---
type: Decision
title: Channel promotion gates
description: Exact-revision, dual-registry and qualified-stage gates for docs and OCI channel moves.
status: stable
owners: [oss-runtime]
code_refs:
  - .github/workflows/cd.yml
  - .github/workflows/landing.yml
  - .github/workflows/release.yml
  - scripts/release.py
  - docs/adr/0052-channel-promotion-gates.md
sources:
  - title: Channel promotion decision
    resource: ../../docs/adr/0052-channel-promotion-gates.md
  - title: Release operations and versioning
    resource: ../../docs/releases.md
---

# Decision

- A docs or OCI channel move needs an EXACT source revision pinned read-only
  from trusted `refs/heads/main`, a full 40-hex commit, and a successful
  exact-commit main CI result. A tag ref, short SHA or unauthenticated CI lookup
  fails closed.
- OCI qualification checks both Linux platform revisions at one verified
  digest. Stable verifies the exact release version on Docker Hub and GHCR.
  Both observed digests are inputs to the Stable transaction stage.
  Nightly stages a digest in GHCR without assigning a development tag, then
  rechecks both public Nightly aliases after promotion. Missing or conflicting
  source evidence refuses the channel move. Verification-only runs do not
  export to the registry.
- Docs qualification requires a schema_version 3 two-channel contract (`Stable`
  and `Nightly` only, no legacy doc snapshots, full-SHA pinned links) from the
  built site and exact site build validation. Stale docs never mask a candidate.
- A move is ONE qualified transaction: reject older candidates against the
  active receipt, verify the immutable GHCR image by the staged OCI digest and
  stage the exact docs artifact,
  confirm a public candidate marker at the non-active `/docs/candidate/<sha>/`
  route before any alias move, then confirm both registries and the live marker
  agree. A receipt records revision, digests, before/after aliases, docs hash,
  marker URLs, run IDs and timestamps. The final Nightly receipt uses fresh
  observations of both public aliases and hashes the served canonical marker.
- `nightly` advances on each successful main on BOTH registries at one digest
  with NO GitHub Release and no redundant `rolling` channel. Its revision lives
  in the published artifact, marker and receipt, never a tracked main file that
  would self-trigger CI. Canonical `carbonpanel-v*` images stay immutable.
- A Nightly rebuild at a different digest skips the Pages probe and alias move
  only when both multi-platform aliases and live docs verify the same prior
  binding for that commit. Recheck main and CI before reporting `already-bound`.
- The Hub-only nightly baseline is not a mandatory first revision; it seeds only
  through a recorded bounded bootstrap with dual-registry parity and a matching
  docs marker. No shipped workflow supplies `--bootstrap`.
- `latest` and `stable` move only from the verified stable digest; the occupied
  `carbonpanel-v2.0.0` and arbitrary/legacy tags never publish.

# Read next

- [Channel promotion recovery](channel-promotion-recovery.md)
- [Release](../workflows/release.md)
