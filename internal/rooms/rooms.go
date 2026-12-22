// Package rooms loads the data file that ties Planning Center rooms to ecobee
// thermostats and says which comfort setting to use when. The file is YAML
// (so JSON works too). See deploy/planningbee.yaml.example and
// docs/configuration.md.
package rooms

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// DefaultSleep is the comfort setting used overnight when a thermostat
// doesn't name one.
const DefaultSleep = "Sleep"

// DefaultEvent is the comfort setting used during an event when a room
// doesn't name one.
var DefaultEvent = Mode{Mode: "Home"}

// Away is the comfort setting for every block with nothing else in it.
const Away = "Away"

// DefaultHeatCoolCutoff is the heat_cool_cutoff used when the file has none.
const DefaultHeatCoolCutoff = 60.0

// File is the parsed data file.
type File struct {
	Sleep       SleepWindow                 `json:"sleep"`
	Thermostats map[string]ThermostatConfig `json:"thermostats"`
	Rooms       map[string]Room             `json:"rooms"`
	// PasscodeEnableTag names a Planning Center event tag: thermostats in a
	// room booked by an event with it are passcode locked from setup until
	// the event ends (not through teardown), and unlocked otherwise. Needs
	// THERMOSTAT_PASSCODE too; "" turns this off.
	PasscodeEnableTag string `json:"passcode_enable_tag"`
	// WeeklyDefaults are times rooms are in use without a calendar event.
	WeeklyDefaults []WeeklyDefault `json:"weekly_defaults"`
	// HeatCoolCutoff is an outside temperature in degrees F. A thermostat in
	// auto mode uses mode_cool for events starting when it is warmer outside,
	// and mode_heat otherwise. Read it with Cutoff.
	HeatCoolCutoff *float64 `json:"heat_cool_cutoff"`
}

// SleepWindow is when the sleep comfort setting applies, every night, as
// "HH:MM" local times on the half hour. Start after end wraps past midnight.
type SleepWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// ThermostatConfig holds per-thermostat settings.
type ThermostatConfig struct {
	// Sleep is the comfort setting used overnight. Omitted means "Sleep";
	// null means no sleep setting (Away all night).
	Sleep *string `json:"sleep"`
	// sleepSet records whether the key was present, to tell null from absent.
	sleepSet bool
}

func (t *ThermostatConfig) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for k, v := range raw {
		switch k {
		case "sleep":
			t.sleepSet = true
			if string(bytes.TrimSpace(v)) == "null" {
				t.Sleep = nil
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return fmt.Errorf("sleep: %w", err)
			}
			t.Sleep = &s
		default:
			return fmt.Errorf("unknown key %q", k)
		}
	}
	return nil
}

// SleepSetting returns the thermostat's sleep comfort setting, or "" for none.
func (t ThermostatConfig) SleepSetting() string {
	if !t.sleepSet {
		return DefaultSleep
	}
	if t.Sleep == nil {
		return ""
	}
	return *t.Sleep
}

// Room is the configuration of one Planning Center room.
type Room struct {
	Thermostats []string               `json:"thermostats"`
	Warmup      *Warmup                `json:"warmup"`
	Event       *Mode                  `json:"event"`
	Tags        map[string]TagOverride `json:"tags"`
}

// Warmup is the comfort setting applied for Minutes before an event starts.
type Warmup struct {
	Minutes int `json:"minutes"`
	Mode
}

// Mode names comfort settings: either Mode for every HVAC mode, or
// ModeHeat and ModeCool chosen by the thermostat's HVAC mode.
type Mode struct {
	Mode     string `json:"mode,omitempty"`
	ModeHeat string `json:"mode_heat,omitempty"`
	ModeCool string `json:"mode_cool,omitempty"`
	// Optional settings needn't exist on every thermostat in the room. Where
	// one is missing, the setting it overrides is used instead: a tag's falls
	// back to the room's, a room's event to Home, a room's warmup to none.
	Optional bool `json:"optional,omitempty"`
}

// TagOverride replaces the room's event and/or warmup settings for events
// that carry the tag.
type TagOverride struct {
	Event  *Mode   `json:"event"`
	Warmup *Warmup `json:"warmup"`
}

