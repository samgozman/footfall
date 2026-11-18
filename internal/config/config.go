// Package config parses the service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Server is the configuration of footfall-server.
type Server struct {
	DatabaseURL           string
	Listen                string
	MetricsListen         string
	TrustedProxies        []netip.Prefix
	IdentityRetentionDays int
	RawRetentionDays      int
	LogLevel              slog.Level
	ReaderPassword        string
	// Sentry is off when SentryDSN is empty.
	SentryDSN         string
	SentryEnvironment string
	SentryRelease     string
}

// LoadDatabase reads only what commands that touch the database need.
func LoadDatabase(getenv func(string) string) (string, error) {
	url := strings.TrimSpace(getenv("DATABASE_URL"))
	if url == "" {
		return "", errors.New("DATABASE_URL is required")
	}
	return url, nil
}

// LoadServer reads and validates the full server configuration.
func LoadServer(getenv func(string) string) (Server, error) {
	var errList []error
	dbURL, err := LoadDatabase(getenv)
	errList = append(errList, err)

	cfg := Server{
		DatabaseURL:    dbURL,
		Listen:         withDefault(getenv("FOOTFALL_LISTEN"), ":8080"),
		MetricsListen:  withDefault(getenv("FOOTFALL_METRICS_LISTEN"), ":9090"),
		ReaderPassword: getenv("FOOTFALL_READER_PASSWORD"),

		SentryDSN:         strings.TrimSpace(getenv("SENTRY_DSN")),
		SentryEnvironment: withDefault(getenv("SENTRY_ENVIRONMENT"), "production"),
		SentryRelease:     strings.TrimSpace(getenv("SENTRY_RELEASE")),
	}
	if cfg.SentryDSN != "" {
		if u, err := url.Parse(cfg.SentryDSN); err != nil || u.User == nil || u.Host == "" {
			errList = append(errList, errors.New("SENTRY_DSN: want a DSN like https://key@o0.ingest.sentry.io/1"))
		}
	}

	cfg.TrustedProxies, err = parsePrefixes(getenv("FOOTFALL_TRUSTED_PROXIES"))
	errList = append(errList, err)
	cfg.IdentityRetentionDays, err = parseDays(getenv, "FOOTFALL_IDENTITY_RETENTION_DAYS", 1095)
	errList = append(errList, err)
	cfg.RawRetentionDays, err = parseDays(getenv, "FOOTFALL_RAW_RETENTION_DAYS", 0)
	errList = append(errList, err)
	if cfg.IdentityRetentionDays == 0 {
		errList = append(errList, errors.New("FOOTFALL_IDENTITY_RETENTION_DAYS must be positive"))
	}

	if lvl := getenv("FOOTFALL_LOG_LEVEL"); lvl != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(lvl)); err != nil {
			errList = append(errList, fmt.Errorf("FOOTFALL_LOG_LEVEL: %w", err))
		}
	}

	if err := errors.Join(errList...); err != nil {
		return Server{}, err
	}
	return cfg, nil
}

func withDefault(v, def string) string {
	if v = strings.TrimSpace(v); v == "" {
		return def
	}
	return v
}

func parseDays(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: want a non-negative number of days, got %q", key, raw)
	}
	return n, nil
}

func parsePrefixes(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			addr, err := netip.ParseAddr(part)
			if err != nil {
				return nil, fmt.Errorf("FOOTFALL_TRUSTED_PROXIES: %w", err)
			}
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("FOOTFALL_TRUSTED_PROXIES: %w", err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
