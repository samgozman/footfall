package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/store"
	"github.com/samgozman/footfall/internal/store/storetest"
)

func newApp(t *testing.T, s *store.Store, id string) {
	t.Helper()
	err := s.CreateApp(context.Background(), store.App{
		ID: id, Name: id, TeamID: "ABCDE12345",
		BundleIDs: []string{"com.example.app", "com.example.app.debug"}, AttestEnvs: []string{"production"},
		AllowUnattested: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	if err := s.Migrate(ctx, time.Now()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var n int
	if err := s.Pool().QueryRow(ctx, "select count(*) from geo_countries").Scan(&n); err != nil || n < 240 {
		t.Fatalf("geo_countries = %d (%v)", n, err)
	}
}

func TestViewsRun(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	views := []string{
		"v_sessions", "v_flows", "v_dau", "v_wau", "v_mau", "v_new_installs", "v_retention_weekly",
		"v_install_home", "v_user_home", "v_home_country_counts", "v_install_area", "v_consent_rate",
		"v_consent_by_source",
		"v_country_breakdown_safe", "v_events_by_area",
	}
	for _, v := range views {
		rows, err := s.Pool().Query(ctx, "select * from "+v)
		if err == nil {
			rows.Close()
			err = rows.Err()
		}
		if err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestReaderRole(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	for range 2 {
		if err := s.EnsureReaderRole(ctx, "s3cret'pw"); err != nil {
			t.Fatal(err)
		}
	}
	var canKeys, canHash, canViews bool
	err := s.Pool().QueryRow(ctx, `select has_table_privilege('footfall_reader', 'attest_keys', 'select'),
		has_column_privilege('footfall_reader', 'installs', 'client_install_hash', 'select'),
		has_table_privilege('footfall_reader', 'v_dau', 'select')`).Scan(&canKeys, &canHash, &canViews)
	if err != nil {
		t.Fatal(err)
	}
	if canKeys || canHash || !canViews {
		t.Errorf("reader privileges: attest_keys=%v client_install_hash=%v v_dau=%v", canKeys, canHash, canViews)
	}
}

func TestApps(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	if err := s.CreateApp(ctx, store.App{ID: "recurred", BundleIDs: []string{"x"}}); !errors.Is(err, store.ErrExists) {
		t.Errorf("duplicate app: %v", err)
	}
	off, minV := false, "2.0"
	if err := s.UpdateApp(ctx, "recurred", store.AppSettings{Enabled: &off, MinAppVersion: &minV}); err != nil {
		t.Fatal(err)
	}
	a, err := s.GetApp(ctx, "recurred")
	if err != nil {
		t.Fatal(err)
	}
	if a.Enabled || a.MinAppVersion != "2.0" || !a.AllowUnattested {
		t.Errorf("updated app: %+v", a)
	}
	if got := a.RPIDs(); len(got) != 2 || got[1] != "ABCDE12345.com.example.app.debug" {
		t.Errorf("RPIDs = %v", got)
	}
	set := store.AppSettings{BundleIDs: []string{"com.example.app", "com.example.app.beta"}, AttestEnvs: []string{"development"}}
	if err := s.UpdateApp(ctx, "recurred", set); err != nil {
		t.Fatal(err)
	}
	if a, err = s.GetApp(ctx, "recurred"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.BundleIDs, set.BundleIDs) || !slices.Equal(a.AttestEnvs, set.AttestEnvs) || a.Enabled {
		t.Errorf("replaced lists: %+v", a)
	}
	if err := s.UpdateApp(ctx, "ghost", store.AppSettings{Enabled: &off}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("update unknown app: %v", err)
	}
	if _, err := s.GetApp(ctx, "ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("get unknown app: %v", err)
	}
	apps, err := s.ListApps(ctx)
	if err != nil || len(apps) != 1 {
		t.Errorf("list: %v %v", apps, err)
	}
}

func TestChallenges(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now()
	if err := s.CreateChallenge(ctx, "recurred", []byte("c1"), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateChallenge(ctx, "recurred", []byte("c2"), now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeChallenge(ctx, "other", []byte("c1"), now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("challenge for another app: %v", err)
	}
	if err := s.ConsumeChallenge(ctx, "recurred", []byte("c1"), now); err != nil {
		t.Errorf("valid challenge: %v", err)
	}
	if err := s.ConsumeChallenge(ctx, "recurred", []byte("c1"), now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("reused challenge: %v", err)
	}
	if err := s.CreateChallenge(ctx, "recurred", []byte("c3"), now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteExpiredChallenges(ctx, now); err != nil || n != 2 {
		t.Errorf("expired challenges deleted = %d (%v)", n, err)
	}
}

func TestPartitions(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	old := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	if err := s.EnsurePartitions(ctx, old, 1); err != nil {
		t.Fatal(err)
	}
	dropped, err := s.DropPartitionsBefore(ctx, time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || len(dropped) != 1 || dropped[0] != "events_2020_01" {
		t.Errorf("dropped = %v (%v)", dropped, err)
	}
}

func TestBatchesAndRollups(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now().UTC()
	in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte("h1"), Now: now}, true)
	if err != nil {
		t.Fatal(err)
	}
	b := store.Batch{
		AppID: "recurred", BatchID: "b1", InstallID: in.ID, ReceivedAt: now, AppVersion: "1.0", Platform: "ios",
		Events: []store.EventRow{{EventID: "e1", Name: "app.open", TS: now}, {EventID: "e2", Name: "app.open", TS: now}},
	}
	for i, want := range []bool{false, true} {
		dup, err := s.WriteBatch(ctx, b)
		if err != nil || dup != want {
			t.Fatalf("write %d: duplicate=%v err=%v", i, dup, err)
		}
	}
	if err := s.RefreshRollups(ctx, now.AddDate(0, 0, -3), now, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshRollups(ctx, now.AddDate(0, 0, -3), now, now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("rollups must be re-runnable: %v", err)
	}
	var installs, events int
	err = s.Pool().QueryRow(ctx, `select (select installs from daily_active where app_id = 'recurred' and platform = 'ios'),
		(select events from daily_event_counts where name = 'app.open')`).Scan(&installs, &events)
	if err != nil || installs != 1 || events != 2 {
		t.Errorf("rollups: installs=%d events=%d err=%v", installs, events, err)
	}
	if n, err := s.DeleteOldBatches(ctx, now.Add(time.Second)); err != nil || n != 1 {
		t.Errorf("old batches deleted = %d (%v)", n, err)
	}
}

func TestRunExclusive(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	now := time.Now()
	calls := 0
	job := func(context.Context) error { calls++; return nil }
	for i, at := range []time.Time{now, now.Add(30 * time.Minute), now.Add(61 * time.Minute)} {
		if _, err := s.RunExclusive(ctx, "hourly", time.Hour, at, job); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if calls != 2 {
		t.Errorf("job ran %d times, want 2", calls)
	}
	failing := func(context.Context) error { return errors.New("boom") }
	if ran, err := s.RunExclusive(ctx, "daily", time.Hour, now, failing); !ran || err == nil {
		t.Errorf("failing job: ran=%v err=%v", ran, err)
	}
	if ran, _ := s.RunExclusive(ctx, "daily", time.Hour, now, job); !ran {
		t.Error("a failed job must be retried on the next tick")
	}
}

func TestSessionAndFlowViews(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now().UTC().Truncate(time.Second)
	in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte("h"), Now: now}, true)
	if err != nil {
		t.Fatal(err)
	}
	at := func(sec int) time.Time { return now.Add(time.Duration(sec) * time.Second) }
	events := []store.EventRow{
		{EventID: "1", Name: "session.start", TS: at(0), SessionID: "s1", Seq: 1, Props: map[string]any{"entry": "widget"}},
		{EventID: "2", Name: "screen.view", TS: at(5), SessionID: "s1", Seq: 2, Screen: "home"},
		{EventID: "3", Name: "subscription.create.started", TS: at(10), SessionID: "s1", Seq: 3, Screen: "subscription.form", FlowID: "f1"},
		{EventID: "4", Name: "subscription.create.completed", TS: at(40), SessionID: "s1", Seq: 4, Screen: "subscription.form", FlowID: "f1"},
		{EventID: "5", Name: "price_history.add.started", TS: at(50), SessionID: "s1", Seq: 5, Screen: "detail", FlowID: "f2", ParentFlowID: "f1"},
		{EventID: "6", Name: "session.end", TS: at(60), SessionID: "s1", Seq: 6},
		// f2 outlives an app switch: it finishes in the next session and is still one flow.
		{EventID: "7", Name: "session.start", TS: at(70), SessionID: "s2", Seq: 1, Props: map[string]any{"entry": "resume"}},
		{EventID: "8", Name: "price_history.add.completed", TS: at(80), SessionID: "s2", Seq: 2, Screen: "detail", FlowID: "f2", ParentFlowID: "f1"},
	}
	_, err = s.WriteBatch(ctx, store.Batch{AppID: "recurred", BatchID: "b", InstallID: in.ID, ReceivedAt: now, Events: events})
	if err != nil {
		t.Fatal(err)
	}

	var entry, exit string
	var n int
	var dur time.Duration
	err = s.Pool().QueryRow(ctx, "select entry_point, exit_screen, events, duration from v_sessions where session_id = 's1'").
		Scan(&entry, &exit, &n, &dur)
	if err != nil || entry != "widget" || exit != "detail" || n != 6 || dur != time.Minute {
		t.Errorf("v_sessions: entry=%q exit=%q events=%d duration=%v err=%v", entry, exit, n, dur, err)
	}
	rows, err := s.Pool().Query(ctx, "select flow, status, coalesce(parent_flow_id, ''), session_id from v_flows order by flow_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var flow, status, parent, session string
		if err := rows.Scan(&flow, &status, &parent, &session); err != nil {
			t.Fatal(err)
		}
		got = append(got, flow+"/"+status+"/"+parent+"/"+session)
	}
	want := []string{"subscription.create/completed//s1", "price_history.add/completed/f1/s1"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("v_flows = %v, want %v", got, want)
	}
}

func TestWriteBatchRefusesWithdrawnInstalls(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now().UTC()
	in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte("h"), Now: now}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw(ctx, in, store.Withdrawal{}, now); err != nil {
		t.Fatal(err)
	}
	b := store.Batch{
		AppID: "recurred", BatchID: "b1", InstallID: in.ID, ReceivedAt: now,
		Events: []store.EventRow{{EventID: "e1", Name: "app.open", TS: now}},
	}
	if _, err := s.WriteBatch(ctx, b); !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("withdrawn install: %v", err)
	}
	b.InstallID = "01JUNKNOWN0000000000000000"
	if _, err := s.WriteBatch(ctx, b); !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("vanished install: %v", err)
	}
	var n int
	if err := s.Pool().QueryRow(ctx, "select count(*) from events").Scan(&n); err != nil || n != 0 {
		t.Fatalf("events written: %d %v", n, err)
	}
}

func TestRollupsCountLateEvents(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now().UTC()
	in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte("h"), Now: now}, true)
	if err != nil {
		t.Fatal(err)
	}
	tenDaysAgo := now.AddDate(0, 0, -10)
	_, err = s.WriteBatch(ctx, store.Batch{
		AppID: "recurred", BatchID: "late", InstallID: in.ID, ReceivedAt: now,
		Events: []store.EventRow{{EventID: "e1", Name: "app.open", TS: tenDaysAgo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshRollups(ctx, now.AddDate(0, 0, -3), now, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	err = s.Pool().QueryRow(ctx, "select coalesce(sum(events), 0) from daily_event_counts where day = $1::date",
		tenDaysAgo.Format(time.DateOnly)).Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("late event not rolled up: %d %v", n, err)
	}
}

// A late event re-opens an old day after some of its events were anonymized (or
// their partition dropped); the rollup must not shrink below what it counted before.
func TestRollupsSurviveAnonymizationOfLateDays(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	newApp(t, s, "recurred")
	now := time.Now().UTC()
	day := now.AddDate(0, 0, -10)
	if err := s.EnsurePartitions(ctx, day, 1); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, h := range []string{"a", "b"} {
		in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte(h), Now: day}, true)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, in.ID)
		_, err = s.WriteBatch(ctx, store.Batch{
			AppID: "recurred", BatchID: "b-" + h, InstallID: in.ID, ReceivedAt: day, AppVersion: "1.0", Platform: "ios",
			Events: []store.EventRow{{EventID: "e-" + h, Name: "app.open", TS: day}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RefreshRollups(ctx, day, day, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool().Exec(ctx, "update events set install_id = null where install_id = $1", ids[0]); err != nil {
		t.Fatal(err)
	}
	_, err := s.WriteBatch(ctx, store.Batch{
		AppID: "recurred", BatchID: "late", InstallID: ids[1], ReceivedAt: now, AppVersion: "1.0", Platform: "ios",
		Events: []store.EventRow{{EventID: "e-late", Name: "app.open", TS: day}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshRollups(ctx, now.AddDate(0, 0, -3), now, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var installs, events int
	err = s.Pool().QueryRow(ctx, `select (select installs from daily_active where day = $1::date and platform = 'ios'),
		(select events from daily_event_counts where day = $1::date and name = 'app.open')`,
		day.Format(time.DateOnly)).Scan(&installs, &events)
	if err != nil || installs != 2 || events != 3 {
		t.Fatalf("late day rollup: installs=%d events=%d err=%v, want 2 and 3", installs, events, err)
	}
}
