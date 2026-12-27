# Public demo coverage matrix

Generated from `proto/carbonpanel/v1` and `web/carbon-panel/src/routes` by
`node scripts/demo-gate/run.mjs --update-matrix`. Do not edit by hand.

Design baseline: `40bc3a0e09675299195bda5a9083c84289c3cfac`

- Routes: 22
- Services: 28
- Generated methods: 283 (163 modeled, 120 unavailable, 0 pending)

## Stages

| Stage | Meaning |
| --- | --- |
| baseline | Disposable static origin, request allowlist, violation fixtures and matrix drift run without a demo build. |
| artifact | The real production demo build loads anonymously, badges itself, serves deep links, isolates two contexts, resets and survives desktop/narrow and both themes. |
| public | The artifact checks pass, every generated method has a modeled or explicitly unavailable disposition, and the manifest source commit matches the head under promotion. |

## Navigable routes

| Route | Kind | Stage | Check | Content probe |
| --- | --- | --- | --- | --- |
| `/` | static | artifact | artifact.deep-link | [data-testid="showcase-dashboard-content"] |
| `/changelog` | static | artifact | artifact.deep-link | [data-testid="changelog-page"] |
| `/docs/api` | static | artifact | artifact.deep-link | [data-testid="public-demo-api-notice"] |
| `/library` | static | artifact | artifact.deep-link | [data-testid="showcase-library-content"] |
| `/library/:id` | dynamic | artifact | artifact.deep-link | [data-testid="showcase-library-detail-content"] |
| `/library/import` | static | artifact | artifact.deep-link | [data-testid="library-import-page"] |
| `/library/new` | static | artifact | artifact.deep-link | [data-testid="library-new-page"] |
| `/login` | static | artifact | artifact.deep-link.redirect | [data-testid="showcase-dashboard-content"] |
| `/modpacks` | static | artifact | artifact.deep-link | [data-testid="showcase-modpacks-content"] |
| `/modpacks/studio` | static | artifact | artifact.deep-link | [data-testid="showcase-studio-content"] |
| `/modpacks/studio/:id` | dynamic | artifact | artifact.deep-link | [data-testid="showcase-studio-workspace"] h1 |
| `/modules` | static | artifact | artifact.deep-link | [data-testid="showcase-modules-content"] |
| `/players` | static | artifact | artifact.deep-link | [data-testid="showcase-players-content"] |
| `/players/:key` | dynamic | artifact | artifact.deep-link | [data-testid="showcase-player-detail-content"] |
| `/profile` | static | artifact | artifact.deep-link | [data-testid="showcase-profile-content"] |
| `/servers` | static | artifact | artifact.deep-link | [data-testid="showcase-servers-content"] |
| `/servers/:id` | dynamic | artifact | artifact.deep-link | [data-testid="showcase-server-detail"] |
| `/servers/:id/players` | dynamic | artifact | artifact.deep-link.redirect | [data-testid="showcase-server-detail"] #server-detail-tabs-panel-players |
| `/servers/new` | static | artifact | artifact.deep-link | [data-testid="server-new-page"] |
| `/settings` | static | artifact | artifact.deep-link | [data-testid="showcase-settings-content"] |
| `/worlds` | static | artifact | artifact.deep-link | [data-testid="showcase-worlds-content"] |
| `/worlds/:server/:world` | dynamic | artifact | artifact.deep-link | [data-testid="showcase-world-map-content"][data-demo-world-state="ready"] |

## Services

