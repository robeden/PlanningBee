// Package plan works out what a thermostat's weekly schedule should be.
//
// An ecobee schedule is 7 days of 48 half-hour blocks, each naming a comfort
// setting, and it repeats every week. The plan covers whole days: today and the
// next six, so on a Thursday it runs through Wednesday. Blocks earlier today
// have passed and are left unplanned (see Block.Planned); that weekday is
// planned for next week from tomorrow on.
//
// Each block gets, in priority order:
//  1. the event setting, if any part of the block is inside a booking;
//  2. the warmup setting, if any part is inside a warmup before a booking;
//  3. the room's weekly default covering the block, if any;
//  4. the thermostat's sleep setting, if the block starts in the sleep window;
//  5. Away.
//
// A setting that can't be resolved (for example mode_heat/mode_cool with the
// thermostat off) falls through to the next rule. An optional setting the
// thermostat doesn't have gives way to the one it overrides (see
// rooms.Mode.Optional).
//
// Blocks overlapping a booking that is in progress now (setup, the event
// itself or teardown) are marked Keep: the thermostat's current schedule for
// them is left as it is, so an event under way is never changed.
package plan

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/robeden/planningbee/internal/rooms"
)

const (
	// BlocksPerDay is the number of half-hour blocks in an ecobee day.
	BlocksPerDay = 48
	// AutoThreshold is an inside temperature, in degrees Fahrenheit. When the
	// thermostat is in auto mode and the outside temperature isn't known,
	// mode_cool is used above it and mode_heat at or below it.
	AutoThreshold = 68.0
	// All-day and middle days of multi-day bookings are active these hours.
	AllDayStart = 8 * 60
	AllDayEnd   = 20 * 60
)

// Booking is one room booking from Planning Center, already including setup
// and teardown time.
type Booking struct {
	Event  string
	Start  time.Time
	End    time.Time
	AllDay bool
	Tags   []string
}

// Thermostat is what the plan needs to know about a thermostat right now.
type Thermostat struct {
	Name        string
	HVACMode    string  // "heat", "cool", "auto", "off", ...
	Temperature float64 // degrees F
}

// Block is the plan for one half-hour block.
type Block struct {
	Setting string // comfort setting name
	Reason  string // for logs
	Start   time.Time
	// Keep means the block overlaps a booking in progress, and the
	// thermostat's current schedule for it must not be changed.
	Keep bool
}

// Planned reports whether the plan covers the block. It doesn't cover those
// that passed earlier today, whose current schedule must not be changed.
func (b Block) Planned() bool { return b.Setting != "" }

// Week is a plan indexed by weekday (time.Sunday = 0) and block (0 = 00:00).
type Week [7][BlocksPerDay]Block

// Input is everything Build needs for one thermostat.
type Input struct {
	Now        time.Time // in the church's time zone
	Room       rooms.Room
	RoomName   string
	Thermostat Thermostat
	Sleep      string // sleep comfort setting, "" for none
	SleepStart int    // minutes after midnight
	SleepEnd   int
	Bookings   []Booking             // bookings of this room
	Defaults   []rooms.WeeklyDefault // weekly defaults of this room
	// Has reports whether the thermostat has a comfort setting, by name.
	// Nil means it has them all.
	Has func(name string) bool
	// Outdoor gives the outside temperature (degrees F) expected at a time.
	// In auto mode, mode_cool is used for bookings starting when it is above
	// Cutoff, and mode_heat otherwise. Nil means it isn't known, and
	// AutoThreshold is used instead.
	Outdoor func(time.Time) float64
	Cutoff  float64
}

// resolve is Resolve for a booking starting at start, using the outside
// temperature if it is known. The note, for logs, gives it when it was used.
func (in Input) resolve(m rooms.Mode, start time.Time) (setting, note string) {
	if m.Mode != "" || in.Outdoor == nil || !strings.EqualFold(in.Thermostat.HVACMode, "auto") {
		return Resolve(m, in.Thermostat), ""
	}
	temp := in.Outdoor(start)
	note = fmt.Sprintf(" (outside %.0f°F)", temp)
	if temp > in.Cutoff {
		return m.ModeCool, note
	}
	return m.ModeHeat, note
}

