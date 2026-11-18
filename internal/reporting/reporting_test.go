package reporting

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

// recorder is a Transport that keeps events in memory instead of sending them.
type recorder struct {
	mu     sync.Mutex
	events []*sentry.Event
}

func (r *recorder) Configure(sentry.ClientOptions)        {}
func (r *recorder) Flush(time.Duration) bool              { return true }
func (r *recorder) FlushWithContext(context.Context) bool { return true }
func (r *recorder) Close()                                {}
func (r *recorder) SendEvent(e *sentry.Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recorder) all() []*sentry.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*sentry.Event(nil), r.events...)
}

func initRecorder(t *testing.T) *recorder {
	t.Helper()
	rec := &recorder{}
	flush, err := Init(Options{DSN: "https://key@o0.ingest.sentry.io/1", Environment: "test", Release: "footfall@test", Transport: rec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		flush()
		sentry.CurrentHub().BindClient(nil)
	})
	return rec
}

func TestInitWithoutDSNIsOff(t *testing.T) {
	t.Setenv("SENTRY_DSN", "https://key@o0.ingest.sentry.io/1")
	flush, err := Init(Options{})
	if err != nil {
		t.Fatal(err)
	}
	flush()
	if sentry.CurrentHub().Client().IsEnabled() {
		t.Fatal("Init without a DSN bound a client from $SENTRY_DSN")
	}
	CaptureError(errors.New("ignored"), nil)
	CapturePanic("ignored", nil)
	CheckIn("hourly", time.Hour, time.Second, nil)
}

// TestEventsCarryNoClientData puts every kind of client data on the scope, as an
// integration would, and checks none of it reaches the transport.
func TestEventsCarryNoClientData(t *testing.T) {
	rec := initRecorder(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/events?install=abc", strings.NewReader(`{"secret":"body"}`))
	req.RemoteAddr = "203.0.113.7:4444"
	req.Header.Set("User-Agent", "Recurred/1.0")
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	req.Header.Set("Authorization", "Bearer token")
	sentry.ConfigureScope(func(s *sentry.Scope) {
		s.SetRequest(req)
		s.SetUser(sentry.User{ID: "install-1", IPAddress: "203.0.113.7"})
		s.AddBreadcrumb(&sentry.Breadcrumb{Message: "install-1 sent a batch"}, 10)
		s.SetContext("install", sentry.Context{"id": "install-1"})
	})
	t.Cleanup(func() { sentry.ConfigureScope(func(s *sentry.Scope) { s.Clear() }) })

	CaptureError(errors.New("store failed"), map[string]string{"route": "/v1/events"})
	CapturePanic("boom", map[string]string{"route": "/v1/events"})

	events := rec.all()
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	for _, e := range events {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"203.0.113.7", "198.51.100.9", "Recurred/1.0", "Bearer token", "install-1", "secret", "install=abc"} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("event leaks %q: %s", leak, raw)
			}
		}
		if e.Tags["route"] != "/v1/events" {
			t.Errorf("route tag = %q", e.Tags["route"])
		}
		if e.Release != "footfall@test" || e.Environment != "test" {
			t.Errorf("release/environment = %q/%q", e.Release, e.Environment)
		}
	}
	if got := events[0].Exception; len(got) == 0 || got[len(got)-1].Value != "store failed" {
		t.Errorf("error event exception = %+v", got)
	}
}

func TestCheckIn(t *testing.T) {
	rec := initRecorder(t)
	CheckIn("daily.batch_cleanup", 24*time.Hour, 3*time.Second, errors.New("failed"))

	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	if e.CheckIn == nil || e.CheckIn.MonitorSlug != "footfall-daily-batch-cleanup" || e.CheckIn.Status != sentry.CheckInStatusError {
		t.Fatalf("check-in = %+v", e.CheckIn)
	}
	if e.MonitorConfig == nil || e.MonitorConfig.CheckInMargin == 0 {
		t.Fatalf("monitor config = %+v", e.MonitorConfig)
	}
}
