package rooms

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

func TestExampleFileLoads(t *testing.T) {
	f, err := Load("../../deploy/planningbee.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	if f.PasscodeEnableTag != "hvac_lock" {
		t.Errorf("passcode_enable_tag = %q", f.PasscodeEnableTag)
	}
	if got := f.Thermostats["Gym"].SleepSetting(); got != "Sleep" {
		t.Errorf("Gym sleep = %q", got)
	}
	if got := f.Thermostats["Sanctuary Foyer"].SleepSetting(); got != "" {
		t.Errorf("Foyer sleep = %q, want none", got)
	}
	if got := (ThermostatConfig{}).SleepSetting(); got != "Sleep" {
		t.Errorf("default sleep = %q", got)
	}
	gym := f.Rooms["Gym"]
	if m, tag := gym.EventMode([]string{"homeschool"}); m.Mode != "Homeschool" || tag != "Homeschool" {
		t.Errorf("EventMode = %v %q", m, tag)
	}
	if m, tag := gym.EventMode(nil); m.Mode != "Home" || tag != "" {
		t.Errorf("EventMode = %v %q", m, tag)
	}
	if w := gym.WarmupFor([]string{"Homeschool"}); w == nil || w.ModeHeat != "Heat Pre" {
		t.Errorf("WarmupFor = %v", w)
	}
	got := strings.Join(f.SettingsFor("Gym"), ",")
	if got != "Away,Cool Pre,Heat Pre,Home,Homeschool,Sleep" {
		t.Errorf("SettingsFor = %s", got)
	}
}

func TestOptionalSettingsAreNotRequired(t *testing.T) {
	f, err := Parse([]byte(`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],
		"tags":{"q":{"event":{"mode":"Quiet","optional":true}},"h":{"event":{"mode":"Homeschool"}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.SettingsFor("x"), ","); got != "Away,Home,Homeschool,Sleep" {
		t.Errorf("SettingsFor = %s", got)
	}
	if got := strings.Join(f.OptionalSettingsFor("x"), ","); got != "Quiet" {
		t.Errorf("OptionalSettingsFor = %s", got)
	}
}

func TestValidation(t *testing.T) {
	for name, tc := range map[string]struct{ json, want string }{
		"typo": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],"warmup":{"miinutes":5,"mode":"P"}}}}`,
			`unknown field "miinutes"`},
		"bad clock": {`{"sleep":{"start":"19:15","end":"07:00"},"rooms":{"A":{"thermostats":["x"]}}}`,
			"sleep.start"},
		"both modes": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],"warmup":{"minutes":5,"mode":"P","mode_heat":"H"}}}}`,
			"not both"},
		"half pair": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],"warmup":{"minutes":5,"mode_heat":"H"}}}}`,
			`both "mode_heat" and "mode_cool"`},
		"no minutes": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],"warmup":{"mode":"P"}}}}`,
			"minutes must be"},
		"shared thermostat": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"]},"B":{"thermostats":["x"]}}}`,
			"already in room"},
		"orphan thermostat": {`{"sleep":{"start":"19:00","end":"07:00"},"thermostats":{"y":{}},"rooms":{"A":{"thermostats":["x"]}}}`,
			"isn't in any room"},
		"empty tag": {`{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"],"tags":{"T":{}}}}}`,
			`needs "event" or "warmup"`},
		"unknown thermostat key": {`{"sleep":{"start":"19:00","end":"07:00"},"thermostats":{"x":{"slep":"S"}},"rooms":{"A":{"thermostats":["x"]}}}`,
			`unknown key "slep"`},
	} {
		_, err := Parse([]byte(tc.json))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestLiveFileLoads(t *testing.T) {
	_, err := Load("../../deploy/planningbee.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("no deploy/planningbee.yaml")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestYAML(t *testing.T) {
	f, err := Parse([]byte(`
# comment
sleep: {start: 19:00, end: "07:00"}   # unquoted clock stays text
thermostats:
  x: {sleep: null}
rooms:
  A:
    thermostats: [x]
    warmup: {minutes: 30, mode: Heat Pre}
    tags:
      q: {event: {mode: "Off", optional: true}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Sleep.Start != "19:00" || f.Thermostats["x"].SleepSetting() != "" ||
		f.Rooms["A"].Warmup.Mode.Mode != "Heat Pre" || !f.Rooms["A"].Tags["q"].Event.Optional {
		t.Errorf("parsed %+v", f)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"typo":          {"sleep: {start: '19:00', end: '07:00'}\nrooms: {A: {thermostats: [x], evnt: {mode: P}}}", `unknown field "evnt"`},
		"duplicate key": {"sleep: {start: '19:00', end: '07:00'}\nrooms:\n  A: {thermostats: [x]}\n  A: {thermostats: [y]}", "already defined"},
		"empty":         {"# nothing\n", "empty file"},
		"tabs":          {"sleep:\n\tstart: '19:00'", "yaml"},
	} {
		if _, err := Parse([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestHeatCoolCutoff(t *testing.T) {
	const base = `{"sleep":{"start":"19:00","end":"07:00"},"rooms":{"A":{"thermostats":["x"]}}`
	for js, want := range map[string]float64{base + `}`: 60, base + `,"heat_cool_cutoff":52.5}`: 52.5, base + `,"heat_cool_cutoff":0}`: 0} {
		if f, err := Parse([]byte(js)); err != nil || f.Cutoff() != want {
			t.Errorf("%s: err = %v, want cutoff %g", js, err, want)
		}
	}
	if _, err := Parse([]byte(base + `,"heat_cool_cutoff":600}`)); err == nil {
		t.Error("cutoff of 600 accepted")
	}
}
