// Package config loads settings from the environment, so the same image runs
// anywhere and secrets can come from files (e.g. Docker secrets).
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config is the runtime configuration.
type Config struct {
	PCOAppID, PCOSecret          string
	EcobeeClientID, EcobeeSecret string
	Location                     *time.Location
	RoomsFile                    string
	TokenFile                    string
	HealthcheckURL               string
	PushoverToken, PushoverUser  string
	PushoverVerbose              bool
	// ThermostatPasscode is the 4-digit passcode set on thermostats during
	// events with the rooms file's passcode_enable_tag and weekly defaults
	// with passcode_lock; "" turns that off.
	ThermostatPasscode        string
	PCOBaseURL, EcobeeBaseURL string // overrides for testing
}

// Load reads configuration using getenv (os.Getenv in production).
//
//	PCO_APP_ID, PCO_SECRET              Planning Center Personal Access Token (required)
//	ECOBEE_CLIENT_ID, ECOBEE_CLIENT_SECRET  SmartBuildings API credentials (required)
//	  Each of the four may instead be a file path in NAME_FILE.
//	PLANNINGBEE_TIMEZONE                IANA zone, e.g. America/Chicago (required)
//	PLANNINGBEE_ROOMS                   rooms file (default planningbee.yaml)
//	PLANNINGBEE_TOKEN_FILE              where to keep the ecobee token between runs
//	HEALTHCHECK                         healthchecks.io ping URL (optional)
//	PUSHOVER_TOKEN, PUSHOVER_USER       Pushover app token and user key (optional;
//	                                    may also be given as NAME_FILE)
//	PUSHOVER_VERBOSE                    "true" to also send a message after
//	                                    every successful sync with changes
//	THERMOSTAT_PASSCODE                 4 digits; locks thermostats during
//	                                    events with the rooms file's
//	                                    passcode_enable_tag and weekly
//	                                    defaults with passcode_lock (optional;
//	                                    may also be given as NAME_FILE)
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	c := Config{
		RoomsFile:     withDefault(getenv("PLANNINGBEE_ROOMS"), "planningbee.yaml"),
		TokenFile:     getenv("PLANNINGBEE_TOKEN_FILE"),
		PCOBaseURL:    getenv("PCO_BASE_URL"),
		EcobeeBaseURL: getenv("ECOBEE_BASE_URL"),
	}
	req := func(dst *string, name string) {
		v, err := secret(getenv, name)
		if err != nil {
			errs = append(errs, err)
		} else if v == "" {
			errs = append(errs, fmt.Errorf("%s (or %s_FILE) is required", name, name))
		}
		*dst = v
	}
	req(&c.PCOAppID, "PCO_APP_ID")
	req(&c.PCOSecret, "PCO_SECRET")
	req(&c.EcobeeClientID, "ECOBEE_CLIENT_ID")
	req(&c.EcobeeSecret, "ECOBEE_CLIENT_SECRET")

	if tz := getenv("PLANNINGBEE_TIMEZONE"); tz == "" {
		errs = append(errs, errors.New("PLANNINGBEE_TIMEZONE is required (e.g. America/Chicago)"))
	} else {
		var err error
		if c.Location, err = time.LoadLocation(tz); err != nil {
			errs = append(errs, fmt.Errorf("PLANNINGBEE_TIMEZONE: %w", err))
		}
	}

	if v := getenv("HEALTHCHECK"); v != "" {
		// The URL is a secret, so errors don't repeat it.
		if u, err := url.Parse(v); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			errs = append(errs, errors.New("HEALTHCHECK must be an http or https URL"))
		} else {
			c.HealthcheckURL = v
		}
	}

	var err error
	if c.PushoverToken, err = secret(getenv, "PUSHOVER_TOKEN"); err != nil {
		errs = append(errs, err)
	}
	if c.PushoverUser, err = secret(getenv, "PUSHOVER_USER"); err != nil {
		errs = append(errs, err)
	}
	c.PushoverVerbose = getenv("PUSHOVER_VERBOSE") == "true"
	if (c.PushoverToken == "") != (c.PushoverUser == "") {
		errs = append(errs, errors.New("set both PUSHOVER_TOKEN and PUSHOVER_USER, or neither"))
	}

	if c.ThermostatPasscode, err = secret(getenv, "THERMOSTAT_PASSCODE"); err != nil {
		errs = append(errs, err)
	} else if c.ThermostatPasscode != "" && !validPasscode(c.ThermostatPasscode) {
		// The value is a secret, so the error doesn't repeat it.
		errs = append(errs, errors.New("THERMOSTAT_PASSCODE must be exactly 4 digits (0-9)"))
	}
	return c, errors.Join(errs...)
}

// validPasscode reports whether s is 4 ASCII digits.
func validPasscode(s string) bool {
	if len(s) != 4 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// secret reads NAME, or the contents of the file named by NAME_FILE. Both
// unset gives "".
func secret(getenv func(string) string, name string) (string, error) {
	if v := getenv(name); v != "" {
		return v, nil
	}
	path := getenv(name + "_FILE")
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("%s_FILE %s is empty", name, path)
	}
	return v, nil
}

func withDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
