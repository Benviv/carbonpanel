---
type: Decision
title: Mods browser target context
description: Opening the mods browser uses the same loader, Minecraft version and compatible-side context as later searches; providers without sides omit the side filter.
status: stable
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/features/mods/mods-browser-store.svelte.ts
  - web/carbon-panel/src/lib/components/mod-browser-dialog.svelte
  - web/carbon-panel/src/lib/components/mod-browser-dialog.dom.test.ts
  - web/carbon-panel/src/lib/features/mods/mods-browser-store.test.ts
  - internal/rpc/handlers/mod_search.go
  - scripts/review/wizard-datapack-upload-check.mjs
sources:
  - title: Mods UI unification plan
    resource: ../../docs/plans/mods-ui-unification.md
---

# Choice

- The dialog's opening catalog request uses the target's loader, Minecraft
  version and compatible-side context. For a saved server,
  `internal/rpc/handlers/mod_search.go` defaults an empty `side` to `server`,
  so plugin browsing still filters unsupported results even though the
  plugin-loader dialog sends no side field.
- Only plugin-loader targets omit the wire `side` filter and default `side:`
  chip: Bukkit/Paper-family loaders have no sides. Every other loader keeps
  the server-compatible default, including an empty-serverId wizard target.
  `defaultSide()` in `mod-browser-dialog.svelte` keys the choice on
  `isPluginLoader(gameLoader)` and passes it through `setTarget`; the store
  forwards `filters?.side ?? target.side` in `mods-browser-store.svelte.ts`.
- An explicit manual search overrides the target default, including removing a
  filter. Reopening the dialog, or a target sync that keeps it open, runs that
  filter-aware search so custom `loader:`/`version:`/`side:` chips survive;
  a target identity change rebuilds the default chips before searching.
- The heading and remaining copy use the same `contentDirectoryFor(gameLoader)`
  result as the install destination: plugin targets say "Browse compatible
  plugins"/"Browse & Install Online Plugins", "Searching compatible plugins",
  "No matching plugins found" and "View plugins added during this session";
  mod targets keep the "mods" equivalents. A selected project keeps its title.
- The shared store owns this context; hosts pass it through `setTarget` rather
  than duplicating wizard-specific search code.

# Consequences

The opening list and later searches agree, so a wizard does not briefly render
client-only projects that the next search would hide. Provider-specific modes
remain separate: plugin browsing never claims side support, and back navigation
or filtered searches keep their own request context.

# Verification

`mods-browser-store.test.ts` covers the first wizard request, a side-less
provider and an explicit manual override. `mod-browser-dialog.dom.test.ts`
covers the custom loader chip across close/reopen plus plugin/mod title,
loading and empty-result copy. The Create Server harness asserts the opening
`searchMods` payload and queued release/version state without weakening
selectors.
