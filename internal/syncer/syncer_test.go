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

	mode         string // "" means heat
	weatherErr   error
	weatherCalls int
}

func (f *fakeThermostats) Thermostats(context.Context) ([]ecobee.Thermostat, error) {
	return []ecobee.Thermostat{{ID: "1", Name: "Sanctuary Front North"}, {ID: "2", Name: "Gym"}, {ID: "3", Name: "Library"}}, nil
}

func (f *fakeThermostats) Status(context.Context, string) (ecobee.Status, error) {
	if f.mode != "" {
		return ecobee.Status{HVACMode: f.mode, Temperature: 75}, nil
	}
	return ecobee.Status{HVACMode: "heat", Temperature: 65}, nil
}

func (f *fakeThermostats) ComfortSettings(context.Context, string) ([]ecobee.ComfortSetting, error) {
	return f.settings, nil
}

func (f *fakeThermostats) Schedule(_ context.Context, id string) (ecobee.Schedule, error) {
	return f.schedules[id], nil
}

func (f *fakeThermostats) Weather(context.Context, string, *time.Location) (ecobee.Forecast, error) {
	f.weatherCalls++
	return ecobee.Forecast{}, f.weatherErr // the zero Forecast is always 0°F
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
	if got := SummarizeLines(res.Applied); got != "  Su 15-15:30 - Away (Sanctuary)" || len(res.WouldApply) != 0 {
		t.Fatalf("SummarizeLines(Applied) = %q", got)
	}
}

func TestEarlierTodayIsNotChanged(t *testing.T) {
	s := allAway()
	s["saturday"][16] = "home" // 08:00 today: passed, so left alone
	s["saturday"][19] = "home" // 09:30, up to the current block
	s["saturday"][20] = "home" // 10:00: the current block
	s["friday"][47] = "home"   // the last block planned
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": s}, settings: standardSettings}
	syncer := newSyncer(t, therm, true)
	syncer.Calendar = &fakeCalendar{}
	if _, err := syncer.Run(context.Background(), saturday()); err != nil {
		t.Fatal(err)
	}
	want := []string{"1 [saturday] 10:00-10:30 away", "1 [friday] 23:30-23:59 away"}
	if fmt.Sprint(therm.updates) != fmt.Sprint(want) {
		t.Fatalf("updates = %q, want %q", therm.updates, want)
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
	if res.Changes == 0 || len(res.Applied) != 0 || SummarizeLines(res.WouldApply) != "  Su 15-15:30 - Away (Sanctuary)" {
		t.Fatalf("res = %+v", res)
	}
}

func TestSummarizeLines(t *testing.T) {
	loc, _ := time.LoadLocation("America/Chicago")
	sat := time.Date(2026, 12, 19, 8, 0, 0, 0, loc)
	sun := sat.AddDate(0, 0, 1)
	spans := []Span{
		{Date: sun, First: 18, Last: 20, Setting: "Home", Room: "Gym"},
		{Date: sat, First: 45, Last: 48, Setting: "Home", Room: "Gym"},
		{Date: sat, First: 46, Last: 48, Setting: "Home", Room: "Gym"}, // same change on another thermostat
		{Date: sat, First: 46, Last: 48, Setting: "Home", Room: "Chapel"},
		{Date: sat, First: 20, Last: 22, Setting: "Away", Room: "Gym"},
		{Date: sat, First: 22, Last: 24, Setting: "Away", Room: "Gym"}, // touches the one above
		{Date: sat, First: 21, Last: 23, Setting: "Sleep", Room: "Gym"},
	}
	want := "  Sa 10-12 - Away (Gym)\n  Sa 10:30-11:30 - Sleep (Gym)\n  Sa 22:30-24 - Home (Gym)\n  Sa 23-24 - Home (Chapel)\n  Su 9-10 - Home (Gym)"
	if got := SummarizeLines(spans); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := SummarizeLines(nil); got != "" {
		t.Fatalf("SummarizeLines(nil) = %q", got)
	}
}

func TestLostWritesAreResentThenReported(t *testing.T) {
	// The fake accepts writes but never applies them.
	therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()}, settings: standardSettings}
	s := newSyncer(t, therm, true)
	for i, wantErr := range []bool{false, false, true, true} {
		res, err := s.Run(context.Background(), saturday())
		if res.Written != 2 || (err != nil) != wantErr {
			t.Fatalf("sync %d: written = %d, err = %v", i, res.Written, err)
		}
		if wantErr && !strings.Contains(err.Error(), "don't stick") {
			t.Fatalf("sync %d: err = %v", i, err)
		}
	}
	// Once they stick, all is well, and the count starts over.
	sun := therm.schedules["1"]["sunday"]
	sun[16], sun[17], sun[18], sun[19] = "smart3", "smart3", "home", "home"
	if res, err := s.Run(context.Background(), saturday()); err != nil || res.Written != 0 {
		t.Fatalf("after sticking: written = %d, err = %v", res.Written, err)
	}
	if len(s.sent) != 0 {
		t.Fatalf("sent = %v", s.sent)
	}
}

func TestRecordSentCoversEndOfDay(t *testing.T) {
	s := &Syncer{}
	s.recordSent("1", ecobee.ScheduleUpdate{Days: []string{"monday", "tuesday"}, First: "22:30", Last: "23:59", Ref: "sleep"}, 0)
	b := s.sent["1"].blocks
	if len(b) != 6 || b[block{"monday", 45}] != "sleep" || b[block{"tuesday", 47}] != "sleep" {
		t.Fatalf("blocks = %v", b)
	}
}

func TestWeatherIsUsedOnlyInAutoModeAndOptional(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		err    error
		calls  int
		warmup string
	}{
		{"heat", nil, 0, "smart3"},
		{"auto", nil, 1, "smart3"},                      // 0 outside: heat, though 75 inside
		{"auto", fmt.Errorf("no weather"), 1, "smart2"}, // falls back to inside
	} {
		therm := &fakeThermostats{schedules: map[string]ecobee.Schedule{"1": allAway()}, settings: standardSettings, mode: tc.mode, weatherErr: tc.err}
		if _, err := newSyncer(t, therm, true).Run(context.Background(), saturday()); err != nil {
			t.Fatal(err)
		}
		if want := "1 [sunday] 08:00-09:00 " + tc.warmup; therm.weatherCalls != tc.calls || therm.updates[0] != want {
			t.Errorf("%+v: calls = %d, updates = %q", tc, therm.weatherCalls, therm.updates)
		}
	}
}
