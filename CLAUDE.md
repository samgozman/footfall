# CLAUDE.md

footfall is a self-hosted, multi-app telemetry server. The binary is `cmd/footfall-server`, the database is Postgres, and the contract is `api/openapi.yaml`.

## Commands

```sh
make generate     # regenerate internal/api/openapi.gen.go from api/openapi.yaml
make build        # static binary in bin/
make test         # go test -race ./... (Postgres via testcontainers; skipped without Docker, fails in CI)
make cover
make lint-build   # install the pinned golangci-lint into bin/
make lint         # golangci-lint run
make fmt          # gofumpt + goimports through golangci-lint
make tidy
make dev          # compose Postgres + go run the server
```

Set `FOOTFALL_TEST_DATABASE_URL` (a superuser URL) to run the DB tests against an existing Postgres instead of a container. Each test gets its own database.

## Architecture

| Package | Role |
| --- | --- |
| `cmd/footfall-server` | Cobra CLI: `serve` (default), `migrate`, `partitions`, `jobs`, `app ...` |
| `internal/config` | Env parsing. `LoadServer` fails fast and reports every problem at once |
| `internal/api` | `openapi.gen.go` (generated, never edit), strict-server handlers in `server.go`, body, gzip and client-IP middleware |
| `internal/auth` | `Authenticator` interface, `AppAttest` and `Unattested` implementations, `Chain` dispatch |
| `internal/attest` | Pure App Attest verification (`VerifyAttestation`, `VerifyAssertion`) with the embedded Apple root CA. `attesttest` mints fake chains for tests |
| `internal/ingest` | Per-event validation, privacy limits, `app.snapshot`/`app.location` extraction, version gate |
| `internal/store` | All SQL, embedded migrations under an advisory lock, partitions, rollups, job locking. `storetest` gives each test a fresh database |
| `internal/anonymize` | The one anonymization procedure, used by withdrawal and identity retention |
| `internal/jobs` | In-process scheduler. Hourly: expired challenges. Daily: partitions, rollups, withdrawals, retention, cleanup |
| `internal/geo` | Embedded tz→country (`zone.tab` + links), alpha-3→alpha-2, currency and macro-region tables |
| `internal/ratelimit` | In-memory token buckets keyed per install or IP, with idle eviction |
| `internal/metrics` | Prometheus collectors on a private registry |
| `internal/reporting` | Optional Sentry client: errors, panics and job cron check-ins. Off without `SENTRY_DSN`; `scrub` strips request and user data |
| `internal/errs` | `errs.Close`, `errs.Rollback` for deferred cleanup |
| `observability/grafana` | Dashboard JSON |

Request path: metrics → `withRequestInfo` (256 KiB cap, gzip, raw bytes kept for the assertion, client IP) → OpenAPI validation → strict handler → `auth.Chain` → rate limit → `ingest.Prepare` → `store.WriteBatch` (idempotent on `batch_id`).

## Conventions

- Change the API in `api/openapi.yaml` first, then run `make generate`. CI fails when generated code drifts.
- Schema changes go in a new `internal/store/migrations/NNNN_name.sql`. Never edit a migration that has shipped. Views are defined in migrations too; replace them in a new migration.
- Write plain SQL through pgx. No ORM.
- Use stdlib first: `net/http` routing, `log/slog` JSON, `slices`/`maps`.
- Comments are sparse and explain why, not what. Every `//nolint` names the linter and the reason.
- Errors are wrapped with context. Sentinels (`store.ErrNotFound`, `auth.ErrUnauthorized`, `attest.Err*`) are checked with `errors.Is`.
- Tests use plain `testing`, no assertion libraries. HTTP tests go through `httptest` and the generated client, DB tests through `storetest.New(t)`, and tests never use the network. App Attest is tested offline with `attesttest` plus one real-device golden vector in `internal/attest/testdata`.
- Pin every third-party dependency to something immutable, with the human version next to it: GitHub Actions by commit SHA plus `# vX.Y.Z`, container images (Dockerfile `FROM` and `syntax`, compose, `storetest.Image`, BuildKit, the reaper pre-pull in CI) as `name:tag@sha256:...`, Go modules through `go.mod` and `go.sum`, and tools through `go install`/`go tool` so the checksum database verifies them. Update a pin by changing the digest and the version together.
- Every change ends green on `make lint test`.

### Commit messages

Follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/):
`<type>[optional scope]: <description>`.

**Types**: `feat`, `fix`, `chore`, `docs`, `test`, `ci`, `refactor`, `perf`,
`style`, `build`, `revert`. Use the package name as the scope where it fits,
e.g. `fix(store): …`. The body explains why. PR titles follow the same format,
since they become the squash-merge commit.

## Privacy rules (enforced in code and review)

- Never persist or log IPs, User-Agents, request headers or request bodies. There are no per-request access logs. Log a key id only through `auth.ShortHash`.
- Send Sentry only errors, stacks and fixed tags (`route`, `job`). Never put anything request- or user-derived on a Sentry scope; `reporting.scrub` and its leak test are the backstop, not the plan.
- Properties are enum-like only (see `ingest.checkValue`). Don't loosen this without a reason in the PR.
- Consent is stored only as daily aggregates. Unknown apps get the same 204 as known ones.
- Anything new keyed by `install_id` or `user_id` must be handled in `anonymize`, and the no-leftovers test must cover it.
- Country-level views fold small cells (`settings.display_k`).

## Open items

- A golden assertion vector from a real device. The attestation golden vector is real, but assertion verification is so far proven only against minted keys.
- The custom golangci-lint `maxcomments` plugin used in other services isn't wired in yet. `.golangci.yml` uses the standard v2 binary.
