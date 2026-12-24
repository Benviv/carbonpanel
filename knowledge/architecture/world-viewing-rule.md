---
type: Architecture
title: "Map viewing — Rule"
description: "WorldViewService observes worlds; it does not own them. A WorldRef"
status: stable
owners: [oss-runtime]
code_refs: [proto/carbonpanel/v1/worldview.proto, internal/worldview, internal/bluemapdiscovery, internal/rpc/services/module_bluemap.go, web/carbon-panel/src/lib/components/worldview, web/carbon-panel/src/routes/worlds]
sources:
  - title: Parent concept
    resource: world-viewing.md
  - title: Installed BlueMap discovery
    resource: ../../docs/adr/0040-bluemap-installed-module-discovery.md
---
# Rule

`WorldViewService` observes worlds; it does not own them. A `WorldRef`
identifies a library binding, a server-local level or a static tile snapshot —
a folder name is never an identity. Map overlays and the opt-in player
visibility flag are the only mutations, and both are audited. Teleport and
world/region operations stay on the existing server, config and file RPCs with
their own authorization.

The server preview and World tab share a map dialog. Loading labels identify the renderer phase. The built-in preview omits a routine badge and the dialog dates the newest visible chunk save when known.
The compass respects browser and panel reduced-motion preferences. Command feedback stays with Administration, where Pause and Resume autosave use the audited server command RPC after confirmation.
Without an explicit level, scoped GetWorldViewStatus resolves the active map. Standalone links still check only map
access. The catalogue requires a global read grant. Setup and unavailable
states do not mount an iframe.
A failed refresh keeps a valid last-known map and reports the error. The page
renews both built-in and renderer sessions before their deadline, hides expired
maps and retries temporary failures while the scope remains authorized. Read
denials and scope changes clear the current map session. Renderer changes
acquire a matching session before mounting the replacement map.

The native viewport reads saved terrain through a scoped session for the
dimensions the manifest lists. A dimension change keeps the camera and swaps
terrain; shared and copied links carry the selected dimension. The `/worlds`
list and `/worlds/[server]/[world]` routes stay the page-level entry points;
the server dialog complements them. Renderer readiness does not imply live players. The
native map also offers managed BlueMap setup with the existing authorization
and consent checks. Format checks and tiles share bounded workers. Deferred
inventory checks keep world links visible. Active lifecycle operations
temporarily refuse reads. The viewport bounds tile requests and aborts work
outside the current session, dimension or viewport. It identifies empty and
partial saves. Shared links carry coordinates and require the recipient’s
scoped read permission. The readonly map shows non-sensitive markers,
waypoints and points of interest for the selected dimension from scoped
ListMapOverlays results. The marker list centers offscreen points. A link
whose dimension is not served falls back to the served spawn and is applied
once when a refreshed manifest starts serving it; manual navigation keeps the
camera. A spent link is never replayed: a manifest that stops and later
resumes serving its dimension keeps the served-spawn fallback instead of
moving back to the link, and only clearing the URL link releases it for a
fresh visit. Administrative teleport runs in the selected dimension, so a
shared End or Nether link never teleports in the player’s current dimension.

Renderer traffic stays same-origin with short-lived keys and an AuthStore session
cookie renewed before each map session. Each asset read rechecks the server’s
map-read permission. Renderer endpoints stay private. Endpoint and renderer
failures have distinct states. Authorized commands remain available on saved
terrain or when the renderer is unavailable.
