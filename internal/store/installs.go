package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oklog/ulid/v2"

	"github.com/samgozman/footfall/internal/errs"
)

// Install state errors.
var (
	ErrStaleCounter = errors.New("assertion counter already used")
	ErrWithdrawn    = errors.New("install withdrawn")
)

// Install is the identity events are recorded under.
type Install struct {
	ID        string
	AppID     string
	Attested  bool
	Withdrawn bool
}

// AttestKey is a verified App Attest key and its install.
type AttestKey struct {
	KeyID     []byte
	RPID      string
	PublicKey []byte
	Counter   uint32
	Install   Install
}

// NewInstall describes the install row created on attestation or first unattested batch.
type NewInstall struct {
	AppID             string
	Attested          bool
	ClientInstallHash []byte
	UserID            string
	AppVersion        string
	Platform          string
	ReConsent         bool
	Now               time.Time
}

// CreateChallenge stores a single-use attestation challenge.
func (s *Store) CreateChallenge(ctx context.Context, appID string, challenge []byte, expires time.Time) error {
	_, err := s.pool.Exec(ctx, "insert into attest_challenges (challenge, app_id, expires_at) values ($1, $2, $3)",
		challenge, appID, expires)
	return err
}

// ConsumeChallenge deletes a challenge and reports ErrNotFound when it was unknown, expired or for another app.
func (s *Store) ConsumeChallenge(ctx context.Context, appID string, challenge []byte, now time.Time) error {
	var expires time.Time
	err := s.pool.QueryRow(ctx, "delete from attest_challenges where challenge = $1 and app_id = $2 returning expires_at",
		challenge, appID).Scan(&expires)
	if err != nil {
		return notFound(err)
	}
	if !now.Before(expires) {
		return ErrNotFound
	}
	return nil
}

// DeleteExpiredChallenges removes challenges past their expiry.
func (s *Store) DeleteExpiredChallenges(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, "delete from attest_challenges where expires_at <= $1", now)
	return tag.RowsAffected(), err
}

const insertInstall = `insert into installs (id, app_id, attested, client_install_hash, user_id, first_seen, last_seen,
	first_app_version, last_app_version, platform, re_consent) values ($1, $2, $3, $4, $5, $6, $6, $7, $7, $8, $9)`

func installArgs(id string, n NewInstall) []any {
	var hash []byte
	if len(n.ClientInstallHash) > 0 {
		hash = n.ClientInstallHash
	}
	return []any{
		id, n.AppID, n.Attested, hash, nullable(n.UserID), n.Now, nullable(n.AppVersion),
		nullable(n.Platform), n.ReConsent,
	}
}

// CreateAttestedInstall stores a new install bound to a verified key.
func (s *Store) CreateAttestedInstall(ctx context.Context, n NewInstall, keyID []byte, rpID string, publicKey []byte) (id string, err error) {
	id = ulid.Make().String()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer errs.Rollback(ctx, &err, tx)
	if _, err := tx.Exec(ctx, insertInstall, installArgs(id, n)...); err != nil {
		return "", fmt.Errorf("insert install: %w", err)
	}
	_, err = tx.Exec(ctx, `insert into attest_keys (key_id, install_id, rp_id, public_key, counter, created_at)
		values ($1, $2, $3, $4, 0, $5)`, keyID, id, rpID, publicKey, n.Now)
	if isUniqueViolation(err) {
		return "", fmt.Errorf("key: %w", ErrExists)
	}
	if err != nil {
		return "", fmt.Errorf("insert key: %w", err)
	}
	return id, tx.Commit(ctx)
}

// UnattestedInstall finds or creates the install for a hashed client UUID.
func (s *Store) UnattestedInstall(ctx context.Context, n NewInstall, create bool) (Install, error) {
	in, err := s.installByHash(ctx, n.ClientInstallHash)
	if !errors.Is(err, ErrNotFound) || !create {
		return in, err
	}
	n.Attested = false
	id := ulid.Make().String()
	_, err = s.pool.Exec(ctx, insertInstall+" on conflict (client_install_hash) do nothing", installArgs(id, n)...)
	if err != nil {
		return Install{}, fmt.Errorf("insert install: %w", err)
	}
	return s.installByHash(ctx, n.ClientInstallHash)
}