// missing reports whether s, resolved from an optional mode, isn't on the
// thermostat.
func (in Input) missing(m rooms.Mode, s string) bool {
	return m.Optional && s != "" && in.Has != nil && !in.Has(s)
}

// event returns the event setting for a booking's tags and start, and a note for the
// logs: the tag that chose it, and any optional setting skipped for lack of it
// on the thermostat ("hvac_quiet: no Quiet"). outside is resolve's note.
func (in Input) event(tags []string, start time.Time) (setting, note, outside string) {
	tagMode, tag := in.Room.EventMode(tags)
	roomMode, _ := in.Room.EventMode(nil)
	var skipped []string
	for _, m := range []rooms.Mode{tagMode, roomMode, rooms.DefaultEvent} {
		setting, outside = in.resolve(m, start)
		if !in.missing(m, setting) {
			break
		}
		skipped = append(skipped, "no "+setting)
	}
	note = strings.Join(append([]string{tag}, skipped...), ": ")
	return setting, strings.TrimPrefix(note, ": "), outside
}

// warmup returns the warmup for a booking's tags and start, its setting and
// resolve's note, or nil.
func (in Input) warmup(tags []string, start time.Time) (*rooms.Warmup, string, string) {
	for _, w := range []*rooms.Warmup{in.Room.WarmupFor(tags), in.Room.Warmup} {
		if w == nil {
			return nil, "", ""
		}
		if s, outside := in.resolve(w.Mode, start); !in.missing(w.Mode, s) {
			return w, s, outside
		}
	}
	return nil, "", ""
}

// weeklyDefault returns the setting of the weekly default covering the block
// starting at start. Defaults are on the half hour, so they cover whole blocks.
func (in Input) weeklyDefault(start time.Time) (string, bool) {
	for _, d := range in.Defaults {
		if s, e, ok := d.On(start); ok && !start.Before(s) && start.Before(e) {
			return d.Setting, true
		}
	}
	return "", false
}

type interval struct {
	start, end time.Time
	setting    string
	reason     string
}

// Build returns the desired schedule for one thermostat.
func Build(in Input) Week {
	loc := in.Now.Location()
	var events, warmups []interval
	for _, b := range in.Bookings {
		for _, iv := range activeIntervals(b, loc) {
			evSetting, note, evOutside := in.event(b.Tags, iv.start)
			reason := b.Event
			if note != "" {
				reason += " [" + note + "]"
			}
			w, wuSetting, wuOutside := in.warmup(b.Tags, iv.start)
			if evSetting != "" {
				events = append(events, interval{iv.start, iv.end, evSetting, reason + evOutside})
			}
			if w != nil && wuSetting != "" {
				ws := iv.start.Add(-time.Duration(w.Minutes) * time.Minute)
				warmups = append(warmups, interval{ws, iv.start, wuSetting, "warmup: " + reason + wuOutside})
			}
		}
	}
	// Earlier intervals win ties, so results don't depend on input order.
	byStart := func(s []interval) {
		sort.SliceStable(s, func(i, j int) bool { return s[i].start.Before(s[j].start) })
	}
	byStart(events)
	byStart(warmups)
	var inProgress []interval
	for _, iv := range events {
		if !iv.start.After(in.Now) && iv.end.After(in.Now) {
			inProgress = append(inProgress, iv)
		}
	}

	var week Week
	forEachBlock(in.Now, func(day time.Weekday, slot int, start, end time.Time) {
		blk := Block{Setting: rooms.Away, Reason: "away", Start: start}
		if iv, ok := overlapping(events, start, end); ok {
			blk.Setting, blk.Reason = iv.setting, iv.reason
		} else if iv, ok := overlapping(warmups, start, end); ok {
			blk.Setting, blk.Reason = iv.setting, iv.reason
		} else if s, ok := in.weeklyDefault(start); ok {
			blk.Setting, blk.Reason = s, "weekly default"
		} else if in.Sleep != "" && inWindow(slot*30, in.SleepStart, in.SleepEnd) {
			blk.Setting, blk.Reason = in.Sleep, "sleep"
		}
		if iv, ok := overlapping(inProgress, start, end); ok {
			blk.Keep, blk.Reason = true, "in progress, kept: "+iv.reason
		}
		week[day][slot] = blk
	})
	return week
}

