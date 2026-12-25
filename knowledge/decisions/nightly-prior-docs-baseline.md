---
type: Decision
title: Nightly prior docs baseline after artifact expiry
description: When the artifact of the last successful Pages deployment is no longer retained, the Nightly transaction rebuilds its prior docs from that deployment's commit and compares them with the live site.
status: stable
owners: [oss-runtime]
code_refs:
  - .github/workflows/cd.yml
  - scripts/docs_publication_gate.py
sources:
  - title: Parent concept
    resource: channel-promotion-recovery.md
  - title: Release operations and versioning
    resource: ../../docs/releases.md
---

# Decision

- The Nightly transaction reads the prior docs before it decides anything: they
  carry the Stable identity, form the base of the probe site and are the
  rollback bytes. They come from the retained artifact of the last successful
  Pages deployment, checked byte for byte against the live site.
- Only when that artifact is no longer retained are they rebuilt, with the same
  `recover-prior-pages` gate command as the docs-only lane: from the
  deployment's exact commit, confirmed on `origin/main`, in a separate
  worktree, with the live Nightly and Stable identities, then compared with the
  live site.
- A deployment that published a probe or rollback artifact serves bytes built
  from an earlier commit. An expired one is never rebuilt and blocks the run. A
  failed rebuild or comparison also blocks it, before any write.
- A rebuilt baseline is a reconstruction and is never claimed exact. It is
  reported as a warning with `baseline_mode=reconstructed`.

# Consequence

- A same-commit Nightly rebuild deploys nothing, so it does not refresh the
  retained artifact. Without the rebuild, a quiet period longer than the
  retention window would block every later Nightly run until someone deployed
  Pages by hand.
- After expiry each run rebuilds the site once more until a real promotion
  deploys and uploads a fresh artifact.

# Read next

- [Channel promotion recovery and serialization](channel-promotion-recovery.md)
- [Maintained guide publication — Decision](maintained-guide-publication.md)
