# ADR 0059: Read-only public demo artifact from trusted main

- Status: Accepted
- Date: 2026-12-04
- Owners: oss-runtime
- Relates to: ADR 0041 (bounded trusted-main nightly), ADR 0052 (channel
  promotion gates), OSS-515, OSS-517, OSS-522

## Context

The public demo is a separately compiled browser-only variant of the SvelteKit
application. It must not share the installed Panel's authenticated transport,
demo seeds, credentials or Packet/Pages publication path. Its artifact also
must not assume a hostname or public route before a host is deliberately
selected.

The existing Nightly publisher already proves an exact main commit and a
dual-registry image digest. The public Nightly can still be behind main or have
an expired Pages rollback artifact, so a successful CI or CD run alone is not
evidence that a demo build is currently promotable.

## Decision

1. The demo is a separate compile-time build selected by
   `CARBONPANEL_BUILD_PROFILE=demo` through `scripts/web-demo-build.sh`, which
   writes `web/carbon-panel/demo-build`. Its distribution profile is named
   `public-demo`. The ordinary build refuses the demo profile and embeds only
   `web/carbon-panel/build`; packaging refuses a tree without the demo identity
   files, so the two outputs cannot be exchanged.
2. A read-only packaging lane checks out a full 40-hex trusted-main commit,
   verifies exact-commit push CI, builds the profile with an empty base path and
   the SvelteKit SPA fallback, and records the public Nightly receipt. It never
   deploys, moves a registry alias, creates a release, writes Pages/DNS or uses a
   deployment credential.
3. The build stamps `demo.json` (profile, source revision, version) and
   `demo-manifest.json` (gate schema, source commit, build profile and asset
   digest). Packaging verifies both against the pinned source and recomputes the
   gate digest over sorted `path NUL bytes NUL` records. The publication manifest
   is immutable with respect to compiled bytes: its `asset_sha256` covers a
   path-sorted list of every file except the manifest, including each file hash
   and size. A deterministic ZIP sidecar pins the archive, manifest and artifact
   hashes. Validation recomputes all of them and refuses path traversal,
   absolute paths, symlinks, a non-empty base, a wrong profile/build selection or
   gate identity, a missing entrypoint, version or demo identity file, and any
   post-package change.
4. The manifest records the live Nightly commit, digest, state and receipt plus
   `matches_source`. A build newer than the live Nightly is a candidate. Before
   promotion, a fresh recheck must show that the candidate source is still the
   latest eligible public Nightly; a newer Nightly makes it stale and a Nightly
   behind main holds it.
5. Promotion is not part of this lane. The last-good rollback design retains the
   prior qualified manifest, archive and receipt, requires the candidate to
   descend from that commit, and restores the retained bytes after a failed
   preview or verification. A historical SHA is never rebuilt to claim byte
   identity.
6. The lane is independent of the Stable scheduler, `pages-deploy`, the
   `/docs/candidate/<sha>/` path and every existing Pages writer. It uploads only
   a workflow staging artifact named `public-demo-<full-sha>`.
7. A separate activation adapter applies a promotion decision to a Cloudflare
   Workers Static Assets script. It pins the active deployment, requires the
   retained last-good version's supported `workers/message` metadata to match its
   archive and manifest digests, requires an explicit numeric 100% active
   percentage, preflights the uploaded candidate UUID against the candidate
   digests, activates it with the documented percentage strategy, and reads the
   deployment and public identity back. A commit-only `workers/tag` or the
   pre-annotation first legacy rollout is refused rather than treated as
   verified. A lost write response is observed before any rollback; rollback is
   scoped to the candidate still being active, prefers the acknowledged
   deployment id for ownership, and never overwrites an intervening deployment.
   An ambiguous rollback response gets a bounded authenticated read-only
   reconciliation (never a retried mutation) and is reported restored only when
   the provider deployment and public identity independently match the pinned
   version. Observe-then-write is not atomic, so callers must serialize
   promotions for one script.

## Consequences

A demo candidate can be built and audited for any exact successful main commit
without waiting for Nightly or touching production. It cannot be promoted merely
because packaging succeeded: the live Nightly recheck and retained last-good
artifact remain separate gates. The activation adapter is exercised only against
an injected transport; the live account, version upload, public origin and
propagation timing remain host-dependent and are not rehearsed here. Its writes
use the documented percentage strategy and disambiguate a lost response by
observing the active deployment; its ordinary read-backs are single-shot and
fail closed, so a slow propagation appears as a held promotion rather than a
silent success. Only an ambiguous rollback write gets the bounded read-only
reconciliation described above. Rollback is confined to the candidate, prefers
deployment ids when available, and refuses to overwrite an intervening
deployment, but observe-then-write is not atomic and callers must serialize
promotions for one script. The current stale Nightly or broken Pages rollback
baseline is reported as a held candidate, not repaired or masked by this lane.

Only `CARBONPANEL_BUILD_PROFILE=demo` selects the demo. The retired
`CARBONPANEL_PUBLIC_DEMO` selector is no longer read by the web configuration:
`scripts/web-build.sh` unsets an inherited value before invoking Vite and
refuses the demo profile, while `scripts/web-demo-build.sh` requires the demo
profile and unsets the legacy value. An inherited legacy value is therefore
ignored, never an alternate way to compile demo modules into `build`.
