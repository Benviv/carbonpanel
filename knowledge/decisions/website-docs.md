---
type: Decision
title: Website and documentation publication
description: Publish the homepage and commit-pinned application documentation as one Pages artifact with independent presentation.
status: stable
owners: [oss-runtime]
code_refs: [.github/workflows/landing.yml, .github/workflows/docs.yml, docs/website-source.json, docs/maintained-guides.json, docs/version-index.json, docs/adr/0045-version-contract-and-multi-version-docs.md, docs/adr/0050-maintained-operational-guides.md, scripts/version_contract.py, scripts/maintained_guides.py, scripts/test_maintained_guides.py, scripts/version_bump.py, scripts/openapi_version.py, scripts/test_openapi_version.py, scripts/browser_version_check.py, scripts/test_version_contract.py, internal/rpc/handlers/openapi.go, docs/carbon-panel, docs/design-system, docs/carbon-panel/src/components/SocialHead.astro, landing/assets, web/carbon-panel/src/lib/design-system/tokens.css, scripts/build_website.py, scripts/check_website.py, scripts/generate_social_cards.py, web/carbon-panel/homepage-fragments]
sources:
  - title: Website publishing
    resource: ../../docs/website-publishing.md
---

# Parts

- [Website and documentation publication — Decision](website-docs-decision.md) — The homepage and documentation share one artifact. Only the website deployment
- [Homepage entry paths and channel-neutral metadata — Decision](homepage-entry-paths.md) — Two hero entry paths, subordinate sample controls, no version claim.
- [Website and documentation publication — Decision (part 2)](website-docs-decision-2.md) — reserve artwork space with viewport-relative percentage padding on that
- [Website and documentation publication — Rationale + Verification](website-docs-rationale.md) — Independent Pages deployments overwrite one another. A single artifact preserves
- [Public roadmap aggregate boundary](public-roadmap.md)

The combined artifact carries Carbon Desktop's legal pages and public Entra
proof. Pages uploads retain the proof's dot-directory. The website build excludes
other hidden paths from the generated artifact.
Stable publication checks that these public files match the trusted dispatch
revision so older release targets cannot remove or revert them.

Release-specific docs corrections can replace authored pages and examples
from `docs/stable-backports/<tag>/` or `docs/nightly-backports/<commit>/` in
the matching website snapshot. When two verified Nightly revisions need the
same effective docs, `docs/nightly-backports/aliases.json` can point both to
one backport after comparing the rendered inputs for both pins. The backports
and aliases are part of the docs-only presentation fingerprint. The pinned application, schema and image identity
come from the qualified product build.

The maintained Proxmox guide links to the released controller CT archive,
checksum and package receipt, and identifies the matching public GHCR artifact.

Nightly and immutable docs with a matching Stable route use that route as their
search canonical. The browser publication check verifies that both editions
remain accessible and that their duplicate roots stay out of the sitemap.
The website build rewrites legacy project URLs to the transferred repository
when it renders pinned documentation, preserving the linked commit or tag.
Release probes identify themselves as Carbon Panel publication clients when
fetching public Pages artifacts through Cloudflare.
Artifact qualification checks the exact Nightly GHCR reference alongside the
commit and digest, including when a site-only build preserves a live receipt.

The Pages artifact owns the homepage resource CSP and referrer metadata.
Cloudflare owns HTTP response policy for the website host. Keep the demo
origin and anonymous static artifact consumers outside website session policy.
The separate, disabled docs CSP pilot applies report-only to exact docs paths.
Verify inline script hashes from the approved Pages artifact before enabling it.
The website CI validates generated OpenAPI documents and local link targets.

Fresh documentation builds require the deferred same-origin version switcher
and reject inline change handlers. The Nightly staging transaction validates
its freshly generated candidate separately from the byte-verified prior site
that it preserves.
