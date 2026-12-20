---
type: Decision
title: Plugin indexer seam
description: Hangar and Modrinth plugin discovery behind a PluginIndexer registry, gated by one loader-capability predicate.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/indexers/plugin.go
  - internal/indexers/hangar
  - internal/rpc/handlers/mod_search.go
  - internal/minecraft/modside.go
  - internal/rpc/services/mod_plugins.go
  - internal/rpc/services/mod.go
  - web/carbon-panel/src/lib/features/mods/loader-directories.ts
  - proto/carbonpanel/v1/common.proto
sources:
  - title: Provider adapters
    resource: provider-adapters.md
---

# Plugin discovery seam

- `internal/indexers/plugin.go` mirrors the datapack registry with a
  `PluginIndexer` interface and factory registry; Hangar implements it as the
  plugin-native provider for Paper-family loaders.
- Loader capability is derived from
  `minecraft.GetModLoaderInfo(loader).ModsDirectory == "plugins"` — the same
  predicate the install path and proto `supports_plugins` use — so
  classification, search routing and write target cannot disagree.
- Search merges Hangar with Modrinth `project_type:plugin` results; every
  result keeps its own source label. Hangar slugs are globally unique and
  resolve through the bare project page.
- Modrinth plugin search sends a Modrinth loader facet, not the panel loader
  name: Folia maps to `folia`, and every Paper-API-compatible loader (Paper,
  Purpur, Spigot, Bukkit, Pufferfish, Glowstone) maps to `paper`. Requesting a
  server-software facet Modrinth does not publish would return no plugins.
- Version lookup routes an explicit recognized provider directly to that
  provider. Automatic Hangar-to-Modrinth fallback runs only when the request
  omitted the provider, so a slug collision cannot replace the selected
  provider's artifact.
- Hangar has no server-side game-version filter: compatibility filters
  client-side from `platformDependencies`, segment-aware (1.21 matches 1.21.1,
  not 1.21.10). A listed `LATEST` or an inclusive numeric range such as
  `1.8-1.21.10` covers the versions it names.
- Plugin jars are classified by `plugin.yml` / `paper-plugin.yml`, checked
  before fabric/quilt descriptors. Upload validation uses
  `minecraft.InspectModSideForLoader`: `plugin.yml` is accepted by every
  Bukkit/Paper-family loader, but `paper-plugin.yml` only by Paper, Purpur,
  Pufferfish and Folia. `ValidatePluginJar` therefore refuses a paper-only jar
  on Spigot/Bukkit. `ModService.ImportUploadedMod` runs that validation before
  staging into `plugins/`, so a mod-only jar cannot be staged on a Paper-family
  server.
- The loader capability list is shared by the backend loader table, the proto
  `ModLoader` enum and the frontend `PLUGIN_LOADERS` set; Pufferfish is a
  Paper-family plugin loader in all three.

# Read next

- [Provider adapters](provider-adapters.md)