// Names returns every comfort setting name the mode can refer to.
func (m Mode) Names() []string {
	var out []string
	for _, s := range []string{m.Mode, m.ModeHeat, m.ModeCool} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (m Mode) validate() error {
	switch {
	case m.Mode != "" && (m.ModeHeat != "" || m.ModeCool != ""):
		return errors.New(`use either "mode" or "mode_heat" and "mode_cool", not both`)
	case m.Mode == "" && (m.ModeHeat == "" || m.ModeCool == ""):
		return errors.New(`needs "mode", or both "mode_heat" and "mode_cool"`)
	}
	return nil
}

// EventMode returns the event setting for an event with the given tags, and
// which tag (if any) chose it.
func (r Room) EventMode(tags []string) (Mode, string) {
	if tag, o := r.matchTag(tags, func(o TagOverride) bool { return o.Event != nil }); tag != "" {
		return *o.Event, tag
	}
	if r.Event != nil {
		return *r.Event, ""
	}
	return DefaultEvent, ""
}

// WarmupFor returns the warmup for an event with the given tags, or nil.
func (r Room) WarmupFor(tags []string) *Warmup {
	if tag, o := r.matchTag(tags, func(o TagOverride) bool { return o.Warmup != nil }); tag != "" {
		return o.Warmup
	}
	return r.Warmup
}

// matchTag picks the first matching configured tag, alphabetically, that
// passes ok. Tag names are matched case-insensitively.
func (r Room) matchTag(tags []string, ok func(TagOverride) bool) (string, TagOverride) {
	if len(r.Tags) == 0 {
		return "", TagOverride{}
	}
	names := make([]string, 0, len(r.Tags))
	for name := range r.Tags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		o := r.Tags[name]
		if !ok(o) {
			continue
		}
		if slices.ContainsFunc(tags, func(t string) bool { return strings.EqualFold(t, name) }) {
			return name, o
		}
	}
	return "", TagOverride{}
}

// Load reads and validates the data file.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// Parse decodes and validates the data file, YAML or JSON. Unknown keys are
// errors, so typos are caught.
//
// The YAML is converted to JSON and decoded strictly from there, so both
// formats follow the same rules (including null vs. absent keys).
func Parse(data []byte) (*File, error) {
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("empty file")
	}
	js, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("converting to JSON: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	return &f, f.validate()
}

func (f *File) validate() error {
	var errs []error
	if _, err := ParseClock(f.Sleep.Start); err != nil {
		errs = append(errs, fmt.Errorf("sleep.start: %w", err))
	}
	if _, err := ParseClock(f.Sleep.End); err != nil {
		errs = append(errs, fmt.Errorf("sleep.end: %w", err))
	}
	if len(f.Rooms) == 0 {
		errs = append(errs, errors.New("no rooms"))
	}
	f.PasscodeEnableTag = strings.TrimSpace(f.PasscodeEnableTag)
	owner := map[string]string{} // thermostat -> room
	for _, name := range sortedKeys(f.Rooms) {
		r := f.Rooms[name]
		where := fmt.Sprintf("rooms[%q]", name)
		if len(r.Thermostats) == 0 {
			errs = append(errs, fmt.Errorf("%s: no thermostats", where))
		}
		for _, t := range r.Thermostats {
			if prev, dup := owner[t]; dup {
				errs = append(errs, fmt.Errorf("%s: thermostat %q is already in room %q", where, t, prev))
			}
			owner[t] = name
		}
		if r.Warmup != nil {
			errs = append(errs, validateWarmup(where+".warmup", *r.Warmup)...)
		}
		if r.Event != nil {
			if err := r.Event.validate(); err != nil {
				errs = append(errs, fmt.Errorf("%s.event: %w", where, err))
			}
		}
		for tag, o := range r.Tags {
			tw := fmt.Sprintf("%s.tags[%q]", where, tag)
			if o.Event == nil && o.Warmup == nil {
				errs = append(errs, fmt.Errorf(`%s: needs "event" or "warmup"`, tw))
			}
			if o.Event != nil {
				if err := o.Event.validate(); err != nil {
					errs = append(errs, fmt.Errorf("%s.event: %w", tw, err))
				}
			}
			if o.Warmup != nil {
				errs = append(errs, validateWarmup(tw+".warmup", *o.Warmup)...)
			}
		}
	}
	if c := f.Cutoff(); c < -50 || c > 150 {
		errs = append(errs, fmt.Errorf("heat_cool_cutoff: %g: want degrees Fahrenheit between -50 and 150", c))
	}
	errs = append(errs, f.validateDefaults()...)
	for t := range f.Thermostats {
		if _, ok := owner[t]; !ok {
			errs = append(errs, fmt.Errorf("thermostats[%q] isn't in any room", t))
		}
	}
	return errors.Join(errs...)
}

