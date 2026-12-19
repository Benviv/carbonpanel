# OSS-457 reconciliation verdict

Head: `675e4b0ae777a2448105a6690b95c8074f5b8b01` (main)
Scope: datapack Enter submission + "remove the legacy World View tab" (OSS-457)

## Verdict

**No code change is warranted, and no route or link should be deleted.**
OSS-457 is a mixed ticket:

- The datapack Enter fix is **already shipped** and covered by a test that passes at this head.
- The removal of `/worlds` routes and the map share link was **superseded by an explicit product
  decision**: the merge that reconciled the branches kept the routes, and the follow-up commit
  restored the page presentation. The routes and link are present and functional at this head.
- The "legacy World View tab" removal is **already shipped**: the server detail page has one
  `World` tab and opens World View as a dialog; there is no duplicate tab.

Only `docs/audits/oss457-worlds-route-verdict.md` is committed with this report. The route
disposition below is evidence for the owner's delete-vs-amend call, which remains open (see
"Reconciliation with the prior coordination audit"); this report does not decide it.

## 1. Datapack Enter fix (shipped, tested)

`web/carbon-panel/src/lib/components/datapack-search.svelte:94-101`:

```ts
function onkeydown(event: KeyboardEvent) {
    if (event.key === 'Enter') {
        // Stop implicit <form> submission: this input can sit inside the
        // create-server wizard form, and Enter must only trigger a search.
        event.preventDefault();
        search();
    }
}
```

The handler both cancels the implicit submit and runs only `search()`.

`web/carbon-panel/src/lib/components/datapack-search.test.ts:12-19` asserts the Enter branch calls
`event.preventDefault()` before `search()` and stays keyed to `Enter`:

```ts
/function onkeydown\(event: KeyboardEvent\) \{[\s\S]*?event\.preventDefault\(\);[\s\S]*?search\(\);[\s\S]*?\}/
```

## 2. `/worlds` routes exist and render

- Index: `web/carbon-panel/src/routes/worlds/+page.svelte` — real page with
  `CarbonPageHeader title="World View"` (`:188`), target rows keyed by `targetHref(target)`
  (`:326-339`), and the `resolve('/worlds/[server]/[world]', ...)` link builder (`:164-171`).
- Detail: `web/carbon-panel/src/routes/worlds/[server]/[world]/+page.svelte:7-9` renders
  `WorldViewWorkspace serverId={page.params.server} worldKey={page.params.world}`.
- Rendering is client-side (`web/carbon-panel/src/routes/+layout.ts:1-3`: `ssr = false`,
  `prerender = false`), so the dynamic route is resolved by the SPA router rather than a
  prerender entry; it is not a static-file 404.
- The index page has its own source test at `web/carbon-panel/src/routes/worlds/stale-refresh.test.ts`
  (last-good rows, dismissible stale banner, single retry path), and the detail route keeps
  `scoped-auth.test.ts` beside it.

## 3. "Copy map link" exists and produces a working link

- Control: `web/carbon-panel/src/lib/components/worldview/NativeMapViewport.svelte:843-849`
  (`{#if mapLink}` → button "Copy map link"), handler at `:491-498` writes
  `mapLink(block, activeDimension)` to the clipboard.
- Prop: declared at `NativeMapViewport.svelte:74` and passed by the workspace at
  `WorldViewWorkspace.svelte:1084`.
- Link construction: `WorldViewWorkspace.svelte:273-284` resolves
  `/worlds/[server]/[world]` with `serverId` and the opaque URL-safe `effectiveWorldKey`
  (`world-ref.ts` encodes `w1.<base64url>`; no slashes), then sets `x`, `z`, and
  `dimension`.
- Target route consumes exactly those params: `WorldViewWorkspace.svelte:230-234` reads
  `dimension` via `parseNativeDimensionParam`, `:268-270` reads `x`/`z`, and the detail route
  passes the path params through (above). The server dialog passes the same encoded key:
  `server-ui/ServerWorld.svelte:504-519` uses `encodeWorldKey`, and
  `routes/servers/[id]/+page.svelte:222-227` stores it in `?map=`.
- The copied-link contract is covered by
  `web/carbon-panel/src/routes/worlds/[server]/[world]/scoped-auth.test.ts:123-142`:
  "a copied Nether map link carries dimension=nether" and map links/selector share one
  dimension mapping.

