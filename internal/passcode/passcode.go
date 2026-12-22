// Package passcode locks managed thermostats with a passcode while an event
// with a chosen Planning Center tag is on in their room, or a weekly default
// with passcode_lock covers the time, and keeps them unlocked the rest of the
// time.
//
// An event's lock window runs from the start of its booking (including
// setup) to the end of the event itself (pco.Booking.EventEnd: teardown is
// left out). All-day and multi-day events use the plan's hours (see
// plan.Active). Windows come from the bookings of the last sync, so changes
// in Planning Center are picked up hourly. A weekly default's lock holds for
// its whole block, whatever events are on during it.
//
// The Controller is driven by its owner:
//   - after each sync, Update with what the sync read, then Check, which
//     reads every thermostat's passcode state and corrects any that differ;
//   - at the time Next returns (a window starting or ending, or a retry
//     falling due), Tick, which writes only the thermostats whose wanted
//     state changed or whose retry is due, without reading first.
//
// A failed write that could succeed later (see ecobee.Retryable) is retried
// after each of RetryDelays. When retries run out, or the error won't go
// away by retrying, the controller sends one alert, and waits for the next
// sync's Check (or a change of wanted state) to try again. When a thermostat
// it alerted about is right again, it says so.
//
// Thermostats not enabled for writes are dry runs: changes are only logged.
// A Controller is not safe for concurrent use.
package passcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/robeden/planningbee/internal/ecobee"
	"github.com/robeden/planningbee/internal/pco"
	"github.com/robeden/planningbee/internal/plan"
	"github.com/robeden/planningbee/internal/rooms"
)

// API is the ecobee side.
type API interface {
	AccessControl(ctx context.Context, id string) (ecobee.AccessControl, error)
	SetAccessControl(ctx context.Context, id string, a ecobee.AccessControl) error
}

// DefaultRetryDelays are the waits before each retry of a failed write.
var DefaultRetryDelays = []time.Duration{time.Minute, 4 * time.Minute, 16 * time.Minute}

// Window is a stretch [Start, End) during which a room is locked.
type Window struct {
	Start, End time.Time
	Event      string
}

// Controller locks and unlocks thermostats. See the package comment.
type Controller struct {
	API      API
	Passcode string // 4 digits
	Tag      string // Planning Center tag, matched ignoring case; "" for none
	Rooms    *rooms.File
	Location *time.Location
	// Live reports whether a thermostat may be written; nil means none.
	Live func(thermostat string) bool
	// Alert sends a notification; nil sends none.
	Alert       func(ctx context.Context, title, msg string) error
	Logger      *slog.Logger
	RetryDelays []time.Duration // nil means DefaultRetryDelays

	ids     map[string]string   // thermostat name -> id
	windows map[string][]Window // room -> lock windows
	state   map[string]*therm
}

// therm is what the controller knows about one thermostat.
type therm struct {
	known, locked bool // locked is the last state read or written, if known

	failures int       // failed writes in a row for failWant
	failWant bool      // the state the failures were trying to set
	retryAt  time.Time // when to try again; zero once given up
	alerted  bool      // an alert was sent and the thermostat isn't right yet
}

func (s *therm) clearFailures() {
	s.failures, s.retryAt = 0, time.Time{}
}

// Update takes the thermostat IDs and room bookings a sync read. Empty ids
// keep the previous ones, and rooms missing from bookings (their bookings
// couldn't be read) keep their previous windows.
func (c *Controller) Update(ids map[string]string, bookings map[string][]pco.Booking) {
	if c.windows == nil {
		c.windows = map[string][]Window{}
	}
	if len(ids) > 0 {
		c.ids = maps.Clone(ids)
	}
	for room, bs := range bookings {
		if _, ok := c.Rooms.Rooms[room]; !ok {
			continue
		}
		var ws []Window
		for _, b := range bs {
			if b.Canceled || c.Tag == "" || !slices.ContainsFunc(b.Tags, func(t string) bool { return strings.EqualFold(t, c.Tag) }) {
				continue
			}
			pb := plan.Booking{Event: b.Event, Start: b.Start, End: b.EventEnd, AllDay: b.AllDay}
			for _, sp := range plan.Active(pb, c.Location) {
				ws = append(ws, Window{Start: sp.Start, End: sp.End, Event: b.Event})
			}
		}
		sort.SliceStable(ws, func(i, j int) bool { return ws[i].Start.Before(ws[j].Start) })
		c.windows[room] = ws
	}
}

