package syncer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/robeden/planningbee/internal/ecobee"
	"github.com/robeden/planningbee/internal/pco"
	"github.com/robeden/planningbee/internal/rooms"
)

type fakeCalendar struct{ bookings map[string][]pco.Booking }

func (f *fakeCalendar) Rooms(context.Context) ([]pco.Room, error) {
	return []pco.Room{{ID: "r1", Name: "Sanctuary"}, {ID: "r2", Name: "Gym"}}, nil
}

func (f *fakeCalendar) Bookings(_ context.Context, id string, _, _ time.Time) ([]pco.Booking, error) {
	return f.bookings[id], nil
}

type fakeThermostats struct {
	schedules map[string]ecobee.Schedule
	settings  []ecobee.ComfortSetting
	updates   []string
}

func (f *fakeThermostats) Thermostats(context.Context) ([]ecobee.Thermostat, error) {
	return []ecobee.Thermostat{{ID: "1", Name: "Sanctuary Front North"}, {ID: "2", Name: "Gym"}, {ID: "3", Name: "Library"}}, nil
}

func (f *fakeThermostats) Status(context.Context, string) (ecobee.Status, error) {
	return ecobee.Status{HVACMode: "heat", Temperature: 65}, nil
}

func (f *fakeThermostats) ComfortSettings(context.Context, string) ([]ecobee.ComfortSetting, error) {
	return f.settings, nil
}

func (f *fakeThermostats) Schedule(_ context.Context, id string) (ecobee.Schedule, error) {
	return f.schedules[id], nil
}

func (f *fakeThermostats) UpdateSchedule(_ context.Context, id string, u ecobee.ScheduleUpdate) error {
	f.updates = append(f.updates, fmt.Sprintf("%s %v %s-%s %s", id, u.Days, u.First, u.Last, u.Ref))
	return nil
}

func allAway() ecobee.Schedule {
	s := ecobee.Schedule{}
	for _, d := range []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"} {
		s[d] = make([]string, 48)
		for i := range s[d] {
			s[d][i] = "away"
		}
	}
	return s
}

const roomsJSON = `{
  "sleep": {"start": "19:00", "end": "07:00"},
  "thermostats": {"Sanctuary Front North": {"sleep": null}},
  "rooms": {
    "Sanctuary": {
      "thermostats": ["Sanctuary Front North"],
      "warmup": {"minutes": 60, "mode_heat": "Heat Pre", "mode_cool": "Cool Pre"}
    }
  }
}`

func newSyncer(t *testing.T, therm *fakeThermostats, live bool) *Syncer {
	t.Helper()
	file, err := rooms.Parse([]byte(roomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("America/Chicago")
	sunday := func(h, m int) time.Time { return time.Date(2026, 11, 29, h, m, 0, 0, loc) }
	return &Syncer{
		Calendar: &fakeCalendar{bookings: map[string][]pco.Booking{"r1": {
			{Event: "Lord's Supper", Start: sunday(9, 0), End: sunday(9, 45)},
			{Event: "Canceled", Start: sunday(14, 0), End: sunday(15, 0), Canceled: true},
		}}},
		Thermostats: therm,
		Rooms:       file,
		Location:    loc,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Live:        func(string) bool { return live },
	}
}

var standardSettings = []ecobee.ComfortSetting{
	{Name: "Away", Ref: "away"}, {Name: "Home", Ref: "home"}, {Name: "Sleep", Ref: "sleep"},
	{Name: "Cool Pre", Ref: "smart2"}, {Name: "Heat Pre", Ref: "smart3"},
}

func saturday() time.Time {
	loc, _ := time.LoadLocation("America/Chicago")
	return time.Date(2026, 11, 28, 10, 10, 0, 0, loc)
}

func TestDryRunWritesNothing(t *testing.T) {
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()}, settings: standardSettings}
	res, err := newSyncer(t, therm, false).Run(context.Background(), saturday())
	if err != nil {
		t.Fatal(err)
	}
	if res.Thermostats != 1 || res.Changes != 2 || res.Written != 0 || len(therm.updates) != 0 {
		t.Fatalf("res = %+v, updates = %v", res, therm.updates)
	}
}