// forEachBlock calls fn for each block from the one containing now through the
// end of the sixth day after today. Times are built from wall-clock dates, so
// daylight saving changes don't shift blocks.
func forEachBlock(now time.Time, fn func(day time.Weekday, slot int, start, end time.Time)) {
	loc := now.Location()
	y, m, d := now.Date()
	cur := (now.Hour()*60 + now.Minute()) / 30
	for off := 0; off < 7; off++ {
		for slot := range BlocksPerDay {
			if off == 0 && slot < cur {
				continue
			}
			start := time.Date(y, m, d+off, 0, slot*30, 0, 0, loc)
			end := time.Date(y, m, d+off, 0, slot*30+30, 0, 0, loc)
			fn(start.Weekday(), slot, start, end)
		}
	}
}

// Span is a stretch of time [Start, End).
type Span struct{ Start, End time.Time }

// Active returns the times a booking has the room in use, as the plan
// counts them (see activeIntervals), in loc.
func Active(b Booking, loc *time.Location) []Span {
	ivs := activeIntervals(b, loc)
	out := make([]Span, len(ivs))
	for i, iv := range ivs {
		out[i] = Span{iv.start, iv.end}
	}
	return out
}

// activeIntervals expands a booking into the times the room is in use:
//   - all-day bookings: 08:00-20:00 on every day they cover;
//   - timed bookings within a day: their own times;
//   - timed bookings spanning days: real start until 20:00 on the first day,
//     08:00-20:00 on middle days, 08:00 until real end on the last day.
func activeIntervals(b Booking, loc *time.Location) []interval {
	start, end := b.Start.In(loc), b.End.In(loc)
	if !end.After(start) {
		return nil
	}
	last := end.Add(-time.Nanosecond) // the day of the final instant
	at := func(t time.Time, mins int) time.Time {
		y, m, d := t.Date()
		return time.Date(y, m, d, 0, mins, 0, 0, loc)
	}
	sameDay := func(a, b time.Time) bool {
		ay, am, ad := a.Date()
		by, bm, bd := b.Date()
		return ay == by && am == bm && ad == bd
	}
	if !b.AllDay && sameDay(start, last) {
		return []interval{{start: start, end: end}}
	}
	var out []interval
	for day := at(start, 0); !day.After(last); day = at(day, 24*60) {
		s, e := at(day, AllDayStart), at(day, AllDayEnd)
		if !b.AllDay {
			if sameDay(day, start) {
				s = start
				if !e.After(s) { // starts after 20:00: run to midnight
					e = at(day, 24*60)
				}
			}
			if sameDay(day, last) {
				e = end
				if !e.After(s) { // ends before 08:00: from midnight
					s = at(day, 0)
				}
			}
		}
		if e.After(s) {
			out = append(out, interval{start: s, end: e})
		}
	}
	return out
}

func overlapping(ivs []interval, start, end time.Time) (interval, bool) {
	for _, iv := range ivs {
		if iv.start.Before(end) && iv.end.After(start) {
			return iv, true
		}
	}
	return interval{}, false
}

// inWindow reports whether minute m is in [start, end), wrapping midnight
// when start > end.
func inWindow(m, start, end int) bool {
	if start <= end {
		return m >= start && m < end
	}
	return m >= start || m < end
}

// Resolve picks the comfort setting name for the thermostat's HVAC mode, or
// "" if the mode doesn't apply (e.g. heat/cool-only settings while off).
func Resolve(m rooms.Mode, t Thermostat) string {
	if m.Mode != "" {
		return m.Mode
	}
	switch strings.ToLower(t.HVACMode) {
	case "heat", "auxheatonly":
		return m.ModeHeat
	case "cool":
		return m.ModeCool
	case "auto":
		if t.Temperature > AutoThreshold {
			return m.ModeCool
		}
		return m.ModeHeat
	}
	return ""
}

// Days are ecobee's day names, indexed by time.Weekday.
var Days = [7]string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

// Clock formats a block index as ecobee's "HH:MM", with 48 as "23:59" (the
// API's way of saying end of day).
func Clock(slot int) string {
	if slot >= BlocksPerDay {
		return "23:59"
	}
	return fmt.Sprintf("%02d:%02d", slot/2, slot%2*30)
}