// windowsAt returns the room's lock windows: those of its events, and those
// of its weekly defaults from today through the same day next week.
func (c *Controller) windowsAt(room string, now time.Time) []Window {
	ws := slices.Clone(c.windows[room])
	y, m, d := now.In(c.Location).Date()
	for _, def := range c.Rooms.DefaultsFor(room) {
		if !def.PasscodeLock {
			continue
		}
		for off := 0; off <= 7; off++ {
			// Noon, as midnight doesn't exist on some daylight saving days.
			if s, e, ok := def.On(time.Date(y, m, d+off, 12, 0, 0, 0, c.Location)); ok {
				ws = append(ws, Window{Start: s, End: e, Event: "weekly default"})
			}
		}
	}
	return ws
}

// Want reports whether the thermostat should be locked at now, and the
// window that locks it.
func (c *Controller) Want(thermostat string, now time.Time) (bool, Window) {
	room, _, ok := c.Rooms.RoomOf(thermostat)
	if !ok {
		return false, Window{}
	}
	for _, w := range c.windowsAt(room, now) {
		if !now.Before(w.Start) && now.Before(w.End) {
			return true, w
		}
	}
	return false, Window{}
}

// thermostats returns the managed thermostats with known IDs, sorted.
func (c *Controller) thermostats() []string {
	var out []string
	for _, name := range c.Rooms.Managed() {
		if _, ok := c.ids[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

func (c *Controller) st(name string) *therm {
	if c.state == nil {
		c.state = map[string]*therm{}
	}
	s, ok := c.state[name]
	if !ok {
		s = &therm{}
		c.state[name] = s
	}
	return s
}

func (c *Controller) logger() *slog.Logger {
	if c.Logger == nil {
		return slog.Default()
	}
	return c.Logger
}

func (c *Controller) delays() []time.Duration {
	if c.RetryDelays == nil {
		return DefaultRetryDelays
	}
	return c.RetryDelays
}

// Next returns when Tick should next run: the next window start or end
// after now, or a retry falling due (now, if one is already due). Zero means
// nothing is coming up.
func (c *Controller) Next(now time.Time) time.Time {
	var next time.Time
	consider := func(t time.Time) {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	for _, name := range c.thermostats() {
		if s := c.st(name); s.failures > 0 && !s.retryAt.IsZero() {
			if !s.retryAt.After(now) {
				return now
			}
			consider(s.retryAt)
		}
		room, _, _ := c.Rooms.RoomOf(name)
		for _, w := range c.windowsAt(room, now) {
			consider(w.Start)
			consider(w.End)
		}
	}
	return next
}

// Tick writes the thermostats whose wanted state differs from the one last
// read or written, unless a retry for it isn't due yet or has been given up.
// Errors are logged (and alerted, when given up), not returned.
func (c *Controller) Tick(ctx context.Context, now time.Time) {
	for _, name := range c.thermostats() {
		if ctx.Err() != nil {
			return
		}
		s := c.st(name)
		want, w := c.Want(name, now)
		if s.known && s.locked == want {
			s.clearFailures()
			continue
		}
		if s.failures > 0 && s.failWant == want && (s.retryAt.IsZero() || now.Before(s.retryAt)) {
			continue // waiting to retry, or given up until the next Check
		}
		c.set(ctx, name, want, w, now)
	}
}

// Check reads every managed thermostat's passcode state and writes those
// that differ from the wanted state, even ones given up on. It returns the
// errors reading or writing.
func (c *Controller) Check(ctx context.Context, now time.Time) error {
	var errs []error
	for _, name := range c.thermostats() {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		s := c.st(name)
		want, w := c.Want(name, now)
		a, err := c.API.AccessControl(ctx, c.ids[name])
		if err != nil {
			s.known = false
			errs = append(errs, fmt.Errorf("thermostat %q: reading passcode state: %w", name, err))
			continue
		}
		if c.matches(a, want) {
			s.known, s.locked = true, want
			s.clearFailures()
			c.recovered(ctx, name, want)
			continue
		}
		c.logger().Info("passcode state differs", "thermostat", name, "is", a, "want_locked", want)
		s.known = false
		s.clearFailures() // a fresh round of retries
		if err := c.set(ctx, name, want, w, now); err != nil {
			errs = append(errs, fmt.Errorf("thermostat %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// matches reports whether a is the wanted state. A locked thermostat must
// protect everything ecobee reports on, and have our passcode if ecobee
// shows it (it may be masked).
func (c *Controller) matches(a ecobee.AccessControl, want bool) bool {
	if !want {
		return !a.Enabled
	}
	if !a.Enabled || (a.Protected != nil && !a.Protected.All()) {
		return false
	}
	return !isPasscode(a.Passcode) || a.Passcode == c.Passcode
}

func isPasscode(s string) bool {
	return len(s) == 4 && strings.Trim(s, "0123456789") == ""
}

func verb(lock bool) string {
	if lock {
		return "lock"
	}
	return "unlock"
}

func state(lock bool) string {
	if lock {
		return "locked"
	}
	return "unlocked"
}

// set writes the wanted state, or logs it for dry-run thermostats, and
// handles failures: it schedules a retry, or gives up and alerts.
func (c *Controller) set(ctx context.Context, name string, want bool, w Window, now time.Time) error {
	s := c.st(name)
	log := c.logger().With("thermostat", name)
	if want {
		log = log.With("event", w.Event, "until", w.End.In(c.Location).Format(time.RFC3339))
	}
	live := c.Live != nil && c.Live(name)
	if !live {
		log.Info("would " + verb(want) + " passcode (dry run)")
		s.known, s.locked = true, want // so a dry run logs each change once
		return nil
	}

	a := ecobee.AccessControl{Enabled: false}
	if want {
		a = ecobee.AccessControl{Enabled: true, Passcode: c.Passcode,
			Protected: &ecobee.PasscodeProtected{Temperature: true, SystemMode: true, Schedule: true, Vacation: true, Other: true}}
	}
	err := c.API.SetAccessControl(ctx, c.ids[name], a)
	if err == nil {
		log.Info("passcode " + state(want))
		s.known, s.locked = true, want
		s.clearFailures()
		c.recovered(ctx, name, want)
		return nil
	}
	s.known = false
	if ctx.Err() != nil {
		return err
	}
	if s.failures == 0 || s.failWant != want {
		s.failures, s.failWant = 0, want
	}
	s.failures++
	if d := c.delays(); ecobee.Retryable(err) && s.failures <= len(d) {
		s.retryAt = now.Add(d[s.failures-1])
		log.Warn("couldn't "+verb(want)+" passcode; will retry", "err", err,
			"attempt", s.failures, "retry_at", s.retryAt.In(c.Location).Format(time.RFC3339))
		return fmt.Errorf("couldn't %s passcode (will retry): %w", verb(want), err)
	}
	s.retryAt = time.Time{}
	log.Error("couldn't "+verb(want)+" passcode; giving up until the next sync", "err", err, "attempts", s.failures)
	if !s.alerted && c.Alert != nil {
		msg := fmt.Sprintf("Couldn't %s the passcode on %s after %d %s: %v\n\nIt will be tried again at the next sync.",
			verb(want), name, s.failures, map[bool]string{true: "try", false: "tries"}[s.failures == 1], err)
		if c.Alert(ctx, "PlanningBee passcode "+verb(want)+" failed", msg) == nil {
			s.alerted = true
		}
	}
	return fmt.Errorf("couldn't %s passcode: %w", verb(want), err)
}

// recovered sends the all-clear for a thermostat that was alerted about.
func (c *Controller) recovered(ctx context.Context, name string, locked bool) {
	s := c.st(name)
	if !s.alerted || c.Alert == nil {
		return
	}
	if c.Alert(ctx, "PlanningBee passcode fixed", fmt.Sprintf("%s is %s now, as it should be.", name, state(locked))) == nil {
		s.alerted = false
	}
}
