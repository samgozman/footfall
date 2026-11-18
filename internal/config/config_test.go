package config_test

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/samgozman/footfall/internal/config"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadServerDefaults(t *testing.T) {
	cfg, err := config.LoadServer(env(map[string]string{"DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" || cfg.MetricsListen != ":9090" {
		t.Errorf("listen defaults: %q %q", cfg.Listen, cfg.MetricsListen)
	}
	if cfg.IdentityRetentionDays != 1095 || cfg.RawRetentionDays != 0 {
		t.Errorf("retention defaults: %d %d", cfg.IdentityRetentionDays, cfg.RawRetentionDays)
	}
	if cfg.SentryDSN != "" || cfg.SentryEnvironment != "production" || cfg.SentryRelease != "" {
		t.Errorf("sentry defaults: %q %q %q", cfg.SentryDSN, cfg.SentryEnvironment, cfg.SentryRelease)
	}
	if cfg.LogLevel != slog.LevelInfo || len(cfg.TrustedProxies) != 0 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadServerValues(t *testing.T) {
	cfg, err := config.LoadServer(env(map[string]string{
		"DATABASE_URL":                     "postgres://x",
		"FOOTFALL_TRUSTED_PROXIES":         "10.0.0.0/8, 172.18.0.1 ,fd00::/8",
		"FOOTFALL_IDENTITY_RETENTION_DAYS": "30",
		"FOOTFALL_RAW_RETENTION_DAYS":      "400",
		"FOOTFALL_LOG_LEVEL":               "debug",
		"SENTRY_DSN":                       " https://key@o0.ingest.sentry.io/1 ",
		"SENTRY_ENVIRONMENT":               "staging",
		"SENTRY_RELEASE":                   "footfall@abc",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrustedProxies) != 3 || cfg.TrustedProxies[1].String() != "172.18.0.1/32" {
		t.Errorf("proxies: %v", cfg.TrustedProxies)
	}
	if cfg.IdentityRetentionDays != 30 || cfg.RawRetentionDays != 400 || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("values: %+v", cfg)
	}
	if cfg.SentryDSN != "https://key@o0.ingest.sentry.io/1" || cfg.SentryEnvironment != "staging" || cfg.SentryRelease != "footfall@abc" {
		t.Errorf("sentry: %q %q %q", cfg.SentryDSN, cfg.SentryEnvironment, cfg.SentryRelease)
	}
}

func TestLoadServerErrors(t *testing.T) {
	_, err := config.LoadServer(env(map[string]string{
		"FOOTFALL_TRUSTED_PROXIES":         "nope",
		"FOOTFALL_IDENTITY_RETENTION_DAYS": "-1",
		"FOOTFALL_LOG_LEVEL":               "loud",
		"SENTRY_DSN":                       "not a dsn",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"DATABASE_URL", "FOOTFALL_TRUSTED_PROXIES", "FOOTFALL_IDENTITY_RETENTION_DAYS", "FOOTFALL_LOG_LEVEL", "SENTRY_DSN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}
