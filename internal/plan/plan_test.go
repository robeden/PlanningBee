package plan

import (
	"testing"
	"time"

	"github.com/robeden/planningbee/internal/rooms"
)

var chicago = mustLoad("America/Chicago")

func mustLoad(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// at builds a Chicago time.
func at(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, chicago)
}

var sanctuary = rooms.Room{
	Thermostats: []string{"Sanctuary Front North"},
	Warmup:      &rooms.Warmup{Minutes: 60, Mode: rooms.Mode{ModeHeat: "Heat Pre", ModeCool: "Cool Pre"}},
}

func input(now time.Time, room rooms.Room, hvac string, temp float64, bookings ...Booking) Input {
	return Input{
		Now: now, Room: room, RoomName: "Sanctuary",
		Thermostat: Thermostat{Name: "T", HVACMode: hvac, Temperature: temp},
		Sleep:      "Sleep", SleepStart: 19 * 60, SleepEnd: 7 * 60,
		Bookings: bookings,
	}
}

// settings returns the settings of day's blocks from "HH:MM" for n blocks.
func settings(w Week, day time.Weekday, from string, n int) []string {
	m, err := rooms.ParseClock(from)
	if err != nil {
		panic(err)
	}
	var out []string
	for i := range n {
		out = append(out, w[day][m/30+i].Setting)
	}
	return out
}

func expect(t *testing.T, w Week, day time.Weekday, from string, want ...string) {
	t.Helper()
	got := settings(w, day, from, len(want))
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s from %s: got %q, want %q", day, from, got, want)
			return
		}
	}
}

// Saturday Nov 28 2026, 10:10.
var now = at(2026, 11, 28, 10, 10)

func TestLordsSupperWithWarmupInHeatMode(t *testing.T) {
	w := Build(input(now, sanctuary, "heat", 65,
		Booking{Event: "Lord's Supper", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 9, 45)}))

	expect(t, w, time.Sunday, "06:30", "Sleep", "Away", "Away", "Heat Pre", "Heat Pre", "Home", "Home", "Away")
	expect(t, w, time.Sunday, "18:30", "Away", "Sleep")
	if r := w[time.Sunday][18].Reason; r != "Lord's Supper" {
		t.Errorf("reason = %q", r)
	}
}

func TestShortWarmupCoversWholeBlock(t *testing.T) {
	room := sanctuary
	room.Warmup = &rooms.Warmup{Minutes: 28, Mode: rooms.Mode{Mode: "Pre"}}
	w := Build(input(now, room, "heat", 65,
		Booking{Event: "E", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 10, 30)}))
	expect(t, w, time.Sunday, "08:00", "Away", "Pre", "Home", "Home", "Home", "Away")
}

func TestUnalignedEventCoversPartialBlocks(t *testing.T) {
	room := sanctuary
	room.Warmup = nil
	w := Build(input(now, room, "heat", 65,
		Booking{Event: "E", Start: at(2026, 11, 29, 9, 15), End: at(2026, 11, 29, 9, 31)}))
	expect(t, w, time.Sunday, "08:30", "Away", "Home", "Home", "Away")
}

func TestBackToBackEventsKeepHomeThroughGap(t *testing.T) {
	w := Build(input(now, sanctuary, "heat", 65,
		Booking{Event: "A", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 9, 45)},
		Booking{Event: "B", Start: at(2026, 11, 29, 10, 30), End: at(2026, 11, 29, 11, 0)}))
	// B's warmup (09:30-10:30) overlaps A; event wins at 09:30, warmup at 10:00.
	expect(t, w, time.Sunday, "08:00", "Heat Pre", "Heat Pre", "Home", "Home", "Heat Pre", "Home", "Away")
}

func TestCoolAndAutoModes(t *testing.T) {
	b := Booking{Event: "E", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 10, 0)}
	for _, tc := range []struct {
		hvac string
		temp float64
		want string
	}{
		{"cool", 60, "Cool Pre"},
		{"heat", 80, "Heat Pre"},
		{"auto", 68.5, "Cool Pre"},
		{"auto", 68, "Heat Pre"},
		{"auto", 60, "Heat Pre"},
		{"off", 60, "Away"}, // no "mode" to fall back on: warmup skipped
	} {
		w := Build(input(now, sanctuary, tc.hvac, tc.temp, b))
		if got := w[time.Sunday][16].Setting; got != tc.want {
			t.Errorf("%s at %v: got %q, want %q", tc.hvac, tc.temp, got, tc.want)
		}
		if got := w[time.Sunday][18].Setting; got != "Home" {
			t.Errorf("%s: event block = %q", tc.hvac, got)
		}
	}
}

