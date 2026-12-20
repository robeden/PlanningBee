// Package plan works out what a thermostat's weekly schedule should be.
//
// An ecobee schedule is 7 days of 48 half-hour blocks, each naming a comfort
// setting, and it repeats every week. The plan covers the next 168 hours from
// now: blocks later today stand for today, and blocks earlier today stand for
// the same weekday next week (today's have already passed).
//
// Each block gets, in priority order:
//  1. the event setting, if any part of the block is inside a booking;
//  2. the warmup setting, if any part is inside a warmup before a booking;
//  3. the thermostat's sleep setting, if the block starts in the sleep window;
//  4. Away.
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
	// AutoThreshold picks mode_cool above it and mode_heat at or below it,
	// when the thermostat is in auto mode. Degrees Fahrenheit.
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
	Bookings   []Booking // bookings of this room
	// Has reports whether the thermostat has a comfort setting, by name.
	// Nil means it has them all.
	Has func(name string) bool
}

// missing reports whether s, resolved from an optional mode, isn't on the
// thermostat.
func (in Input) missing(m rooms.Mode, s string) bool {
	return m.Optional && s != "" && in.Has != nil && !in.Has(s)
}

// event returns the event setting for a booking's tags, and a note for the
// logs: the tag that chose it, and any optional setting skipped for lack of it
// on the thermostat ("hvac_quiet: no Quiet").
func (in Input) event(tags []string) (setting, note string) {
	tagMode, tag := in.Room.EventMode(tags)
	roomMode, _ := in.Room.EventMode(nil)
	var skipped []string
	for _, m := range []rooms.Mode{tagMode, roomMode, rooms.DefaultEvent} {
		setting = Resolve(m, in.Thermostat)
		if !in.missing(m, setting) {
			break
		}
		skipped = append(skipped, "no "+setting)
	}
	note = strings.Join(append([]string{tag}, skipped...), ": ")
	return setting, strings.TrimPrefix(note, ": ")
}

// warmup returns the warmup for a booking's tags and its setting, or nil.
func (in Input) warmup(tags []string) (*rooms.Warmup, string) {
	for _, w := range []*rooms.Warmup{in.Room.WarmupFor(tags), in.Room.Warmup} {
		if w == nil {
			return nil, ""
		}
		if s := Resolve(w.Mode, in.Thermostat); !in.missing(w.Mode, s) {
			return w, s
		}
	}
	return nil, ""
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
		evSetting, note := in.event(b.Tags)
		reason := b.Event
		if note != "" {
			reason += " [" + note + "]"
		}
		w, wuSetting := in.warmup(b.Tags)
		for _, iv := range activeIntervals(b, loc) {
			if evSetting != "" {
				events = append(events, interval{iv.start, iv.end, evSetting, reason})
			}
			if w != nil && wuSetting != "" {
				ws := iv.start.Add(-time.Duration(w.Minutes) * time.Minute)
				warmups = append(warmups, interval{ws, iv.start, wuSetting, "warmup: " + reason})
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

// forEachBlock calls fn for each of the 336 blocks in the 168 hours starting
// at the block containing now. Times are built from wall-clock dates, so
// daylight saving changes don't shift blocks.
func forEachBlock(now time.Time, fn func(day time.Weekday, slot int, start, end time.Time)) {
	loc := now.Location()
	y, m, d := now.Date()
	cur := (now.Hour()*60 + now.Minute()) / 30
	for off := 0; off <= 7; off++ {
		for slot := range BlocksPerDay {
			if (off == 0 && slot < cur) || (off == 7 && slot >= cur) {
				continue
			}
			start := time.Date(y, m, d+off, 0, slot*30, 0, 0, loc)
			end := time.Date(y, m, d+off, 0, slot*30+30, 0, 0, loc)
			fn(start.Weekday(), slot, start, end)
		}
	}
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
