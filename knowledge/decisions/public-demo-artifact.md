---
type: Decision
title: Read-only public demo artifact
description: Exact-main, host-neutral demo packaging with an immutable manifest, live Nightly recheck and retained last-good rollback.
status: stable
owners: [oss-runtime]
code_refs:
  - .github/workflows/public-demo-artifact.yml
  - scripts/public_demo_artifact.py
  - scripts/cloudflare_workers_promotion.py
  - scripts/cloudflare_workers_version_upload.py
  - scripts/demo-gate/workers-static-host.mjs
  - scripts/test_public_demo_artifact.py
  - scripts/test_cloudflare_workers_promotion.py
  - scripts/web-demo-build.sh
  - scripts/demo-gate/write-manifest.mjs
  - docs/public-demo-artifact.md
sources:
  - { title: Public demo artifact contract, resource: ../../docs/public-demo-artifact.md }
  - { title: ADR 0059, resource: ../../docs/adr/0059-public-demo-nightly-artifact.md }
---

# Decision

- Only `CARBONPANEL_BUILD_PROFILE=demo` selects the publication build:
  `scripts/web-demo-build.sh` writes `web/carbon-panel/demo-build` and refuses a
  tree without `demo.json`/`demo-manifest.json`; the normal build refuses demo.
- `demo-manifest.json` is the browser-gate identity: schema
  `carbon-panel-demo-gate/v1`, source commit, build profile and the digest over
  sorted `path NUL bytes NUL` records. Packaging verifies it before and after
  adding `public-demo-manifest.json`; a stale or mismatched stamp fails closed.
- Packaging checks out a full 40-hex trusted-main commit, verifies exact-commit
  push CI, builds with an empty base/SPA fallback, and records green-CI evidence
  (run id, matching SHA, `push`, main ref, `completed`, `success`) plus Nightly.
- The publication manifest `asset_sha256` covers every compiled file except the
  manifest, with path, size and per-file hash; a deterministic ZIP sidecar pins
  all three hashes. Validation recomputes them and refuses tampering, traversal,
  symlinks, absolute paths, a non-empty base, a wrong profile/build/gate identity,
  or missing `index.html`, `version.json`, `demo.json` or `demo-manifest.json`.
- A build newer than the live Nightly is only a candidate. Promotion requires a
  fresh recheck that the candidate source is still the latest eligible Nightly;
  a newer Nightly makes it stale and a Nightly behind main holds it.
- Retain the prior qualified manifest, archive and receipt; the candidate must
  descend from it. On failure restore the retained bytes and revalidate, never
  rebuilding a historical SHA.
- Read-only packaging retains staged bytes and a decision, separate from Pages, Stable and registry writes.
  A pinned checkpoint ties retained bytes and public version to an acknowledged deployment. Missing checkpoints and stale Nightlies hold; malformed evidence fails.
- Cloudflare Workers activation requires explicit numeric 100% traffic, prefers
  deployment ids, rolls back only its candidate, and reconciles ambiguous
  rollbacks read-only; callers serialize; provider and public must agree.
- Version creation uploads verified assets and reads back the UUID and annotations through an injected transport.
  Worker-first routing uses one ASSETS binding, routes from the candidate Git commit and candidate-derived CSP hashes. The uploader reads executable modules from the trusted host commit and verifies that pin on version readback.

# Read next

- [Public demo build profile](public-demo-build-profile.md)
- [Public demo browser gate](public-demo-browser-gate.md)
- [Channel promotion gates](channel-promotion.md)
- [Split Nightly recovery](nightly-recovery.md)
- [Release](../workflows/release.md)