| Service | Proto | Surfaces |
| --- | --- | --- |
| ActivityService | activity.proto | / |
| AuthService | auth.proto | /login, /profile |
| BackupService | backup.proto | /servers/:id |
| BlueprintService | blueprint.proto | /library |
| ConfigService | config.proto | /servers/:id, /settings |
| DatapackService | datapack.proto | /servers/:id, /worlds |
| FileService | file.proto | /servers/:id, /library |
| MinecraftService | minecraft.proto | /servers/new, /servers/:id |
| ModBrowseService | mod_browse.proto | /servers/:id |
| ModService | mod.proto | /servers/:id |
| ModpackService | modpack.proto | /modpacks, /modpacks/studio, /modpacks/studio/:id |
| ModuleService | module.proto | /modules |
| NodeControlService | node_control.proto | /settings |
| NodeService | node.proto | /, /settings |
| OperationService | operation.proto | / |
| PackwizService | packwiz.proto | /modpacks/studio, /modpacks/studio/:id |
| PlayerService | player.proto | /players, /players/:key, /servers/:id |
| ProxyService | proxy.proto | /servers/:id |
| RoleService | role.proto | /profile, /settings |
| ServerService | server.proto | /, /servers, /servers/new, /servers/:id |
| StagedConfigService | staged_config.proto | /servers/:id |
| SubuserService | subuser.proto | /servers/:id |
| SupportService | support.proto | /, /docs/api |
| TaskService | task.proto | /servers/:id |
| UploadService | upload.proto | /servers/:id, /library |
| UserService | user.proto | /settings, /profile |
| WorldService | world.proto | /worlds, /worlds/:server/:world, /library |
| WorldViewService | worldview.proto | /worlds/:server/:world, /servers/:id, /library/:id |

## Generated methods

