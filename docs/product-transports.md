# Product transport inventory

The console's administrative and product JSON contract is generated from
`proto/carbonpanel/v1`. [ADR 0012](adr/0012-product-transports.md) defines the
compatibility window and migration sequence. Existing HTTP consumers are live
contracts; routes are retained until equivalent behavior, permission scope,
error mapping and generated clients are verified.

| HTTP family | Current first-party consumers | Shared behavior and migration boundary |
| --- | --- | --- |
| `/api/v1/nodes/scan` | Compatibility integrations; `node-settings.svelte` uses generated NodeService.ScanNodes | Shared bounded daemon discovery plus known-node count; nodes/read on global scope. Adapter retains numeric legacy candidate fields. |
| `/api/v1/settings/validate-key` | Compatibility integrations only; `api-keys-settings.svelte` uses generated ConfigService.ValidateProviderKey | Provider credential validation; settings/read on global scope. Both transports share indexers.ValidateProviderKey and the requireGlobalObject policy. Provider validation results remain distinct from transport/authentication failures. |
| `/api/v1/servers/{id}/mods/{search,install}` and `/{project}/versions` | Retired: the paths answer 410 with a successor procedure. `mod-browser-dialog.svelte`, `routes/servers/new/+page.svelte` (install), Studio `studio/mod-actions.ts` (search/version lookup) and `studio/dependencies.ts` (dependency version lookup) use generated `ModBrowseService` | Generated `ModBrowseService` (`SearchMods`, `GetModVersions`, `InstallMods`) is the only transport. `mods/read` for browse/versions and `mods/create` for install are enforced on the `server_id` carried by the request (`none`/empty means the global `*` object), so a per-server role or subuser grant works exactly as it did on the retired adapter and never widens to another server. Dependency selection, filename confinement, per-item errors and install audit stay in the shared operation behind the procedures. |
| `/api/v1/packwiz/packs` and `/{id}` | Compatibility integrations; Studio `routes/modpacks/studio/+page.svelte` and `studio/pack-metadata.ts` use generated `PackwizService` for `ListPacks`, `GetPack`, `CreatePack`, `UpdatePack`, `ClonePack` and `DeletePack` (import remains on the adapter) | Generated `PackwizService` covers `ListPacks`, `GetPack`, `CreatePack`, `UpdatePack`, `ClonePack`, `RefreshPack`, `CheckUpdates` and `DeletePack`; multipart import remains on the HTTP adapter. Both transports share one `PackwizOperations` instance and emit RFC3339Nano `updated_at` timestamps. `Pack.options` is JSON-encoded on the wire and rejects malformed or non-object JSON with `InvalidArgument`. `modpacks/read` for list/get/check-updates and `modpacks/create` for create/update/clone/refresh/delete on the global `*` object match the legacy handler. Compatibility HTTP routes stay live for the ADR 0012 deprecation window. Multipart import, upload-session byte routes, raw pack files and export archives stay HTTP. |
| `/api/v1/packwiz/packs/{id}/{refresh,updates,migrate,mc-version,deploy}` | Studio `studio/pack-maintenance.ts`, `studio/migration.ts`, `pack-content-panel.svelte` and `modpack-deploy-dialog.svelte` use generated `PackwizService` for `RefreshPack`, `CheckUpdates`, `ApplyUpdates`, `MigratePack` and `DeployPack` (`SetMcVersion` has no current first-party Studio caller; Studio handles MC-version changes via `UpdatePack` + `MigratePack`) | Refresh, update-check, update-apply, migration, MC-version change and deploy share one `PackwizOperations` instance (including one `deploying` map) with the compatibility HTTP routes (retained for the ADR 0012 window), preserving `StaleReport`, optional `MigrationReport` and soft `migration_error` on `SetMcVersion` and dry-run/apply semantics on `MigratePack`. `DeployPack` additionally enforces `servers/update[server_id]` inside `PackwizOperations.Deploy` on both transports. Recovery boundaries are unchanged. |
| `/api/v1/packwiz/packs/{id}/mods` (add, PATCH, DELETE, batch, direct URL) | Compatibility integrations; Studio `studio/mod-actions.ts` and `studio/dependencies.ts` use generated `PackwizService` (`AddPackMod`, `AddUrlMod`, `UpdatePackMod`, `DeletePackMod`, `BatchPackMods`) | The compatibility JSON routes (retained for the ADR 0012 window) and the generated methods call the same `PackwizOperations` methods. `modpacks/create` on the global `*` object matches the legacy adapter, including the soft dependency-resolution result and best-effort batch semantics. |
| `/api/v1/packwiz/packs/{id}/{datapacks,content,files,datapack-folder}` | Studio detail; `pack-content-panel.svelte`, `studio/pack-resources.ts` and `routes/modpacks/studio/[id]/+page.svelte` use generated `PackwizService` (`SetDatapackFolder`, `SearchContent`, `ListContentVersions`, `AddContent`, `AddContentUrl`, `UploadContent`, `UpdateContent`, `DeleteContent`, `AddDatapack`, `UploadDatapack`, `ListPackFiles`, `SavePackFile`, `DeletePackFile`) | All 13 control-JSON operations share one `PackwizOperations` instance with their compatibility HTTP routes (retained for the ADR 0012 window) under global `modpacks/read` (list/search/versions) and `modpacks/create` (mutations). Multipart `POST /files`, multipart `POST /packs/import`, raw `pack.toml`, upload sessions and export archives stay HTTP per ADR 0012. |
| `/api/v1/packwiz/loaders/{loader}/versions` | Studio list/detail (`routes/modpacks/studio/+page.svelte`, `studio/loader-versions.ts`) use the public bootstrap adapter; `routes/servers/new/+page.svelte` and `lib/components/server-settings.svelte` use the separate authenticated generated `MinecraftService.GetLoaderVersions` | The public packwiz catalog route is adapter-only: it is intentionally unauthenticated and sits before the studio management authorization check, so giving that route a generated RPC would change its resource scope. `MinecraftService.GetLoaderVersions` is a separate authenticated generated RPC used by first-party server setup/settings callers; it does not replace the public bootstrap route. Any migration of the public route requires a separate policy decision, not a mechanical client switch. |
| `/api/v1/staged-config/{server}` and change apply/rollback/delete | `staged-config-view.svelte` uses generated `StagedConfigService`; the JSON adapter remains for compatibility integrations | Generated `StagedConfigService` (`ListStagedChanges`, `StageConfigChange`, `ApplyStagedChange`, `RollbackStagedChange`, `DiscardStagedChange`) and the legacy JSON routes share one `StagedConfigOperations` instance. `server_config/read` for list and `server_config/create` for mutations, scoped to the request's `server_id`; the service re-authorizes the staged record's real owner before any mutation, matching the adapter's dual check. Default apply mode, cron trimming, status filtering and error messages stay in the shared operation. |
| `/api/v2/metrics/` | Metrics integration and administrative metrics clients | Protocol exposition stays HTTP; any JSON administrative controls follow the generated contract policy. |

