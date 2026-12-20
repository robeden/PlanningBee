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
}

// Result summarises a sync.
type Result struct {
	Thermostats int // thermostats planned
	Changes     int // schedule ranges that differ
	Written     int // ranges written
	// Applied lists the ranges written to live thermostats, and WouldApply
	// the ranges dry-run thermostats would have changed, each in date
	// order. Ranges from different thermostats may overlap; Summarize
	// merges them.
	Applied, WouldApply []Span
}

// Span is a stretch [First, Last) of blocks on one date.
type Span struct {
	Date        time.Time
	First, Last int
}

// Run syncs once. It carries on past a failing room or thermostat and
// returns all the errors together.
func (s *Syncer) Run(ctx context.Context, now time.Time) (Result, error) {
	now = now.In(s.Location)
	var res Result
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
		for _, b := range raw {
			if b.Canceled {
				s.Logger.Debug("skipping canceled booking", "room", roomName, "event", b.Event, "start", b.Start)
				continue
			}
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
	week := plan.Build(in)
	live := s.Live != nil && s.Live(name)
	log := s.Logger.With("thermostat", name, "hvac_mode", status.HVACMode, "temperature", status.Temperature, "live", live)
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
		spans = append(spans, Span{Date: r.Date, First: r.First, Last: r.Last})
	}
	if !live {
		return len(runs), 0, spans, nil
	}
	for _, u := range Merge(runs, refs) {
		if err := s.Thermostats.UpdateSchedule(ctx, id, u); err != nil {
			return len(runs), written, nil, err
		}
		written++
	}
	return len(runs), written, spans, nil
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

// Summarize describes spans briefly, e.g. "Mo 13-14, Tu 15-17,19-20:30":
// one entry per date in date order, with overlapping or touching spans
// (say, from two thermostats in a room) merged. Times are 24-hour, with
// minutes only when not on the hour. It returns "" for no spans.
func Summarize(spans []Span) string {
	type date struct {
		y   int
		m   time.Month
		d   int
		day time.Weekday
	}
	var order []date
	byDate := map[date][][2]int{}
	for _, sp := range spans {
		y, m, d := sp.Date.Date()
		k := date{y, m, d, sp.Date.Weekday()}
		if _, ok := byDate[k]; !ok {
			order = append(order, k)
		}
		byDate[k] = append(byDate[k], [2]int{sp.First, sp.Last})
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		return time.Date(a.y, a.m, a.d, 0, 0, 0, 0, time.UTC).Before(time.Date(b.y, b.m, b.d, 0, 0, 0, 0, time.UTC))
	})
	var parts []string
	for _, k := range order {
		ivs := byDate[k]
		sort.Slice(ivs, func(i, j int) bool { return ivs[i][0] < ivs[j][0] })
		var merged [][2]int
		for _, iv := range ivs {
			if n := len(merged); n > 0 && iv[0] <= merged[n-1][1] {
				merged[n-1][1] = max(merged[n-1][1], iv[1])
				continue
			}
			merged = append(merged, iv)
		}
		ranges := make([]string, len(merged))
		for i, iv := range merged {
			ranges[i] = shortClock(iv[0]) + "-" + shortClock(iv[1])
		}
		parts = append(parts, dayAbbr[k.day]+" "+strings.Join(ranges, ","))
	}
	return strings.Join(parts, ", ")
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
