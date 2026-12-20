package ecobee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAPI issues tokens "t1", "t2", ... and accepts only the latest one,
// unless expire is set, which makes the current token report expiry once.
type fakeAPI struct {
	tokens  atomic.Int32
	expire  atomic.Bool
	patches []ScheduleUpdate
	srv     *httptest.Server
}

func newFake(t *testing.T) *fakeAPI {
	f := &fakeAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if r.Method != http.MethodPost || body["client_id"] != "id" || body["client_secret"] != "secret" ||
				body["grant_type"] != "client_credentials" || body["audience"] != "https://api.sb.ecobee.com" {
				http.Error(w, `{"error":"bad"}`, http.StatusUnauthorized)
				return
			}
			n := f.tokens.Add(1)
			fmt.Fprintf(w, `{"access_token":"t%d","token_type":"Bearer","expires_in":7200}`, n)
			return
		}
		want := fmt.Sprintf("Bearer t%d", f.tokens.Load())
		if r.Header.Get("Authorization") != want {
			http.Error(w, `{"status":"error","message":{"error":"invalid token"}}`, http.StatusUnauthorized)
			return
		}
		if f.expire.CompareAndSwap(true, false) {
			http.Error(w, `{"exp":"token expired"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/thermostatIds":
			fmt.Fprint(w, `{"status":"success","data":{"items":[{"id":"1"},{"id":"2"}],"count":2}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/thermostats/1":
			fmt.Fprint(w, `{"status":"success","data":{"id":"1","name":"Gym","thermostatName":"Gym"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/thermostats/2":
			fmt.Fprint(w, `{"status":"success","data":{"id":"2","name":"Sanctuary Front South","thermostatName":"My ecobee"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/thermostats/1/status":
			fmt.Fprint(w, `{"status":"success","data":{"hvacMode":"heat","temperature":65.5,"comfortSetting":"away"}}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/thermostats/1/schedule":
			var u ScheduleUpdate
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &u); err != nil {
				t.Errorf("bad patch body %s", body)
			}
			f.patches = append(f.patches, u)
			fmt.Fprintf(w, `{"status":"success","data":%s}`, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestReusesOneTokenAcrossCalls(t *testing.T) {
	f := newFake(t)
	c := NewClient("id", "secret", WithBaseURL(f.srv.URL))
	ts, err := c.Thermostats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Status(context.Background(), "1"); err != nil {
		t.Fatal(err)
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("fetched %d tokens, want 1", f.tokens.Load())
	}
	if fmt.Sprint(ts) != "[{1 Gym} {2 Sanctuary Front South}]" {
		t.Fatalf("thermostats = %v (should use name, not thermostatName)", ts)
	}
}

func TestRefetchesOnlyWhenExpired(t *testing.T) {
	f := newFake(t)
	c := NewClient("id", "secret", WithBaseURL(f.srv.URL))
	ctx := context.Background()
	clock := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return clock }
	if _, err := c.Status(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(2 * time.Hour)
	f.expire.Store(true)
	s, err := c.Status(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if f.tokens.Load() != 2 || s.HVACMode != "heat" || s.Temperature != 65.5 {
		t.Fatalf("tokens = %d, status = %+v", f.tokens.Load(), s)
	}
}

func TestOtherUnauthorizedIsNotRetried(t *testing.T) {
	f := newFake(t)
	c := NewClient("id", "secret", WithBaseURL(f.srv.URL))
	c.token = "stale" // not expired, just wrong
	_, err := c.Status(context.Background(), "1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
	if f.tokens.Load() != 0 {
		t.Fatalf("fetched %d tokens on a non-expiry 401", f.tokens.Load())
	}
}

func TestTokenFileIsReusedAcrossClients(t *testing.T) {
	f := newFake(t)
	file := filepath.Join(t.TempDir(), "token.json")
	ctx := context.Background()
	if _, err := NewClient("id", "secret", WithBaseURL(f.srv.URL), WithTokenFile(file)).Status(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewClient("id", "secret", WithBaseURL(f.srv.URL), WithTokenFile(file)).Status(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("fetched %d tokens, want 1", f.tokens.Load())
	}
	// Other credentials don't pick up the cached token.
	other := NewClient("other", "secret", WithBaseURL(f.srv.URL), WithTokenFile(file))
	other.mu.Lock()
	other.loadToken()
	tok := other.token
	other.mu.Unlock()
	if tok != "" {
		t.Fatal("token from other credentials was reused")
	}
}

func TestUpdateScheduleRequiresAllowWrites(t *testing.T) {
	f := newFake(t)
	c := NewClient("id", "secret", WithBaseURL(f.srv.URL))
	u := ScheduleUpdate{Days: []string{"sunday", "monday"}, First: "08:00", Last: "09:30", Ref: "smart3"}
	if err := c.UpdateSchedule(context.Background(), "1", u); !errors.Is(err, ErrNotWritable) {
		t.Fatalf("err = %v", err)
	}
	if len(f.patches) != 0 || f.tokens.Load() != 0 {
		t.Fatal("request sent for a thermostat not enabled for writes")
	}
	c.AllowWrites("1")
	if err := c.UpdateSchedule(context.Background(), "1", u); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.patches) != fmt.Sprint([]ScheduleUpdate{u}) {
		t.Fatalf("patches = %v", f.patches)
	}
}

func TestCooldownLimitsTokenRequests(t *testing.T) {
	f := newFake(t)
	c := NewClient("id", "secret", WithBaseURL(f.srv.URL))
	clock := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return clock }
	ctx := context.Background()
	if _, err := c.Status(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	// The server claims expiry a minute after issuing: don't fetch again.
	clock = clock.Add(time.Minute)
	f.expire.Store(true)
	if _, err := c.Status(ctx, "1"); !errors.Is(err, ErrTokenCooldown) {
		t.Fatalf("err = %v, want cooldown", err)
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("fetched %d tokens", f.tokens.Load())
	}
	// The cooldown survives a restart through the token file.
	file := filepath.Join(t.TempDir(), "token.json")
	c1 := NewClient("id", "secret", WithBaseURL(f.srv.URL), WithTokenFile(file))
	c1.now = func() time.Time { return clock }
	c1.Status(ctx, "1") // fetches t2
	c2 := NewClient("id", "secret", WithBaseURL(f.srv.URL), WithTokenFile(file))
	c2.now = func() time.Time { return clock.Add(time.Minute) }
	f.expire.Store(true)
	if _, err := c2.Status(ctx, "1"); !errors.Is(err, ErrTokenCooldown) {
		t.Fatalf("after restart: err = %v, want cooldown", err)
	}
	if f.tokens.Load() != 2 {
		t.Fatalf("fetched %d tokens, want 2", f.tokens.Load())
	}
}

func TestTokenEndpointIsNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusUnauthorized} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, `{"error":"rate_limit_exceeded"}`, status)
		}))
		_, err := NewClient("id", "secret", WithBaseURL(srv.URL)).Status(context.Background(), "1")
		srv.Close()
		if err == nil || calls.Load() != 1 {
			t.Errorf("status %d: %d calls, err = %v", status, calls.Load(), err)
		}
	}
}

func TestOnlyExactExpiryBodyCountsAsExpired(t *testing.T) {
	for body, want := range map[string]bool{
		`{ "exp": "token expired" }`:                                          true,
		`{"exp":"Token Expired"}`:                                             true,
		`{"message": "Bad token; invalid JSON"}`:                              false,
		`{"error":"access_denied","error_description":"expired credentials"}`: false,
		`token expired`:                                                       false,
	} {
		if got := isExpired(http.StatusUnauthorized, []byte(body)); got != want {
			t.Errorf("isExpired(%s) = %v, want %v", body, got, want)
		}
	}
	if isExpired(http.StatusForbidden, []byte(`{"exp":"token expired"}`)) {
		t.Error("403 counted as expired")
	}
}