No dead end: the link points at an existing route that reads the parameters it emits.

## 4. No duplicate "World View" tab

`web/carbon-panel/src/routes/servers/[id]/+page.svelte:144-157` defines the server tabs and
contains a single world tab:

```ts
{ id: 'world', label: 'World', icon: Globe2 },
```

World View is opened from that tab as a dialog, not as a second tab:
`+page.svelte:1182` renders `<WorldViewWorkspace ... presentation="dialog" />` inside the map modal.
No `World View` tab id/label exists in the tab list.

This is also the shipped changelog statement at `web/carbon-panel/src/lib/changelog.md:49`:
"The legacy standalone World View tab is removed; the map lives in the server's World tab and the
library links there, and the map's shared link carries the selected dimension."

## History: why the removal must not be re-applied

- `8b523182d` (2026-11-23) removed the mapLink affordance from
  `NativeMapViewport.svelte` (including `copyMapLink` and the "Copy map link" button), deleted
  `routes/worlds/+page.svelte`, `routes/worlds/[server]/[world]/+page.svelte` and
  `routes/worlds/stale-refresh.test.ts`, and dropped the `'page'` presentation/breadcrumb from
  `WorldViewWorkspace.svelte`.
- `9af1164da` (2026-11-23) added the dimension-aware live-terrain work on top; the merge
  `9cb729f64` (2026-11-27) reintroduced the `mapLink` prop (its diff against its first parent
  adds `mapLink`), so the affordance was back before the main merge.
- `6244ab6d1` (2026-11-27, "Merge current main into the PR 729 Nightly batch") explicitly says:
  "Keep the current World View page routes while retaining the batch's native live-terrain
  viewport ... World View page presentation is restored in the follow-up commit." The merge kept
  main's route files.
- `26b7a4a47` (2026-11-27, "fix(worldview): keep the page routes after the main merge") is that
  follow-up: it restores `presentation?: 'page'`, the `World View` breadcrumb, and the
  "All worlds"/"Server maps" back link in `WorldViewWorkspace.svelte`.

So 8b523182d's removals are obsolete history, not the intended end state at this head.

## OSS-457 disposition

| Ticket part | Status |
| --- | --- |
| Datapack Enter searches instead of submitting the wizard | **Shipped** at `8b523182d`, intact at head, tested |
| Remove "Copy map link" | **Superseded** — reverted by `9cb729f64`/`6244ab6d1`; link is functional |
| Remove standalone `/worlds` routes | **Superseded** — routes kept by `6244ab6d1`, presentation restored by `26b7a4a47` |
| Remove legacy duplicate "World View" tab | **Already shipped** — one `World` tab; map opens as a dialog |

Remaining implementation for OSS-457: **none**.

## Focused tests run

From `C:/carbonpanel-wt/oss457-worlds-route/web/carbon-panel`:

```
bun test --conditions=browser --isolate \
  src/lib/components/datapack-search.test.ts \
  src/routes/worlds/stale-refresh.test.ts \
  "src/routes/worlds/[server]/[world]/scoped-auth.test.ts"
```

Result: `10 pass, 0 fail` across 3 files (bun 1.4.2).

A DOM-level run of `NativeMapViewport.dom.test.ts` and
`WorldViewWorkspace.native-dimension.dom.test.ts` could not start in this checkout because
`web/carbon-panel/node_modules` is absent (`Cannot find module '@happy-dom/global-registrator'`);
the source-level tests above are the runnable /worlds-route coverage here.

## Reconciliation with the prior coordination audit

The 2026-12-08 08:18 coordination pass classified the restored routes as a merge-integrity regression: commit 8b523182d deleted `routes/worlds/+page.svelte` and the server/world page, and restack merge 6244ab6d1 restored the pre-deletion blob. This document does not settle that conflict on its own. It records what is verifiably true at main (routes, Copy map link, single World tab and dialog all live and tested) and why deleting them now would remove a working, user-visible entry point.

Resolution path: the owner confirms whether OSS-457's removal acceptance still applies. If it does, the routes, the Copy map link and their source tests are removed in one reviewed change; if it does not, the ticket acceptance is amended to say the standalone routes stay and only the duplicate tab is removed. OSS-457 stays In Review until that call is made.

