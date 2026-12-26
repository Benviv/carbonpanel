# Public demo browser gate

An independent, disposable gate for the public Carbon Panel demo. It owns the
coverage matrix and the browser/transport checks that decide whether a demo
artifact may be called eligible; it does not own the demo implementation, a
mock backend, publication or the homepage entry point.

The gate never starts a Go controller, Docker, a real Panel database or any
live environment. It serves an existing static directory from a loopback-only
disposable origin and records what the browser actually did.

## Run

```sh
# Regenerate the matrix after a route or RPC change.
node scripts/demo-gate/run.mjs --update-matrix

# Baseline: no demo build exists. Proves the gate itself fails closed.
node scripts/demo-gate/run.mjs --self-test

# Artifact: a compiled production demo directory.
node scripts/demo-gate/run.mjs --artifact tmp/demo-build \
  --head "$(git rev-parse HEAD)" --target artifact

# Promotion: the same artifact evaluated for the public stage (head and
# coverage matrix included).
node scripts/demo-gate/run.mjs --artifact tmp/demo-build \
  --head "$(git rev-parse HEAD)" --target public

# `--artifact` is required for a run. `--target` defaults to `artifact`;
# `--target artifact` and `--target public` both require it. `baseline` is not
# a runnable target: baseline evidence comes from `--self-test`.

# Unit and browser tests for the gate itself.
node --test scripts/demo-gate/
```

## Pull-request contract

`.github/workflows/public-demo-contract.yml` runs on pull requests and main
pushes that touch the demo package, gate, build selectors, route tree, protobuf
contracts or the artifact lane. It runs the Python artifact tests and the
non-browser `node --test` unit suites (everything except the browser-backed
`gate-browser.test.mjs`), builds `web/carbon-panel/demo-build` with
`CARBONPANEL_BUILD_PROFILE=demo`, installs the pinned Chromium harness, runs
`run.mjs --artifact web/carbon-panel/demo-build --target artifact --head
"$(git rev-parse HEAD)"`, and uploads
`tmp/demo-gate-output/` as evidence. The lane is read-only and never deploys or
publishes.

The browser driver is the locked Playwright package already used by
`scripts/review`; install it with `node scripts/review/setup-browser.mjs`.
Evidence is written to `tmp/demo-gate-output/<timestamp>/` (`gate.json`,
`report.md`, `browser.json` when a browser ran, and screenshots). `--out`
overrides the directory. Exit code is `0` when the requested stage is eligible,
`1` when it is not, `2` on a setup error (for example no artifact directory,
`index.html` missing, or `--artifact` combined with `--target baseline`).

## Stages and atomic eligibility

| Stage | Required evidence |
| --- | --- |
| `baseline` | Static-origin contract, request allowlist, every seeded violation rejected (including a request that arrives after initial idle), two-context isolation, no credentials, generated matrix exactly in sync with routes and protobuf contracts, and every modeled/unavailable declaration matching a resolved service registration. |
| `artifact` | Baseline plus: anonymous first visit, visible demo badge, the rendered banner provenance paragraph `Source <head12>` matching the compiled bytes, every route direct-loads and shows its content probe, a real create journey submitted from the keyboard (focus `Previous`, `Tab` to the `Create Server` submit, `Enter`) with detail and inventory read-back, a representative write reads back, two visitors stay independent across reload and a fresh context never sees the created server, reset by name removes the created server and restores the seed, reserved paths fail closed, no cookies or token storage, desktop/narrow and light/dark render without overflow, and every navigated route has a settled network window with zero external requests and zero socket attempts. |
| `public` | Artifact plus: every generated method has a modeled or explicitly unavailable disposition and the manifest source commit still matches the head under promotion. |

Eligibility is atomic: the run is judged against an explicit expected id set
derived from the same matrix configuration the gate consumes, not against
whatever the run happened to record. Every expected check must be present and
`passed`, every considered row must carry an id, every considered non-baseline
row must carry the artifact's computed digest, and the manifest must name that
digest. Public rows are excluded during an artifact-target run: they are not
considered and their digests are not checked. A missing, blank, failed or
skipped check makes the whole target ineligible; there is no partial pass. The
report counts considered rows against the target and lists out-of-target rows
separately. See `eligibility.mjs` and `eligibility.test.mjs`.