func TestOffModeUsesPlainMode(t *testing.T) {
	room := sanctuary
	room.Warmup = &rooms.Warmup{Minutes: 30, Mode: rooms.Mode{Mode: "Pre"}}
	w := Build(input(now, room, "off", 60,
		Booking{Event: "E", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 10, 0)}))
	expect(t, w, time.Sunday, "08:30", "Pre", "Home")
}

func TestEventTagOverridesEventSetting(t *testing.T) {
	gym := rooms.Room{
		Thermostats: []string{"Gym"},
		Warmup:      &rooms.Warmup{Minutes: 30, Mode: rooms.Mode{ModeHeat: "Heat Pre", ModeCool: "Cool Pre"}},
		Tags: map[string]rooms.TagOverride{
			"Homeschool": {Event: &rooms.Mode{Mode: "Homeschool"}},
			"Zzz":        {Event: &rooms.Mode{Mode: "Quiet"}},
		},
	}
	w := Build(input(now, gym, "heat", 65,
		Booking{Event: "Co-op", Start: at(2026, 12, 3, 8, 30), End: at(2026, 12, 3, 12, 30), Tags: []string{"zzz", "homeschool"}},
		Booking{Event: "Basketball", Start: at(2026, 12, 3, 18, 0), End: at(2026, 12, 3, 19, 0)}))
	expect(t, w, time.Thursday, "07:30", "Away", "Heat Pre", "Homeschool")
	expect(t, w, time.Thursday, "12:00", "Homeschool", "Away")
	expect(t, w, time.Thursday, "17:30", "Heat Pre", "Home", "Home", "Sleep")
	if r := w[time.Thursday][17].Reason; r != "Co-op [Homeschool]" {
		t.Errorf("reason = %q", r)
	}
}

func TestAllDayEventRunsEightToEight(t *testing.T) {
	w := Build(input(now, sanctuary, "heat", 65,
		Booking{Event: "Retreat", Start: at(2026, 11, 30, 0, 0), End: at(2026, 12, 2, 0, 0), AllDay: true}))
	for _, day := range []time.Weekday{time.Monday, time.Tuesday} {
		expect(t, w, day, "06:30", "Sleep", "Heat Pre", "Heat Pre", "Home")
		expect(t, w, day, "19:30", "Home", "Sleep")
	}
	expect(t, w, time.Wednesday, "08:00", "Away")
}

func TestMultiDayTimedEvent(t *testing.T) {
	thursday := at(2026, 12, 3, 10, 10)
	w := Build(input(thursday, sanctuary, "heat", 65,
		Booking{Event: "Conference", Start: at(2026, 12, 4, 18, 0), End: at(2026, 12, 6, 12, 0)}))
	expect(t, w, time.Friday, "16:30", "Away", "Heat Pre", "Heat Pre", "Home", "Home", "Home", "Home", "Sleep")
	expect(t, w, time.Saturday, "07:00", "Heat Pre", "Heat Pre", "Home")
	expect(t, w, time.Saturday, "19:30", "Home", "Sleep")
	expect(t, w, time.Sunday, "07:00", "Heat Pre", "Heat Pre", "Home")
	expect(t, w, time.Sunday, "11:30", "Home", "Away")
}

func TestCoversTodayAndNextSixDays(t *testing.T) {
	w := Build(input(now, sanctuary, "heat", 65,
		// Today (Saturday) at 08:00 has passed...
		Booking{Event: "Past", Start: at(2026, 11, 28, 8, 0), End: at(2026, 11, 28, 9, 0)},
		// ...and next Saturday isn't planned until tomorrow.
		Booking{Event: "Next week", Start: at(2026, 12, 5, 8, 0), End: at(2026, 12, 5, 9, 0)},
		// Later today and all of Friday, the last day, are.
		Booking{Event: "Last day", Start: at(2026, 12, 4, 22, 0), End: at(2026, 12, 5, 0, 0)},
		Booking{Event: "Today", Start: at(2026, 11, 28, 14, 0), End: at(2026, 11, 28, 15, 0)}))
	for day := range w {
		for slot, b := range w[day] {
			want := time.Weekday(day) != time.Saturday || slot >= 20
			if b.Planned() != want {
				t.Errorf("%s %s: Planned = %v, want %v", time.Weekday(day), Clock(slot), b.Planned(), want)
			}
		}
	}
	expect(t, w, time.Friday, "21:00", "Heat Pre", "Heat Pre", "Home", "Home", "Home", "Home")
	if d := w[time.Friday][47].Start; !d.Equal(at(2026, 12, 4, 23, 30)) {
		t.Errorf("Friday 23:30 block stands for %v", d)
	}
	expect(t, w, time.Saturday, "13:00", "Heat Pre", "Heat Pre", "Home", "Home", "Away")
	// The current block (10:00) is today's.
	if d := w[time.Saturday][20].Start; !d.Equal(at(2026, 11, 28, 10, 0)) {
		t.Errorf("10:00 block stands for %v", d)
	}

	// The next day, all of Saturday is planned for next week.
	w = Build(input(at(2026, 11, 29, 0, 0), sanctuary, "heat", 65,
		Booking{Event: "Next week", Start: at(2026, 12, 5, 8, 0), End: at(2026, 12, 5, 9, 0)}))
	expect(t, w, time.Saturday, "07:00", "Heat Pre", "Heat Pre", "Home", "Home", "Away")
}

