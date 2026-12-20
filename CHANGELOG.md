# Changelog

All notable changes to this project are documented here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/). Before 1.0, a minor version may break the API or the schema.

## [Unreleased]

## [0.1.0]

The first public release.

- Ingest API for many apps, with App Attest attestation and assertions, and unattested installs flagged and rate-limited harder
- Sessions, screens and nested flows for rebuilding user journeys in SQL
- Home-country inference from location signals, with small country cells folded
- Consent stored as daily aggregates per source; withdrawal and identity retention anonymize installs
- Postgres storage with monthly partitions, rollups and a read-only `footfall_reader` role for Grafana and MCP
- Prometheus metrics, a Grafana dashboard, and optional Sentry error reporting
- Version reporting (`footfall-server --version`) and multi-arch release images with provenance and an SBOM

[Unreleased]: https://github.com/samgozman/footfall/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/samgozman/footfall/releases/tag/v0.1.0
