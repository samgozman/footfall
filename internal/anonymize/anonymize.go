// Package anonymize strips an install's identity from stored data. Withdrawal
// and identity retention both go through it, so there is one procedure to audit.
package anonymize

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/samgozman/footfall/internal/errs"
	"github.com/samgozman/footfall/internal/geo"
	"github.com/samgozman/footfall/internal/store"
)

// Props removed from app.location events; storefront and region are generalized instead.
var locationDetail = []string{"time_zone", "device_language", "app_language", "base_currency", "locale_currency", "currencies"}

// Anonymizer runs the procedure against the database.
type Anonymizer struct {
	Pool *pgxpool.Pool
}

// Install fully anonymizes an install and deletes every row keyed by it.
func (a Anonymizer) Install(ctx context.Context, installID string) error {
	return a.run(ctx, installID, nil)
}

// InstallBefore anonymizes only events received, and observations made, before cutoff.
// The install itself and its key stay.
func (a Anonymizer) InstallBefore(ctx context.Context, installID string, cutoff time.Time) error {
	return a.run(ctx, installID, &cutoff)
}

func (a Anonymizer) run(ctx context.Context, installID string, cutoff *time.Time) (err error) {
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer errs.Rollback(ctx, &err, tx)

	// Locking the install first makes a concurrent WriteBatch wait, then see the install gone.
	var appID string
	err = tx.QueryRow(ctx, `select app_id from installs where id = $1 for update`, installID).Scan(&appID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `select app_id from events where install_id = $1 limit 1`, installID).Scan(&appID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load install: %w", err)
	}

	gen, err := loadGeneralizer(ctx, tx, appID)
	if err != nil {
		return err
	}
	var home string
	err = tx.QueryRow(ctx, "select coalesce(home_country, '') from v_install_home where install_id = $1", installID).Scan(&home)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("home country: %w", err)
	}
	area := gen.generalize(home)

	countries, err := locationCountries(ctx, tx, installID, cutoff)
	if err != nil {
		return err
	}
	mapping := make(map[string]string, len(countries))
	for _, c := range countries {
		mapping[c] = gen.generalize(geo.NormalizeCountry(c))
	}

	_, err = tx.Exec(ctx, `update events set install_id = null, user_id = null, home_area = $2,
		props = case when name = 'app.location' then
			(props - $4::text[] - 'storefront' - 'region') || jsonb_strip_nulls(jsonb_build_object(
				'storefront', $5::jsonb ->> (props ->> 'storefront'),
				'region', $5::jsonb ->> (props ->> 'region')))
			else props end
		where install_id = $1 and ($3::timestamptz is null or received_at < $3)`,
		installID, area, cutoff, locationDetail, mapping)
	if err != nil {
		return fmt.Errorf("anonymize events: %w", err)
	}
	if cutoff == nil {
		if err := tombstone(ctx, tx, installID); err != nil {
			return err
		}
	}
	if err := deleteRows(ctx, tx, installID, cutoff); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func deleteRows(ctx context.Context, tx pgx.Tx, installID string, cutoff *time.Time) error {
	if cutoff != nil {
		_, err := tx.Exec(ctx, "delete from location_observations where install_id = $1 and day < $2::date", installID, *cutoff)
		return err
	}
	for _, q := range []string{
		"delete from location_observations where install_id = $1",
		"delete from install_profile where install_id = $1",
		"delete from attest_keys where install_id = $1",
		"delete from ingest_batches where install_id = $1",
		"delete from pending_withdrawals where install_id = $1",
		"delete from installs where id = $1",
	} {
		if _, err := tx.Exec(ctx, q, installID); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// tombstone remembers the identifiers of a withdrawn install as hashes, so a
// retrying client gets 410 rather than enrolling again under the same identity.
func tombstone(ctx context.Context, tx pgx.Tx, installID string) error {
	var withdrawn bool
	var clientHash, keyID []byte
	err := tx.QueryRow(ctx, `select i.withdrawn_at is not null, i.client_install_hash, k.key_id
		from installs i left join attest_keys k on k.install_id = i.id where i.id = $1`, installID).
		Scan(&withdrawn, &clientHash, &keyID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !withdrawn) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load identifiers: %w", err)
	}
	for kind, id := range map[string][]byte{"install": clientHash, "key": keyID} {
		if len(id) == 0 {
			continue
		}
		_, err := tx.Exec(ctx, `insert into withdrawn_identities (hash, created_at) values ($1, now())
			on conflict do nothing`, store.TombstoneHash(kind, id))
		if err != nil {
			return fmt.Errorf("tombstone: %w", err)
		}
	}
	return nil
}

func locationCountries(ctx context.Context, tx pgx.Tx, installID string, cutoff *time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `select distinct v from events,
		lateral (values (props ->> 'storefront'), (props ->> 'region')) as t(v)
		where install_id = $1 and name = 'app.location' and v is not null
		and ($2::timestamptz is null or received_at < $2)`, installID, cutoff)
	if err != nil {
		return nil, fmt.Errorf("location countries: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

type generalizer struct {
	counts map[string]int
	min    int
}

func (g generalizer) generalize(alpha2 string) string {
	return geo.Generalize(alpha2, g.counts, g.min)
}

func loadGeneralizer(ctx context.Context, tx pgx.Tx, appID string) (generalizer, error) {
	g := generalizer{counts: map[string]int{}, min: 20}
	var raw string
	err := tx.QueryRow(ctx, "select value from settings where key = 'anon_country_min_installs'").Scan(&raw)
	if err == nil {
		if n, perr := strconv.Atoi(raw); perr == nil {
			g.min = n
		}
	}
	rows, err := tx.Query(ctx, "select home_country, installs from v_home_country_counts where app_id = $1", appID)
	if err != nil {
		return g, fmt.Errorf("country counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cc string
		var n int
		if err := rows.Scan(&cc, &n); err != nil {
			return g, err
		}
		g.counts[cc] = n
	}
	return g, rows.Err()
}