func validateWarmup(where string, w Warmup) []error {
	var errs []error
	if w.Minutes <= 0 || w.Minutes > 24*60 {
		errs = append(errs, fmt.Errorf("%s.minutes must be between 1 and 1440", where))
	}
	if err := w.Mode.validate(); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", where, err))
	}
	return errs
}

// Cutoff returns HeatCoolCutoff or its default.
func (f *File) Cutoff() float64 {
	if f.HeatCoolCutoff == nil {
		return DefaultHeatCoolCutoff
	}
	return *f.HeatCoolCutoff
}

// modes returns every mode the room can use.
func (r Room) modes() []Mode {
	modes := []Mode{DefaultEvent}
	if r.Event != nil {
		modes[0] = *r.Event
	}
	if r.Warmup != nil {
		modes = append(modes, r.Warmup.Mode)
	}
	for _, o := range r.Tags {
		if o.Event != nil {
			modes = append(modes, *o.Event)
		}
		if o.Warmup != nil {
			modes = append(modes, o.Warmup.Mode)
		}
	}
	return modes
}

// SplitsHeatCool reports whether the room has any mode_heat and mode_cool.
func (r Room) SplitsHeatCool() bool {
	return slices.ContainsFunc(r.modes(), func(m Mode) bool { return m.Mode == "" })
}

// Managed returns every thermostat name the file manages, sorted.
func (f *File) Managed() []string {
	var out []string
	for _, r := range f.Rooms {
		out = append(out, r.Thermostats...)
	}
	sort.Strings(out)
	return out
}

// RoomOf returns the room a thermostat belongs to.
func (f *File) RoomOf(thermostat string) (string, Room, bool) {
	for name, r := range f.Rooms {
		if slices.Contains(r.Thermostats, thermostat) {
			return name, r, true
		}
	}
	return "", Room{}, false
}

// SettingsFor returns every comfort setting name the thermostat may be
// given, except optional ones, so they can be checked against the
// thermostat before writing.
func (f *File) SettingsFor(thermostat string) []string {
	return f.settingsFor(thermostat, false)
}

// OptionalSettingsFor returns the optional comfort setting names the
// thermostat may be given.
func (f *File) OptionalSettingsFor(thermostat string) []string {
	return f.settingsFor(thermostat, true)
}

func (f *File) settingsFor(thermostat string, optional bool) []string {
	set := map[string]bool{}
	if !optional {
		set[Away] = true
	}
	if s := f.Thermostats[thermostat].SleepSetting(); s != "" && !optional {
		set[s] = true
	}
	if room, r, ok := f.RoomOf(thermostat); ok {
		if !optional {
			for _, d := range f.DefaultsFor(room) {
				set[d.Setting] = true
			}
		}
		for _, m := range r.modes() {
			if m.Optional != optional {
				continue
			}
			for _, n := range m.Names() {
				set[n] = true
			}
		}
	}
	return sortedKeys(set)
}

// ParseClock parses "HH:MM" (or "H:MM") on the half hour into minutes after
// midnight.
func ParseClock(s string) (int, error) {
	if len(s) == 4 && s[1] == ':' {
		s = "0" + s
	}
	var h, m int
	if len(s) != 5 || s[2] != ':' {
		return 0, fmt.Errorf("%q: want HH:MM", s)
	}
	if _, err := fmt.Sscanf(s, "%02d:%02d", &h, &m); err != nil || h > 23 || (m != 0 && m != 30) {
		return 0, fmt.Errorf("%q: want HH:MM on the hour or half hour", s)
	}
	return h*60 + m, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
