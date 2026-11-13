package anonymize_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/samgozman/footfall/internal/anonymize"
	"github.com/samgozman/footfall/internal/auth"
	"github.com/samgozman/footfall/internal/ingest"
	"github.com/samgozman/footfall/internal/store"
	"github.com/samgozman/footfall/internal/store/storetest"
)

type seed struct {
	t   *testing.T
	s   *store.Store
	now time.Time
}

// install creates an unattested install with a location event and an ordinary event.
func (sd seed) install(name, userID, tz, storefront, lang, currency string, receivedAt time.Time) string {
	sd.t.Helper()
	ctx := context.Background()
	in, err := sd.s.UnattestedInstall(ctx, store.NewInstall{
		AppID: "recurred", ClientInstallHash: auth.ClientInstallHash("recurred", name), UserID: userID,
		AppVersion: "1.0", Platform: "ios", Now: receivedAt,
	}, true)
	if err != nil {
		sd.t.Fatal(err)
	}
	prep := ingest.Prepare([]ingest.Event{
		{ID: name + "-loc", Name: ingest.LocationEvent, TS: receivedAt, SessionID: "s-" + name, Props: map[string]any{
			"storefront": storefront, "region": storefront, "time_zone": tz, "device_language": lang,
			"app_language": lang, "base_currency": currency, "locale_currency": currency, "currencies": []any{currency},
		}},
		{ID: name + "-open", Name: "app.open", TS: receivedAt, SessionID: "s-" + name, Seq: 1},
		{ID: name + "-snap", Name: ingest.SnapshotEvent, TS: receivedAt, Props: map[string]any{"plan": "pro"}},
	}, nil, receivedAt)
	_, err = sd.s.WriteBatch(ctx, store.Batch{
		AppID: "recurred", BatchID: name + receivedAt.String(), InstallID: in.ID, UserID: userID, ReceivedAt: receivedAt,
		AppVersion: "1.0", Platform: "ios", Events: prep.Rows, Profile: prep.Profile, Location: prep.Location,
	})
	if err != nil {
		sd.t.Fatal(err)
	}
	return in.ID
}

