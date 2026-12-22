// Package syncer runs one sync: read Planning Center bookings and thermostat
// state, plan each managed thermostat's week, and write the blocks that
// differ (or, for thermostats not enabled for writes, only log them).
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/robeden/planningbee/internal/ecobee"
	"github.com/robeden/planningbee/internal/pco"
	"github.com/robeden/planningbee/internal/plan"
	"github.com/robeden/planningbee/internal/rooms"
)

// Calendar is the Planning Center side.
type Calendar interface {
	Rooms(ctx context.Context) ([]pco.Room, error)
	Bookings(ctx context.Context, roomID string, from, to time.Time) ([]pco.Booking, error)
}

// Thermostats is the ecobee side.
type Thermostats interface {
	Thermostats(ctx context.Context) ([]ecobee.Thermostat, error)
	Status(ctx context.Context, id string) (ecobee.Status, error)
	ComfortSettings(ctx context.Context, id string) ([]ecobee.ComfortSetting, error)
	Schedule(ctx context.Context, id string) (ecobee.Schedule, error)
	Weather(ctx context.Context, id string, loc *time.Location) (ecobee.Forecast, error)
	UpdateSchedule(ctx context.Context, id string, u ecobee.ScheduleUpdate) error
}

// Syncer syncs thermostat schedules with room bookings.
type Syncer struct {
	Calendar    Calendar
	Thermostats Thermostats
	Rooms       *rooms.File
	Location    *time.Location
	Logger      *slog.Logger
	// Live reports whether a thermostat (by name) may be written. Others
	// are dry runs.
	Live func(name string) bool
	// PrintPlan logs the whole planned week of each thermostat.
	PrintPlan bool

	// sent holds the last sync's schedule writes, by thermostat ID, until the
	// next one checks them.
	sent map[string]sent
}

// sent is what a sync wrote to a thermostat's schedule.
type sent struct {
	blocks map[block]string // -> comfort setting ref
	lost   int              // syncs in a row that found writes missing
}

type block struct {
	day  string
	slot int
}

// lostLimit is how many syncs in a row may find a thermostat's writes missing
// before it is an error.
const lostLimit = 2

// Result summarises a sync.
type Result struct {
	Thermostats int // thermostats planned
	Changes     int // schedule ranges that differ
	Written     int // ranges written
	// Applied lists the ranges written to live thermostats, and WouldApply
	// the ranges dry-run thermostats would have changed, each in date
	// order. Ranges from different thermostats may overlap; SummarizeLines
	// merges them.
	Applied, WouldApply []Span
	// ThermostatIDs maps ecobee thermostat names to IDs (empty if they
	// couldn't be listed).
	ThermostatIDs map[string]string
	// Bookings holds the bookings read for each room, canceled ones left
	// out. Rooms whose bookings couldn't be read are missing.
	Bookings map[string][]pco.Booking
}

// Span is a stretch [First, Last) of blocks on one date, in a room's
// thermostat, to be set to the comfort setting Setting.
type Span struct {
	Date        time.Time
	First, Last int
	Setting     string
	Room        string
}

