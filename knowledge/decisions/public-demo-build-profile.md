---
type: Decision
title: Public demo build profile
description: The shared Panel app selects synthetic demo adapters only in a separate compile-time build.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/public-demo
  - web/carbon-panel/sveltekit.config.js
  - scripts/web-demo-build.sh
  - scripts/web-build.sh
---

# Choice

CARBONPANEL_BUILD_PROFILE=demo selects the synthetic RPC transport, session,
banner, persistence, download and WebSocket adapters through exact module
aliases. The build emits to demo-build, outside the ordinary embed tree.
The demo runtime registers local handlers and refuses unimplemented methods
without forwarding them to a controller.

# Boundary

The ordinary build refuses an inherited demo profile, ignores the retired
selector and checks that the normal output contains no demo markers. Its
transport, auth persistence and socket dependencies remain production adapters.
The demo profile preserves the shared Panel routes and does not change normal
support error copy or establish a normal Players redirect. Demo assets carry
an exact source stamp and manifest for downstream byte verification.