The handler routers in `internal/rpc/handlers/{node_scan,key_validator,mod_search,
packwiz,staged_config,metrics}.go` remain authoritative for exact method/path
combinations. The table groups operations rather than claiming every suffix is
interchangeable.

## HTTP content and integration surfaces

| Surface | Reason to retain HTTP |
| --- | --- |
| `/api/v1/upload/{session}`, `/api/v1/download/{session}` | Streaming bytes after generated FileService control creates an authorized session. Used by chunked-upload, stream-download and server-files. |
| `/api/v1/packwiz/{id}/{file}` and pack export archives | Packwiz/client content delivery and binary archives, including Studio's exported manifest URLs. |
| `/api/v1/auth/oidc/{login,callback}` and `/api/v1/auth/oidc/exchange` | Browser redirect/callback and one-time session-token exchange protocol (session token is never placed in a URL). |
| `/api/v1/openapi.yaml` | Generated API documentation consumed by the API viewer. |
| `/healthz`, `/readyz`, `/health/detail` | Operational probes with their existing disclosure and readiness rules. |

## Migration verification

Each converted family needs an application-operation test, a compatibility
JSON/status test, a generated-client positive call and negative permission tests
before its first-party caller switches. Test invalid input, missing resource,
upstream failure and cancellation where the operation supports them. Record
binary/content exceptions in the API viewer; generated control methods appear in
the generated OpenAPI reference. Keeping a compatibility route does not permit a
second implementation of application policy.