## What the baseline proves

- `static-origin.mjs` is the host contract: loopback only, `GET`/`HEAD` only,
  SPA fallback for extensionless UI routes (including under a dotted parent such
  as `/foo.bar/baz`) and the opaque dot-bearing `w1.` world key, JSON `404` for
  reserved prefixes, missing assets, dot-bearing final segments and traversal,
  refusal of NUL/ambiguous encodings, no CORS, `nosniff`, and a restrictive CSP.
- `allowlist.mjs` is the single request policy: same-origin navigations and
  declared static/data types are allowed; external origins, native WebSockets,
  reserved backend prefixes, `Authorization`/`Cookie`/URL credentials, mutations
  and extensionless fetch/XHR are violations.
- `fixtures/` contains one clean page and one page per violation class. The
  self-test fails unless every violation page is rejected. A host CSP refusal is
  read from `securitypolicyviolation`, and a native `WebSocket` is recorded at
  construction, so a blocked attempt is still evidence and not a silent pass.
- A second browser context starts at the seed and cannot see the first context's
  write; neither context receives cookies.
- `matrix.json`/`matrix.md` regenerate byte-for-byte from
  `web/carbon-panel/src/routes` and `proto/carbonpanel/v1`. A new or renamed
  route or RPC fails the gate until the matrix is regenerated and the
  disposition is decided. Each route's `probe` is a stable selector (usually a
  `data-testid`) or an attribute selector, never copy text. Dynamic-route
  samples must resolve to real seeded content; `matrix.json` names the opaque
  `w1.` world key and the canonical Studio `sample` pack rather than a
  guaranteed-invalid path. A probe must identify that content: the Studio probe
  waits for the loaded pack heading, and a route that renders an app-level
  `role="alert"` error state (for example "Failed to load modpack project" or
  "This modpack is not available in the public demo.") fails even when the outer
  shell returned `200`.
- `registrations.mjs` resolves the public-demo `boot.ts` and package
  `register.ts` adapters into the handler names they actually mount. A modeled
  declaration must be present there; an unavailable declaration must be
  absent. An explicit typed refusal handler is registered, so it is modeled
  with evidence that says it refuses, while unavailable means Connect's
  unregistered `Code.Unimplemented` path. Unresolvable registration code fails
  closed rather than being assumed mounted.

## Demo build contract

Artifact mode serves prebuilt bytes: `--artifact` points at a directory that was
already compiled and stamped, and the gate never rebuilds, restamps or otherwise
changes it. What the gate reads is what a host would serve.

The gate drives the real artifact and supplies no handlers, data or mock
transport. A build that wants artifact-stage coverage must provide:

- `demo-manifest.json` at the artifact root:
  `sourceCommit` (40-character SHA), `buildProfile` (one of
  `demo`, `public-demo`, `nightly-demo`), and `assetDigest` (SHA-256 over
  sorted records of `path NUL file bytes NUL`). The digest excludes exactly the
  two identity manifests — `demo-manifest.json` and, when packaging has added
  it, `public-demo-manifest.json` — and no other file. The list is the explicit
  `artifact.manifestFiles` contract in `matrix.json`, validated against
  `artifact.mjs`; it is never inferred from directory contents, and a missing,
  extra, reordered or duplicated entry fails the gate.
  `scripts/web-demo-build.sh` stamps this file through
  `scripts/demo-gate/write-manifest.mjs`.
- `demo.json` at the artifact root repeating the source commit
  (`sourceRevision`, a 40-character SHA), the build profile and a non-empty
  `version`; `version.json` at the root carrying the same non-empty `version`.
  Both versions must be present and agree with each other, and both must agree
  with `demo-manifest.json:version` when that field exists. A missing or empty
  version is an explicit failure, never a skipped comparison.
- `[data-demo-banner]` visible on every route with a provenance paragraph
  reading `Source <first 12 characters of sourceCommit>` at widths of at least
  640px. The gate asserts the rendered text, so JSON agreement alone is not
  enough: an artifact whose compiled bytes show a different revision than
  `--head` fails even when `demo.json`, `version.json` and `demo-manifest.json`
  were restamped to agree.
