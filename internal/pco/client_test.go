package pco

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoomsFollowsPaginationWithAuth(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "app" || pass != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/calendar/v2/resources" || r.URL.Query().Get("where[kind]") != "Room" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("offset") {
		case "":
			fmt.Fprintf(w, `{"data":[{"type":"Resource","id":"1","attributes":{"name":"Sanctuary","kind":"Room"}}],
				"links":{"next":"%s/calendar/v2/resources?where[kind]=Room&offset=1"}}`, srv.URL)
		case "1":
			fmt.Fprint(w, `{"data":[{"type":"Resource","id":"2","attributes":{"name":"Gym","kind":"Room"}},
				{"type":"Resource","id":"3","attributes":{"name":"Projector","kind":"Resource"}}],"links":{}}`)
		}
	}))
	defer srv.Close()

	got, err := NewClient("app", "secret", WithBaseURL(srv.URL)).Rooms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Room{{"1", "Sanctuary"}, {"2", "Gym"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBookingsSpanEventTimesAndCarryTagsAndCanceled(t *testing.T) {
	var instanceCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/calendar/v2/resources/7/resource_bookings":
			q := r.URL.Query()
			if q.Get("where[ends_at][gt]") != "2026-11-29T00:00:00Z" || q.Get("where[starts_at][lt]") != "2026-12-07T00:00:00Z" {
				t.Errorf("query = %v", q)
			}
			fmt.Fprint(w, `{"data":[
				{"type":"ResourceBooking","id":"b1","attributes":{"starts_at":"2026-11-29T15:00:00Z","ends_at":"2026-11-29T15:45:00Z"},
				 "relationships":{"event_instance":{"data":{"type":"EventInstance","id":"i1"}}}},
				{"type":"ResourceBooking","id":"b2","attributes":{"starts_at":"2026-11-29T15:00:00Z","ends_at":"2026-11-29T15:45:00Z"},
				 "relationships":{"event_instance":{"data":{"type":"EventInstance","id":"i1"}}}},
				{"type":"ResourceBooking","id":"b3","attributes":{"starts_at":"2026-11-30T15:00:00Z","ends_at":"2026-11-30T16:00:00Z"},
				 "relationships":{"event_instance":{"data":{"type":"EventInstance","id":"i2"}}}}]}`)
		case "/calendar/v2/event_instances/i1":
			instanceCalls.Add(1)
			if r.URL.Query().Get("include") != "event,event_times,tags" {
				t.Errorf("include = %q", r.URL.Query().Get("include"))
			}
			// As Planning Center sends it: the instance spans every event
			// time, and the event itself is one of them.
			fmt.Fprint(w, `{"data":{"type":"EventInstance","id":"i1","attributes":{"name":"Lord's Supper","all_day_event":false,
				"canceled":false,"starts_at":"2026-11-29T14:30:00Z","ends_at":"2026-11-29T16:15:00Z"}},
				"included":[
				{"type":"Event","id":"e1","attributes":{"name":"Lord's Supper","approval_status":"A"}},
				{"type":"EventTime","id":"t1","attributes":{"name":"Setup","starts_at":"2026-11-29T14:30:00Z","ends_at":"2026-11-29T15:00:00Z"}},
				{"type":"EventTime","id":"t0","attributes":{"name":"Lord's Supper","starts_at":"2026-11-29T15:00:00Z","ends_at":"2026-11-29T15:45:00Z"}},
				{"type":"EventTime","id":"t2","attributes":{"name":"Teardown","starts_at":"2026-11-29T15:45:00Z","ends_at":"2026-11-29T16:15:00Z"}},
				{"type":"Tag","id":"g1","attributes":{"name":"Worship"}}]}`)
		case "/calendar/v2/event_instances/i2":
			instanceCalls.Add(1)
			fmt.Fprint(w, `{"data":{"type":"EventInstance","id":"i2","attributes":{"name":"Choir","all_day_event":false,
				"canceled":true,"starts_at":"2026-11-30T15:00:00Z","ends_at":"2026-11-30T16:00:00Z"}},
				"included":[{"type":"Event","id":"e2","attributes":{"name":"Choir","approval_status":"P"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	from := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	got, err := NewClient("a", "b", WithBaseURL(srv.URL)).Bookings(context.Background(), "7", from, from.AddDate(0, 0, 8))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || instanceCalls.Load() != 2 {
		t.Fatalf("got %d bookings after %d instance calls", len(got), instanceCalls.Load())
	}
	b := got[0]
	if b.Event != "Lord's Supper" || b.Canceled || fmt.Sprint(b.Tags) != "[Worship]" {
		t.Fatalf("booking = %+v", b)
	}
	if !b.Start.Equal(time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)) || !b.End.Equal(time.Date(2026, 11, 29, 16, 15, 0, 0, time.UTC)) {
		t.Fatalf("span = %v - %v, want setup to teardown", b.Start, b.End)
	}
	// The event's own time (15:00-15:45) ends where teardown begins.
	if !b.EventEnd.Equal(time.Date(2026, 11, 29, 15, 45, 0, 0, time.UTC)) {
		t.Fatalf("EventEnd = %v, want the end before teardown", b.EventEnd)
	}
	// Without a teardown time, the event runs to the end of the booking.
	if !got[2].EventEnd.Equal(got[2].End) {
		t.Fatalf("EventEnd = %v, want End %v", got[2].EventEnd, got[2].End)
	}
	if got[1].Canceled || !got[2].Canceled {
		t.Fatalf("canceled = %v, %v, want false, true", got[1].Canceled, got[2].Canceled)
	}
}

func TestIsTeardown(t *testing.T) {
	for name, want := range map[string]bool{
		"Teardown": true, "teardown": true, "Tear Down": true, " tear-down ": true, "TEAR_DOWN": true,
		"Setup": false, "Lord's Supper": false, "Teardown and cleanup": false, "": false,
	} {
		if got := IsTeardown(name); got != want {
			t.Errorf("IsTeardown(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestRefusesCrossOriginNextLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[],"links":{"next":"https://evil.example.com/steal"}}`)
	}))
	defer srv.Close()

	if _, err := NewClient("app", "secret", WithBaseURL(srv.URL)).Rooms(context.Background()); err == nil {
		t.Fatal("expected error for cross-origin next link")
	}
}

func TestRetriesWhenRateLimited(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"1","attributes":{"name":"Gym","kind":"Room"}}]}`)
	}))
	defer srv.Close()

	got, err := NewClient("app", "secret", WithBaseURL(srv.URL)).Rooms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || calls.Load() != 2 {
		t.Fatalf("got %v after %d calls", got, calls.Load())
	}
}

func TestAuthErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"errors":[{"title":"Unauthorized"}]}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := NewClient("app", "wrong", WithBaseURL(srv.URL)).Rooms(context.Background())
	if !IsAuthError(err) {
		t.Fatalf("expected auth error, got %v", err)
	}
}