func TestWarmupOnLastDayForBookingAfterIt(t *testing.T) {
	w := Build(input(now, sanctuary, "heat", 65,
		Booking{Event: "E", Start: at(2026, 12, 5, 0, 30), End: at(2026, 12, 5, 2, 0)}))
	expect(t, w, time.Friday, "23:00", "Sleep", "Heat Pre")
}

func TestNoSleepSetting(t *testing.T) {
	in := input(now, sanctuary, "heat", 65)
	in.Sleep = ""
	w := Build(in)
	expect(t, w, time.Monday, "00:00", "Away")
	expect(t, w, time.Monday, "22:00", "Away")
}

func TestDaylightSavingDay(t *testing.T) {
	// Nov 1 2026 is the fall-back day (25 hours); blocks still follow the clock.
	n := at(2026, 10, 31, 12, 0)
	w := Build(input(n, sanctuary, "heat", 65,
		Booking{Event: "E", Start: at(2026, 11, 1, 9, 0), End: at(2026, 11, 1, 10, 0)}))
	expect(t, w, time.Sunday, "08:00", "Heat Pre", "Heat Pre", "Home", "Home", "Away")
}

func TestClock(t *testing.T) {
	for slot, want := range map[int]string{0: "00:00", 1: "00:30", 47: "23:30", 48: "23:59"} {
		if got := Clock(slot); got != want {
			t.Errorf("Clock(%d) = %q, want %q", slot, got, want)
		}
	}
}

func TestOptionalSettingFallsBack(t *testing.T) {
	room := rooms.Room{
		Thermostats: []string{"Rear North"},
		Warmup:      &rooms.Warmup{Minutes: 60, Mode: rooms.Mode{Mode: "Home"}},
		Tags: map[string]rooms.TagOverride{
			"hvac_quiet": {
				Event:  &rooms.Mode{Mode: "Quiet", Optional: true},
				Warmup: &rooms.Warmup{Minutes: 30, Mode: rooms.Mode{Mode: "Quiet Pre", Optional: true}},
			},
		},
	}
	booking := Booking{Event: "Prayer", Start: at(2026, 12, 3, 10, 0), End: at(2026, 12, 3, 11, 0), Tags: []string{"hvac_quiet"}}

	// Without Quiet or Quiet Pre: the room's own warmup and Home.
	in := input(now, room, "heat", 65, booking)
	in.Has = func(n string) bool { return n != "Quiet" && n != "Quiet Pre" }
	w := Build(in)
	expect(t, w, time.Thursday, "08:30", "Away", "Home", "Home", "Home", "Home", "Away")
	if r := w[time.Thursday][20].Reason; r != "Prayer [hvac_quiet: no Quiet]" {
		t.Errorf("reason = %q", r)
	}

	// With them: the tag's settings.
	in.Has = func(string) bool { return true }
	w = Build(in)
	expect(t, w, time.Thursday, "08:30", "Away", "Away", "Quiet Pre", "Quiet", "Quiet", "Away")
	if r := w[time.Thursday][20].Reason; r != "Prayer [hvac_quiet]" {
		t.Errorf("reason = %q", r)
	}

	// An optional room event falls back to Home.
	room.Event = &rooms.Mode{Mode: "Gentle", Optional: true}
	room.Tags = nil
	in = input(now, room, "heat", 65, booking)
	in.Has = func(n string) bool { return n != "Gentle" }
	expect(t, Build(in), time.Thursday, "10:00", "Home", "Home")
}

func TestEventInProgressIsKept(t *testing.T) {
	// Sunday 09:10, during Lord's Supper (09:00-09:45, setup and teardown
	// included). Its blocks are kept; the next event's are not.
	sunday := at(2026, 11, 29, 9, 10)
	w := Build(input(sunday, sanctuary, "heat", 65,
		Booking{Event: "Lord's Supper", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 9, 45)},
		Booking{Event: "Lunch", Start: at(2026, 11, 29, 11, 0), End: at(2026, 11, 29, 12, 0)},
		Booking{Event: "Ended", Start: at(2026, 11, 29, 7, 0), End: at(2026, 11, 29, 9, 10)}))
	for slot, want := range map[int]bool{17: false, 18: true, 19: true, 20: false, 21: false, 22: false} {
		if got := w[time.Sunday][slot].Keep; got != want {
			t.Errorf("block %s: Keep = %v, want %v (%q)", Clock(slot), got, want, w[time.Sunday][slot].Reason)
		}
	}
	if r := w[time.Sunday][18].Reason; r != "in progress, kept: Lord's Supper" {
		t.Errorf("reason = %q", r)
	}
}

