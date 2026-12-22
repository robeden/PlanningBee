// Package ecobee is a minimal client for the ecobee SmartBuildings API v2
// (https://docs.sb.ecobee.com).
//
// Tokens follow ecobee's rules (docs/authentication-guide, token-rate-limits,
// api-best-practices):
//   - a token is reused for every call until it expires; it is kept in a file
//     so restarts and one-off runs reuse it too;
//   - a new token is requested only when there is none, or after the API
//     answers 401 {"exp": "token expired"}; never proactively;
//   - /token is never retried (a 401 or 429 there would only repeat), and
//     other 401s are never retried;
//   - at most one token is requested per TokenCooldown, even across restarts,
//     so a misbehaving server can't make us request one per call.
//
// Errors follow ecobee's best practices: network errors, 429 and 5xx are
// retried here with exponential backoff; other responses are returned as an
// *APIError (see Retryable for whether a later retry could help).
//
// Writes: UpdateSchedule and SetAccessControl, which refuse to run unless the
// thermostat ID was allowed with AllowWrites. Writes to one thermostat are kept
// WriteInterval apart: ecobee answers 200 to writes sent back to back, but some
// of them are lost.
package ecobee

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the production API.
const DefaultBaseURL = "https://api.sb.ecobee.com/api/v2"

const (
	audience    = "https://api.sb.ecobee.com"
	userAgent   = "planningbee"
	maxAttempts = 4
	// TokenCooldown is the least time between token requests. ecobee calls
	// more than one per minute improper use.
	TokenCooldown = 10 * time.Minute
	// WriteInterval is the default least time between the end of one write to
	// a thermostat and the start of the next to the same one. ecobee doesn't
	// document a figure; this one is ours.
	WriteInterval = 5 * time.Second
	// PollInterval is the least time ecobee asks for between polls of
	// thermostat state (docs/api-best-practices).
	PollInterval = 5 * time.Minute
)

// ErrTokenCooldown is returned instead of requesting a token sooner than
// TokenCooldown after the last one.
var ErrTokenCooldown = errors.New("ecobee: token expired again soon after it was issued; not requesting another yet")

// Client talks to the SmartBuildings API. Requests are serialised (ecobee
// asks clients to keep few connections open).
type Client struct {
	base         string
	clientID     string
	clientSecret string
	tokenFile    string
	httpClient   *http.Client
	logger       *slog.Logger

	mu        sync.Mutex // serialises requests and guards fields below
	token     string
	fetchedAt time.Time // when the token was requested (from the file too)
	writable  map[string]bool
	lastWrite map[string]time.Time // by thermostat ID

	writeInterval time.Duration
	now           func() time.Time
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at a different API (used by tests).
func WithBaseURL(u string) Option { return func(c *Client) { c.base = strings.TrimRight(u, "/") } }

// WithTokenFile keeps the access token in a file between runs.
func WithTokenFile(path string) Option { return func(c *Client) { c.tokenFile = path } }

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(c *Client) { c.logger = l } }

// WithWriteInterval replaces WriteInterval (used by tests).
func WithWriteInterval(d time.Duration) Option { return func(c *Client) { c.writeInterval = d } }

// NewClient returns a client using OAuth client credentials.
func NewClient(clientID, clientSecret string, opts ...Option) *Client {
	c := &Client{
		base:          DefaultBaseURL,
		clientID:      clientID,
		clientSecret:  clientSecret,
		httpClient:    &http.Client{Timeout: 30 * time.Second},
		logger:        slog.Default(),
		writable:      map[string]bool{},
		lastWrite:     map[string]time.Time{},
		writeInterval: WriteInterval,
		now:           time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// AllowWrites permits UpdateSchedule and SetAccessControl on these
// thermostat IDs.
func (c *Client) AllowWrites(ids ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		c.writable[id] = true
	}
}

// APIError is a non-2xx response.
type APIError struct {
	Method, Path string
	StatusCode   int
	Body         string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("ecobee: %s %s returned %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// Retryable reports whether retrying err later could succeed: network
// errors, 429 and 5xx responses (already retried briefly by the client), and
// a token request held back by the cooldown. Other responses (400, 401
// without expiry, 403, 404, 422), refused writes and canceled contexts would
// only repeat.
func Retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrNotWritable) {
		return false
	}
	if errors.Is(err, ErrTokenCooldown) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
	}
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &typeErr) {
		return false
	}
	return true // network errors, timeouts
}

