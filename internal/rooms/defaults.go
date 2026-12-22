package rooms

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// WeeklyDefault is a block of time, repeating every week, when rooms use a
// comfort setting although nothing is on the calendar. Events (and their
// warmups) take priority over it; it takes priority over sleep and Away.
type WeeklyDefault struct {
	Day     string   `json:"day"`   // full English day name, any case
	Start   string   `json:"start"` // local times on the half hour
	End     string   `json:"end"`   // after Start; "24:00" is midnight
	Setting string   `json:"setting"`
	Rooms   []string `json:"rooms"`
	// PasscodeLock locks the rooms' thermostats for the whole block, events
	// included. Needs THERMOSTAT_PASSCODE.
	PasscodeLock bool `json:"passcode_lock"`
}

// Weekday returns the day of the week.
func (d WeeklyDefault) Weekday() (time.Weekday, error) {
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(d.Day, day.String()) {
			return day, nil
		}
	}
	return 0, fmt.Errorf("day: %q: want a full day name such as Sunday", d.Day)
}

// Minutes returns the start and end in minutes after midnight.
func (d WeeklyDefault) Minutes() (start, end int, err error) {
	if start, err = ParseClock(d.Start); err != nil {
		return 0, 0, fmt.Errorf("start: %w", err)
	}
	if d.End == "24:00" {
		return start, 24 * 60, nil
	}
	if end, err = ParseClock(d.End); err != nil {
		return 0, 0, fmt.Errorf("end: %w", err)
	}
	if end <= start {
		return 0, 0, fmt.Errorf("end %s must be after start %s (split a block that passes midnight in two)", d.End, d.Start)
	}
	return start, end, nil
}

// On returns when the block starts and ends on the date of t, in t's time
// zone. ok is false if that date is another day of the week.
func (d WeeklyDefault) On(t time.Time) (start, end time.Time, ok bool) {
	day, err := d.Weekday()
	if err != nil || t.Weekday() != day {
		return time.Time{}, time.Time{}, false
	}
	s, e, err := d.Minutes()
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	y, m, dd := t.Date()
	return time.Date(y, m, dd, 0, s, 0, 0, t.Location()), time.Date(y, m, dd, 0, e, 0, 0, t.Location()), true
}

// DefaultsFor returns the weekly defaults of a room.
func (f *File) DefaultsFor(room string) []WeeklyDefault {
	var out []WeeklyDefault
	for _, d := range f.WeeklyDefaults {
		if slices.Contains(d.Rooms, room) {
			out = append(out, d)
		}
	}
	return out
}

// UsesPasscode reports whether anything in the file asks for thermostats to
// be passcode locked.
func (f *File) UsesPasscode() bool {
	return f.PasscodeEnableTag != "" ||
		slices.ContainsFunc(f.WeeklyDefaults, func(d WeeklyDefault) bool { return d.PasscodeLock })
}

func (f *File) validateDefaults() []error {
	var errs []error
	type block struct{ index, start, end int }
	type roomDay struct {
		room string
		day  time.Weekday
	}
	seen := map[roomDay][]block{}
	for i, d := range f.WeeklyDefaults {
		where := fmt.Sprintf("weekly_defaults[%d]", i)
		day, dayErr := d.Weekday()
		start, end, timeErr := d.Minutes()
		for _, err := range []error{dayErr, timeErr} {
			if err != nil {
				errs = append(errs, fmt.Errorf("%s.%w", where, err))
			}
		}
		if strings.TrimSpace(d.Setting) == "" {
			errs = append(errs, fmt.Errorf(`%s: needs "setting"`, where))
		}
		if len(d.Rooms) == 0 {
			errs = append(errs, fmt.Errorf("%s: no rooms", where))
		}
		for _, room := range d.Rooms {
			if _, ok := f.Rooms[room]; !ok {
				errs = append(errs, fmt.Errorf("%s: room %q isn't in rooms", where, room))
				continue
			}
			if dayErr != nil || timeErr != nil {
				continue
			}
			k := roomDay{room, day}
			for _, b := range seen[k] {
				if b.index != i && start < b.end && b.start < end {
					errs = append(errs, fmt.Errorf("%s: overlaps weekly_defaults[%d] in room %q", where, b.index, room))
				}
			}
			seen[k] = append(seen[k], block{i, start, end})
		}
	}
	return errs
}
