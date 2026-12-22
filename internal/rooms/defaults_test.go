package rooms

import (
	"strings"
	"testing"
	"time"
)

// parseDefaults parses a file with rooms A and B and the given defaults.
func parseDefaults(defaults string) (*File, error) {
	return Parse([]byte(`
sleep: {start: "19:00", end: "07:00"}
rooms:
  A: {thermostats: [x]}
  B: {thermostats: [y]}
weekly_defaults:
` + defaults))
}

func TestWeeklyDefaults(t *testing.T) {
	f, err := parseDefaults(`
  - day: "sunday"
    start: 8:00
    end: "13:00"
    setting: "Comfy"
    rooms: [A]
    passcode_lock: true
  - {day: Sunday, start: "13:00", end: "24:00", setting: Home, rooms: [A, B]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := f.DefaultsFor("A"), f.DefaultsFor("B"); len(a) != 2 || len(b) != 1 || !a[0].PasscodeLock || b[0].PasscodeLock {
		t.Errorf("DefaultsFor: A %+v, B %+v", a, b)
	}
	if s, e, err := f.WeeklyDefaults[0].Minutes(); s != 480 || e != 780 || err != nil {
		t.Errorf("Minutes = %d, %d, %v", s, e, err)
	}
	if d, err := f.WeeklyDefaults[0].Weekday(); d != time.Sunday || err != nil {
		t.Errorf("Weekday = %v, %v", d, err)
	}
	if !f.UsesPasscode() {
		t.Error("UsesPasscode = false")
	}
	if got := strings.Join(f.SettingsFor("x"), ","); got != "Away,Comfy,Home,Sleep" {
		t.Errorf("SettingsFor(x) = %s", got)
	}
	if got := strings.Join(f.SettingsFor("y"), ","); got != "Away,Home,Sleep" {
		t.Errorf("SettingsFor(y) = %s", got)
	}
}

func TestWeeklyDefaultsValidation(t *testing.T) {
	const ok = `  - {day: Sunday, start: "8:00", end: "13:00", setting: Home, rooms: [A]}` + "\n"
	for name, tc := range map[string]struct{ yaml, want string }{
		"day":        {`  - {day: Sun, start: "8:00", end: "13:00", setting: Home, rooms: [A]}`, "weekly_defaults[0].day"},
		"start":      {`  - {day: Sunday, start: "8:15", end: "13:00", setting: Home, rooms: [A]}`, "weekly_defaults[0].start"},
		"no end":     {`  - {day: Sunday, start: "8:00", setting: Home, rooms: [A]}`, "weekly_defaults[0].end"},
		"backwards":  {`  - {day: Sunday, start: "22:00", end: "2:00", setting: Home, rooms: [A]}`, "must be after start"},
		"no setting": {`  - {day: Sunday, start: "8:00", end: "13:00", rooms: [A]}`, `needs "setting"`},
		"no rooms":   {`  - {day: Sunday, start: "8:00", end: "13:00", setting: Home}`, "no rooms"},
		"bad room":   {`  - {day: Sunday, start: "8:00", end: "13:00", setting: Home, rooms: [C]}`, `room "C" isn't in rooms`},
		"typo":       {`  - {day: Sunday, start: "8:00", end: "13:00", setting: Home, rooms: [A], passcode: true}`, `unknown field "passcode"`},
		"overlap":    {ok + `  - {day: Sunday, start: "12:30", end: "14:00", setting: Home, rooms: [B, A]}`, `overlaps weekly_defaults[0] in room "A"`},
	} {
		if _, err := parseDefaults(tc.yaml); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if _, err := parseDefaults(ok + `  - {day: Monday, start: "8:00", end: "13:00", setting: Home, rooms: [A]}`); err != nil {
		t.Errorf("same time on another day: %v", err)
	}
}