// Run syncs once. It carries on past a failing room or thermostat and
// returns all the errors together.
func (s *Syncer) Run(ctx context.Context, now time.Time) (Result, error) {
	now = now.In(s.Location)
	res := Result{ThermostatIDs: map[string]string{}, Bookings: map[string][]pco.Booking{}}
	var errs []error

	thermostats, err := s.Thermostats.Thermostats(ctx)
	if err != nil {
		return res, fmt.Errorf("listing thermostats: %w", err)
	}
	ids := map[string]string{} // name -> id
	for _, t := range thermostats {
		if prev, dup := ids[t.Name]; dup {
			errs = append(errs, fmt.Errorf("two thermostats are named %q (%s and %s)", t.Name, prev, t.ID))
		}
		ids[t.Name] = t.ID
		res.ThermostatIDs[t.Name] = t.ID
	}

	pcoRooms, err := s.Calendar.Rooms(ctx)
	if err != nil {
		return res, fmt.Errorf("listing Planning Center rooms: %w", err)
	}
	roomIDs := map[string]string{}
	for _, r := range pcoRooms {
		roomIDs[r.Name] = r.ID
	}

	sleepStart, _ := rooms.ParseClock(s.Rooms.Sleep.Start)
	sleepEnd, _ := rooms.ParseClock(s.Rooms.Sleep.End)
	// Bookings that end after the current block starts, through 8 days out
	// (7 days of schedule plus up to a day of warmup).
	from := now.Truncate(30 * time.Minute)
	to := now.AddDate(0, 0, 8)

	for _, roomName := range sortedKeys(s.Rooms.Rooms) {
		room := s.Rooms.Rooms[roomName]
		roomID, ok := roomIDs[roomName]
		if !ok {
			errs = append(errs, fmt.Errorf("room %q: no Planning Center room with that name", roomName))
			continue
		}
		raw, err := s.Calendar.Bookings(ctx, roomID, from, to)
		if err != nil {
			errs = append(errs, fmt.Errorf("room %q: %w", roomName, err))
			continue
		}
		var bookings []plan.Booking
		res.Bookings[roomName] = []pco.Booking{}
		for _, b := range raw {
			if b.Canceled {
				s.Logger.Debug("skipping canceled booking", "room", roomName, "event", b.Event, "start", b.Start)
				continue
			}
			res.Bookings[roomName] = append(res.Bookings[roomName], b)
			bookings = append(bookings, plan.Booking{
				Event: b.Event, Start: b.Start, End: b.End, AllDay: b.AllDay, Tags: b.Tags,
			})
		}
		s.Logger.Info("room bookings", "room", roomName, "bookings", len(bookings), "skipped", len(raw)-len(bookings))

		for _, tName := range room.Thermostats {
			id, ok := ids[tName]
			if !ok {
				errs = append(errs, fmt.Errorf("thermostat %q: not found in ecobee", tName))
				continue
			}
			in := plan.Input{
				Now: now, Room: room, RoomName: roomName, Bookings: bookings,
				Defaults:   s.Rooms.DefaultsFor(roomName),
				Sleep:      s.Rooms.Thermostats[tName].SleepSetting(),
				SleepStart: sleepStart, SleepEnd: sleepEnd,
			}
			changes, written, spans, err := s.syncThermostat(ctx, tName, id, in)
			res.Thermostats++
			res.Changes += changes
			res.Written += written
			if s.Live != nil && s.Live(tName) {
				res.Applied = append(res.Applied, spans...)
			} else {
				res.WouldApply = append(res.WouldApply, spans...)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("thermostat %q: %w", tName, err))
			}
		}
	}
	for _, spans := range [][]Span{res.Applied, res.WouldApply} {
		sort.SliceStable(spans, func(i, j int) bool { return spans[i].Date.Before(spans[j].Date) })
	}
	return res, errors.Join(errs...)
}

