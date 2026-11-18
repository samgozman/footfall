// Package jobs runs maintenance in-process: partitions, rollups, anonymization and cleanup.
// Each job runs under a Postgres advisory lock, so extra replicas never double-run it.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/samgozman/footfall/internal/anonymize"
	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/reporting"
	"github.com/samgozman/footfall/internal/store"
)

const (
	withdrawalDelay = 4 * 24 * time.Hour
	batchRetention  = 14 * 24 * time.Hour
	rollupDays      = 3
	rollupLookback  = 48 * time.Hour
)

var errPanicked = errors.New("job panicked")

// Scheduler owns the maintenance loop.
type Scheduler struct {
	Store                 *store.Store
	Anonymizer            anonymize.Anonymizer
	Metrics               *metrics.Metrics
	Logger                *slog.Logger
	Now                   func() time.Time
	IdentityRetentionDays int
	RawRetentionDays      int
}

// Run checks every tick whether a job is due until ctx is done.
func (s *Scheduler) Run(ctx context.Context, tick time.Duration) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		s.RunDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type step struct {
	name string
	fn   func(context.Context, time.Time) error
}

// dailySteps run in this order; rollups go before anonymization so the
// day's counts include installs that are about to be anonymized.
func (s *Scheduler) dailySteps() []step {
	return []step{
		{"partitions", func(ctx context.Context, now time.Time) error { return s.Store.EnsurePartitions(ctx, now, 2) }},
		{"rollups", func(ctx context.Context, now time.Time) error {
			return s.Store.RefreshRollups(ctx, now.AddDate(0, 0, -rollupDays), now, now.Add(-rollupLookback))
		}},
		{"withdrawals", s.withdrawals},
		{"identity_retention", s.identityRetention},
		{"batch_cleanup", func(ctx context.Context, now time.Time) error {
			_, err := s.Store.DeleteOldBatches(ctx, now.Add(-batchRetention))
			return err
		}},
		{"raw_retention", s.rawRetention},
	}
}

// RunDue runs every job that is due. Each daily step is scheduled on its own,
// so a failing step is retried without re-running the ones that succeeded,
// and steps after a failure wait for it.
func (s *Scheduler) RunDue(ctx context.Context) {
	s.run(ctx, "hourly", time.Hour, func(ctx context.Context, _ time.Time) error { return s.Hourly(ctx) })
	for _, st := range s.dailySteps() {
		if !s.run(ctx, "daily."+st.name, 24*time.Hour, st.fn) {
			return
		}
	}
}

func (s *Scheduler) run(ctx context.Context, name string, every time.Duration, fn func(context.Context, time.Time) error) bool {
	now := s.Now()
	start := time.Now()
	ran, err := s.Store.RunExclusive(ctx, name, every, now, func(ctx context.Context) (err error) {
		// A panicking job fails like any other instead of taking the server down.
		defer func() {
			if v := recover(); v != nil {
				reporting.CapturePanic(v, map[string]string{"job": name})
				err = fmt.Errorf("%w: %v", errPanicked, v)
			}
		}()
		return fn(ctx, now)
	})
	if ran || err != nil {
		reporting.CheckIn(name, every, time.Since(start), err)
	}
	switch {
	case err != nil:
		s.Metrics.JobRuns.WithLabelValues(name, "error").Inc()
		s.Logger.ErrorContext(ctx, "job failed", slog.String("job", name), slog.Any("error", err))
		if !errors.Is(err, errPanicked) {
			reporting.CaptureError(err, map[string]string{"job": name})
		}
		return false
	case ran:
		s.Metrics.JobRuns.WithLabelValues(name, "ok").Inc()
		s.Logger.InfoContext(ctx, "job done", slog.String("job", name))
	}
	return true
}

// Hourly removes expired attestation challenges.
func (s *Scheduler) Hourly(ctx context.Context) error {
	_, err := s.Store.DeleteExpiredChallenges(ctx, s.Now())
	return err
}

// Daily runs every daily step now, in order, ignoring the schedule.
func (s *Scheduler) Daily(ctx context.Context) error {
	now := s.Now()
	for _, st := range s.dailySteps() {
		if err := st.fn(ctx, now); err != nil {
			return fmt.Errorf("%s: %w", st.name, err)
		}
	}
	return nil
}

func (s *Scheduler) withdrawals(ctx context.Context, now time.Time) error {
	ids, err := s.Store.PendingWithdrawals(ctx, now.Add(-withdrawalDelay))
	if err != nil {
		return err
	}
	return s.each(ctx, ids, s.Anonymizer.Install)
}

func (s *Scheduler) identityRetention(ctx context.Context, now time.Time) error {
	cutoff := now.AddDate(0, 0, -s.IdentityRetentionDays)
	stale, err := s.Store.StaleInstalls(ctx, cutoff)
	if err != nil {
		return err
	}
	if err := s.each(ctx, stale, s.Anonymizer.Install); err != nil {
		return err
	}
	active, err := s.Store.InstallsWithEventsBefore(ctx, cutoff)
	if err != nil {
		return err
	}
	return s.each(ctx, active, func(ctx context.Context, id string) error {
		return s.Anonymizer.InstallBefore(ctx, id, cutoff)
	})
}

func (s *Scheduler) rawRetention(ctx context.Context, now time.Time) error {
	if s.RawRetentionDays <= 0 {
		return nil
	}
	dropped, err := s.Store.DropPartitionsBefore(ctx, now.AddDate(0, 0, -s.RawRetentionDays))
	if len(dropped) > 0 {
		s.Logger.InfoContext(ctx, "dropped event partitions", slog.Any("partitions", dropped))
	}
	return err
}

// each keeps going past a failing install; failures are counted and retried on the next run
// rather than failing the whole step (which would block the steps after it).
func (s *Scheduler) each(ctx context.Context, ids []string, fn func(context.Context, string) error) error {
	failed := 0
	var last error
	for _, id := range ids {
		if err := fn(ctx, id); err != nil {
			failed++
			last = err
		}
	}
	if failed > 0 {
		s.Metrics.JobRuns.WithLabelValues("anonymize_install", "error").Add(float64(failed))
		s.Logger.ErrorContext(ctx, "anonymization failed for some installs",
			slog.Int("failed", failed), slog.Int("total", len(ids)), slog.Any("last_error", last))
		reporting.CaptureError(fmt.Errorf("anonymize %d of %d installs: %w", failed, len(ids), last),
			map[string]string{"job": "anonymize_install"})
	}
	return ctx.Err()
}
