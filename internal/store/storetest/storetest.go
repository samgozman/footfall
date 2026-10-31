// Package storetest gives each test its own migrated database.
// It uses FOOTFALL_TEST_DATABASE_URL when set, otherwise one Postgres
// container per test binary. Without Docker it skips locally and fails in CI.
package storetest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/samgozman/footfall/internal/store"
)

// Image is the Postgres image the tests run against.
const Image = "postgres:18-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5"

var (
	once     sync.Once
	adminURL string
	errStart error
	seq      atomic.Int64
)

func admin(t *testing.T) string {
	t.Helper()
	if u := os.Getenv("FOOTFALL_TEST_DATABASE_URL"); u != "" {
		return u
	}
	if os.Getenv("CI") == "" {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}
	once.Do(func() {
		ctx := context.Background()
		c, err := postgres.Run(ctx, Image, postgres.WithDatabase("footfall"), postgres.WithUsername("footfall"),
			postgres.WithPassword("footfall"), postgres.BasicWaitStrategies())
		if err != nil {
			errStart = err
			return
		}
		adminURL, errStart = c.ConnectionString(ctx, "sslmode=disable")
	})
	if errStart != nil {
		t.Fatalf("start postgres: %v", errStart)
	}
	return adminURL
}

// New returns a store on a fresh, migrated database that is dropped after the test.
func New(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	base := admin(t)
	name := fmt.Sprintf("footfall_test_%d_%d", os.Getpid(), seq.Add(1))
	exec(t, base, "create database "+name)

	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	s, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		exec(t, base, "drop database if exists "+name+" with (force)")
	})
	if err := s.Migrate(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	return s
}

func exec(t *testing.T, dsn, sql string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
}