// ---- token handling ----

type tokenCache struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"` // informational; never used to refresh early
	FetchedAt   int64  `json:"fetched_at,omitempty"`
	// Client is a hash of the client ID, so a token from other credentials
	// isn't reused.
	Client string `json:"client,omitempty"`
}

func (c *Client) clientHash() string {
	sum := sha256.Sum256([]byte(c.clientID))
	return hex.EncodeToString(sum[:8])
}

// loadToken reads the cached token, if any. Caller holds mu.
func (c *Client) loadToken() {
	if c.token != "" || c.tokenFile == "" {
		return
	}
	data, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return
	}
	var tc tokenCache
	if json.Unmarshal(data, &tc) == nil && tc.AccessToken != "" && (tc.Client == "" || tc.Client == c.clientHash()) {
		c.token = tc.AccessToken
		if tc.FetchedAt > 0 {
			c.fetchedAt = time.Unix(tc.FetchedAt, 0)
		}
	}
}

// fetchToken gets a new token. Caller holds mu.
func (c *Client) fetchToken(ctx context.Context) error {
	if !c.fetchedAt.IsZero() && c.now().Sub(c.fetchedAt) < TokenCooldown {
		return ErrTokenCooldown
	}
	body, _ := json.Marshal(map[string]string{
		"audience":      audience,
		"grant_type":    "client_credentials",
		"client_id":     c.clientID,
		"client_secret": c.clientSecret,
	})
	// Counts as an attempt even if it fails, so failures can't loop quickly.
	c.fetchedAt = c.now()
	status, hdr, resp, err := c.do(ctx, http.MethodPost, "/token", body, "", 1)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &APIError{http.MethodPost, "/token", status, truncate(string(resp), 200)}
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(resp, &tr); err != nil || tr.AccessToken == "" {
		return fmt.Errorf("ecobee: bad token response: %v", err)
	}
	c.token = tr.AccessToken
	c.logger.Info("ecobee: fetched access token",
		"expires_in", tr.ExpiresIn, "tokens_left", hdr.Get("x-token-ratelimit-remaining"))
	if c.tokenFile != "" {
		data, _ := json.Marshal(tokenCache{
			AccessToken: tr.AccessToken,
			ExpiresAt:   c.fetchedAt.Unix() + tr.ExpiresIn,
			FetchedAt:   c.fetchedAt.Unix(),
			Client:      c.clientHash(),
		})
		if err := os.WriteFile(c.tokenFile, data, 0o600); err != nil {
			c.logger.Warn("ecobee: can't save token", "err", err)
		}
	}
	return nil
}

// isExpired reports ecobee's expired-token response: 401 {"exp": "token expired"}.
func isExpired(status int, body []byte) bool {
	if status != http.StatusUnauthorized {
		return false
	}
	var b struct {
		Exp string `json:"exp"`
	}
	return json.Unmarshal(body, &b) == nil && strings.EqualFold(strings.TrimSpace(b.Exp), "token expired")
}

// ---- requests ----

