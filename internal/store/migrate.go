package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/samgozman/footfall/internal/errs"
	"github.com/samgozman/footfall/internal/geo"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

const migrateLockKey = 7_242_001

// Migrate applies pending migrations under an advisory lock, then refreshes
// reference data and makes sure upcoming event partitions exist.
func (s *Store) Migrate(ctx context.Context, now time.Time) (err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1)", migrateLockKey); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	defer func() {
		_, uerr := conn.Exec(context.WithoutCancel(ctx), "select pg_advisory_unlock($1)", migrateLockKey)
		if err == nil && uerr != nil {
			err = fmt.Errorf("advisory unlock: %w", uerr)
		}
	}()

	if err := applyMigrations(ctx, conn.Conn()); err != nil {
		return err
	}
	if err := seedCountries(ctx, conn.Conn()); err != nil {
		return err
	}
	return s.EnsurePartitions(ctx, now, 2)
}

type migration struct {
	version int
	name    string
}

func migrationList() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(prefix)
		if !ok || err != nil {
			return nil, fmt.Errorf("migration %q has no numeric prefix", e.Name())
		}
		out = append(out, migration{version: v, name: e.Name()})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	return out, nil
}

func applyMigrations(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.Exec(ctx, `create table if not exists schema_migrations (
		version int primary key, applied_at timestamptz not null default now())`)
	if err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	list, err := migrationList()
	if err != nil {
		return err
	}
	for _, m := range list {
		if err := applyOne(ctx, conn, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

func applyOne(ctx context.Context, conn *pgx.Conn, m migration) (err error) {
	var done bool
	err = conn.QueryRow(ctx, "select exists(select 1 from schema_migrations where version = $1)", m.version).Scan(&done)
	if err != nil || done {
		return err
	}
	sql, err := migrationFS.ReadFile("migrations/" + m.name)
	if err != nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer errs.Rollback(ctx, &err, tx)
	if _, err := tx.Exec(ctx, string(sql)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "insert into schema_migrations (version) values ($1)", m.version); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func seedCountries(ctx context.Context, conn *pgx.Conn) error {
	batch := &pgx.Batch{}
	for _, c := range geo.Countries() {
		batch.Queue(`insert into geo_countries (alpha2, alpha3, currency, area) values ($1, $2, $3, $4)
			on conflict (alpha2) do update set alpha3 = excluded.alpha3, currency = excluded.currency, area = excluded.area`,
			c.Alpha2, c.Alpha3, nullable(c.Currency), c.Area)
	}
	if err := conn.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("seed geo_countries: %w", err)
	}
	return nil
}

// EnsureReaderRole creates or updates the read-only analysis role.
func (s *Store) EnsureReaderRole(ctx context.Context, password string) error {
	var stmt string
	err := s.pool.QueryRow(ctx, `select case
		when exists (select 1 from pg_roles where rolname = 'footfall_reader')
		then format('alter role footfall_reader with login password %L', $1::text)
		else format('create role footfall_reader with login password %L', $1::text) end`, password).Scan(&stmt)
	if err != nil {
		return fmt.Errorf("reader role statement: %w", err)
	}
	stmts := []string{
		stmt,
		"grant usage on schema public to footfall_reader",
		`grant select on events, apps, app_events, install_profile, location_observations, consent_daily,
			daily_active, daily_event_counts, settings, geo_countries,
			v_sessions, v_flows, v_dau, v_wau, v_mau, v_new_installs, v_retention_weekly, v_install_home,
			v_user_home, v_home_country_counts, v_install_area, v_consent_rate, v_consent_by_source,
			v_country_breakdown_safe,
			v_events_by_area to footfall_reader`,
		`grant select (id, app_id, attested, user_id, first_seen, last_seen, first_app_version, last_app_version,
			platform, re_consent, withdrawn_at) on installs to footfall_reader`,
	}
	for _, q := range stmts {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("reader role: %w", err)
		}
	}
	return nil
}