// syncThermostat returns the number of runs that differ, the number of
// updates written, and the spans of the runs: written ones when live (none
// if a write fails), or those that would be written in a dry run.
func (s *Syncer) syncThermostat(ctx context.Context, name, id string, in plan.Input) (changes, written int, spans []Span, err error) {
	status, err := s.Thermostats.Status(ctx, id)
	if err != nil {
		return 0, 0, nil, err
	}
	settings, err := s.Thermostats.ComfortSettings(ctx, id)
	if err != nil {
		return 0, 0, nil, err
	}
	refs := map[string]string{}  // name -> ref
	names := map[string]string{} // ref -> name, for logs
	for _, cs := range settings {
		refs[strings.ToLower(cs.Name)] = cs.Ref
		names[cs.Ref] = cs.Name
	}
	var missing []string
	for _, n := range s.Rooms.SettingsFor(name) {
		if _, ok := refs[strings.ToLower(n)]; !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return 0, 0, nil, fmt.Errorf("missing comfort settings %s", strings.Join(missing, ", "))
	}
	var absent []string
	for _, n := range s.Rooms.OptionalSettingsFor(name) {
		if _, ok := refs[strings.ToLower(n)]; !ok {
			absent = append(absent, n)
		}
	}
	if len(absent) > 0 {
		s.Logger.Debug("optional comfort settings not on thermostat", "thermostat", name, "settings", strings.Join(absent, ", "))
	}
	current, err := s.Thermostats.Schedule(ctx, id)
	if err != nil {
		return 0, 0, nil, err
	}

	in.Thermostat = plan.Thermostat{Name: name, HVACMode: status.HVACMode, Temperature: status.Temperature}
	in.Has = func(n string) bool { _, ok := refs[strings.ToLower(n)]; return ok }
	live := s.Live != nil && s.Live(name)
	log := s.Logger.With("thermostat", name, "hvac_mode", status.HVACMode, "temperature", status.Temperature, "live", live)
	// Only auto mode has to choose between heat and cool settings.
	if strings.EqualFold(status.HVACMode, "auto") && in.Room.SplitsHeatCool() {
		if fc, err := s.Thermostats.Weather(ctx, id, s.Location); err != nil {
			log.Warn("no outside temperature; choosing heat or cool settings by inside temperature", "err", err)
		} else {
			in.Outdoor, in.Cutoff = fc.At, s.Rooms.Cutoff()
			log.Info("choosing heat or cool settings by outside temperature", "outside_now", fc.Current(), "cutoff", in.Cutoff)
		}
	}
	week := plan.Build(in)
	if status.IsConnected {
		log.Info("thermostat online", "connected", true)
	} else {
		log.Warn("thermostat offline: ecobee may not apply changes to it", "connected", false)
	}
	lost := s.checkSent(id, current, log)
	if lost >= lostLimit {
		// Carry on, to send them again, but report it. The text has no
		// details that vary, so it alerts once.
		offline := ""
		if !status.IsConnected {
			offline = " (it is offline)"
		}
		defer func() {
			err = errors.Join(err, fmt.Errorf("ecobee accepts schedule changes but they don't stick%s", offline))
		}()
	}
	if s.PrintPlan {
		for _, line := range Describe(week) {
			log.Info("plan", "day", line.Day, "blocks", line.Text)
		}
	}

	runs, err := Diff(week, current, refs)
	if err != nil {
		return 0, 0, nil, err
	}
	for _, k := range Kept(week, current, refs) {
		log.Info("keeping (event in progress)",
			"date", k.Date.Format("Mon Jan 2"), "from", plan.Clock(k.First), "to", plan.Clock(k.Last),
			"setting", k.Setting, "is", displayRefs(k.Was, names), "reason", k.Reason)
	}
	for _, r := range runs {
		log.Info(map[bool]string{true: "changing", false: "would change"}[live],
			"date", r.Date.Format("Mon Jan 2"), "from", plan.Clock(r.First), "to", plan.Clock(r.Last),
			"setting", r.Setting, "was", displayRefs(r.Was, names), "reason", r.Reason)
	}
	if len(runs) == 0 {
		log.Info("schedule up to date")
	}
	for _, r := range runs {
		spans = append(spans, Span{Date: r.Date, First: r.First, Last: r.Last, Setting: r.Setting, Room: in.RoomName})
	}
	if !live {
		return len(runs), 0, spans, nil
	}
	for _, u := range Merge(runs, refs) {
		if err := s.Thermostats.UpdateSchedule(ctx, id, u); err != nil {
			return len(runs), written, nil, err
		}
		written++
		s.recordSent(id, u, lost)
		log.Info("schedule change sent", "days", strings.Join(u.Days, ","), "from", u.First, "to", u.Last, "setting", displayRefs([]string{u.Ref}, names))
	}
	return len(runs), written, spans, nil
}

