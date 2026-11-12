package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func partitionName(month time.Time) string {
	return fmt.Sprintf("events_%04d_%02d", month.Year(), int(month.Month()))
}

// EnsurePartitions creates the monthly events partition for now and the next ahead months.
func (s *Store) EnsurePartitions(ctx context.Context, now time.Time, ahead int) error {
	month := monthStart(now)
	for range ahead + 1 {
		next := month.AddDate(0, 1, 0)
		q := fmt.Sprintf("create table if not exists %s partition of events for values from ('%s') to ('%s')",
			pgx.Identifier{partitionName(month)}.Sanitize(), month.Format(time.DateOnly), next.Format(time.DateOnly))
		if _, err := s.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("create partition %s: %w", partitionName(month), err)
		}
		month = next
	}
	return nil
}

// DropPartitionsBefore drops monthly partitions that end on or before cutoff.
func (s *Store) DropPartitionsBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select c.relname from pg_inherits i
		join pg_class c on c.oid = i.inhrelid join pg_class p on p.oid = i.inhparent
		where p.relname = 'events' order by c.relname`)
	if err != nil {
		return nil, fmt.Errorf("list partitions: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list partitions: %w", err)
	}
	var dropped []string
	for _, name := range names {
		month, err := time.Parse("events_2006_01", name)
		if err != nil || month.AddDate(0, 1, 0).After(cutoff) {
			continue
		}
		if _, err := s.pool.Exec(ctx, "drop table "+pgx.Identifier{name}.Sanitize()); err != nil {
			return dropped, fmt.Errorf("drop %s: %w", name, err)
		}
		dropped = append(dropped, name)
	}
	return dropped, nil
}
