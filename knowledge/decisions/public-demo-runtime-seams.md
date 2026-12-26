---
type: Decision
title: Public demo runtime seams
description: Non-RPC guard policies, canonical fixture IDs and typed refusals keep the public demo navigable but unable to reach a real origin.
status: draft
owners: [oss-runtime]
code_refs: [web/carbon-panel/src/lib/public-demo/guard.ts, web/carbon-panel/src/lib/public-demo/ids.ts, web/carbon-panel/src/lib/public-demo/boot.ts, web/carbon-panel/src/lib/public-demo/content, web/carbon-panel/src/lib/public-demo/fleet, web/carbon-panel/src/lib/public-demo/proxy, web/carbon-panel/src/lib/public-demo/settings, web/carbon-panel/src/lib/public-demo/players, web/carbon-panel/src/lib/public-demo/studio, web/carbon-panel/src/lib/api/auth-persistence.ts, web/carbon-panel/src/lib/components/carbon/CarbonShell.svelte, web/carbon-panel/src/lib/components/server-ui/ServerTabPanel.svelte, "web/carbon-panel/src/routes/servers/[[]id]/+page.svelte", web/carbon-panel/src/routes/docs/api/+page.svelte, scripts/demo-gate/matrix.json]
---

# Choice

Guard seams have two policies. Fetch, XHR, resources, sockets and beacons stay strict: only same-origin static assets and registered local REST routes pass. Paths are decoded repeatedly and normalized before reserved-prefix checks (backslashes become separators, leading `//` cannot become an authority, prefixes match case-insensitively), so `/%61pi/...`, `/%2561pi/...`, `/%5Capi/...`, `//api` and `/API` fail closed.
Navigation is separate: same-origin UI routes reach SvelteKit; reserved prefixes, cross-origin targets and ambiguous encodings are blocked.
Native form writes, actionless forms, `sendBeacon` and detached anchor clicks are classified and recorded, including a submitter's `formaction`/`formmethod` override; the Navigation API cancels direct `location.assign`/`replace` to reserved paths.
Synthetic downloads use Blob URLs, and the demo session persists no credentials (`PERSIST_BROWSER_SESSION = false`).

The fixed banner publishes its height plus bottom gap as `--carbon-bottom-inset`; the shell reserves it as `margin-bottom` on `#carbon-main` so in-flow bottom-edge controls are not covered at rest. A stylesheet rule also uses the token as `scroll-padding-bottom`, which affects only focus and programmatic scroll operations (not at-rest position); the server page raises it with `max()` while its floating save bar is mounted so both bands coexist. The narrow Studio settings spacing, not the scroll padding, is what keeps the first-paint Save Settings button above the banner.
Narrow tab panels opt out of viewport-height inner scrolling, so a deep-linked Players roster shows its first row without an inner scroll while the page still scrolls through `#carbon-main`; ordinary builds set no inset and compute no extra scroll padding.
The server-detail deep-link effect resolves its panel inside `tick()` and retries on `requestAnimationFrame` (bounded to 1 s) until the lazily mounted panel exists, so the pass that flips `loading` to false cannot settle without starting the scroll tracker.

Fleet, settings and content share the OSS-516 canonical IDs (`demo-server-vanilla|paper|modded`, `demo-node-local|edge`), and boot handlers read the registered fleet instead of a second seed.
Settings resolve wizard-created IDs through that fleet, so they get the same default config categories, tasks and closed batch; reset drops them and unknown IDs stay `NotFound`. By-id task, execution and scheduler reads re-check fleet existence, so a deleted server's task, execution or next run stops resolving instead of surviving until reset.
A fleet start/restart/recreate notifies settings through `onServerRunning`, which commits only `NEXT_RESTART` batches, applying staged config and the typed memory runtime patch together; `AT_TIME`/`IDLE` stay staged and deleted servers fail closed. A successful publication invalidates the shared scheduled-batch view for that server only, so the dashboard card and configuration form re-read the applied or closed state without a route remount.
A publication refused by node capacity records the typed refusal while leaving the reviewed batch open; the error clears on a later successful publish, a discard, or another stage for that server. `ConfigService.UpdateServerConfig` returns the committed `batch_id`/`batch_revision` on every staging acknowledgement, so the panel joins the exact reviewed batch without a second read, in either stage order.
`ServerService.StageServerRuntimeUpdate` shares that one batch and revision fence: `NEXT_RESTART`/unspecified creates or joins it, staging the live allocation is a `staged:false` no-op, and a memory increase is admitted only when the owning node's `ListNodes` allocation plus the delta fits its limit (`ResourceExhausted` otherwise). Timed/idle windows, an apply time or idle minutes on next-restart, stale identity, empty or non-positive memory and unreadable runtime fields are typed refusals; retargeting a batch that carries a staged runtime patch is refused because it could only publish on the next restart.

Settings surfaces stay honest without inventing a backend. `UserService` and `RoleService`
expose bounded synthetic users, roles and a permission matrix; account, invite, enrollment,
deletion, role and permission mutations stay typed `Unimplemented` with disabled controls.
`/profile` reads a registered `AuthService.ListAPITokens` handler returning an empty bounded
list; the page and shell profile popup read `isPublicDemoSession`, state credentials are
unavailable, expose no dead control and keep token writes `Unimplemented`. Settings -> Auth
explains the synthetic session without an auth-config RPC, Logs returns a bounded seeded
transcript without polling or file-logging blame, and Routing/`GetServerRouting` stay
disabled/`NotFound`.

Content writes mutate the model: bind/unbind recomputes every revision's `bound` projection and datapack installs read back; mod browsing is read-only and mod installs stay unavailable.
Operations without a journal return typed `Unimplemented`/`valid:false`. Task IDs are scoped per server.
The map session uses the bundled `/demo/maps/demo-world.svg`. The fleet adapter also registers a deterministic Minecraft catalog and one modpack preset so the create-server wizard can finish a fake create that the Servers list reads back.

Players registers only PlayerService reads against a deterministic directory keyed by the canonical server IDs and fleet sample; stats, advancements and character deep data are synthetic snapshots, `server_id` scopes detail reads, and skins are bundled PNG face/skin/portrait/cape bytes.
Ban/kick/pardon/op/allowlist/bulk/undo/refresh stay unmapped as typed Unimplemented.
Studio REST registers pack list, create, import and read locally; indexer and sync are disabled and a create/import must read back.

See [Public demo Studio REST](public-demo-studio-rest.md) for pack list,
create/import read-back and disabled indexer/sync, and
[Public demo fleet honesty](public-demo-fleet-honesty.md) for metadata
`UpdateServer`, proxy reads and typed refusals.

# Alternatives

- A permissive policy and raw-pathname prefix checks let encoded paths look static.

# Consequence

The browser gate must serve the SPA fallback for UI routes, refuse reserved prefixes and missing assets, and observe no unexpected network requests. The `/worlds/:server/:world` uses in-app navigation because dotted last segments look like assets. `/docs/api` asks the session seam for the profile: the demo renders the static service/REST catalog with an honest notice and no Scalar frame, spec or font request; the ordinary build keeps the live viewer.