func TestLiveWritesSkipsCanceledAndOnlyManagedThermostats(t *testing.T) {
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()}, settings: standardSettings}
	res, err := newSyncer(t, therm, true).Run(context.Background(), saturday())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1 [sunday] 08:00-09:00 smart3", "1 [sunday] 09:00-10:00 home"}
	if fmt.Sprint(therm.updates) != fmt.Sprint(want) || res.Written != 2 {
		t.Fatalf("updates = %q, want %q", therm.updates, want)
	}

	// A second sync against the updated schedule changes nothing.
	s := allAway()
	s["sunday"][16], s["sunday"][17], s["sunday"][18], s["sunday"][19] = "smart3", "smart3", "home", "home"
	therm2 := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": s}, settings: standardSettings}
	res, err = newSyncer(t, therm2, true).Run(context.Background(), saturday())
	if err != nil || res.Changes != 0 || len(therm2.updates) != 0 {
		t.Fatalf("second sync: res = %+v, err = %v, updates = %v", res, err, therm2.updates)
	}
}

func TestMissingComfortSettingIsAnErrorAndNothingIsWritten(t *testing.T) {
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()},
		settings: []ecobee.ComfortSetting{{Name: "Away", Ref: "away"}, {Name: "Home", Ref: "home"}}}
	_, err := newSyncer(t, therm, true).Run(context.Background(), saturday())
	if err == nil || !strings.Contains(err.Error(), "Cool Pre, Heat Pre") {
		t.Fatalf("err = %v", err)
	}
	if len(therm.updates) != 0 {
		t.Fatalf("updates = %v", therm.updates)
	}
}

func TestMergeCombinesDays(t *testing.T) {
	refs := map[string]string{"home": "home", "away": "away"}
	runs := []Run{
		{Day: time.Monday, First: 16, Last: 20, Setting: "Home"},
		{Day: time.Tuesday, First: 16, Last: 20, Setting: "Home"},
		{Day: time.Tuesday, First: 20, Last: 48, Setting: "Away"},
	}
	got := Merge(runs, refs)
	want := "[{[monday tuesday] 08:00 10:00 home} {[tuesday] 10:00 23:59 away}]"
	if fmt.Sprint(got) != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}

func TestEventInProgressIsNotChanged(t *testing.T) {
	loc, _ := time.LoadLocation("America/Chicago")
	s := allAway()
	s["sunday"][18] = "sleep" // during Lord's Supper (09:00-09:45): wrong, but kept
	s["sunday"][30] = "home"  // 15:00: no event, so changed
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": s}, settings: standardSettings}
	res, err := newSyncer(t, therm, true).Run(context.Background(), time.Date(2026, 11, 29, 9, 10, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1 [sunday] 15:00-15:30 away"}
	if fmt.Sprint(therm.updates) != fmt.Sprint(want) || res.Changes != 1 {
		t.Fatalf("res = %+v, updates = %q, want %q", res, therm.updates, want)
	}
	if got := Summarize(res.Applied); got != "Su 15-15:30" || len(res.WouldApply) != 0 {
		t.Fatalf("Summarize(Applied) = %q", got)
	}
}

func TestDryRunAppliesNothing(t *testing.T) {
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()}, settings: standardSettings}
	s := allAway()
	s["sunday"][30] = "home"
	therm.schedules["1"] = s
	loc, _ := time.LoadLocation("America/Chicago")
	res, err := newSyncer(t, therm, false).Run(context.Background(), time.Date(2026, 11, 29, 9, 10, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	if res.Changes == 0 || len(res.Applied) != 0 || Summarize(res.WouldApply) != "Su 15-15:30" {
		t.Fatalf("res = %+v", res)
	}
}

func TestSummarize(t *testing.T) {
	loc, _ := time.LoadLocation("America/Chicago")
	mon := time.Date(2026, 12, 21, 8, 0, 0, 0, loc)
	tue := mon.AddDate(0, 0, 1)
	nextMon := mon.AddDate(0, 0, 7)
	spans := []Span{
		{Date: tue, First: 14, Last: 16}, // 7-8
		{Date: mon, First: 2, Last: 4},   // 1-2
		{Date: tue, First: 6, Last: 10},  // 3-5
		{Date: tue, First: 8, Last: 9},   // inside 3-5 (another thermostat)
		{Date: nextMon, First: 27, Last: 48},
	}
	if got, want := Summarize(spans), "Mo 1-2, Tu 3-5,7-8, Mo 13:30-24"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := Summarize(nil); got != "" {
		t.Fatalf("Summarize(nil) = %q", got)
	}
	// Touching spans join.
	if got := Summarize([]Span{{Date: mon, First: 2, Last: 4}, {Date: mon, First: 4, Last: 5}}); got != "Mo 1-2:30" {
		t.Fatalf("got %q", got)
	}
}
