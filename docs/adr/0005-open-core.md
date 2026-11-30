# ADR 0005 — Open-source engine (Apache-2.0), hosted service in a private repository

- Status: **Accepted**
- Date: 2026-11-29

## Context
The owner wants Sancho to be an open-source project that others can use and contribute
to, and also to run a commercial hosted service. The hosted service needs a marketing
website, an operator admin area, hosted sign-in, plans and billing, none of which a
self-hosted team needs. Work on those had started on branches of this repository.

## Decision
1. **License: Apache-2.0** for this repository. Contributions use the **DCO** (`git commit
   -s`), no CLA: Apache-2.0 already lets the owner, and anyone else, build closed products
   on the engine, so no copyright assignment is needed.
2. **This repository is the engine**: protocols, collector, monitor API, exporter,
   migrations, web UI, SDKs, self-host deployment. **Organizations and tenant isolation
   belong to the engine** too: self-hosted teams need them, and isolation code benefits
   most from public review.
3. **The hosted service is a distribution in a private repository**: website, admin back
   office, hosted identity providers, billing, plan limits/quotas, production
   infrastructure. It depends on a tagged engine release as a Go module.
4. The engine stays extensible instead of carrying product code: Go packages live in
   `pkg/` (importable, previously `internal/`), and the monitor, collector and migrations
   expose hooks (middleware, Connect interceptors, extra routes, `collector.Verifier`,
   namespaced migration sets). See [open-core.md](../open-core.md).
5. Private work never lands in the public repository. The engine was published as a
   **new repository with a fresh history** (`sancho-observer`), so no earlier commit with
   hosted-only code is public. Engine parts of the earlier multi-tenancy work are
   upstreamed here as normal PRs.

## Consequences
- The Go API under `pkg/` becomes a public surface; pre-1.0 it may change between minor
  versions, with release notes. Protocols keep buf's wire-compatibility rules.
- A competitor may host the engine too. The hosted service competes on operations,
  hosted-only features and support, not on access to the code.
- Features that need a new hook are added here first, which keeps the private repository
  thin and pushes generally useful work upstream.
- Release tags are needed for the private repository to pin versions.