// recordSent notes a schedule write for the next sync's checkSent.
func (s *Syncer) recordSent(id string, u ecobee.ScheduleUpdate, lost int) {
	if s.sent == nil {
		s.sent = map[string]sent{}
	}
	w, ok := s.sent[id]
	if !ok {
		w = sent{blocks: map[block]string{}, lost: lost}
		s.sent[id] = w
	}
	for slot := range plan.BlocksPerDay {
		// Clock strings of one form sort by time.
		if c := plan.Clock(slot); c >= u.First && c < u.Last {
			for _, d := range u.Days {
				w.blocks[block{d, slot}] = u.Ref
			}
		}
	}
}

// checkSent compares the thermostat's schedule with what the last sync wrote
// to it, and forgets the latter. It returns how many syncs in a row, this one
// included, found writes missing.
func (s *Syncer) checkSent(id string, current ecobee.Schedule, log *slog.Logger) int {
	w, ok := s.sent[id]
	if !ok {
		return 0
	}
	delete(s.sent, id)
	missing := 0
	for b, ref := range w.blocks {
		if day := current[b.day]; b.slot >= len(day) || day[b.slot] != ref {
			missing++
		}
	}
	if missing == 0 {
		log.Info("earlier schedule changes confirmed", "blocks", len(w.blocks))
		return 0
	}
	log.Warn("earlier schedule changes didn't stick", "blocks_missing", missing, "blocks_sent", len(w.blocks), "times", w.lost+1)
	return w.lost + 1
}

// Run is a stretch of one day's blocks [First, Last) that should change to
// Setting.
type Run struct {
	Day         time.Weekday
	Date        time.Time // the date the blocks stand for
	First, Last int
	Setting     string
	Reason      string
	Was         []string // current refs, deduplicated
}

// Diff compares the plan with the current schedule. refs maps lowercase
// comfort setting names to refs.
// Blocks of an event in progress (plan.Block.Keep) are never changed.
func Diff(week plan.Week, current ecobee.Schedule, refs map[string]string) ([]Run, error) {
	return diff(week, current, refs, false)
}

// diff compares the blocks whose Keep is keep.
func diff(week plan.Week, current ecobee.Schedule, refs map[string]string, keep bool) ([]Run, error) {
	var runs []Run
	for day := time.Sunday; day <= time.Saturday; day++ {
		cur := current[plan.Days[day]]
		if len(cur) != plan.BlocksPerDay {
			return nil, fmt.Errorf("schedule for %s has %d blocks, want %d", plan.Days[day], len(cur), plan.BlocksPerDay)
		}
		var open *Run
		for slot := 0; slot <= plan.BlocksPerDay; slot++ {
			var want string
			var blk plan.Block
			if slot < plan.BlocksPerDay {
				blk = week[day][slot]
				want = refs[strings.ToLower(blk.Setting)]
			}
			differs := slot < plan.BlocksPerDay && blk.Keep == keep && want != cur[slot]
			// A day's blocks stand for two dates (later today, and earlier
			// next week), so runs also break where the date changes.
			if open != nil && (!differs || blk.Setting != open.Setting || !sameDate(blk.Start, open.Date)) {
				open.Last = slot
				runs = append(runs, *open)
				open = nil
			}
			if differs {
				if open == nil {
					open = &Run{Day: day, Date: blk.Start, First: slot, Setting: blk.Setting, Reason: blk.Reason}
				}
				if !slices.Contains(open.Was, cur[slot]) {
					open.Was = append(open.Was, cur[slot])
				}
			}
		}
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Date.Before(runs[j].Date) })
	return runs, nil
}

// Kept returns the changes Diff leaves out because their event is in
// progress: blocks marked Keep whose current setting differs from the plan.
// They are only logged.
func Kept(week plan.Week, current ecobee.Schedule, refs map[string]string) []Run {
	runs, _ := diff(week, current, refs, true)
	return runs
}

