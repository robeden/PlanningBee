package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func baseEnv() map[string]string {
	return map[string]string{
		"PCO_APP_ID": "a", "PCO_SECRET": "b", "ECOBEE_CLIENT_ID": "c", "ECOBEE_CLIENT_SECRET": "d",
		"PLANNINGBEE_TIMEZONE": "America/Chicago",
	}
}

func load(env map[string]string) (Config, error) {
	return Load(func(k string) string { return env[k] })
}

func TestThermostatPasscode(t *testing.T) {
	for v, ok := range map[string]bool{
		"":      true, // unset: feature off
		"0000":  true,
		"4821":  true,
		"123":   false,
		"12345": false,
		"12a4":  false,
		" 1234": false,
		"１２３４":  false, // full-width digits
		"-123":  false,
	} {
		env := baseEnv()
		if v != "" {
			env["THERMOSTAT_PASSCODE"] = v
		}
		c, err := load(env)
		if ok != (err == nil) {
			t.Errorf("THERMOSTAT_PASSCODE=%q: err = %v", v, err)
			continue
		}
		if ok && c.ThermostatPasscode != v {
			t.Errorf("THERMOSTAT_PASSCODE=%q: got %q", v, c.ThermostatPasscode)
		}
		if err != nil && strings.Contains(err.Error(), v) {
			t.Errorf("error repeats the passcode: %v", err)
		}
	}
}

func TestThermostatPasscodeFromFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "passcode")
	os.WriteFile(file, []byte("2468\n"), 0o600)
	env := baseEnv()
	env["THERMOSTAT_PASSCODE_FILE"] = file
	c, err := load(env)
	if err != nil || c.ThermostatPasscode != "2468" {
		t.Fatalf("got %q, %v", c.ThermostatPasscode, err)
	}
}