| Method | Stream | Status | Evidence |
| --- | --- | --- | --- |
| `ActivityService.ListActivityLogs` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#activity.listActivityLogs |
| `AuthService.BeginTwoFactorEnrollment` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `AuthService.ChangePassword` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.ConfirmTwoFactorEnrollment` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `AuthService.CreateAPIToken` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.CreateInvite` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.DeleteAPIToken` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.DeleteInvite` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.DisableTwoFactor` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `AuthService.GetAuthConfig` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.GetAuthStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/boot.ts#AuthService.getAuthStatus |
| `AuthService.GetCurrentUser` | unary | modeled | web/carbon-panel/src/lib/public-demo/boot.ts#AuthService.getCurrentUser |
| `AuthService.GetInvite` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.GetOIDCLoginURL` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.GetTwoFactorStatus` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `AuthService.ListAPITokens` | unary | modeled | web/carbon-panel/src/lib/public-demo/boot.ts#AuthService.listAPITokens — bounded empty list; the synthetic session owns no API tokens and no token value is read, stored or minted |
| `AuthService.ListInvites` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.Login` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.Logout` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.RegenerateRecoveryCodes` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `AuthService.Register` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.UpdateAuthSettings` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.UseRecoveryKey` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.ValidateInvite` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (credential, invite, token, OIDC and recovery flows are outside the synthetic session) |
| `AuthService.VerifySecondFactor` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (local two-factor enrollment and verification require real accounts and are outside the synthetic session) |
| `BackupService.CreateBackup` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no backup store is modeled) |
| `BackupService.DeleteBackup` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no backup store is modeled) |
| `BackupService.ListBackups` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#backups.listBackups |
| `BackupService.RestoreBackup` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no backup store is modeled) |
| `BackupService.SetBackupLocked` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no backup store is modeled) |
| `BlueprintService.GetBlueprint` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no blueprint fixtures are modeled) |
| `BlueprintService.ListBlueprints` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no blueprint fixtures are modeled) |
| `ConfigService.DiscardUpdateBatch` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.discardUpdateBatch |
| `ConfigService.GetGlobalSettings` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.getGlobalSettings |
| `ConfigService.GetServerConfig` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.getServerConfig |
| `ConfigService.GetUpdateBatch` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.getUpdateBatch |
| `ConfigService.SyncGlobalSettingsToServers` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.syncGlobalSettingsToServers |
| `ConfigService.UpdateGlobalSettings` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.updateGlobalSettings |
| `ConfigService.UpdateServerConfig` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.updateServerConfig |
| `ConfigService.ValidateProviderKey` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.validateProviderKey |
| `DatapackService.DeleteDatapack` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.deleteDatapack |
| `DatapackService.InstallDatapack` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.installDatapack |
| `DatapackService.ListDatapacks` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.listDatapacks |
| `DatapackService.SearchDatapacks` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.searchDatapacks |
| `DatapackService.UploadDatapack` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.uploadDatapack |
| `FileService.CloseStream` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.CopyFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.CreateArchive` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.CreateFolder` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.DeleteFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.DownloadArchive` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.DownloadRemoteArchive` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.ExportWorld` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.ExtractArchive` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.GetExtractionStatus` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.GetFile` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#files.getFile |
| `FileService.GetRemoteArchiveProgress` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.InitFileDownload` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.ListFiles` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#files.listFiles |
| `FileService.MoveFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.OpenStream` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.ReadStreamFrame` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.RenameFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.SaveUploadedFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `FileService.UpdateFile` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no FileService handler is registered; the in-memory file store is not wired to RPC) |
| `MinecraftService.GetDockerImages` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoMinecraftHandlers.getDockerImages |
| `MinecraftService.GetLoaderVersions` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoMinecraftHandlers.getLoaderVersions |
| `MinecraftService.GetMinecraftVersions` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoMinecraftHandlers.getMinecraftVersions |
| `MinecraftService.GetModLoaders` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoMinecraftHandlers.getModLoaders |
| `ModBrowseService.GetModVersions` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.getModVersions |
| `ModBrowseService.InstallMods` | unary | unavailable | web/carbon-panel/src/lib/public-demo/content/register.ts — createModBrowseService registers only searchMods and getModVersions; InstallMods is intentionally absent, so web/carbon-panel/src/lib/public-demo/transport.ts leaves it to Connect's typed Unimplemented (the read-only fixtures cannot read back an install) |
| `ModBrowseService.SearchMods` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/catalog-service.ts#DemoCatalogService.searchMods |
| `ModService.DeleteMod` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModService.GetFabricOptimizationStack` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModService.GetMod` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModService.ImportUploadedMod` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModService.InstallFabricOptimizationStack` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModService.ListMods` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#mods.listMods |
| `ModService.UpdateMod` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no installed-mod service is modeled) |
| `ModpackService.DeleteModpack` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.GetIndexerStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#getIndexerStatus |
| `ModpackService.GetModpack` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoModpackHandlers.getModpack |
| `ModpackService.GetModpackBySlug` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.GetModpackByURL` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.GetModpackConfig` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoModpackHandlers.getModpackConfig |
| `ModpackService.GetModpackFiles` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#getModpackFiles |
| `ModpackService.GetModpackVersions` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoModpackHandlers.getModpackVersions |
| `ModpackService.ImportRemoteModpack` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.ImportUploadedModpack` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.ListFavorites` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoModpackHandlers.listFavorites |
| `ModpackService.SearchModpacks` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/minecraft.ts#demoModpackHandlers.searchModpacks |
| `ModpackService.SyncModpackFiles` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModpackService.SyncModpacks` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#syncModpacks — registered explicit FailedPrecondition refusal; no provider sync is performed |
| `ModpackService.ToggleFavorite` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (remote indexer, import and sync operations are outside the synthetic catalog) |
| `ModuleService.CreateModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.CreateModuleTemplate` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.DeleteModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.DeleteModuleTemplate` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetAvailableAliases` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetModuleLogs` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetModuleTemplate` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetNextAvailableModulePort` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.GetResolvedAliases` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#modules.getResolvedAliases |
| `ModuleService.ListModuleTemplates` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#modules.listModuleTemplates |
| `ModuleService.ListModules` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#modules.listModules |
| `ModuleService.RecreateModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.RestartModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.StartModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.StopModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.UpdateModule` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `ModuleService.UpdateModuleTemplate` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (modules are not modeled) |
| `NodeControlService.AckOperation` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.BeginEnrollmentChallenge` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.ClaimEnrollment` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.CreateEnrollment` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.DispatchOperation` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.NegotiateVersion` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.OpenControlSession` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.ReportHealth` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.ReportPreflight` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeControlService.RevokeCredential` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node enrollment and control belong to a live cluster) |
| `NodeService.CreateNode` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node registry writes and scanning are not modeled) |
| `NodeService.DeleteNode` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node registry writes and scanning are not modeled) |
| `NodeService.GetNode` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#nodeService.getNode |
| `NodeService.ListNodes` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#nodeService.listNodes |
| `NodeService.PingNode` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#nodeService.pingNode |
| `NodeService.ScanNodes` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/register.ts#scanNodes - typed refusal; the demo scans no host and throws FailedPrecondition instead of the unregistered Unimplemented path |
| `NodeService.UpdateNode` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (node registry writes and scanning are not modeled) |
| `OperationService.GetOperation` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no operation journal is modeled) |
| `OperationService.ListOperations` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/server-content.ts#operations.listOperations |
| `OperationService.ResolveOperation` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (no operation journal is modeled) |
| `PackwizService.AddContent` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#addContent — explicit FailedPrecondition refusal; no content item is added |
| `PackwizService.AddContentUrl` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#addContentUrl — explicit FailedPrecondition refusal; no content URL is added |
| `PackwizService.AddDatapack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#addDatapack — explicit FailedPrecondition refusal; no datapack is installed |
| `PackwizService.AddPackMod` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#addPackMod — explicit FailedPrecondition refusal; no pack mod is added |
| `PackwizService.AddUrlMod` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#addUrlMod — explicit FailedPrecondition refusal; no URL mod is added |
| `PackwizService.ApplyUpdates` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#applyUpdates — explicit FailedPrecondition refusal; no content update is applied |
| `PackwizService.BatchPackMods` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#batchPackMods — explicit FailedPrecondition refusal; no batch mutation runs |
| `PackwizService.CheckUpdates` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#checkUpdates |
| `PackwizService.ClonePack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#clonePack |
| `PackwizService.CreatePack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#createPack |
| `PackwizService.DeleteContent` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#deleteContent — explicit FailedPrecondition refusal; no content item is removed |
| `PackwizService.DeletePack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#deletePack |
| `PackwizService.DeletePackFile` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#deletePackFile |
| `PackwizService.DeletePackMod` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#deletePackMod — explicit FailedPrecondition refusal; no pack mod is removed |
| `PackwizService.DeployPack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#deployPack — explicit FailedPrecondition refusal; no server is modified |
| `PackwizService.GetPack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#getPack |
| `PackwizService.ListContentVersions` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#listContentVersions — explicit FailedPrecondition refusal; no external provider is contacted |
| `PackwizService.ListPackFiles` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#listPackFiles |
| `PackwizService.ListPacks` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#listPacks |
| `PackwizService.MigratePack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#migratePack |
| `PackwizService.RefreshPack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#refreshPack |
| `PackwizService.SavePackFile` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#savePackFile |
| `PackwizService.SearchContent` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#searchContent — explicit FailedPrecondition refusal; no external provider is contacted |
| `PackwizService.SetDatapackFolder` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#setDatapackFolder |
| `PackwizService.SetMcVersion` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#setMcVersion |
| `PackwizService.UpdateContent` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#updateContent — explicit FailedPrecondition refusal; no content item is changed |
| `PackwizService.UpdatePack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#updatePack |
| `PackwizService.UpdatePackMod` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#updatePackMod — explicit FailedPrecondition refusal; no pack mod is changed |
| `PackwizService.UploadContent` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#uploadContent — explicit FailedPrecondition refusal; no content item is uploaded |
| `PackwizService.UploadDatapack` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#uploadDatapack — explicit FailedPrecondition refusal; no datapack is uploaded |
| `PlayerService.BanPlayer` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.banPlayer — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.BulkPlayerAction` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.bulkPlayerAction — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.GetPlayer` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.getPlayer |
| `PlayerService.GetPlayerDeepData` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.getPlayerDeepData |
| `PlayerService.GetPlayerSkin` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.getPlayerSkin |
| `PlayerService.KickPlayer` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.kickPlayer — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.ListPlayerAccess` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.listPlayerAccess |
| `PlayerService.ListPlayerCapabilities` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.listPlayerCapabilities |
| `PlayerService.ListPlayerHistory` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.listPlayerHistory |
| `PlayerService.ListPlayerSessions` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.listPlayerSessions |
| `PlayerService.ListPlayers` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.listPlayers |
| `PlayerService.LookupPlayer` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.lookupPlayer |
| `PlayerService.PardonPlayer` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.pardonPlayer — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.RefreshPlayerSkin` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.refreshPlayerSkin — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.SetOperator` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.setOperator — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.SetWhitelistEntry` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.setWhitelistEntry — typed FailedPrecondition refusal; no demo state is changed |
| `PlayerService.UndoPlayerAction` | unary | modeled | web/carbon-panel/src/lib/public-demo/players/service.ts#createDemoPlayerService.undoPlayerAction — typed FailedPrecondition refusal; no demo state is changed |
| `ProxyService.CreateProxyListener` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.DeleteProxyListener` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.GetProxyListeners` | unary | modeled | web/carbon-panel/src/lib/public-demo/proxy/proxy-service.ts#createDemoProxyService.getProxyListeners |
| `ProxyService.GetProxyRoutes` | unary | modeled | web/carbon-panel/src/lib/public-demo/proxy/proxy-service.ts#createDemoProxyService.getProxyRoutes |
| `ProxyService.GetProxyStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/proxy/proxy-service.ts#createDemoProxyService.getProxyStatus |
| `ProxyService.GetServerRouting` | unary | modeled | web/carbon-panel/src/lib/public-demo/proxy/proxy-service.ts#createDemoProxyService.getServerRouting |
| `ProxyService.GetVelocitySecret` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.RotateVelocitySecret` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.StageServerRouting` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.SyncVelocitySecretToServer` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.UpdateProxyConfig` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.UpdateProxyListener` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `ProxyService.UpdateServerRouting` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (proxy configuration is not modeled) |
| `RoleService.AssignRole` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `RoleService.CreateRole` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `RoleService.DeleteRole` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `RoleService.GetPermissionMatrix` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.getPermissionMatrix |
| `RoleService.GetRole` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.getRole |
| `RoleService.GetUserRoles` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.getUserRoles |
| `RoleService.ListRoles` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.listRoles |
| `RoleService.UnassignRole` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `RoleService.UpdatePermissions` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `RoleService.UpdateRole` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (role administration is not modeled) |
| `ServerService.ClearServerLogs` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.clearServerLogs |
| `ServerService.CreateServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.createServer |
| `ServerService.DeepSleepServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.deepSleepServer |
| `ServerService.DeleteServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.deleteServer |
| `ServerService.ExportServerArchive` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/register.ts#exportServerArchive — explicitly refuses archive export with FailedPrecondition |
| `ServerService.GetNextAvailablePort` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.getNextAvailablePort |
| `ServerService.GetServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.getServer |
| `ServerService.GetServerLogs` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.getServerLogs |
| `ServerService.ListServerPlayers` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.listServerPlayers |
| `ServerService.ListServers` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.listServers |
| `ServerService.MigrateServer` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (archive, migration, update and MCLogs writes are outside the synthetic fleet) |
| `ServerService.PauseServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.pauseServer |
| `ServerService.PreviewServerArchive` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (archive, migration, update and MCLogs writes are outside the synthetic fleet) |
| `ServerService.RecreateServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.recreateServer |
| `ServerService.RestartServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.restartServer |
| `ServerService.SendCommand` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.sendCommand |
| `ServerService.StageServerRuntimeUpdate` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/config.ts#createDemoConfigHandlers.stageServerRuntimeUpdate - memory-only next-restart staging; the response joins the reviewed batch with stage- and apply-time node-capacity revalidation, while timed/idle windows, a different pending value and other runtime fields are refused |
| `ServerService.StartServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.startServer |
| `ServerService.StopServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.stopServer |
| `ServerService.UpdateServer` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/fleet.ts#serverService.updateServer |
| `ServerService.UploadToMCLogs` | unary | modeled | web/carbon-panel/src/lib/public-demo/fleet/register.ts#uploadToMCLogs - typed refusal; no log leaves the tab and FailedPrecondition replaces the unregistered Unimplemented path |
| `StagedConfigService.ApplyStagedChange` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (staged changes use ConfigService batches; no StagedConfigService handler is registered) |
| `StagedConfigService.DiscardStagedChange` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (staged changes use ConfigService batches; no StagedConfigService handler is registered) |
| `StagedConfigService.ListStagedChanges` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (staged changes use ConfigService batches; no StagedConfigService handler is registered) |
| `StagedConfigService.RollbackStagedChange` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (staged changes use ConfigService batches; no StagedConfigService handler is registered) |
| `StagedConfigService.StageConfigChange` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (staged changes use ConfigService batches; no StagedConfigService handler is registered) |
| `SubuserService.ListSubusers` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (subuser management is not modeled) |
| `SubuserService.RemoveSubuser` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (subuser management is not modeled) |
| `SubuserService.SetSubuser` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (subuser management is not modeled) |
| `SupportService.DownloadSupportBundle` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/support.ts#downloadSupportBundle - typed refusal; no bundle file is available and FailedPrecondition replaces the unregistered Unimplemented path |
| `SupportService.GenerateSupportBundle` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/support.ts#generateSupportBundle - typed refusal; no archive is created and FailedPrecondition replaces the unregistered Unimplemented path |
| `SupportService.GetApplicationLogs` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/support.ts#createDemoSupportHandlers.getApplicationLogs |
| `SupportService.UploadSupportBundle` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/support.ts#uploadSupportBundle - typed refusal; nothing is sent to a support service and FailedPrecondition replaces the unregistered Unimplemented path |
| `TaskService.CancelExecution` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.cancelExecution |
| `TaskService.CreateTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.createTask |
| `TaskService.DeleteTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.deleteTask |
| `TaskService.GetSchedulerStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.getSchedulerStatus |
| `TaskService.GetTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.getTask |
| `TaskService.GetTaskExecution` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.getTaskExecution |
| `TaskService.ListServerExecutions` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.listServerExecutions |
| `TaskService.ListTaskExecutions` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.listTaskExecutions |
| `TaskService.ListTasks` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.listTasks |
| `TaskService.ToggleTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.toggleTask |
| `TaskService.TriggerTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.triggerTask |
| `TaskService.UpdateTask` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/tasks.ts#createDemoTaskHandlers.updateTask |
| `UploadService.CancelUpload` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#cancelUpload |
| `UploadService.GetUploadStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#getUploadStatus |
| `UploadService.InitUpload` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#initUpload |
| `UploadService.UploadChunk` | unary | modeled | web/carbon-panel/src/lib/public-demo/studio/register.ts#uploadChunk |
| `UserService.BeginOIDCLink` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (user administration is not modeled) |
| `UserService.CreateUser` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (user administration is not modeled) |
| `UserService.DeleteUser` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (user administration is not modeled) |
| `UserService.GetUser` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.getUser |
| `UserService.ListUsers` | unary | modeled | web/carbon-panel/src/lib/public-demo/settings/identity.ts#createDemoIdentityHandlers.listUsers |
| `UserService.ResetUserTwoFactor` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (administrator factor reset requires real user accounts outside the synthetic demo) |
| `UserService.UpdateUser` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (user administration is not modeled) |
| `WorldService.BindWorld` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.bindWorld |
| `WorldService.CheckCompatibility` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.checkCompatibility |
| `WorldService.CreateWorldFromConfig` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.createWorldFromConfig |
| `WorldService.GetBinding` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getBinding |
| `WorldService.GetImportJob` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getImportJob |
| `WorldService.GetProviderCapabilities` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getProviderCapabilities |
| `WorldService.GetRevision` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getRevision |
| `WorldService.GetWorldConfigSchema` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getWorldConfigSchema |
| `WorldService.GetWorldEntry` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.getWorldEntry |
| `WorldService.ImportWorld` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.importWorld |
| `WorldService.ListBindings` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.listBindings |
| `WorldService.ListImportJobs` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.listImportJobs |
| `WorldService.ListRevisions` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.listRevisions |
| `WorldService.ListWorldEntries` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.listWorldEntries |
| `WorldService.PreviewWorldConfig` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.previewWorldConfig |
| `WorldService.ResolveWorldOperation` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/world-library-service.ts#DemoWorldLibraryServiceImpl.resolveWorldOperation — registered explicit Code.Unimplemented refusal; the demo has no operation journal |
| `WorldService.SearchWorldArtifacts` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.searchWorldArtifacts |
| `WorldService.UnbindWorld` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/register.ts#createWorldService.unbindWorld |
| `WorldViewService.GetWorldViewSession` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.getWorldViewSession |
| `WorldViewService.GetWorldViewStatus` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.getWorldViewStatus |
| `WorldViewService.ListCapabilities` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.listCapabilities |
| `WorldViewService.ListMapOverlays` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.listMapOverlays |
| `WorldViewService.ListWorldViewTargets` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.listWorldViewTargets |
| `WorldViewService.SetMapOverlay` | unary | modeled | web/carbon-panel/src/lib/public-demo/content/worldview-service.ts#DemoWorldViewServiceImpl.setMapOverlay |
| `WorldViewService.SetPlayerVisibility` | unary | unavailable | web/carbon-panel/src/lib/public-demo/transport.ts — no typed handler is registered; the Connect router fails closed with Code.Unimplemented (player visibility is not modeled by the demo world-view workspace) |

