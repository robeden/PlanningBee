package passcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/robeden/planningbee/internal/ecobee"
	"github.com/robeden/planningbee/internal/pco"
	"github.com/robeden/planningbee/internal/rooms"
)

type fakeAPI struct {
	state  map[string]ecobee.AccessControl // id -> as ecobee reports it
	errs   []error                         // returned by the next writes, in order
	getErr error
	writes []string
}

func (f *fakeAPI) AccessControl(_ context.Context, id string) (ecobee.AccessControl, error) {
	if f.getErr != nil {
		return ecobee.AccessControl{}, f.getErr
	}
	return f.state[id], nil
}

func (f *fakeAPI) SetAccessControl(_ context.Context, id string, a ecobee.AccessControl) error {
	desc := fmt.Sprintf("%s enabled=%v", id, a.Enabled)
	if a.Enabled {
		desc += fmt.Sprintf(" passcode=%s all=%v", a.Passcode, a.Protected.All())
	}
	f.writes = append(f.writes, desc)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return err
		}
	}
	if !a.Enabled {
		a = ecobee.AccessControl{}
	}
	f.state[id] = a
	return nil
}

const roomsJSON = `{
  "sleep": {"start": "22:00", "end": "06:00"},
  "passcode_enable_tag": "hvac_lock",
  "rooms": {
    "Sanctuary": {"thermostats": ["Front", "Rear"]},
    "Gym": {"thermostats": ["Gym"]}
  }
}`

var loc, _ = time.LoadLocation("America/Chicago")

// at is a time on Sunday 2026-12-27.
func at(h, m int) time.Time { return time.Date(2026, 12, 27, h, m, 0, 0, loc) }

type harness struct {
	c      *Controller
	api    *fakeAPI
	alerts []string
}

