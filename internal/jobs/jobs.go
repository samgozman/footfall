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
	"github.com/samgozman/footfall/internal/store"
)

const (
	withdrawalDelay = 4 * 24 * time.Hour
	batchRetention  = 14 * 24 * time.Hour
	rollupDays      = 3
)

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

// RunDue runs the hourly and daily jobs when they are due.
func (s *Scheduler) RunDue(ctx context.Context) {
	s.run(ctx, "hourly", time.Hour, s.Hourly)
	s.run(ctx, "daily", 24*time.Hour, s.Daily)
}

func (s *Scheduler) run(ctx context.Context, name string, every time.Duration, fn func(context.Context) error) {
	ran, err := s.Store.RunExclusive(ctx, name, every, s.Now(), fn)
	switch {
	case err != nil:
		s.Metrics.JobRuns.WithLabelValues(name, "error").Inc()
		s.Logger.ErrorContext(ctx, "job failed", slog.String("job", name), slog.Any("error", err))
	case ran:
		s.Metrics.JobRuns.WithLabelValues(name, "ok").Inc()
		s.Logger.InfoContext(ctx, "job done", slog.String("job", name))
	}
}

// Hourly removes expired attestation challenges.
func (s *Scheduler) Hourly(ctx context.Context) error {
	_, err := s.Store.DeleteExpiredChallenges(ctx, s.Now())
	return err
}

// Daily runs the nightly steps in order; rollups go before anonymization.
func (s *Scheduler) Daily(ctx context.Context) error {
	now := s.Now()
	steps := []struct {
		name string
		fn   func(context.Context, time.Time) error
	}{
		{"partitions", func(ctx context.Context, now time.Time) error { return s.Store.EnsurePartitions(ctx, now, 2) }},
		{"rollups", func(ctx context.Context, now time.Time) error {
			return s.Store.RefreshRollups(ctx, now.AddDate(0, 0, -rollupDays), now)
		}},
		{"withdrawals", s.withdrawals},
		{"identity_retention", s.identityRetention},
		{"batch_cleanup", func(ctx context.Context, now time.Time) error {
			_, err := s.Store.DeleteOldBatches(ctx, now.Add(-batchRetention))
			return err
		}},
		{"raw_retention", s.rawRetention},
	}
	var all []error
	for _, st := range steps {
		if err := st.fn(ctx, now); err != nil {
			all = append(all, fmt.Errorf("%s: %w", st.name, err))
		}
	}
	return errors.Join(all...)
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

func (s *Scheduler) each(ctx context.Context, ids []string, fn func(context.Context, string) error) error {
	var all []error
	for _, id := range ids {
		if err := fn(ctx, id); err != nil {
			all = append(all, err)
		}
	}
	return errors.Join(all...)
}
