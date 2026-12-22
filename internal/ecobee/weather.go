package ecobee

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"time"
)

// Forecast is the outside weather at a thermostat's location.
type Forecast struct {
	current reading
	points  []reading // forecasts for a moment, in time order, after current
	days    []day
}

type reading struct {
	at   time.Time
	temp float64 // degrees F
}

type day struct {
	date      time.Time // midnight
	high, low float64
}

// Outside temperatures beyond these, in degrees F, are taken as no value.
const (
	minOutside = -50
	maxOutside = 130
)

// weatherMaxAge is how far the current reading's time may be from now.
const weatherMaxAge = 6 * time.Hour

// Weather returns the outside weather for a thermostat, whose times are in
// loc. ecobee documents the endpoint (reference/getthermostatweatherforecast)
// but not its response: the page shows the schedule's schema instead. Fields
// and time zone are read from real responses, so callers should manage without.
func (c *Client) Weather(ctx context.Context, id string, loc *time.Location) (Forecast, error) {
	var out struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(id)+"/weather", nil, &out); err != nil {
		return Forecast{}, err
	}
	return parseForecast(out.Data, c.now(), loc)
}

// parseForecast reads {"items": [...]}. The first item is the current weather.
// The rest are a mix of forecasts for a moment, every six hours for about a
// day, and for whole days, for about four; only the latter have a high and
// low. Missing temperatures are -500.2 (see minOutside).
func parseForecast(data []byte, now time.Time, loc *time.Location) (Forecast, error) {
	var v struct {
		Items []struct {
			Date string   `json:"date"`
			Temp *float64 `json:"temperature"`
			High *float64 `json:"temperatureHigh"`
			Low  *float64 `json:"temperatureLow"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return Forecast{}, err
	}
	valid := func(t *float64) bool { return t != nil && *t >= minOutside && *t <= maxOutside }
	var f Forecast
	for i, it := range v.Items {
		at, err := time.ParseInLocation(time.DateTime, it.Date, loc)
		switch {
		case i == 0:
			if err != nil || !valid(it.Temp) {
				return Forecast{}, errors.New("ecobee: no current outside temperature")
			}
			if now.Sub(at).Abs() > weatherMaxAge {
				return Forecast{}, errors.New("ecobee: outside weather is out of date (" + it.Date + ")")
			}
			f.current = reading{at, *it.Temp}
		case err != nil:
		case valid(it.High) && valid(it.Low):
			f.days = append(f.days, day{at, *it.High, *it.Low})
		case valid(it.Temp):
			last := f.current
			if n := len(f.points); n > 0 {
				last = f.points[n-1]
			}
			if at.After(last.at) {
				f.points = append(f.points, reading{at, *it.Temp})
			}
		}
	}
	if len(v.Items) == 0 {
		return Forecast{}, errors.New("ecobee: no outside weather")
	}
	return f, nil
}

// Current is the outside temperature now, in degrees F.
func (f Forecast) Current() float64 { return f.current.temp }

// At estimates the outside temperature at t: between the six-hourly forecasts
// while they last, then from the day's high and low, and beyond the forecast
// the current temperature.
func (f Forecast) At(t time.Time) float64 {
	if !t.After(f.current.at) {
		return f.current.temp
	}
	prev := f.current
	for _, p := range f.points {
		if !t.After(p.at) {
			frac := float64(t.Sub(prev.at)) / float64(p.at.Sub(prev.at))
			return prev.temp + frac*(p.temp-prev.temp)
		}
		prev = p
	}
	for _, d := range f.days {
		local := t.In(d.date.Location())
		y, m, dd := local.Date()
		if dy, dm, ddd := d.date.Date(); y != dy || m != dm || dd != ddd {
			continue
		}
		// A smooth day, warmest at 15:00 and coldest at 03:00.
		hours := float64(local.Hour()) + float64(local.Minute())/60
		return (d.high+d.low)/2 + (d.high-d.low)/2*math.Cos(2*math.Pi*(hours-15)/24)
	}
	return f.current.temp
}