func setup(t *testing.T) seed {
	t.Helper()
	s := storetest.New(t)
	err := s.CreateApp(context.Background(), store.App{
		ID: "recurred", Name: "Recurred", TeamID: "ABCDE12345",
		BundleIDs: []string{"com.example.app"}, AllowUnattested: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sd := seed{t: t, s: s, now: time.Now().UTC()}
	for i := range 20 {
		sd.install(fmt.Sprintf("de-%d", i), "", "Europe/Berlin", "DEU", "de", "EUR", sd.now)
	}
	return sd
}

// leftovers lists tables where any row's text form still contains needle.
func leftovers(t *testing.T, s *store.Store, needle string) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := s.Pool().Query(ctx, `select c.relname from pg_class c join pg_namespace n on n.oid = c.relnamespace
		where n.nspname = 'public' and c.relkind = 'r' and c.relname not in ('geo_countries', 'schema_migrations')`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, tbl := range tables {
		var n int
		q := fmt.Sprintf("select count(*) from %s x where x::text like '%%' || $1 || '%%'", pgx.Identifier{tbl}.Sanitize())
		if err := s.Pool().QueryRow(ctx, q, needle).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			hits = append(hits, tbl)
		}
	}
	return hits
}

func TestInstallLeavesNothingBehind(t *testing.T) {
	sd := setup(t)
	ctx := context.Background()
	rare := sd.install("is-1", "user-iceland-42", "Atlantic/Reykjavik", "ISL", "is-IS", "ISK", sd.now)
	common := sd.install("de-x", "user-berlin-7", "Europe/Berlin", "DEU", "de", "EUR", sd.now)
	if err := sd.s.Withdraw(ctx, store.Install{ID: rare, AppID: "recurred"}, store.Withdrawal{}, sd.now); err != nil {
		t.Fatal(err)
	}

	a := anonymize.Anonymizer{Pool: sd.s.Pool()}
	if err := a.Install(ctx, rare); err != nil {
		t.Fatal(err)
	}
	if err := a.Install(ctx, common); err != nil {
		t.Fatal(err)
	}
	if err := a.Install(ctx, rare); err != nil {
		t.Fatalf("second run must be a no-op: %v", err)
	}

	for _, needle := range []string{rare, "user-iceland-42", "Atlantic/Reykjavik", "is-IS", "ISK", common, "user-berlin-7"} {
		if hits := leftovers(t, sd.s, needle); len(hits) > 0 {
			t.Errorf("%q still present in %s", needle, strings.Join(hits, ", "))
		}
	}

	var area, storefront string
	err := sd.s.Pool().QueryRow(ctx, `select home_area, props ->> 'storefront' from events
		where event_id = 'is-1-loc'`).Scan(&area, &storefront)
	if err != nil {
		t.Fatal(err)
	}
	if area != "europe_other" || storefront != "europe_other" {
		t.Errorf("rare country: home_area=%q storefront=%q, want europe_other", area, storefront)
	}
	err = sd.s.Pool().QueryRow(ctx, `select home_area, props ->> 'storefront' from events
		where event_id = 'de-x-loc'`).Scan(&area, &storefront)
	if err != nil {
		t.Fatal(err)
	}
	if area != "DE" || storefront != "DE" {
		t.Errorf("common country: home_area=%q storefront=%q, want DE", area, storefront)
	}

	var sessions int
	err = sd.s.Pool().QueryRow(ctx, "select count(*) from events where session_id = 's-is-1' and install_id is null").Scan(&sessions)
	if err != nil || sessions != 2 {
		t.Errorf("in-session links must survive anonymization: %d %v", sessions, err)
	}
}

func TestInstallBeforeKeepsRecentData(t *testing.T) {
	sd := setup(t)
	ctx := context.Background()
	old := sd.now.AddDate(-4, 0, 0)
	if err := sd.s.EnsurePartitions(ctx, old, 0); err != nil {
		t.Fatal(err)
	}
	id := sd.install("long-1", "user-long", "Europe/Berlin", "DEU", "de", "EUR", old)
	sd.install("long-1", "user-long", "Europe/Berlin", "DEU", "de", "EUR", sd.now)

	cutoff := sd.now.AddDate(-3, 0, 0)
	if err := (anonymize.Anonymizer{Pool: sd.s.Pool()}).InstallBefore(ctx, id, cutoff); err != nil {
		t.Fatal(err)
	}
	var oldLinked, newLinked, installs, obs int
	q := `select
		(select count(*) from events where install_id = $1 and received_at < $2),
		(select count(*) from events where install_id = $1 and received_at >= $2),
		(select count(*) from installs where id = $1),
		(select count(*) from location_observations where install_id = $1)`
	if err := sd.s.Pool().QueryRow(ctx, q, id, cutoff).Scan(&oldLinked, &newLinked, &installs, &obs); err != nil {
		t.Fatal(err)
	}
	if oldLinked != 0 || newLinked != 3 || installs != 1 || obs != 1 {
		t.Errorf("old linked=%d new linked=%d installs=%d observations=%d", oldLinked, newLinked, installs, obs)
	}
}

func TestInstallCleansEventsOfAVanishedInstall(t *testing.T) {
	sd := setup(t)
	ctx := context.Background()
	id := sd.install("ghost", "user-ghost", "Europe/Berlin", "DEU", "de", "EUR", sd.now)
	for _, q := range []string{
		"delete from location_observations where install_id = $1",
		"delete from install_profile where install_id = $1", "delete from ingest_batches where install_id = $1",
		"delete from installs where id = $1",
	} {
		if _, err := sd.s.Pool().Exec(ctx, q, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := (anonymize.Anonymizer{Pool: sd.s.Pool()}).Install(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{id, "user-ghost"} {
		if hits := leftovers(t, sd.s, needle); len(hits) > 0 {
			t.Errorf("%q still present in %s", needle, strings.Join(hits, ", "))
		}
	}
}
