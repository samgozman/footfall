# Security policy

footfall verifies App Attest and stores data about other people's devices, so security reports matter.

## Reporting a vulnerability

Report it privately through [GitHub's private vulnerability reporting](https://github.com/samgozman/footfall/security/advisories/new). Don't open a public issue.

Include the affected version or commit, the steps to reproduce, and what an attacker gains. Don't include real event payloads, IPs or install ids.

You'll get a reply within a week. Fixes go out from `main` first, and a tagged release follows.

## Supported versions

Only the latest release and `main` get fixes while footfall is below 1.0.

## In scope

- Bypassing App Attest verification or the unattested rate limits
- Reading or writing data across apps
- Anything that persists or logs IPs, User-Agents or request bodies, or leaks them to Sentry
- Getting past anonymization, withdrawal or the `footfall_reader` role's restrictions
