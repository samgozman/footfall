package ingest_test

import (
	"strings"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/ingest"
	"github.com/samgozman/footfall/internal/store"
)

var now = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

func ev(mut func(*ingest.Event)) ingest.Event {
	e := ingest.Event{
		ID: "01JABC", Name: "subscription.create.completed", TS: now, SessionID: "s-1", Seq: 3,
		Screen: "subscription.form", Props: map[string]any{"source": "template", "count": 3.0, "ok": true},
	}
	if mut != nil {
		mut(&e)
	}
	return e
}

func TestPrepareRejectsSingleEvents(t *testing.T) {
	cases := map[string]ingest.Event{
		"invalid_id":         ev(func(e *ingest.Event) { e.ID = "has space" }),
		"invalid_name":       ev(func(e *ingest.Event) { e.Name = "NoDots" }),
		"invalid_ts":         ev(func(e *ingest.Event) { e.TS = time.Time{} }),
		"invalid_seq":        ev(func(e *ingest.Event) { e.Seq = -1 }),
		"invalid_screen":     ev(func(e *ingest.Event) { e.Screen = "Home Screen" }),
		"invalid_link_id":    ev(func(e *ingest.Event) { e.FlowID = "a/b" }),
		"invalid_prop_key":   ev(func(e *ingest.Event) { e.Props = map[string]any{"Bad": 1.0} }),
		"prop_too_long":      ev(func(e *ingest.Event) { e.Props = map[string]any{"k": strings.Repeat("a", 65)} }),
		"prop_not_enum":      ev(func(e *ingest.Event) { e.Props = map[string]any{"k": "free text here"} }),
		"invalid_prop_value": ev(func(e *ingest.Event) { e.Props = map[string]any{"k": map[string]any{}} }),
		"prop_list_too_long": ev(func(e *ingest.Event) { e.Props = map[string]any{"k": make([]any, 17)} }),
	}
	many := map[string]any{}
	for i := range 33 {
		many["k"+strings.Repeat("x", i)] = true
	}
	cases["too_many_props"] = ev(func(e *ingest.Event) { e.Props = many })

	for want, e := range cases {
		t.Run(want, func(t *testing.T) {
			p := ingest.Prepare([]ingest.Event{e, ev(func(e *ingest.Event) { e.ID = "good" })}, nil, now)
			if len(p.Rejected) != 1 || p.Rejected[0].Reason != want {
				t.Fatalf("rejected = %+v, want one %s", p.Rejected, want)
			}
			if len(p.Rows) != 1 || p.Rows[0].EventID != "good" {
				t.Fatalf("the valid event was not kept: %+v", p.Rows)
			}
		})
	}
}

func TestPrepareAcceptsValidShapes(t *testing.T) {
	e := ev(func(e *ingest.Event) {
		e.Props = map[string]any{"currencies": []any{"USD", "EUR"}, "tz": "Europe/Berlin", "v": "1.2.3-beta+4", "n": 1.5}
		e.Screen, e.ParentScreen = "home", "a.b.c.d.e"
	})
	p := ingest.Prepare([]ingest.Event{e}, nil, now)
	if len(p.Rejected) != 0 || len(p.Rows) != 1 {
		t.Fatalf("valid event rejected: %+v", p.Rejected)
	}
}

func TestPrepareDuplicatesAndStrictMode(t *testing.T) {
	p := ingest.Prepare([]ingest.Event{ev(nil), ev(nil)}, nil, now)
	if len(p.Rows) != 1 || len(p.Rejected) != 1 || p.Rejected[0].Reason != "duplicate_id" {
		t.Fatalf("duplicate handling: %+v", p)
	}
	p = ingest.Prepare([]ingest.Event{ev(nil)}, map[string]bool{"other.event": true}, now)
	if len(p.Rejected) != 1 || p.Rejected[0].Reason != "unknown_event" {
		t.Fatalf("strict mode: %+v", p.Rejected)
	}
}

func TestPrepareMarksSuspectTimestamps(t *testing.T) {
	events := []ingest.Event{
		ev(func(e *ingest.Event) { e.ID = "future"; e.TS = now.Add(25 * time.Hour) }),
		ev(func(e *ingest.Event) { e.ID = "old"; e.TS = now.AddDate(0, 0, -31) }),
		ev(func(e *ingest.Event) { e.ID = "fine"; e.TS = now.Add(-time.Hour) }),
	}
	p := ingest.Prepare(events, nil, now)
	got := map[string]bool{}
	for _, r := range p.Rows {
		got[r.EventID] = r.TSSuspect
	}
	if !got["future"] || !got["old"] || got["fine"] {
		t.Fatalf("ts_suspect = %v", got)
	}
}

func TestPrepareSnapshotAndLocation(t *testing.T) {
	events := []ingest.Event{
		{ID: "a", Name: ingest.SnapshotEvent, TS: now, Props: map[string]any{"subscriptions": "6_10"}},
		{ID: "b", Name: ingest.LocationEvent, TS: now, Props: map[string]any{
			"storefront": "ISR", "region": "il", "time_zone": "Asia/Jerusalem", "app_language": "en",
			"base_currency": "ils", "currencies": []any{"ILS", "usd"},
		}},
	}
	p := ingest.Prepare(events, nil, now)
	if p.Profile["subscriptions"] != "6_10" {
		t.Errorf("profile = %v", p.Profile)
	}
	want := store.Location{Storefront: "IL", Region: "IL", TZCountry: "IL", AppLanguage: "en", BaseCurrency: "ILS"}
	if p.Location == nil || *p.Location != want {
		t.Errorf("location = %+v, want %+v", p.Location, want)
	}
	if p.Rows[1].Props["storefront"] != "IL" {
		t.Errorf("stored storefront not normalized: %v", p.Rows[1].Props)
	}
	// Only the zone's country survives ingest; the raw zone and the currency list single out an install.
	for _, k := range []string{"time_zone", "currencies"} {
		if _, ok := p.Rows[1].Props[k]; ok {
			t.Errorf("stored location props keep %q: %v", k, p.Rows[1].Props)
		}
	}
}

func TestVersions(t *testing.T) {
	less := [][2]string{{"1.9", "1.10"}, {"1.8.0", "1.8.1"}, {"1.8", "1.8.1"}, {"2", "10"}, {"1.0-beta", "1.0-rc"}}
	for _, c := range less {
		if !ingest.VersionLess(c[0], c[1]) || ingest.VersionLess(c[1], c[0]) {
			t.Errorf("expected %s < %s", c[0], c[1])
		}
	}
	if ingest.VersionLess("1.8", "1.8.0") || ingest.VersionLess("1.8.0", "1.8") {
		t.Error("1.8 and 1.8.0 must be equal")
	}
	app := store.App{Enabled: true, MinAppVersion: "1.8.0"}
	if ingest.Enabled(app, "1.7.9") || !ingest.Enabled(app, "1.8.0") || !ingest.Enabled(app, "1.10") {
		t.Error("min_app_version gate")
	}
	app.Enabled = false
	if ingest.Enabled(app, "9.9") {
		t.Error("disabled app must stay disabled")
	}
}