// Merge turns runs into API updates, combining identical ranges across days.
func Merge(runs []Run, refs map[string]string) []ecobee.ScheduleUpdate {
	type key struct {
		first, last int
		ref         string
	}
	var order []key
	days := map[key][]string{}
	for _, r := range runs {
		k := key{r.First, r.Last, refs[strings.ToLower(r.Setting)]}
		if _, ok := days[k]; !ok {
			order = append(order, k)
		}
		days[k] = append(days[k], plan.Days[r.Day])
	}
	out := make([]ecobee.ScheduleUpdate, 0, len(order))
	for _, k := range order {
		out = append(out, ecobee.ScheduleUpdate{Days: days[k], First: plan.Clock(k.first), Last: plan.Clock(k.last), Ref: k.ref})
	}
	return out
}

// Line is one day of a plan, for logs.
type Line struct {
	Day  string
	Text string
}

// Describe summarises a planned week as "HH:MM-HH:MM Setting" stretches,
// starting with today.
func Describe(week plan.Week) []Line {
	var out []Line
	for day := time.Sunday; day <= time.Saturday; day++ {
		var parts []string
		start := 0
		for slot := 1; slot <= plan.BlocksPerDay; slot++ {
			if slot == plan.BlocksPerDay || week[day][slot].Setting != week[day][start].Setting || week[day][slot].Reason != week[day][start].Reason {
				end := plan.Clock(slot)
				if slot == plan.BlocksPerDay {
					end = "24:00"
				}
				b := week[day][start]
				p := fmt.Sprintf("%s-%s %s", plan.Clock(start), end, b.Setting)
				if b.Reason != "away" && b.Reason != "sleep" {
					p += " (" + b.Reason + ")"
				}
				parts = append(parts, p)
				start = slot
			}
		}
		out = append(out, Line{Day: plan.Days[day], Text: strings.Join(parts, " | ")})
	}
	return out
}

// dayAbbr are two-letter day names, indexed by time.Weekday.
var dayAbbr = [7]string{"Su", "Mo", "Tu", "We", "Th", "Fr", "Sa"}

// SummarizeLines describes spans one per line, each indented, with the
// comfort setting and room, e.g. "  Sa 22:30-24 - Home (Gym)". Lines are in
// date then time order; overlapping or touching spans with the same setting
// and room (say, from two thermostats in a room) are merged. It returns ""
// for no spans.
func SummarizeLines(spans []Span) string {
	sorted := slices.Clone(spans)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if !sameDate(a.Date, b.Date) {
			return a.Date.Before(b.Date)
		}
		if a.First != b.First {
			return a.First < b.First
		}
		return a.Last < b.Last
	})
	var merged []Span
	for _, sp := range sorted {
		joined := false
		for i := range merged {
			m := &merged[i]
			if m.Setting == sp.Setting && m.Room == sp.Room && sameDate(m.Date, sp.Date) && sp.First <= m.Last && sp.Last >= m.First {
				m.First, m.Last = min(m.First, sp.First), max(m.Last, sp.Last)
				joined = true
				break
			}
		}
		if !joined {
			merged = append(merged, sp)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if !sameDate(a.Date, b.Date) {
			return a.Date.Before(b.Date)
		}
		if a.First != b.First {
			return a.First < b.First
		}
		return a.Room < b.Room
	})
	lines := make([]string, len(merged))
	for i, m := range merged {
		lines[i] = fmt.Sprintf("  %s %s-%s - %s (%s)", dayAbbr[m.Date.Weekday()], shortClock(m.First), shortClock(m.Last), m.Setting, m.Room)
	}
	return strings.Join(lines, "\n")
}

// shortClock formats a block boundary as "13" or "13:30"; 48 is "24".
func shortClock(slot int) string {
	if slot%2 == 0 {
		return fmt.Sprint(slot / 2)
	}
	return fmt.Sprintf("%d:30", slot/2)
}

func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func displayRefs(refs []string, names map[string]string) string {
	out := make([]string, len(refs))
	for i, r := range refs {
		if n, ok := names[r]; ok {
			out[i] = n
		} else {
			out[i] = r
		}
	}
	return strings.Join(out, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