// call makes an authenticated request and decodes the "data" field of the
// response into out (if non-nil).
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.loadToken()
	if c.token == "" {
		if err := c.fetchToken(ctx); err != nil {
			return err
		}
	}
	status, _, resp, err := c.do(ctx, method, path, body, c.token, maxAttempts)
	if err != nil {
		return err
	}
	if isExpired(status, resp) {
		if err := c.fetchToken(ctx); err != nil {
			return err
		}
		if status, _, resp, err = c.do(ctx, method, path, body, c.token, maxAttempts); err != nil {
			return err
		}
	}
	if status < 200 || status > 299 {
		return &APIError{method, path, status, truncate(string(resp), 300)}
	}
	if out == nil {
		return nil
	}
	var env struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp, &env); err != nil {
		return fmt.Errorf("ecobee: decoding %s: %w", path, err)
	}
	if len(env.Data) == 0 && env.Status == "" {
		// Some endpoints are documented as answering without the
		// {"status", "data"} envelope.
		env.Data = resp
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("ecobee: decoding %s data: %w", path, err)
	}
	return nil
}

// do sends a request, making up to attempts tries: network errors, 429 and
// 5xx are retried with exponential backoff. 401s (expired token or bad
// credentials) are never retried here.
func (c *Client) do(ctx context.Context, method, path string, body []byte, token string, attempts int) (int, http.Header, []byte, error) {
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgent)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.httpClient.Do(req)
		var data []byte
		var status int
		var hdr http.Header
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(resp.Body, 10<<20))
			resp.Body.Close()
			status, hdr = resp.StatusCode, resp.Header
		}
		retry := err != nil || status == http.StatusTooManyRequests || status >= 500
		if !retry || attempt >= attempts {
			if err != nil {
				return 0, nil, nil, fmt.Errorf("ecobee: %s %s: %w", method, path, redact(err))
			}
			return status, hdr, data, nil
		}
		wait := backoff
		c.logger.Warn("ecobee: retrying", "path", path, "status", status, "err", err, "wait", wait.String())
		if err := sleep(ctx, wait); err != nil {
			return 0, nil, nil, err
		}
		backoff *= 2
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---- endpoints ----

// Thermostat is the summary of a thermostat.
type Thermostat struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Thermostats lists every thermostat with its name.
func (c *Client) Thermostats(ctx context.Context) ([]Thermostat, error) {
	var ids struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := c.call(ctx, http.MethodGet, "/thermostatIds", nil, &ids); err != nil {
		return nil, err
	}
	out := make([]Thermostat, 0, len(ids.Items))
	for _, it := range ids.Items {
		var t Thermostat
		if err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(it.ID), nil, &t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// Status is the live state of a thermostat.
type Status struct {
	HVACMode       string  `json:"hvacMode"`
	Temperature    float64 `json:"temperature"`
	ComfortSetting string  `json:"comfortSetting"`
	IsConnected    bool    `json:"isConnected"`
}

// Status returns the thermostat's current state.
func (c *Client) Status(ctx context.Context, id string) (Status, error) {
	var s Status
	err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(id)+"/status", nil, &s)
	return s, err
}

// ComfortSetting is one of a thermostat's named setpoint profiles.
type ComfortSetting struct {
	Name string `json:"name"`
	Ref  string `json:"comfortSettingRef"`
}

// ComfortSettings returns the thermostat's comfort settings.
func (c *Client) ComfortSettings(ctx context.Context, id string) ([]ComfortSetting, error) {
	var out struct {
		Items []ComfortSetting `json:"items"`
	}
	err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(id)+"/comfortSettings", nil, &out)
	return out.Items, err
}

// Schedule maps lowercase day names to 48 comfort setting refs.
type Schedule map[string][]string

// Schedule returns the thermostat's weekly schedule.
func (c *Client) Schedule(ctx context.Context, id string) (Schedule, error) {
	var s Schedule
	err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(id)+"/schedule", nil, &s)
	return s, err
}

// ScheduleUpdate sets blocks [First, Last) of Days to Ref. Times are
// "HH:MM"; Last "23:59" means end of day.
type ScheduleUpdate struct {
	Days  []string `json:"days"`
	First string   `json:"firstTimeBlock"`
	Last  string   `json:"lastTimeBlock"`
	Ref   string   `json:"comfortSettingRef"`
}

