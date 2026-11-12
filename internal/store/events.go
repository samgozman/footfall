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

// WriteBatch stores a batch once per install. A batch id seen before returns
// duplicate=true and writes nothing. ErrWithdrawn means the install was withdrawn
// or anonymized meanwhile; the install row stays locked until commit so a
// concurrent anonymization cannot leave linked events behind.
func (s *Store) WriteBatch(ctx context.Context, b Batch) (duplicate bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer errs.Rollback(ctx, &err, tx)

	tag, err := tx.Exec(ctx, `update installs set last_seen = greatest(last_seen, $2),
		last_app_version = $3, first_app_version = coalesce(first_app_version, $3),
		platform = coalesce($4, platform), user_id = coalesce($5, user_id)
		where id = $1 and withdrawn_at is null`,
		b.InstallID, b.ReceivedAt, nullable(b.AppVersion), nullable(b.Platform), nullable(b.UserID))
	if err != nil {
		return false, fmt.Errorf("touch install: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, ErrWithdrawn
	}
	tag, err = tx.Exec(ctx, `insert into ingest_batches (app_id, install_id, batch_id, received_at)
		values ($1, $2, $3, $4) on conflict do nothing`, b.AppID, b.InstallID, b.BatchID, b.ReceivedAt)
	if err != nil {
		return false, fmt.Errorf("record batch: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, nil
	}
	if err := copyEvents(ctx, tx, b); err != nil {
		return false, err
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

// RefreshRollups recomputes daily_active and daily_event_counts for every day in
// [from, to] and for every older day that received events since receivedSince,
// so events that arrive late are still counted.
func (s *Store) RefreshRollups(ctx context.Context, from, to, receivedSince time.Time) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer errs.Rollback(ctx, &err, tx)

	rows, err := tx.Query(ctx, `select distinct `+activityDay+` from events where received_at >= $3
		union select d::date from generate_series($1::date, $2::date, interval '1 day') as d order by 1`,
		from.UTC().Format(time.DateOnly), to.UTC().Format(time.DateOnly), receivedSince)
	if err != nil {
		return fmt.Errorf("rollup days: %w", err)
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil || len(days) == 0 {
		return err
	}
	// An event counted on day D was received no earlier than a day before D (see ingest.futureTolerance).
	scan := days[0].AddDate(0, 0, -2)
	// Events are only ever added, so a recount can only come out lower when some of the
	// day's events lost their install (anonymization) or their partition (raw retention).
	// Keep the larger value so a late event never shrinks a day that was counted before.
	stmts := []string{
		`insert into daily_active (app_id, day, platform, app_version, installs, attested_installs)
		select app_id, ` + activityDay + ` as day, coalesce(platform, ''), coalesce(app_version, ''),
			count(distinct install_id), count(distinct install_id) filter (where attested)
		from events where received_at >= $2 and ` + activityDay + ` = any($1::date[])
		group by 1, 2, 3, 4
		on conflict (app_id, day, platform, app_version) do update set
			installs = greatest(daily_active.installs, excluded.installs),
			attested_installs = greatest(daily_active.attested_installs, excluded.attested_installs)`,
		`insert into daily_event_counts (app_id, day, name, events, installs)
		select app_id, ` + activityDay + ` as day, name, count(*), count(distinct install_id)
		from events where received_at >= $2 and ` + activityDay + ` = any($1::date[])
		group by 1, 2, 3
		on conflict (app_id, day, name) do update set
			events = greatest(daily_event_counts.events, excluded.events),
			installs = greatest(daily_event_counts.installs, excluded.installs)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(ctx, q, days, scan); err != nil {
			return fmt.Errorf("rollups: %w", err)
		}
	}
	return tx.Commit(ctx)
}
