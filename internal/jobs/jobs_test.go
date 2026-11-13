package jobs_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/anonymize"
	"github.com/samgozman/footfall/internal/jobs"
	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/store"
	"github.com/samgozman/footfall/internal/store/storetest"
)

func TestDailyAnonymizesAfterTheRollupWindow(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	err := s.CreateApp(ctx, store.App{
		ID: "recurred", Name: "R", TeamID: "ABCDE12345", BundleIDs: []string{"b"},
		AllowUnattested: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC()
	in, err := s.UnattestedInstall(ctx, store.NewInstall{AppID: "recurred", ClientInstallHash: []byte("h"), Now: start}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.WriteBatch(ctx, store.Batch{
		AppID: "recurred", BatchID: "b1", InstallID: in.ID, ReceivedAt: start,
		Events: []store.EventRow{{EventID: "e1", Name: "app.open", TS: start}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw(ctx, in, store.Withdrawal{}, start); err != nil {
		t.Fatal(err)
	}

	now := start
	sched := &jobs.Scheduler{
		Store: s, Anonymizer: anonymize.Anonymizer{Pool: s.Pool()}, Metrics: metrics.New(),
		Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return now }, IdentityRetentionDays: 1095,
	}
	installs := func() int {
		var n int
		if err := s.Pool().QueryRow(ctx, "select count(*) from installs").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if err := sched.Daily(ctx); err != nil {
		t.Fatal(err)
	}
	if installs() != 1 {
		t.Fatal("withdrawn install anonymized before the rollup window passed")
	}
	var active int
	if err := s.Pool().QueryRow(ctx, "select coalesce(sum(installs), 0) from daily_active").Scan(&active); err != nil || active != 1 {
		t.Fatalf("rollup before anonymization: %d %v", active, err)
	}

	now = start.Add(5 * 24 * time.Hour)
	if err := sched.Daily(ctx); err != nil {
		t.Fatal(err)
	}
	if installs() != 0 {
		t.Fatal("withdrawn install still present after 5 days")
	}
	var linked int
	if err := s.Pool().QueryRow(ctx, "select count(*) from events where install_id is not null").Scan(&linked); err != nil || linked != 0 {
		t.Fatalf("events still linked: %d %v", linked, err)
	}

	sched.RunDue(ctx)
	sched.RunDue(ctx)
}