// ErrNotWritable is returned by UpdateSchedule for thermostats not allowed
// with AllowWrites.
var ErrNotWritable = errors.New("ecobee: writes to this thermostat are not enabled")

// write PATCHes part of a thermostat, if that is allowed, waiting first until
// the write interval has passed since the last write to it.
func (c *Client) write(ctx context.Context, id, part string, in any) error {
	c.mu.Lock()
	ok, last := c.writable[id], c.lastWrite[id]
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotWritable, id)
	}
	if !last.IsZero() {
		if wait := c.writeInterval - c.now().Sub(last); wait > 0 {
			if err := sleep(ctx, wait); err != nil {
				return err
			}
		}
	}
	err := c.call(ctx, http.MethodPatch, "/thermostats/"+url.PathEscape(id)+"/"+part, in, nil)
	c.mu.Lock()
	c.lastWrite[id] = c.now() // failed ones too: they may have arrived
	c.mu.Unlock()
	return err
}

// UpdateSchedule changes part of the weekly schedule. Success means ecobee
// accepted the change, not that it stuck: read the schedule later to be sure.
func (c *Client) UpdateSchedule(ctx context.Context, id string, u ScheduleUpdate) error {
	return c.write(ctx, id, "schedule", u)
}

// AccessControl is a thermostat's passcode protection.
type AccessControl struct {
	// Enabled is whether any functionality is passcode protected.
	Enabled bool `json:"enabled"`
	// Passcode is 4 digits; it must be sent when enabling. It is never
	// logged (see LogValue).
	Passcode string `json:"passcode,omitempty"`
	// Protected says what needs the passcode. ecobee omits it when there is
	// no passcode, and requires every field when it is sent.
	Protected *PasscodeProtected `json:"passcodeProtected,omitempty"`
}

// PasscodeProtected lists the functions that need the passcode.
type PasscodeProtected struct {
	Temperature bool `json:"temperature"`
	SystemMode  bool `json:"systemMode"`
	Schedule    bool `json:"schedule"`
	Vacation    bool `json:"vacation"`
	// Other covers volume, date and time, Wi-Fi, HomeKit, installation and
	// passcode settings, and resets.
	Other bool `json:"other"`
}

// All reports whether every function is protected.
func (p *PasscodeProtected) All() bool {
	return p != nil && p.Temperature && p.SystemMode && p.Schedule && p.Vacation && p.Other
}

// LogValue keeps the passcode out of logs.
func (a AccessControl) LogValue() slog.Value {
	attrs := []slog.Attr{slog.Bool("enabled", a.Enabled), slog.Bool("passcode_set", a.Passcode != "")}
	if a.Protected != nil {
		attrs = append(attrs, slog.Bool("all_protected", a.Protected.All()))
	}
	return slog.GroupValue(attrs...)
}

// String keeps the passcode out of formatted output.
func (a AccessControl) String() string {
	return fmt.Sprintf("{enabled:%v passcode_set:%v all_protected:%v}", a.Enabled, a.Passcode != "", a.Protected.All())
}

// AccessControl returns the thermostat's passcode protection.
func (c *Client) AccessControl(ctx context.Context, id string) (AccessControl, error) {
	var a AccessControl
	err := c.call(ctx, http.MethodGet, "/thermostats/"+url.PathEscape(id)+"/accessControl", nil, &a)
	return a, err
}

// SetAccessControl enables or disables passcode protection. The passcode is
// masked in any error it returns.
func (c *Client) SetAccessControl(ctx context.Context, id string, a AccessControl) error {
	err := c.write(ctx, id, "accessControl", a)
	var apiErr *APIError
	if a.Passcode != "" && errors.As(err, &apiErr) {
		apiErr.Body = strings.ReplaceAll(apiErr.Body, a.Passcode, "****")
	}
	return err
}
