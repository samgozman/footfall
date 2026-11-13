package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrExists is returned when creating an app whose id is taken.
var ErrExists = errors.New("already exists")

// App is a registered client application.
type App struct {
	ID              string
	Name            string
	TeamID          string
	BundleIDs       []string
	AttestEnvs      []string
	AllowUnattested bool
	StrictEvents    bool
	Enabled         bool
	MinAppVersion   string
	CreatedAt       time.Time
}

// RPIDs returns the App Attest app identifiers ("TEAMID.bundle.id").
func (a App) RPIDs() []string {
	out := make([]string, 0, len(a.BundleIDs))
	for _, b := range a.BundleIDs {
		out = append(out, a.TeamID+"."+b)
	}
	return out
}

const appColumns = `id, name, team_id, bundle_ids, attest_envs, allow_unattested, strict_events, enabled,
	coalesce(min_app_version, ''), created_at`

func scanApp(row pgx.Row) (App, error) {
	var a App
	err := row.Scan(&a.ID, &a.Name, &a.TeamID, &a.BundleIDs, &a.AttestEnvs, &a.AllowUnattested,
		&a.StrictEvents, &a.Enabled, &a.MinAppVersion, &a.CreatedAt)
	return a, notFound(err)
}

// CreateApp registers a new app.
func (s *Store) CreateApp(ctx context.Context, a App) error {
	if a.AttestEnvs == nil {
		a.AttestEnvs = []string{}
	}
	_, err := s.pool.Exec(ctx, `insert into apps (id, name, team_id, bundle_ids, attest_envs, allow_unattested,
		strict_events, enabled, min_app_version) values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		a.ID, a.Name, a.TeamID, a.BundleIDs, a.AttestEnvs, a.AllowUnattested, a.StrictEvents, a.Enabled,
		nullable(a.MinAppVersion))
	if isUniqueViolation(err) {
		return fmt.Errorf("app %q: %w", a.ID, ErrExists)
	}
	return err
}

// GetApp loads one app.
func (s *Store) GetApp(ctx context.Context, id string) (App, error) {
	return scanApp(s.pool.QueryRow(ctx, "select "+appColumns+" from apps where id = $1", id))
}

// ListApps returns every app ordered by id.
func (s *Store) ListApps(ctx context.Context) ([]App, error) {
	rows, err := s.pool.Query(ctx, "select "+appColumns+" from apps order by id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (App, error) { return scanApp(r) })
}

// AppSettings are the mutable per-app settings; nil fields are left unchanged.
// BundleIDs and AttestEnvs replace the whole list.
type AppSettings struct {
	Enabled         *bool
	AllowUnattested *bool
	StrictEvents    *bool
	MinAppVersion   *string
	BundleIDs       []string
	AttestEnvs      []string
}

// UpdateApp changes the given settings.
func (s *Store) UpdateApp(ctx context.Context, id string, set AppSettings) error {
	var minVersion *string
	if set.MinAppVersion != nil {
		minVersion = nullable(*set.MinAppVersion)
	}
	tag, err := s.pool.Exec(ctx, `update apps set
		enabled = coalesce($2, enabled),
		allow_unattested = coalesce($3, allow_unattested),
		strict_events = coalesce($4, strict_events),
		min_app_version = case when $5 then $6 else min_app_version end,
		bundle_ids = coalesce($7, bundle_ids),
		attest_envs = coalesce($8, attest_envs)
		where id = $1`, id, set.Enabled, set.AllowUnattested, set.StrictEvents, set.MinAppVersion != nil, minVersion,
		set.BundleIDs, set.AttestEnvs)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AllowEvents adds event names to an app's strict-mode allowlist.
func (s *Store) AllowEvents(ctx context.Context, appID string, names []string) error {
	_, err := s.pool.Exec(ctx, `insert into app_events (app_id, name) select $1, unnest($2::text[])
		on conflict do nothing`, appID, names)
	return err
}

// AllowedEvents returns an app's strict-mode allowlist.
func (s *Store) AllowedEvents(ctx context.Context, appID string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, "select name from app_events where app_id = $1", appID)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}
