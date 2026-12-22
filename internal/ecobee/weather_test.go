package ecobee

import (
	"math"
	"testing"
	"time"
)

// Shaped like a real response, trimmed.
const weatherJSON = `{"id":"1","items":[
 {"date":"2026-12-22 09:06:09","dewPoint":481,"temperature":52.8,"temperatureHigh":60,"temperatureLow":48},
 {"date":"2026-12-22 12:00:00","dewPoint":507,"temperature":59.4,"temperatureHigh":-500.2,"temperatureLow":-500.2},
 {"date":"2026-12-22 18:00:00","dewPoint":518,"temperature":55.4,"temperatureHigh":-500.2,"temperatureLow":-500.2},
 {"date":"2026-12-23 00:00:00","dewPoint":-5002,"temperature":43.5,"temperatureHigh":58.6,"temperatureLow":28.5},
 {"date":"2026-12-23 00:00:00","dewPoint":456,"temperature":49.6,"temperatureHigh":-500.2,"temperatureLow":-500.2},
 {"date":"2026-12-26 00:00:00","dewPoint":-5002,"temperature":37.2,"temperatureHigh":42.1,"temperatureLow":32.4}]}`

func TestForecast(t *testing.T) {
	loc, _ := time.LoadLocation("America/Chicago")
	at := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, loc) }
	f, err := parseForecast([]byte(weatherJSON), at(22, 10), loc)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at   time.Time
		want float64
	}{
		{at(22, 8), 52.8},  // past: current
		{at(22, 12), 59.4}, // on a forecast
		{at(22, 15), 57.4}, // halfway between two
		{at(23, 15), 58.6}, // the day's high
		{at(26, 3), 32.4},  // the day's low
		{at(26, 9), 37.25}, // midway
		{at(28, 18), 52.8}, // beyond the forecast: current
	} {
		if got := f.At(tc.at.UTC()); math.Abs(got-tc.want) > 0.01 {
			t.Errorf("At(%s) = %.2f, want %.2f", tc.at, got, tc.want)
		}
	}
}

func TestForecastRejectsUnusableWeather(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	for name, js := range map[string]string{
		"empty":   `{"items":[]}`,
		"missing": `{"items":[{"date":"2026-12-22 09:00:00","temperature":-500.2}]}`,
		"cold":    `{"items":[{"date":"2026-12-22 09:00:00","temperature":-50.1}]}`,
		"hot":     `{"items":[{"date":"2026-12-22 09:00:00","temperature":130.1}]}`,
		"old":     `{"items":[{"date":"2026-12-21 09:00:00","temperature":50}]}`,
		"no date": `{"items":[{"temperature":50}]}`,
		"other":   `[]`,
	} {
		if _, err := parseForecast([]byte(js), now, time.UTC); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestForecastSkipsBogusTemperatures(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	f, err := parseForecast([]byte(`{"items":[
	 {"date":"2026-12-22 09:00:00","temperature":-50},
	 {"date":"2026-12-22 12:00:00","temperature":131},
	 {"date":"2026-12-22 15:00:00","temperature":130},
	 {"date":"2026-12-23 00:00:00","temperature":-51,"temperatureHigh":60,"temperatureLow":-51}]}`), now, time.UTC)
	if err != nil || f.Current() != -50 || len(f.points) != 1 || f.points[0].temp != 130 || len(f.days) != 0 {
		t.Fatalf("f = %+v, err = %v", f, err)
	}
}
