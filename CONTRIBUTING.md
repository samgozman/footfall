# Contributing

Issues and pull requests are welcome. For anything bigger than a bug fix, open an issue first so we can agree on the approach.

## Setup

You need Go (the version in `go.mod`) and Docker.

```sh
make dev          # Postgres in Docker + the server on :8080
make lint test    # what CI runs; tests start Postgres with testcontainers
make generate     # after changing api/openapi.yaml
```

To run the DB tests against an existing Postgres instead of a container, set `FOOTFALL_TEST_DATABASE_URL` to a superuser URL. Each test gets its own database.

## Rules

- Change the API in `api/openapi.yaml` first, then run `make generate`. Never edit `internal/api/openapi.gen.go` by hand.
- Schema changes go in a new `internal/store/migrations/NNNN_name.sql`. Never edit a migration that has shipped.
- Write plain SQL through pgx, with no ORM. Use the stdlib first.
- Tests use plain `testing`, with no assertion libraries, and never touch the network.
- Pin every third-party dependency to something immutable: actions by commit SHA plus `# vX.Y.Z`, images as `name:tag@sha256:...`.
- Comments explain why, not what. Every `//nolint` names the linter and the reason.

## Commit messages

Follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/):
`<type>[optional scope]: <description>`.

Types: `feat`, `fix`, `chore`, `docs`, `test`, `ci`, `refactor`, `perf`, `style`,
`build`, `revert`. Use the package name as the scope where it fits, e.g.
`fix(store): count a flow once when it spans sessions`.

Each commit does one thing, and its body explains why. PR titles use the same format.

## Privacy

These rules are why footfall exists, so reviews enforce them:

- Never persist or log IPs, User-Agents, request headers or request bodies.
- Put nothing request- or user-derived on a Sentry scope.
- Properties stay enum-like. A change that loosens `ingest.checkValue` needs a reason in the PR.
- Anything new keyed by `install_id` or `user_id` must be handled in `anonymize`, and the no-leftovers test must cover it.

## Releases

Maintainers tag `vX.Y.Z` on `main` after updating [CHANGELOG.md](CHANGELOG.md). The release workflow publishes the image and the GitHub release.
