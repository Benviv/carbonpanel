---
type: Decision
title: Public demo runtime boundary
description: Demo runtime isolates sign-in, browser state, and preview interactions.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/public-demo
  - web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte
  - web/carbon-panel/src/routes/login/+page.svelte
sources:
  - title: Public demo build profile
    resource: public-demo-build-profile.md
---

# Session and persistence

The demo login route prepares the
synthetic session before reading callback parameters, then replaces the route
with the dashboard. Returning after sign-out restores the local operator
without reinstalling adapters. Ordinary login retains the OIDC exchange.

The public demo never reads or persists a browser session token. Startup
and reset remove stale auth entries and keys prefixed with `carbon-public-demo:`
from both browser stores. Unrelated keys survive.

# Preview interactions

The demo refuses server archive export during preparation and explains the
limitation in the dialog. It creates no download session and requests no
archive bytes.

The scheduled-update card listens for synthetic lifecycle invalidations only
in the demo profile. It reloads the current server when the demo publishes
its batch. Other servers and batches with later apply windows keep their
current card. The ordinary profile keeps its existing loads and explicit
refresh actions.

The fixed demo banner publishes its measured bottom inset. The shared shell reserves
that band for pointer and keyboard access to actions at the bottom of the page.
The fixed save and undo bar also reserves that inset on its outer wrapper.
Its existing viewport measurement includes the offset for form and toast
clearance. While an inset is present, the same observer tracks the shell
scrollport so a wrapping banner can move the bar without resizing it.
The ordinary profile leaves the inset unset, so the margin is zero.
After the save bar closes, the demo banner keeps notifications above its
reset control. While the bar is visible, its existing clearance owns that gap.
