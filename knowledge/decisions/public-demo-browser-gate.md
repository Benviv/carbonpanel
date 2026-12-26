---
type: Decision
title: Public demo browser gate
description: A disposable gate owns the demo coverage matrix, same-origin static request allowlist and atomic baseline/artifact/public eligibility.
status: draft
owners: [oss-runtime]
code_refs: [scripts/demo-gate, scripts/review/browser.mjs]
sources:
  - title: Gate guide
    resource: ../../scripts/demo-gate/README.md
---
# Decision

The public demo's browser evidence is produced by `scripts/demo-gate`, separate
from the demo build and from the authenticated review profiles. It reuses the
pinned Playwright driver, serves an existing artifact from a loopback static
origin, and records requests, sockets and CSP refusals. It supplies no handlers
or fixture backend.

One allowlist module is shared by the disposable host and the browser capture:
same-origin navigations and declared static/data types pass; external origins,
native WebSockets, reserved backend prefixes, credentials, mutations and
extensionless fetches fail. The host hashes the artifact's inline SvelteKit
bootstrap scripts for its CSP rather than allowing `script-src 'unsafe-inline'`.
Seeded violation fixtures prove the gate rejects each class, so a green run is
not merely "no observations".

The coverage matrix is generated from the SvelteKit route tree and protobuf
contracts; regenerating it is the drift check. Routes carry a stable content
probe selector rather than copy text. `registrations.mjs` resolves the demo
adapters into the handlers they mount: `modeled` requires that registration,
`unavailable` requires its absence, and an explicit typed refusal is registered
and therefore modeled with evidence saying it refuses. Non-pending evidence
names a repo path and exact handler anchor; a missing path, wrong anchor or
stale registration fails. No checked-in method may remain `pending`.

Eligibility is atomic per stage: `baseline` needs harness/matrix evidence, while `artifact` adds first visit,
badge, deep links, keyboard create, write read-back, two visitors, reset-by-name, reserved-path refusal,
storage and responsive checks. It is judged against an explicit expected id set derived from the matrix,
so stage presence alone cannot pass: blank ids and artifact rows without the digest block, and reports count
considered rows apart from out-of-target rows. Identity requires present, non-empty, equal `demo.json`/`version.json` versions (and `demo-manifest.json` when set) plus rendered `[data-demo-banner]` provenance `Source <head12>` at desktop width, so restamped JSON cannot pass
while the SPA shows another revision. Routes end with zero external requests and
socket attempts; dynamic samples resolve seeded content, including the opaque
`w1.` key, and the host serves it and extensionless routes as the SPA shell while
missing assets, traversal and reserved prefixes stay JSON refusals. Probes reject
app-level errors; `public` adds manifest/head identity and zero pending methods,
and missing, failed or skipped checks block the stage.

# Alternatives

Embedding handlers would validate our own fixture; a hand-maintained route/RPC list
would drift; a live controller would make the gate non-disposable and unable to
run before the demo exists. A service-worker-only check would miss first-load and native-socket attempts.

# Consequence

The demo build must expose a manifest, visible demo badge, reset control, seeded
start/stop actions and theme attributes (observable hooks, not an implementation).
Publishing belongs to artifact/promotion; baseline evidence never substitutes for artifact or live acceptance.
