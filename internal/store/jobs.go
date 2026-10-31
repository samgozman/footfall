package store

import (
	"context"
	"hash/fnv"
	"time"
)

// RunExclusive runs fn when the job is due and no other replica holds it.
// It reports whether fn ran. The job's last run is recorded only when fn succeeds.
func (s *Store) RunExclusive(ctx context.Context, name string, every time.Duration, now time.Time,
	fn func(context.Context) error,
) (ran bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()

	h := fnv.New64a()
	_, _ = h.Write([]byte("footfall-job:" + name))
	key := int64(h.Sum64()) //nolint:gosec // G115: any 64-bit value is a valid advisory lock key.

	var locked bool
	if err := conn.QueryRow(ctx, "select pg_try_advisory_lock($1)", key).Scan(&locked); err != nil || !locked {
		return false, err
	}
	defer func() {
		_, uerr := conn.Exec(context.WithoutCancel(ctx), "select pg_advisory_unlock($1)", key)
		if err == nil {
			err = uerr
		}
	}()

	var due bool
	err = conn.QueryRow(ctx, `select coalesce((select last_run from job_runs where name = $1) <= $2, true)`,
		name, now.Add(-every)).Scan(&due)
	if err != nil || !due {
		return false, err
	}
	if err := fn(ctx); err != nil {
		return true, err
	}
	_, err = conn.Exec(ctx, `insert into job_runs (name, last_run) values ($1, $2)
		on conflict (name) do update set last_run = excluded.last_run`, name, now)
	return true, err
}

// PendingWithdrawals returns installs whose withdrawal was requested before cutoff.
func (s *Store) PendingWithdrawals(ctx context.Context, cutoff time.Time) ([]string, error) {
	return s.ids(ctx, "select install_id from pending_withdrawals where requested_at < $1 order by requested_at", cutoff)
}

// StaleInstalls returns installs not seen since cutoff.
func (s *Store) StaleInstalls(ctx context.Context, cutoff time.Time) ([]string, error) {
	return s.ids(ctx, "select id from installs where last_seen < $1 order by last_seen", cutoff)
}

// InstallsWithEventsBefore returns installs that still own events received before cutoff.
func (s *Store) InstallsWithEventsBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	return s.ids(ctx, `select distinct install_id from events where received_at < $1 and install_id is not null
		union select distinct install_id from location_observations where day < $1::date`, cutoff)
}

func (s *Store) ids(ctx context.Context, q string, arg any) (out []string, err error) {
	rows, err := s.pool.Query(ctx, q, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
