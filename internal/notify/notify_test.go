package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) handler(w http.ResponseWriter, req *http.Request) {
	req.ParseForm()
	body := req.PostForm.Get("title")
	if p := req.PostForm.Get("priority"); p != "" {
		body += " [" + p + "] " + req.PostForm.Get("message")
	}
	if body == "" {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	r.mu.Lock()
	r.calls = append(r.calls, req.URL.Path+" "+body)
	r.mu.Unlock()
}

func TestReportPingsAndAlertsOncePerProblem(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	r := &Reporter{
		HealthcheckURL:   srv.URL + "/hc/uuid",
		PushoverToken:    "tok",
		PushoverUser:     "user",
		PushoverEndpoint: srv.URL + "/pushover",
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()
	r.Report(ctx, nil, "", "")
	r.Report(ctx, errors.New("boom"), "", "")
	r.Report(ctx, errors.New("boom"), "", "")
	r.Report(ctx, errors.New("different"), "", "")
	r.Report(ctx, nil, "", "")
	r.Report(ctx, nil, "", "")

	want := []string{
		"/hc/uuid ",
		"/hc/uuid/fail boom", "/pushover PlanningBee sync failed",
		"/hc/uuid/fail boom",
		"/hc/uuid/fail different", "/pushover PlanningBee sync failed",
		"/hc/uuid ", "/pushover PlanningBee sync recovered",
		"/hc/uuid ",
	}
	if len(rec.calls) != len(want) {
		t.Fatalf("calls = %q", rec.calls)
	}
	for i := range want {
		if rec.calls[i] != want[i] {
			t.Fatalf("calls = %q, want %q", rec.calls, want)
		}
	}
}

func TestDisabledChannelsSendNothing(t *testing.T) {
	(&Reporter{PushoverVerbose: true}).Report(context.Background(), errors.New("x"), "", "")
	(&Reporter{PushoverVerbose: true}).Report(context.Background(), nil, "  Mo 1-2 - Home (Gym)", "") // must not panic or send
}

func TestVerboseMessages(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	r := &Reporter{
		PushoverToken:    "tok",
		PushoverUser:     "user",
		PushoverVerbose:  true,
		PushoverEndpoint: srv.URL + "/pushover",
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()
	r.Report(ctx, nil, "", "")
	r.Report(ctx, nil, "  Mo 1-2 - Home (Gym)\n  Tu 3-5 - Away (Gym)", "")
	r.Report(ctx, errors.New("boom"), "  Mo 1-2 - Home (Gym)", "")
	r.Report(ctx, nil, "", "")
	r.Report(ctx, nil, "", "  Mo 13-14 - Home (Gym)\n  Tu 15-17 - Away (Gym)")
	r.Report(ctx, nil, "  Mo 1-2 - Home (Gym)", "  Tu 3-4 - Sleep (Gym)")

	want := []string{
		"/pushover PlanningBee [-2] Sync complete, no changes",
		"/pushover PlanningBee [-1] Sync complete, with changes:\n  Mo 1-2 - Home (Gym)\n  Tu 3-5 - Away (Gym)",
		"/pushover PlanningBee sync failed",
		"/pushover PlanningBee sync recovered",
		"/pushover PlanningBee [-2] Sync complete, no changes",
		"/pushover PlanningBee [-1] Dry run sync complete, would have changed:\n  Mo 13-14 - Home (Gym)\n  Tu 15-17 - Away (Gym)",
		"/pushover PlanningBee [-1] Sync complete, with changes:\n  Mo 1-2 - Home (Gym)\nDry run would have changed:\n  Tu 3-4 - Sleep (Gym)",
	}
	if fmt.Sprint(rec.calls) != fmt.Sprint(want) {
		t.Fatalf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestAlert(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	r := &Reporter{PushoverToken: "tok", PushoverUser: "user", PushoverEndpoint: srv.URL + "/pushover",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := r.Alert(context.Background(), "PlanningBee passcode", "x"); err != nil {
		t.Fatal(err)
	}
	if err := (&Reporter{}).Alert(context.Background(), "t", "m"); err != nil {
		t.Fatal(err) // disabled: sends nothing
	}
	if fmt.Sprint(rec.calls) != "[/pushover PlanningBee passcode]" {
		t.Fatalf("calls = %q", rec.calls)
	}
}
