# OSS-448 slice 6: World View terrain Live toggle defaults on server state

## Defect

`NativeMapViewport` initialised `live = $state(true)` unconditionally, so a
stopped/unknown server still scheduled 60-second terrain rechecks. Plan intent
(`docs/plans/live-terrain-and-save-flow.md:209-210`) is a Live toggle that
defaults on when the server is running.

## Plan reference

- `docs/plans/live-terrain-and-save-flow.md:209-210` - Live toggle defaults on
  when the server is running; off behaves like today.
- Unresolved UX question kept open: `docs/plans/live-terrain-and-save-flow.md:420`
  (Live TTL default 60 s vs 120 s and whether the Live toggle defaults on while
  a server is running - needs a UX pass against real save cadences). This
  change keeps that policy open by gating the default on server state rather than
  changing the cadence.

## Change

- `web/carbon-panel/src/lib/components/worldview/NativeMapViewport.svelte`:
  added optional `serverRunning` prop (default `true`, backward compatible) and
  initialised `live = $state(serverRunning)`. Control and manual "Refresh
  terrain" button remain enabled.
- `web/carbon-panel/src/lib/components/worldview/WorldViewWorkspace.svelte`:
  now accepts an optional `serverRunning?: boolean` prop (default `true`) and
  passes `serverRunning ?? <worldview-status derivation>` to the
  `NativeMapViewport` mount. The prop wins because the workspace's only
  production mount sits under `RendererState.NATIVE_AVAILABLE`, which the
  backend also reports for a stopped server (`internal/worldview/service.go`),
  so the old derivation was always true there.
- `web/carbon-panel/src/routes/servers/[id]/+page.svelte`: both
  `WorldViewWorkspace` mounts (preview card and map dialog) pass the real
  running/starting state:

  ```
  serverRunning={server.status === ServerStatus.RUNNING ||
  	server.status === ServerStatus.STARTING}
  ```

  `ServerStatus` was already imported from
  `$lib/proto/carbonpanel/v1/common_pb`.

- `web/carbon-panel/test/fixtures/native-map-viewport-host.svelte`: threaded
  `initialServerRunning` through for tests.
- `web/carbon-panel/src/lib/components/worldview/NativeMapViewport.dom.test.ts`:
  added coverage for `serverRunning=false` (Live off), `serverRunning=true`,
  and default (Live on).
- `web/carbon-panel/src/lib/components/worldview/WorldViewWorkspace.native-dimension.dom.test.ts`:
  the real-workspace mount asserts the native viewport's Live toggle defaults on
  without the prop and starts off when `serverRunning=false`.
- `web/carbon-panel/src/routes/servers/scheduling-ui.contract.test.ts`: source
  contract that both server-page mounts pass the
  `ServerStatus.RUNNING || ServerStatus.STARTING` expression.

No freshness/refresh cadence, saved-age text, or backend/RPC changes.

## Commands and results

From `web/carbon-panel`:

- `bun run check` -> 0 errors, 0 warnings (both tsconfigs).
- `bun run lint` -> prettier clean, eslint clean.
- `bun test --conditions=browser --isolate src/lib/components/worldview/` -> 24 pass, 0 fail.
- `bun test --conditions=browser --isolate src/routes/servers/scheduling-ui.contract.test.ts` -> 16 pass, 0 fail.
- `bunx prettier --write` on touched files.

## Residual

- A direct world link (`/worlds/[server]/[world]`) still mounts
  `WorldViewWorkspace` without server inventory, so it keeps today's Live-on
  default. Residual, not a regression.
- The viewport seeds `live` from `serverRunning` at initialisation only; a
  server starting or stopping while the map is open does not flip the toggle
  (init-only seeding).
- Physical-cluster Live behaviour against real save cadences is unverified;
  the UX pass at `docs/plans/live-terrain-and-save-flow.md:420` remains open.
- Manual-refresh-with-Live-off fetch coverage was not added as a stable
  component test (button does not render until visible tiles settle in the
  happy-dom harness); loader-level recheck behaviour is already covered by
  `native-map-loader.test.ts`.

## Exact head

`caf19d49883835548f3ad02c35107b621602c7d8` (wiring commit; the audit-note
update follows it)

Verdict: PASS
Verdict reasons: WorldViewWorkspace.svelte accepts and forwards `serverRunning`; both server-page mounts pass the real `ServerStatus.RUNNING || ServerStatus.STARTING` state; real-workspace DOM tests prove Live off for `serverRunning=false` and on by default; svelte-check 0 errors/0 warnings; lint clean; worldview suite 24 pass/0 fail; route contract 16 pass/0 fail; head `caf19d49883835548f3ad02c35107b621602c7d8`.
