package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/samgozman/footfall/internal/errs"
)

// EventRow is one validated event ready to insert.
type EventRow struct {
	EventID      string
	Name         string
	TS           time.Time
	TSSuspect    bool
	SessionID    string
	Seq          int32
	Screen       string
	ParentScreen string
	FlowID       string
	ParentFlowID string
	Props        map[string]any
}

// Location is one day's location and language signals for an install.
type Location struct {
	Storefront     string
	Region         string
	TimeZone       string
	TZCountry      string
	DeviceLanguage string
	AppLanguage    string
	BaseCurrency   string
	LocaleCurrency string
	Currencies     []string
}

// Batch is everything one accepted request writes.
type Batch struct {
	AppID       string
	BatchID     string
	InstallID   string
	UserID      string
	Attested    bool
	ReceivedAt  time.Time
	AppVersion  string
	Platform    string
	DeviceClass string
	OSVersion   string
	Events      []EventRow
	Profile     map[string]any
	Location    *Location
}

var eventColumns = []string{
	"received_at", "app_id", "install_id", "user_id", "event_id", "name", "ts", "ts_suspect", "session_id", "seq",
	"screen", "parent_screen", "flow_id", "parent_flow_id", "app_version", "platform", "device_class", "os_version",
	"attested", "props",
}

// WriteBatch stores a batch once. A batch id seen before returns duplicate=true and writes nothing.
func (s *Store) WriteBatch(ctx context.Context, b Batch) (duplicate bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer errs.Rollback(ctx, &err, tx)

	tag, err := tx.Exec(ctx, `insert into ingest_batches (app_id, batch_id, received_at) values ($1, $2, $3)
		on conflict do nothing`, b.AppID, b.BatchID, b.ReceivedAt)
	if err != nil {
		return false, fmt.Errorf("record batch: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, nil
	}
	if err := copyEvents(ctx, tx, b); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `update installs set last_seen = greatest(last_seen, $2),
		last_app_version = $3, first_app_version = coalesce(first_app_version, $3),
		platform = coalesce($4, platform), user_id = coalesce($5, user_id) where id = $1`,
		b.InstallID, b.ReceivedAt, nullable(b.AppVersion), nullable(b.Platform), nullable(b.UserID))
	if err != nil {
		return false, fmt.Errorf("touch install: %w", err)
	}
	if err := upsertSnapshots(ctx, tx, b); err != nil {
		return false, err
	}
	return false, tx.Commit(ctx)
}

func copyEvents(ctx context.Context, tx pgx.Tx, b Batch) error {
	if len(b.Events) == 0 {
		return nil
	}
	rows := make([][]any, 0, len(b.Events))
	for _, e := range b.Events {
		props := e.Props
		if props == nil {
			props = map[string]any{}
		}
		rows = append(rows, []any{
			b.ReceivedAt, b.AppID, b.InstallID, nullable(b.UserID), e.EventID, e.Name, e.TS, e.TSSuspect,
			nullable(e.SessionID), e.Seq, nullable(e.Screen), nullable(e.ParentScreen), nullable(e.FlowID),
			nullable(e.ParentFlowID), nullable(b.AppVersion), nullable(b.Platform), nullable(b.DeviceClass),
			nullable(b.OSVersion), b.Attested, props,
		})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"events"}, eventColumns, pgx.CopyFromRows(rows)); err != nil {
		return fmt.Errorf("copy events: %w", err)
	}
	return nil
}

func upsertSnapshots(ctx context.Context, tx pgx.Tx, b Batch) error {
	if b.Profile != nil {
		_, err := tx.Exec(ctx, `insert into install_profile (install_id, updated_at, props) values ($1, $2, $3)
			on conflict (install_id) do update set updated_at = excluded.updated_at, props = excluded.props`,
			b.InstallID, b.ReceivedAt, b.Profile)
		if err != nil {
			return fmt.Errorf("upsert profile: %w", err)
		}
	}
	if l := b.Location; l != nil {
		_, err := tx.Exec(ctx, `insert into location_observations (install_id, day, storefront, region, time_zone,
			tz_country, device_language, app_language, base_currency, locale_currency, currencies)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			on conflict (install_id, day) do update set storefront = excluded.storefront, region = excluded.region,
			time_zone = excluded.time_zone, tz_country = excluded.tz_country, device_language = excluded.device_language,
			app_language = excluded.app_language, base_currency = excluded.base_currency,
			locale_currency = excluded.locale_currency, currencies = excluded.currencies`,
			b.InstallID, b.ReceivedAt.UTC().Format(time.DateOnly), nullable(l.Storefront), nullable(l.Region),
			nullable(l.TimeZone), nullable(l.TZCountry), nullable(l.DeviceLanguage), nullable(l.AppLanguage),
			nullable(l.BaseCurrency), nullable(l.LocaleCurrency), l.Currencies)
		if err != nil {
			return fmt.Errorf("upsert location: %w", err)
		}
	}
	return nil
}

// DeleteOldBatches forgets batch ids received before cutoff.
func (s *Store) DeleteOldBatches(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, "delete from ingest_batches where received_at < $1", cutoff)
	return tag.RowsAffected(), err
}

const activityDay = "((case when ts_suspect then received_at else ts end) at time zone 'UTC')::date"

// RefreshRollups recomputes daily_active and daily_event_counts for days in [from, to].
func (s *Store) RefreshRollups(ctx context.Context, from, to time.Time) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer errs.Rollback(ctx, &err, tx)
	f, t := from.UTC().Format(time.DateOnly), to.UTC().Format(time.DateOnly)
	scan := from.UTC().AddDate(0, 0, -2)
	stmts := []string{
		"delete from daily_active where day between $1 and $2",
		"delete from daily_event_counts where day between $1 and $2",
		`insert into daily_active (app_id, day, platform, app_version, installs, attested_installs)
		select app_id, ` + activityDay + ` as day, coalesce(platform, ''), coalesce(app_version, ''),
			count(distinct install_id), count(distinct install_id) filter (where attested)
		from events where received_at >= $3 and ` + activityDay + ` between $1 and $2
		group by 1, 2, 3, 4`,
		`insert into daily_event_counts (app_id, day, name, events, installs)
		select app_id, ` + activityDay + ` as day, name, count(*), count(distinct install_id)
		from events where received_at >= $3 and ` + activityDay + ` between $1 and $2
		group by 1, 2, 3`,
	}
	for i, q := range stmts {
		args := []any{f, t}
		if i >= 2 {
			args = append(args, scan)
		}
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			return fmt.Errorf("rollups: %w", err)
		}
	}
	return tx.Commit(ctx)
}