func (s *Store) installByHash(ctx context.Context, hash []byte) (Install, error) {
	var in Install
	err := s.pool.QueryRow(ctx, `select id, app_id, attested, withdrawn_at is not null from installs
		where client_install_hash = $1`, hash).Scan(&in.ID, &in.AppID, &in.Attested, &in.Withdrawn)
	return in, notFound(err)
}

// KeyByID loads an App Attest key with its install.
func (s *Store) KeyByID(ctx context.Context, keyID []byte) (AttestKey, error) {
	var k AttestKey
	var counter int64
	err := s.pool.QueryRow(ctx, `select k.key_id, k.rp_id, k.public_key, k.counter, i.id, i.app_id, i.attested,
		i.withdrawn_at is not null from attest_keys k join installs i on i.id = k.install_id where k.key_id = $1`, keyID).
		Scan(&k.KeyID, &k.RPID, &k.PublicKey, &counter, &k.Install.ID, &k.Install.AppID, &k.Install.Attested, &k.Install.Withdrawn)
	k.Counter = uint32(counter) //nolint:gosec // G115: the column only ever holds uint32 assertion counters.
	return k, notFound(err)
}

// AdvanceCounter stores a newer assertion counter, refusing to go backwards.
func (s *Store) AdvanceCounter(ctx context.Context, keyID []byte, counter uint32, now time.Time) error {
	tag, err := s.pool.Exec(ctx, "update attest_keys set counter = $2, last_used = $3 where key_id = $1 and counter < $2",
		keyID, int64(counter), now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleCounter
	}
	return nil
}

// Withdrawal is what a client reports about its own withdrawal; empty fields fall back to
// what the install last reported, then to "unknown".
type Withdrawal struct {
	Source     string
	AppVersion string
	Platform   string
}

// Withdraw stops ingest for an install and queues its anonymization. It is idempotent: only the
// first call counts the withdrawal in consent_daily, which holds no install id.
func (s *Store) Withdraw(ctx context.Context, in Install, w Withdrawal, now time.Time) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer errs.Rollback(ctx, &err, tx)
	var platform, version *string
	err = tx.QueryRow(ctx, `update installs set withdrawn_at = $2 where id = $1 and withdrawn_at is null
		returning platform, last_app_version`, in.ID, now).Scan(&platform, &version)
	first := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = tx.Exec(ctx, `insert into pending_withdrawals (install_id, app_id, requested_at) values ($1, $2, $3)
		on conflict do nothing`, in.ID, in.AppID, now)
	if err != nil {
		return err
	}
	if first {
		err = countConsent(ctx, tx, in.AppID, "withdrawn", orUnknown(w.Source),
			orUnknown(w.AppVersion, deref(version)), orUnknown(w.Platform, deref(platform)), now)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// CountConsent adds one anonymous consent decision to the daily aggregate.
func (s *Store) CountConsent(ctx context.Context, appID, decision, source, appVersion, platform string, now time.Time) error {
	return countConsent(ctx, s.pool, appID, decision, orUnknown(source), appVersion, platform, now)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func countConsent(ctx context.Context, db execer, appID, decision, source, appVersion, platform string, now time.Time) error {
	_, err := db.Exec(ctx, `insert into consent_daily (app_id, day, decision, source, app_version, platform, count)
		select $1, $2, $3, $4, $5, $6, 1 where exists (select 1 from apps where id = $1 and enabled)
		on conflict (app_id, day, decision, source, app_version, platform) do update set count = consent_daily.count + 1`,
		appID, now.UTC().Format(time.DateOnly), decision, source, appVersion, platform)
	return err
}

// orUnknown returns the first non-empty value, or "unknown".
func orUnknown(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return "unknown"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// TombstoneHash is the stored form of a withdrawn identifier (key id or client install hash).
func TombstoneHash(kind string, id []byte) []byte {
	h := sha256.Sum256(append([]byte(kind+":"), id...))
	return h[:]
}

// IsWithdrawnIdentity reports whether an identifier belonged to an install anonymized after withdrawal.
func (s *Store) IsWithdrawnIdentity(ctx context.Context, hash []byte) (bool, error) {
	var found bool
	err := s.pool.QueryRow(ctx, "select exists(select 1 from withdrawn_identities where hash = $1)", hash).Scan(&found)
	return found, err
}
