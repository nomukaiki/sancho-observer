# Security policy

## Supported versions

Sancho is pre-1.0. Security fixes go to the latest release and `main`.

## Reporting a vulnerability

Please **do not** open a public issue, pull request or discussion.

Report it privately through GitHub:
**Security → Report a vulnerability** on this repository
([private vulnerability reporting](../../security/advisories/new)).

Include what is affected (service, version or commit), how to reproduce it, and the
impact you expect. We aim to acknowledge reports within 3 working days and to agree on a
disclosure date with you once a fix is ready.

## Scope

In scope: the collector, monitor API, exporter, migrations, web UI, protocols and the
deployment configuration in this repository. Hosted services run by third parties on top
of Sancho are out of scope here; report those to their operators.

See the security notes in [docs/architecture.md](docs/architecture.md) for how a
deployment is expected to be configured (admin token, TLS, which services to expose).
