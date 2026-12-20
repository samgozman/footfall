## What and why



## Checklist

- [ ] `make lint test` is green
- [ ] Commits and the PR title follow Conventional Commits (`type(scope): description`)
- [ ] API changes start in `api/openapi.yaml`, followed by `make generate`
- [ ] Schema changes are a new migration, and no migration that has shipped is edited
- [ ] Nothing new persists or logs IPs, User-Agents, headers or bodies, or puts request data on a Sentry scope
- [ ] Anything new keyed by `install_id` or `user_id` is handled in `anonymize` and covered by the no-leftovers test
