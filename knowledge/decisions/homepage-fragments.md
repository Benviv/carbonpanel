---
type: Decision
title: Homepage UI fragments
description: Render real panel feature components as isolated, browser-local homepage examples.
status: stable
owners: [oss-runtime]
code_refs: [web/carbon-panel/homepage-fragments, web/carbon-panel/src/lib/components/fragments, landing/index.html, scripts/build_website.py]
sources:
  - title: Website publishing and fragment build
    resource: ../../docs/website-publishing.md
---

The homepage hero links to the full browser-local demo at
`https://demo.carbonpanel.dev/` on its own origin. The in-page controls still
open the embedded server example. Captions identify controls users can try.
Lifecycle actions update the activity summary in place. The log opens only
when a visitor expands it.

# Parts

- [Homepage UI fragments — Decision](homepage-fragments-decision.md) — The homepage reuses feature components consumed by the installed panel. It
- [Homepage UI fragments — Decision (part 2)](homepage-fragments-decision-2.md) — Prerendered declarative shadow roots contain the actual component HTML and
