---
type: Architecture
title: "RPC contract — Rule (part 2)"
description: "Packwiz pack control and staged config rollout are further compatibility"
status: stable
owners: [oss-runtime]
code_refs: [proto/carbonpanel/v1, internal/rpc, buf.gen.yaml, web/carbon-panel/src/lib/proto, internal/nodescan]
sources:
  - title: Parent concept
    resource: rpc-contract.md
---
Packwiz pack control and staged config rollout are further compatibility
migrations. Generated `PackwizService` (30 RPCs: pack CRUD, clone/refresh,
updates check/apply, datapack folder, MC version/migration, mod CRUD/batch/URL,
pack text files, content search/versions/CRUD/URL/upload, datapack add/upload,
deploy) shares one `handlers.PackwizOperations` (including one `deploying`
map) with `/api/v1/packwiz/packs`; global `*` scope uses `modpacks/read` for
reads and `modpacks/create` for mutations. `DeployPack` additionally enforces
`servers/update[server_id]` inside `PackwizOperations.Deploy` on both
transports. `Pack.options` JSON rejects malformed/non-object values
(`InvalidArgument`), `SetMcVersion` keeps soft `migration_error`, `MigratePack`
keeps dry-run/apply reports, and `AddPackMod` keeps soft dependency resolution.
Generated `StagedConfigService` (ListStagedChanges, StageConfigChange,
ApplyStagedChange, RollbackStagedChange, DiscardStagedChange) shares one
`handlers.StagedConfigOperations` with `/api/v1/staged-config/{server}/staged`,
scoped to `server_id` (read/create), re-authorizing the record's real owner
before mutation. Both fail closed with a nil enforcer. Multipart
import/files, streamed upload bytes (`PUT /api/v1/upload/{session}`), export
archives, raw pack files and the unauthenticated loader-version catalog stay
HTTP per ADR 0012. Legacy routes remain for the ADR 0012 window.

Online mod browse is the second compatibility migration, and its REST adapter
is now retired: generated `ModBrowseService` (`SearchMods`, `GetModVersions`,
`InstallMods`) is the only transport, backed by `ModOnlineManager`. The legacy
`/api/v1/servers/{id}/mods/search`, `/{slug}/versions` and `/install` routes
stay mounted behind `handlers.DeprecatedModBrowseHandler`, returning `410 Gone`
with a `Link: <successor>; rel="successor-version"` header and a JSON body
naming the successor procedure without authenticating, reading the store, calling
a provider or writing a mod (`Next` is never invoked). Browse/version lookup
require `mods/read` and install requires `mods/create`, enforced via
`ObjectIDField: "server_id"` on the request's `server_id`: empty `server_id`
resolves to `*`, while the literal `"none"` sentinel matches only a global `*`
policy (never a per-server grant), so per-server role and subuser grants apply
only to their own server and Studio's `"none"` browse mode requires a global
policy. First-party callers (`mod-browser-dialog.svelte`,
`routes/servers/new/+page.svelte` install, Studio `studio/mod-actions.ts`
search/version lookup and `studio/dependencies.ts` dependency version lookup)
use generated `ModBrowseService`.

Online mod installs stream to confined node-local staging. Completion publishes
the whole JAR into the mapped mods directory, so an interrupted retry leaves the
previous file usable.
ModBrowse preserves required and incompatible declarations from its providers.
Create Server resolves exact requirements across the selected mod set and
rejects provider-declared incompatibilities before applying it.
