// Package notify reports sync results: healthchecks.io pings after each sync
// and Pushover messages when syncing fails or recovers (and, if verbose,
// after every successful sync).
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const pushoverURL = "https://api.pushover.net/1/messages.json"

// Reporter sends the outcome of each sync. A zero field disables that
// channel. Safe for concurrent use.
type Reporter struct {
	// HealthcheckURL is pinged after a successful sync, and HealthcheckURL
	// + "/fail" after a failed one (healthchecks.io conventions).
	HealthcheckURL string
	// PushoverToken and PushoverUser enable Pushover alerts.
	PushoverToken, PushoverUser string
	// PushoverVerbose also sends a low-priority Pushover message after each
	// successful sync, listing what changed.
	PushoverVerbose bool
	Logger          *slog.Logger

	// for tests
	PushoverEndpoint string
	Client           *http.Client

	mu        sync.Mutex
	lastAlert string // error text last sent to Pushover; "" when healthy
}

// Report records a sync outcome. changes summarises the schedule changes
// written, and wouldChange those dry-run thermostats would have made (""
// for none), one indented change per line; they are used only for verbose
// messages. Report never fails; problems are logged.
func (r *Reporter) Report(ctx context.Context, syncErr error, changes, wouldChange string) {
	r.ping(ctx, syncErr)
	r.alert(ctx, syncErr)
	if syncErr == nil {
		r.verbose(ctx, changes, wouldChange)
	}
}

func (r *Reporter) logger() *slog.Logger {
	if r.Logger == nil {
		return slog.Default()
	}
	return r.Logger
}

func (r *Reporter) client() *http.Client {
	if r.Client == nil {
		return &http.Client{Timeout: 15 * time.Second}
	}
	return r.Client
}

func (r *Reporter) ping(ctx context.Context, syncErr error) {
	if r.HealthcheckURL == "" {
		return
	}
	u, body := strings.TrimRight(r.HealthcheckURL, "/"), ""
	if syncErr != nil {
		u += "/fail"
		body = truncate(syncErr.Error(), 10000)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(body))
	if err != nil {
		r.logger().Warn("health check ping failed", "err", redact(err))
		return
	}
	if err := r.send(req); err != nil {
		// The URL is a secret, so it isn't logged.
		r.logger().Warn("health check ping failed", "err", err)
	}
}

// alert sends a Pushover message when the error changes (including from
// none to some) and when syncing recovers, so a lasting failure doesn't
// send a message every hour.
func (r *Reporter) alert(ctx context.Context, syncErr error) {
	if r.PushoverToken == "" || r.PushoverUser == "" {
		return
	}
	r.mu.Lock()
	prev := r.lastAlert
	var title, msg string
	switch {
	case syncErr != nil && syncErr.Error() != prev:
		title, msg = "PlanningBee sync failed", syncErr.Error()
		r.lastAlert = msg
	case syncErr == nil && prev != "":
		title, msg = "PlanningBee sync recovered", "Thermostat schedules are syncing again."
		r.lastAlert = ""
	}
	r.mu.Unlock()
	if title == "" {
		return
	}

	if err := r.push(ctx, title, msg, 0); err != nil {
		r.logger().Warn("pushover alert failed", "err", err)
		// Try again next sync.
		r.mu.Lock()
		r.lastAlert = prev
		r.mu.Unlock()
	}
}

// Alert sends one Pushover message at normal priority, if Pushover is set
// up. Failures are logged; the caller decides whether to repeat it.
func (r *Reporter) Alert(ctx context.Context, title, msg string) error {
	if r.PushoverToken == "" || r.PushoverUser == "" {
		return nil
	}
	err := r.push(ctx, title, msg, 0)
	if err != nil {
		r.logger().Warn("pushover alert failed", "title", title, "err", err)
	}
	return err
}

// Pushover priorities for verbose messages: -2 is delivered without any
// notification, -1 quietly.
const (
	priorityNoChanges = -2
	priorityChanges   = -1
)

// verbose sends the after-sync message when PushoverVerbose is set. It is
// not retried.
func (r *Reporter) verbose(ctx context.Context, changes, wouldChange string) {
	if !r.PushoverVerbose || r.PushoverToken == "" || r.PushoverUser == "" {
		return
	}
	msg, priority := "Sync complete, no changes", priorityNoChanges
	switch {
	case changes != "" && wouldChange != "":
		msg, priority = "Sync complete, with changes:\n"+changes+"\nDry run would have changed:\n"+wouldChange, priorityChanges
	case changes != "":
		msg, priority = "Sync complete, with changes:\n"+changes, priorityChanges
	case wouldChange != "":
		msg, priority = "Dry run sync complete, would have changed:\n"+wouldChange, priorityChanges
	}
	if err := r.push(ctx, "PlanningBee", msg, priority); err != nil {
		r.logger().Warn("pushover message failed", "err", err)
	}
}

// push sends one Pushover message.
func (r *Reporter) push(ctx context.Context, title, msg string, priority int) error {
	endpoint := r.PushoverEndpoint
	if endpoint == "" {
		endpoint = pushoverURL
	}
	form := url.Values{
		"token":   {r.PushoverToken},
		"user":    {r.PushoverUser},
		"title":   {title},
		"message": {truncate(msg, 1000)},
	}
	if priority != 0 {
		form.Set("priority", strconv.Itoa(priority))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r.send(req)
}

func (r *Reporter) send(req *http.Request) error {
	resp, err := r.client().Do(req)
	if err != nil {
		return redact(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// redact drops the URL (which may hold a secret) from net/http errors.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
