---
type: Decision
title: "Website and documentation publication — Decision (part 2)"
description: "reserve artwork space with viewport-relative percentage padding on that"
status: stable
owners: [oss-runtime]
sources:
  - title: Parent concept
    resource: website-docs.md
---
  reserve artwork space with viewport-relative percentage padding on that
  frame: it collapses the copy at ultrawide sizes. The mobile layout uses one
  content column above the terrain.
- The craft section raises its local grid contrast without changing the other
  homepage grids, and preserves the fade around the content frame. Its square
  grid uses both axes at every viewport size, with smaller cells and a full-width
  fade on mobile; the general mobile grid suppression does not apply here.
- A published release pin uses the release tag as its label. Any other commit is
  labelled a development snapshot. Do not infer a release from a package version
  or an inherited tag; the label names an explicit tag or the maintainer's
  snapshot choice.
- Every published page declares the full Open Graph and Twitter set: type,
  site name, title, description, URL, a versioned absolute 1200 by 630 image
  and its alt text. The homepage, documentation home and any page without a
  dedicated card share `landing/assets/og.png`.
- Prominent routes (documentation home, introduction, Docker Compose, API
  reference, design system) use a dedicated card. `check_website.py` rejects a
  page that is missing metadata, points at a relative or missing image, or lets
  a prominent route fall back to the shared card. Keep preview copy free of em
  dashes.
- Authored cross-page links must resolve under the pinned route. Site-root paths
  (for example `/getting-started/docker-compose/`) are rebased by the renderer;
  a lone `../` on a nested page resolves inside its own directory and fails.
  `scripts/check_website.py` resolves every internal link in the rendered
  artifact, including non-canonical candidate recovery builds.
- The combined Pages artifact generates its root `sitemap.xml` from every
  indexable published HTML route except the synthetic 404 page, with the
  deployment date as `lastmod`; utility pages with `noindex` are excluded.
  Website validation rejects missing or incomplete output.
- Current social cards are rendered from `assets/branding/social-preview.html`
  with the approved logo, homepage terrain and Plex fonts. The crop centers
  the lit doorway and nearby terraces so they read at thumbnail size. The website uses
  1200 by 630 PNGs; GitHub has a separate 1280 by 640 repository PNG and an
  independent upload setting. Regeneration must not alter the approved logo.
  The shared website card uses a dark left text gradient with an untinted
  right-hand view. Regenerate it independently of route and repository cards.
- At serve time, `internal/rpc/handlers/openapi.go` filters unmounted
  `carbonpanel.v1.NodeControlService` paths, its tag, and schemas reachable
  only from those paths out of `/api/v1/openapi.yaml`, while raw generated
  `schemav1.yaml` artifacts retain the full `carbonpanel.v1` contract.
