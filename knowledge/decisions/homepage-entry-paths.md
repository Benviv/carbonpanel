---
type: Decision
title: Homepage entry paths and channel-neutral metadata
description: Keep Install and the hosted live demo as the hero's two ways in, with samples subordinate and no version claim.
status: stable
owners: [oss-runtime]
code_refs: [landing/index.html, landing/assets/styles.css, landing/assets/script.js, scripts/test_landing_page.py]
sources:
  - title: Parent concept
    resource: website-docs.md
---
# Decision

The homepage hero presents two entry paths: Install Carbon Panel and the hosted
live demo. The embedded server, Studio and update-batch fixtures stay visible as
interactive samples; their "Try the controls" jump lives in the hero footnote so
it does not compete with the two ways in. The jump still hydrates and focuses
the server fixture rather than only scrolling.
The navigation and footer link to the community at `discord.carbonpanel.dev` and
the public development roadmap.

On narrow screens the extra hero tint follows the copy and fades before the
interactive preview so the surrounding world stays visible. The carousel
shares one scene duration across autoplay, image movement and progress.
The homepage and its share card use IBM Plex Sans Semibold for the main
headline and Regular for the supporting lines.

The homepage names no release channel and must not hard-code a product version
in its metadata; channel identity belongs to the documentation version contract.
The FAQPage entry mirrors the visible questions and answers on the page.