func TestMultiDayEventInProgressKeepsOnlyToday(t *testing.T) {
	saturday := at(2026, 12, 5, 12, 0)
	w := Build(input(saturday, sanctuary, "heat", 65,
		Booking{Event: "Conference", Start: at(2026, 12, 4, 18, 0), End: at(2026, 12, 6, 12, 0)}))
	if !w[time.Saturday][24].Keep || !w[time.Saturday][39].Keep || w[time.Saturday][40].Keep {
		t.Errorf("Saturday: want kept 12:00-20:00 only")
	}
	if w[time.Sunday][16].Keep || w[time.Sunday][20].Keep {
		t.Errorf("Sunday blocks kept")
	}
}

func TestWeeklyDefaultGivesWayToEventsAndWarmups(t *testing.T) {
	room := sanctuary
	room.Event = &rooms.Mode{Mode: "Quiet"}
	in := input(now, room, "heat", 65,
		Booking{Event: "Service", Start: at(2026, 11, 29, 10, 0), End: at(2026, 11, 29, 11, 0)})
	in.Defaults = []rooms.WeeklyDefault{{Day: "Sunday", Start: "8:00", End: "13:00", Setting: "Home"}}
	w := Build(in)
	expect(t, w, time.Sunday, "07:30", "Away",
		"Home", "Home", "Heat Pre", "Heat Pre", "Quiet", "Quiet", "Home", "Home", "Home", "Home", "Away")
	expect(t, w, time.Monday, "08:00", "Away")
	if r := w[time.Sunday][16].Reason; r != "weekly default" {
		t.Errorf("reason = %q", r)
	}
}

func TestWeeklyDefaultOverridesSleepAndIsNotKept(t *testing.T) {
	in := input(now, sanctuary, "heat", 65) // Saturday 10:10
	in.Defaults = []rooms.WeeklyDefault{
		{Day: "Sunday", Start: "06:00", End: "07:00", Setting: "Home"},
		{Day: "Saturday", Start: "06:00", End: "11:00", Setting: "Home"},
		{Day: "Saturday", Start: "20:00", End: "24:00", Setting: "Home"},
	}
	w := Build(in)
	expect(t, w, time.Sunday, "05:30", "Sleep", "Home", "Home", "Away")
	expect(t, w, time.Saturday, "10:00", "Home", "Home", "Away")
	expect(t, w, time.Saturday, "19:30", "Sleep", "Home")
	expect(t, w, time.Saturday, "23:30", "Home")
	expect(t, w, time.Sunday, "00:00", "Sleep")
	if w[time.Saturday][20].Keep {
		t.Error("a default under way was marked Keep")
	}
}

func TestWeeklyDefaultOnDaylightSavingDay(t *testing.T) {
	in := input(at(2026, 3, 7, 10, 0), sanctuary, "heat", 65) // clocks change Mar 8
	in.Defaults = []rooms.WeeklyDefault{{Day: "Sunday", Start: "8:00", End: "9:00", Setting: "Home"}}
	expect(t, Build(in), time.Sunday, "07:30", "Away", "Home", "Home", "Away")
}

func TestAutoModeUsesOutsideTemperatureAtEventStart(t *testing.T) {
	in := input(now, sanctuary, "auto", 75, // warm inside, which is ignored
		Booking{Event: "Cold", Start: at(2026, 11, 29, 9, 0), End: at(2026, 11, 29, 10, 0)},
		Booking{Event: "Warm", Start: at(2026, 11, 30, 9, 0), End: at(2026, 11, 30, 10, 0)})
	in.Cutoff = 55
	in.Outdoor = func(t time.Time) float64 {
		if t.Equal(at(2026, 11, 30, 9, 0)) {
			return 55.1
		}
		return 55
	}
	w := Build(in)
	expect(t, w, time.Sunday, "08:00", "Heat Pre", "Heat Pre", "Home")
	expect(t, w, time.Monday, "08:00", "Cool Pre", "Cool Pre", "Home")
	if r := w[time.Sunday][16].Reason; r != "warmup: Cold (outside 55°F)" {
		t.Errorf("reason = %q", r)
	}
	if r := w[time.Sunday][18].Reason; r != "Cold" {
		t.Errorf("reason = %q", r)
	}
	in.Thermostat.HVACMode = "cool"
	expect(t, Build(in), time.Sunday, "08:00", "Cool Pre")
}