- `[data-demo-badge]` containing the configured text (`Demo`), always visible.
- `[data-demo-reset]` which cancels pending demo work and restores the seed.
- On `/servers`, seeded stopped servers expose `button[title="Start"]` and
  running servers expose `button[title="Stop"]`; starting one is the
  representative write used for read-back, isolation and reset.
- `html[data-carbon-theme="light|dark"]` follows the emulated colour scheme.
- A link for every dynamic route, or `artifact.routeSamples` in `matrix.json`.
  A sample must resolve to seeded content (for example the opaque `w1.` world key
  and the canonical `sample` Studio pack), not merely return HTTP 200.
- For probed routes, the stable selector in `matrix.json`'s route `probe` (for
  example `[data-testid="showcase-players-content"]`) must be visible after the
  route loads. The world view probe also requires
  `data-demo-world-state="ready"`, so an invalid world key fails the gate. The
  Studio detail probe requires the loaded pack heading; an app-level
  `CarbonErrorState` (including the public-demo refusal) fails the route.

These hooks and the mutation scenario are configuration in `matrix.json`'s
`artifact` block, preserved by regeneration. They are the minimum observable
contract; the gate does not prescribe implementation. Failures name the missing
hook or link.

## Matrix maintenance

`matrix.json` maps every navigable route and every generated service method,
with stream kind, status and evidence. Statuses are `pending`, `modeled` or
`unavailable`; every method in the checked-in matrix must have a non-pending
status, and non-pending evidence must start with a repo-relative path to the
concrete handler or fail-closed guard, optionally followed by `#function`. A
`modeled` method names the typed handler that is actually registered. An
`unavailable` method has no registration and names `transport.ts`'s fail-closed
`Code.Unimplemented` path plus a short reason. A registered handler that
explicitly refuses is `modeled`: the disposition says a typed handler exists,
and its evidence says the handler refuses rather than pretending to succeed.
Declarations are recorded in `declarations`, keyed by `Service.Method`:

```json
"declarations": {
  "ServerService.ListServers": {
    "status": "modeled",
    "evidence": "web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.listServers"
  },
  "NodeControlService.CreateEnrollment": {
    "status": "unavailable",
    "evidence": "web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler; Connect fails closed with Code.Unimplemented (live enrollment is outside the synthetic boundary)"
  }
}
```

A declaration that does not match a generated method fails validation, so a
rename cannot leave a stale exemption. Evidence whose referenced path no longer
exists also fails validation. `public` eligibility stays blocked while any
method is `pending`. Do not hand-edit the generated method or route tables; run
`--update-matrix`.

## Limits

- Baseline fixtures prove the gate rejects a known-bad page; they do not prove
  a demo build is correct.
- Artifact runs serve an existing compiled directory; they do not build, publish,
  promote or roll back it, and they do not check the homepage CTA.
- The disposable origin is a host-contract fixture, not the production CDN.
- Browser coverage is Chromium with the pinned review driver; other engines and
  assistive-technology acceptance are separate evidence.
- Modelled bytes, provider content, real Minecraft behavior and hosted-service
  isolation are outside this gate. Claim live acceptance only from the intended
  channel.

## Files

| File | Purpose |
| --- | --- |
| `allowlist.mjs`, `allowlist.test.mjs` | Request policy shared by the host and capture. |
| `static-origin.mjs`, `static-origin.test.mjs` | Disposable loopback static host contract. |
| `artifact.mjs`, `artifact.test.mjs` | Deterministic artifact digest and manifest validation. |
| `capture.mjs`, `capture.test.mjs` | Playwright request/socket/CSP observation, settled-network window and per-route traffic classification. |
| `registrations.mjs`, `registrations.test.mjs` | Static resolution of the mounted public-demo handlers and declaration drift comparison. |
| `inventory.mjs`, `matrix.json`, `matrix.md` | Generated route and RPC coverage matrix. |
| `eligibility.mjs` | Atomic stage predicate. |
| `run.mjs` | CLI, self-test fixtures, artifact journey and reports. |
| `fixtures/` | Clean and violation pages used only by the baseline self-test. |
