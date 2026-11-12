# footfall

A small self-hosted telemetry server for native apps. It takes product-usage events from apps, checks that they come from a genuine copy of the app (Apple App Attest), and stores them in Postgres so you can analyse them with SQL from Grafana or from an LLM connected over MCP with a read-only role.

- One ingest API for many apps, registered from the CLI.
- App Attest assertions on every batch. Devices that can't attest are still accepted, but their events are flagged and rate-limited harder.
- Sessions, ordered sequences, screens and nested flows, so you can rebuild user journeys in SQL.
- The server works out where an install lives from repeated location signals.
- Privacy is enforced on the server: no IPs are stored, free-text properties are rejected, consent counts are kept only as aggregates, and withdrawn or expired identities are anonymized.
- It ships as one static binary in a `FROM scratch` image and needs only one Postgres. There is no admin UI.

## Quick start

```sh
make dev            # Postgres in Docker + the server on :8080 (metrics on :9090)

export DATABASE_URL='postgres://footfall:footfall@localhost:5432/footfall?sslmode=disable'
go run ./cmd/footfall-server app add --id recurred --name Recurred \
  --team ABCDE12345 --bundle samgozman.recurred-ios --env production
go run ./cmd/footfall-server app list
```

Register a separate app for debug and TestFlight builds so their data never mixes with production. TestFlight builds attest in the production environment, so allow both environments:

```sh
footfall-server app add --id recurred-dev --name "Recurred (dev)" --team ABCDE12345 \
  --bundle samgozman.recurred-ios --bundle samgozman.recurred-ios.debug --env development --env production
```

## CLI

| Command | What it does |
| --- | --- |
| `serve` (default) | Migrate, serve the API, serve `/metrics` and run the maintenance jobs |
| `migrate` | Apply migrations under an advisory lock, then exit |
| `partitions` | Create the current and next two monthly `events` partitions |
| `jobs hourly\|daily` | Run one maintenance job now |
| `app add\|list\|enable\|disable\|set\|allow-event` | Manage apps, the kill switch, `min_app_version` and strict mode |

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

## API

The contract lives in [`api/openapi.yaml`](api/openapi.yaml). Bodies are JSON, at most 256 KiB, and may be sent with `Content-Encoding: gzip`.

| Route | Purpose |
| --- | --- |
| `GET /healthz` | Returns 204 when the database answers |
| `POST /v1/attest/challenge` | Returns a single-use challenge (32 bytes, valid for 5 minutes) |
| `POST /v1/attest` | Verifies an App Attest attestation and returns `install_id` |
| `POST /v1/events` | Ingests a batch of up to 200 events |
| `POST /v1/consent` | Counts an anonymous opt-in or decline. It always returns 204 |
| `POST /v1/withdraw` | Stops collection for the install and queues it for anonymization |

Batch responses carry `config.enabled`. It is the per-app kill switch and also turns off clients older than `min_app_version`. The other status codes:

- `401`: the assertion failed. Re-attest after repeated 401s.
- `410`: the app is disabled or the install was withdrawn. Stop sending and wipe the local identity.
- `429`: rate limited. Honour `Retry-After`. Limits apply per install, per client IP (per /64 for IPv6), to failed requests per IP, and to new enrolments overall.
- `503`: the server is busy. Retry later.

### Client obligations

The Swift client package is built from these rules:

1. Send nothing before the user opts in, except the single `/v1/consent` call that reports their decision.
2. Attest once: `generateKey`, then `attestKey(keyId, clientDataHash: SHA256(challenge))`.
3. Sign every request: send `Footfall-Key-Id` (base64) and `Footfall-Assertion` (base64 CBOR from `generateAssertion(keyId, clientDataHash: SHA256(body bytes as sent))`). Send signed requests one at a time. The server only accepts assertion counters that increase, so a request that overtakes a later-signed one gets 401.
4. If the device can't attest (Simulator, some Macs, extensions), send `Footfall-Install: <random UUID>` instead.
5. Never send user content. Event and screen names are code identifiers. Property values are numbers, booleans, enum-like strings (64 characters or fewer, `[A-Za-z0-9_.:+/-]`) or short string lists. Bucket counts on the device.
6. Send `app.snapshot` (bucketed product state) and `app.location` (`storefront`, `region`, `time_zone`, `device_language`, `app_language`, `base_currency`, `locale_currency`, `currencies`) once a day.
7. Use a fresh ULID or UUID for every `batch_id`. A retried batch is recognised per install and stored once.
8. When the user withdraws, call `/v1/withdraw`, then delete the key, the install id and the queue. After withdrawal, that key or install id keeps getting 410, even after the data is anonymized. If the user opts in again later, create a new identity and send `re_consent: true`.

## Deploying

The `docker` CI job publishes `ghcr.io/samgozman/footfall-server:{latest,sha-<commit>}` on every push to `main` once tests, lint and the generate check pass. It then moves the `deploy` branch, which Coolify watches.

```yaml
services:
  footfall:
    image: ghcr.io/samgozman/footfall-server:latest
    environment:
      DATABASE_URL: postgres://footfall:${POSTGRES_PASSWORD}@postgres:5432/footfall?sslmode=disable
      FOOTFALL_TRUSTED_PROXIES: 10.0.0.0/8
      FOOTFALL_READER_PASSWORD: ${READER_PASSWORD}
    depends_on: [postgres]
  postgres:
    image: postgres:18-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5
    environment:
      POSTGRES_USER: footfall
      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}
      POSTGRES_DB: footfall
    volumes: [pgdata:/var/lib/postgresql]
volumes:
  pgdata:
```

The image has no shell, so set up the health check on the host with `GET /healthz`. Only `:8080` goes through the reverse proxy.

## Analysis

Point Grafana and any MCP at the `footfall_reader` role. It can read the views, the rollups and `events`. It has no access to `attest_keys`, `attest_challenges` or `installs.client_install_hash`. Import [`observability/grafana/footfall.json`](observability/grafana/footfall.json) and pick the Postgres and Prometheus data sources.

| View | Answers |
| --- | --- |
| `v_sessions`, `v_flows` | Session entry and exit, duration, flow completion and nesting |
| `v_dau`, `v_wau`, `v_mau` | Active installs and users, with attested-only columns |
| `v_new_installs`, `v_retention_weekly` | Growth and weekly cohorts, excluding re-consented installs |
| `v_install_home`, `v_user_home` | Home country, how certain it is, and segment (`aligned`, `foreign_store`, `multi_currency`, `traveler`, `unknown`) |
| `v_country_breakdown_safe`, `v_events_by_area` | Country and area breakdowns, with small cells folded into `other` |
| `v_consent_rate` | Weekly opt-in rate per platform |

Two tunables live in the `settings` table: `display_k` (default 5) and `anon_country_min_installs` (default 20).