func newHarness(t *testing.T, live bool) *harness {
	t.Helper()
	file, err := rooms.Parse([]byte(roomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{api: &fakeAPI{state: map[string]ecobee.AccessControl{}}}
	h.c = &Controller{
		API: h.api, Passcode: "4821", Tag: file.PasscodeEnableTag, Rooms: file, Location: loc,
		Live:   func(string) bool { return live },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Alert: func(_ context.Context, title, msg string) error {
			h.alerts = append(h.alerts, title)
			return nil
		},
	}
	h.c.Update(map[string]string{"Front": "1", "Rear": "2", "Gym": "3", "Elsewhere": "9"}, map[string][]pco.Booking{
		"Sanctuary": {
			// Setup 9:30, event 10:00-11:00, teardown to 11:30.
			{Event: "Service", Start: at(9, 30), End: at(11, 30), EventEnd: at(11, 0), Tags: []string{"Worship", "HVAC_Lock"}},
			{Event: "Untagged", Start: at(13, 0), End: at(14, 0), EventEnd: at(14, 0), Tags: []string{"Worship"}},
			{Event: "Canceled", Start: at(15, 0), End: at(16, 0), EventEnd: at(16, 0), Tags: []string{"hvac_lock"}, Canceled: true},
		},
		"Gym": {},
	})
	return h
}

func TestWindowsRunFromSetupToEventEnd(t *testing.T) {
	h := newHarness(t, true)
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{at(9, 29), false}, {at(9, 30), true}, {at(10, 59), true}, {at(11, 0), false}, {at(11, 15), false},
		{at(13, 30), false}, {at(15, 30), false},
	} {
		if got, _ := h.c.Want("Front", tc.now); got != tc.want {
			t.Errorf("Want(Front, %s) = %v, want %v", tc.now.Format("15:04"), got, tc.want)
		}
	}
	if got, _ := h.c.Want("Gym", at(10, 0)); got {
		t.Error("Gym locked by a Sanctuary event")
	}
	if got := h.c.Next(at(8, 0)); !got.Equal(at(9, 30)) {
		t.Errorf("Next(8:00) = %v", got)
	}
	if got := h.c.Next(at(9, 30)); !got.Equal(at(11, 0)) {
		t.Errorf("Next(9:30) = %v", got)
	}
	if got := h.c.Next(at(11, 0)); !got.IsZero() {
		t.Errorf("Next(11:00) = %v, want nothing", got)
	}
}

func TestUpdateKeepsRoomsThatWerentRead(t *testing.T) {
	h := newHarness(t, true)
	h.c.Update(nil, map[string][]pco.Booking{"Gym": {}})
	if got, _ := h.c.Want("Front", at(10, 0)); !got {
		t.Fatal("Sanctuary's windows were dropped when its bookings weren't read")
	}
	h.c.Update(nil, map[string][]pco.Booking{"Sanctuary": {}})
	if got, _ := h.c.Want("Front", at(10, 0)); got {
		t.Fatal("Sanctuary's windows weren't replaced")
	}
}

func TestCheckThenTickLocksAndUnlocksOnlyOnChange(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	h.api.state["3"] = ecobee.AccessControl{Enabled: true, Passcode: "****"} // Gym left locked
	if err := h.c.Check(ctx, at(8, 0)); err != nil {
		t.Fatal(err)
	}
	h.c.Tick(ctx, at(8, 30)) // nothing changed
	h.c.Tick(ctx, at(9, 30))
	h.c.Tick(ctx, at(10, 0)) // still locked: no write
	h.c.Tick(ctx, at(11, 0))
	want := []string{
		"3 enabled=false",
		"1 enabled=true passcode=4821 all=true", "2 enabled=true passcode=4821 all=true",
		"1 enabled=false", "2 enabled=false",
	}
	if fmt.Sprint(h.api.writes) != fmt.Sprint(want) {
		t.Fatalf("writes = %q\nwant %q", h.api.writes, want)
	}
	if len(h.alerts) != 0 {
		t.Fatalf("alerts = %q", h.alerts)
	}
}

func TestCheckCorrectsWrongState(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	all := &ecobee.PasscodeProtected{Temperature: true, SystemMode: true, Schedule: true, Vacation: true, Other: true}
	h.api.state["1"] = ecobee.AccessControl{Enabled: true, Passcode: "****", Protected: all} // right (masked)
	h.api.state["2"] = ecobee.AccessControl{Enabled: true, Passcode: "1111", Protected: all} // wrong passcode
	h.api.state["3"] = ecobee.AccessControl{}                                                // right
	if err := h.c.Check(ctx, at(10, 0)); err != nil {
		t.Fatal(err)
	}
	h.api.state["1"] = ecobee.AccessControl{Enabled: true, Passcode: "4821",
		Protected: &ecobee.PasscodeProtected{Temperature: true}} // not everything protected
	if err := h.c.Check(ctx, at(10, 30)); err != nil {
		t.Fatal(err)
	}
	want := []string{"2 enabled=true passcode=4821 all=true", "1 enabled=true passcode=4821 all=true"}
	if fmt.Sprint(h.api.writes) != fmt.Sprint(want) {
		t.Fatalf("writes = %q\nwant %q", h.api.writes, want)
	}
}

func TestRetriesWithBackoffThenAlertsAndRecovers(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	if err := h.c.Check(ctx, at(8, 0)); err != nil {
		t.Fatal(err)
	}
	busy := &ecobee.APIError{StatusCode: 503}
	// Front: the lock fails at 9:30 and on all three retries.
	h.api.errs = []error{busy, nil, busy, busy, busy}
	h.c.Tick(ctx, at(9, 30)) // Front fails, Rear locks
	for i, d := range DefaultRetryDelays {
		retry := h.c.Next(at(9, 30).Add(time.Second))
		if i > 0 {
			retry = h.c.Next(h.c.state["Front"].retryAt.Add(-time.Second))
		}
		if !retry.Equal(h.c.state["Front"].retryAt) {
			t.Fatalf("retry %d: Next = %v, want %v", i+1, retry, h.c.state["Front"].retryAt)
		}
		if i == 0 && !retry.Equal(at(9, 30).Add(d)) {
			t.Fatalf("first retry at %v, want %v later", retry, d)
		}
		h.c.Tick(ctx, retry)
	}
	if fmt.Sprint(h.alerts) != "[PlanningBee passcode lock failed]" {
		t.Fatalf("alerts = %q", h.alerts)
	}
	n := len(h.api.writes)
	if n != 5 {
		t.Fatalf("writes = %q", h.api.writes)
	}
	// Given up: no more writes until the next check, and nothing scheduled
	// but the window's end.
	h.c.Tick(ctx, at(10, 50))
	if len(h.api.writes) != n {
		t.Fatalf("wrote after giving up: %q", h.api.writes[n:])
	}
	if got := h.c.Next(at(10, 50)); !got.Equal(at(11, 0)) {
		t.Fatalf("Next = %v", got)
	}
	// The next sync's check finds it unlocked and locks it: all clear.
	if err := h.c.Check(ctx, at(10, 55)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(h.alerts) != "[PlanningBee passcode lock failed PlanningBee passcode fixed]" {
		t.Fatalf("alerts = %q", h.alerts)
	}
}

func TestPermanentErrorAlertsWithoutRetrying(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	h.api.state["1"] = ecobee.AccessControl{Enabled: true}
	h.api.errs = []error{&ecobee.APIError{StatusCode: 403, Body: "Not authorized"}}
	err := h.c.Check(ctx, at(12, 0))
	if err == nil {
		t.Fatal("check succeeded")
	}
	if len(h.api.writes) != 1 || fmt.Sprint(h.alerts) != "[PlanningBee passcode unlock failed]" {
		t.Fatalf("writes = %q, alerts = %q", h.api.writes, h.alerts)
	}
	if got := h.c.Next(at(12, 0)); !got.IsZero() {
		t.Fatalf("retry scheduled for a 403: %v", got)
	}
	// Failing again at the next check doesn't alert again.
	h.api.errs = []error{&ecobee.APIError{StatusCode: 403}}
	h.c.Check(ctx, at(13, 0))
	if len(h.api.writes) != 2 || len(h.alerts) != 1 {
		t.Fatalf("writes = %q, alerts = %q", h.api.writes, h.alerts)
	}
}

func TestReadErrorsAreReportedAndNothingWritten(t *testing.T) {
	h := newHarness(t, true)
	h.api.getErr = errors.New("connection refused")
	if err := h.c.Check(context.Background(), at(10, 0)); err == nil {
		t.Fatal("no error")
	}
	if len(h.api.writes) != 0 {
		t.Fatalf("writes = %q", h.api.writes)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	h := newHarness(t, false)
	ctx := context.Background()
	h.api.state["3"] = ecobee.AccessControl{Enabled: true}
	if err := h.c.Check(ctx, at(8, 0)); err != nil {
		t.Fatal(err)
	}
	h.c.Tick(ctx, at(9, 30))
	h.c.Tick(ctx, at(11, 0))
	if len(h.api.writes) != 0 || len(h.alerts) != 0 {
		t.Fatalf("writes = %q, alerts = %q", h.api.writes, h.alerts)
	}
}

func TestWeeklyDefaultLocks(t *testing.T) {
	h := newHarness(t, true)
	h.c.Rooms.WeeklyDefaults = []rooms.WeeklyDefault{
		{Day: "Sunday", Start: "10:30", End: "14:00", Setting: "Home", Rooms: []string{"Sanctuary"}, PasscodeLock: true},
		{Day: "Sunday", Start: "8:00", End: "12:00", Setting: "Home", Rooms: []string{"Gym"}},
	}
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{at(9, 29), false}, {at(9, 30), true}, // tagged event, before the default
		{at(11, 0), true}, {at(13, 30), true}, // event over; untagged event on
		{at(14, 0), false}, {at(11, 0).AddDate(0, 0, 1), false}, {at(11, 0).AddDate(0, 0, 7), true},
	} {
		if got, _ := h.c.Want("Front", tc.now); got != tc.want {
			t.Errorf("Want(Front, %s) = %v, want %v", tc.now, got, tc.want)
		}
	}
	if got, _ := h.c.Want("Gym", at(9, 0)); got {
		t.Error("Gym locked by a default without passcode_lock")
	}
	if got := h.c.Next(at(11, 0)); !got.Equal(at(14, 0)) {
		t.Errorf("Next(11:00) = %v", got)
	}
	if got, want := h.c.Next(at(14, 0)), at(10, 30).AddDate(0, 0, 7); !got.Equal(want) {
		t.Errorf("Next(14:00) = %v, want %v", got, want)
	}
}

func TestWeeklyDefaultLocksWithoutTag(t *testing.T) {
	h := newHarness(t, true)
	h.c.Tag = ""
	h.c.Rooms.WeeklyDefaults = []rooms.WeeklyDefault{
		{Day: "Sunday", Start: "8:00", End: "9:00", Setting: "Home", Rooms: []string{"Gym"}, PasscodeLock: true},
	}
	h.c.Update(nil, map[string][]pco.Booking{"Sanctuary": {
		{Event: "E", Start: at(8, 0), End: at(9, 0), EventEnd: at(9, 0), Tags: []string{""}},
	}})
	h.c.Tick(context.Background(), at(8, 0))
	if !h.api.state["3"].Enabled || h.api.state["1"].Enabled {
		t.Errorf("state = %v", h.api.state)
	}
	h.c.Tick(context.Background(), at(9, 0))
	if h.api.state["3"].Enabled {
		t.Error("Gym still locked after the default ended")
	}
}
