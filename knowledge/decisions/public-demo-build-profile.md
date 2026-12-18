---
type: Decision
title: Public demo build profile
description: The shared Panel app selects synthetic demo adapters only in a separate compile-time build.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/public-demo
  - web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte
  - web/carbon-panel/sveltekit.config.js
  - scripts/web-demo-build.sh
  - scripts/web-build.sh
  - scripts/demo-gate/artifact.mjs
  - scripts/demo-gate/write-manifest.mjs
---

# Choice

CARBONPANEL_BUILD_PROFILE=demo selects the synthetic RPC transport, session,
banner, persistence, download and WebSocket adapters through exact module
aliases. The build emits to demo-build, outside the ordinary embed tree.
The demo runtime registers local handlers and refuses unimplemented methods
without forwarding them to a controller. The demo login route prepares the
synthetic session before reading callback parameters, then replaces the route
with the dashboard. Returning after sign-out restores the local operator
without reinstalling adapters. Ordinary login retains the OIDC exchange.

The public demo never reads or persists a browser session token. Startup
and reset remove stale auth entries and keys prefixed with `carbon-public-demo:`
from both browser stores. Unrelated keys survive.

# Boundary

The ordinary build refuses an inherited demo profile, ignores the retired
selector and checks that the normal output contains no demo markers. Its
transport, auth persistence and socket dependencies remain production adapters.
The demo profile preserves the shared Panel routes and does not change normal
support error copy or establish a normal Players redirect. Demo assets carry
an exact source stamp and manifest for downstream byte verification. The
demo build binds its source to Git HEAD and resolves one UI version before
compilation. Repackaging must match the existing stamp. A failed scan stops
either build before it can report success.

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

The build-only CI contract verifies both build roots on the same disposable
runner and checks the demo identity and digest again after archive extraction.
Its retained output records the commit and package digest without qualifying
that build for deployment.
