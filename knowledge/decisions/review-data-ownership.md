---
type: Decision
title: Review stack data ownership
description: Review stack cleanup requires a scoped session path, matching marker and matching container label.
status: stable
owners: [oss-runtime]
code_refs:
  - scripts/review/devstack.sh
  - scripts/review/test-ownership.sh
  - scripts/manual-review/review.sh
  - scripts/manual-review/ownership-check.sh
  - .github/workflows/review-ownership.yml
sources:
  - title: Review harness
    resource: ../../scripts/review/README.md
---

# Choice

Single-stack review sessions own a direct named child under the user's review
cache. The path must resolve within the user home and match the session name;
unmarked directories are not adopted. A marker and matching Docker
label establish ownership before stopping or explicitly cleaning a session.
Ordinary down preserves its files. Listeners bind to loopback.

The controller-only profile uses the same ownership and teardown rules. It
seeds the admin account and starts without a Docker socket, game or renderer.

The optional renderer sidecar carries the same session ownership label. Both
start and teardown inspect the sidecar, verify that label and remove only the
inspected immutable container ID; a name collision without the expected label
is a hard refusal, never a removal or replacement. A disposable fake-docker
fixture covers the refusal and ID-only removal paths.

# Consequences

Old unmarked sessions require a deliberate migration; they are never silently
removed. New dual sessions require an equivalent revision-bound marker and
matching container labels. Their health and admin bootstrap requests are
bounded and go directly to loopback, bypassing host proxy and curl settings.
Teardown checks both immutable container IDs before
removing either. Dual reset validates both instance paths before stopping
anything, then deletes only the marked session's a/b instance data after
revalidating ownership. Source checkouts and neighboring sessions survive;
symlinked instance paths are refused. Down always preserves data, and up
refuses to replace a mismatched worktree. This does not establish lifecycle or
gameplay acceptance.

Single-profile seeding waits for asynchronous container creation to finish
before starting its fixture. Error/unhealthy states and a bounded readiness
timeout fail setup; they cannot produce a ready URL.
Fresh starter game ports are selected from a bounded free-port range beginning
at 25585 by default, with an explicit per-session override, so reviews do not
occupy the ordinary development/test game port.
