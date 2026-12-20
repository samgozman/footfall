# footfall

[![CI](https://github.com/samgozman/footfall/actions/workflows/ci.yml/badge.svg)](https://github.com/samgozman/footfall/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/samgozman/footfall)](https://github.com/samgozman/footfall/releases)
[![Go Report Card](https://goreportcard.com/badge/github.com/samgozman/footfall)](https://goreportcard.com/report/github.com/samgozman/footfall)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A small self-hosted telemetry server for native apps. It takes product-usage events from apps, checks that they come from a genuine copy of the app (Apple App Attest), and stores them in Postgres so you can analyse them with SQL from Grafana or from an LLM connected over MCP with a read-only role.

- One ingest API for many apps, registered from the CLI.
- App Attest assertions on every batch. Devices that can't attest are still accepted, but their events are flagged and rate-limited harder.
- Sessions, ordered sequences, screens and nested flows, so you can rebuild user journeys in SQL.
- The server works out where an install lives from repeated location signals.
- Privacy is enforced on the server: no IPs are stored, free-text properties are rejected, consent counts are kept only as aggregates, and withdrawn or expired identities are anonymized.
- It ships as one static binary in a `FROM scratch` image and needs only one Postgres. There is no admin UI.

> **Status:** pre-1.0. The API and the schema can still change between minor versions, and [CHANGELOG.md](CHANGELOG.md) says when they do.

## Quick start

```sh
make dev            # Postgres in Docker + the server on :8080 (metrics on :9090)

export DATABASE_URL='postgres://footfall:footfall@localhost:5432/footfall?sslmode=disable'
go run ./cmd/footfall-server app add --id myapp --name "My App" \
  --team ABCDE12345 --bundle com.example.myapp --env production
go run ./cmd/footfall-server app list
```

Register a separate app for debug and TestFlight builds so their data never mixes with production. TestFlight builds attest in the production environment, so allow both environments:

```sh
footfall-server app add --id myapp-dev --name "My App (dev)" --team ABCDE12345 \
  --bundle com.example.myapp --bundle com.example.myapp.debug --env development --env production
```

## CLI

| Command | What it does |
| --- | --- |
| `serve` (default) | Migrate, serve the API, serve `/metrics` and run the maintenance jobs |
| `migrate` | Apply migrations under an advisory lock, then exit |
| `partitions` | Create the current and next two monthly `events` partitions |
| `jobs hourly\|daily` | Run one maintenance job now |
| `app add\|list\|enable\|disable\|set\|allow-event` | Manage apps: bundles, App Attest environments, the kill switch, `min_app_version` and strict mode |

## Configuration

Configuration comes from environment variables only.

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATABASE_URL` | required | Postgres URL for the service role |
| `FOOTFALL_LISTEN` | `:8080` | Public API |
| `FOOTFALL_METRICS_LISTEN` | `:9090` | Prometheus `/metrics`. Don't expose it publicly |
| `FOOTFALL_TRUSTED_PROXIES` | none | Comma-separated CIDRs or IPs whose `X-Forwarded-For` is trusted |
| `FOOTFALL_IDENTITY_RETENTION_DAYS` | `1095` | How long events stay linked to an install before they are anonymized |
| `FOOTFALL_RAW_RETENTION_DAYS` | `0` | Drop event partitions older than this. `0` keeps them forever |
| `FOOTFALL_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `FOOTFALL_READER_PASSWORD` | none | When set, create or update the `footfall_reader` role on start |
| `SENTRY_DSN` | none | When set, report server errors, panics and job check-ins to Sentry. Events carry no request, IP or user data |
| `SENTRY_ENVIRONMENT` | `production` | Sentry environment. `make dev` sets `development` |
| `SENTRY_RELEASE` | build's commit | Sentry release. The published image sets `footfall@<commit sha>` |

## API

The contract lives in [`api/openapi.yaml`](api/openapi.yaml). Bodies are JSON, at most 256 KiB, and may be sent with `Content-Encoding: gzip`.

| Route | Purpose |
| --- | --- |
| `GET /healthz` | Returns 204 when the database answers |
| `POST /v1/attest/challenge` | Returns a single-use challenge (32 bytes, valid for 5 minutes) |
| `POST /v1/attest` | Verifies an App Attest attestation and returns `install_id` |
| `POST /v1/events` | Ingests a batch of up to 200 events |
| `POST /v1/consent` | Counts an anonymous opt-in or decline, per `source`. It always returns 204 |
| `POST /v1/withdraw` | Stops collection for the install, queues it for anonymization and counts one anonymous `withdrawn` decision |

Batch responses carry `config.enabled`. It is the per-app kill switch and also turns off clients older than `min_app_version`. The other status codes:

- `401`: the assertion failed. Re-attest after repeated 401s.
- `410`: the app is disabled or the install was withdrawn. Stop sending and wipe the local identity.
- `429`: rate limited. Honour `Retry-After`. Limits apply per install, per client IP (per /64 for IPv6), to failed requests per IP, and to new enrolments overall.
- `503`: the server is busy. Retry later.

### Client obligations

The Swift client package is built from these rules:

1. Send nothing before the user opts in, except the single `/v1/consent` call that reports their decision. Name where it was made in `source` (a code identifier such as `onboarding` or `settings_toggle`), so opt-in rates can be told apart per surface.
2. Attest once: `generateKey`, then `attestKey(keyId, clientDataHash: SHA256(challenge))`.
3. Sign every request: send `Footfall-Key-Id` (base64) and `Footfall-Assertion` (base64 CBOR from `generateAssertion(keyId, clientDataHash: SHA256(body bytes as sent))`). Send signed requests one at a time. The server only accepts assertion counters that increase, so a request that overtakes a later-signed one gets 401.
4. If the device can't attest (Simulator, some Macs, extensions), send `Footfall-Install: <random UUID>` instead.
5. Never send user content. Event and screen names are code identifiers. Property values are numbers, booleans, enum-like strings (64 characters or fewer, `[A-Za-z0-9_.:+/-]`) or short string lists. Bucket counts on the device.
6. Send `app.snapshot` (bucketed product state) and `app.location` (`storefront`, `region`, `time_zone`, `device_language`, `app_language`, `base_currency`, `locale_currency`) once a day. The server keeps only the time zone's country, never the zone itself, and drops a `currencies` list if an older client sends one.
7. Use a fresh ULID or UUID for every `batch_id`. A retried batch is recognised per install and stored once.
8. When the user withdraws, call `/v1/withdraw` (with `source`, `app_version` and `platform`), then delete the key, the install id and the queue. After withdrawal, that key or install id keeps getting 410, even after the data is anonymized. If the user opts in again later, create a new identity and send `re_consent: true`.

## Deploying

Images are published to `ghcr.io/samgozman/footfall-server` for `linux/amd64` and `linux/arm64`:

| Tag | Tracks |
| --- | --- |
| `X.Y.Z`, `X.Y` | Tagged releases. Pin one of these |
| `latest`, `sha-<commit>` | Every push to `main` (amd64 only) |

You need the image, one Postgres and a reverse proxy in front of `:8080`. `serve` applies migrations on start. [`deploy/compose.yaml`](deploy/compose.yaml) is a working example of the server with its Postgres; replace its `SERVICE_PASSWORD_*` variables with your own secrets.

- Set `FOOTFALL_TRUSTED_PROXIES` to the network your reverse proxy reaches the app from. Otherwise every client shares the proxy's IP and its rate limits. A CDN that proxies traffic (such as Cloudflare in proxied mode) hides client IPs the same way unless you trust its ranges too.
- Expose only `:8080`. Keep `/metrics` on `:9090` private.
- The image has no shell, so probe `GET /healthz` from outside. Run CLI commands with `docker exec <container> /footfall-server ...`, and check the build with `footfall-server --version`.

### This repository's own deployment

On every push to `main`, CI publishes `latest` and `sha-<commit>` and moves the `deploy` branch, which the maintainer's host deploys from. When the `SENTRY_AUTH_TOKEN` secret is set, CI also creates the Sentry release `footfall@<commit>` with its commits and a `production` deploy. Pushing a `vX.Y.Z` tag runs [`release.yml`](.github/workflows/release.yml), which publishes the multi-arch image with provenance and an SBOM, then creates the GitHub release.

## Analysis

Point Grafana and any MCP at the `footfall_reader` role. It can read the views, the rollups and `events`. It has no access to `attest_keys`, `attest_challenges` or `installs.client_install_hash`. Import [`observability/grafana/footfall.json`](observability/grafana/footfall.json) and pick the Postgres and Prometheus data sources.

| View | Answers |
| --- | --- |
| `v_sessions`, `v_flows` | Session entry and exit, duration, flow completion and nesting |
| `v_dau`, `v_wau`, `v_mau` | Active installs and users, with attested-only columns |
| `v_new_installs`, `v_retention_weekly` | Growth and weekly cohorts, excluding re-consented installs |
| `v_install_home`, `v_user_home` | Home country, how certain it is, and segment (`aligned`, `foreign_store`, `multi_currency`, `traveler`, `unknown`) |
| `v_country_breakdown_safe`, `v_events_by_area` | Country and area breakdowns, with small cells folded into `other` |
| `v_consent_rate`, `v_consent_by_source` | Weekly opt-in rate per platform; per source with withdrawals and net opt-ins |

Two tunables live in the `settings` table: `display_k` (default 5) and `anon_country_min_installs` (default 20).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues privately, as [SECURITY.md](SECURITY.md) describes.

## License

[MIT](LICENSE)
