# OSS-337 — REST / Connect / proto / OpenAPI acceptance follow-up

**Reviewed code head:** `671923127389e4b65d984525677ca747cc6044d9` (main).
The accompanying record commit changes documentation and one explanatory
comment only; the focused suites below were re-run on that commit with the same
results.
**Scope:** the surfaces still listed as compatibility adapters after PR #758
(Studio ModBrowse) and the staged-config/Studio slices. Read-only mapping plus
repo-native tests; no live host, Docker daemon, provider, registry or release
call was made, and no product behavior was changed.

The migration rule is [ADR 0012](../adr/0012-product-transports.md): a route may
only be considered equivalent when behavior, permission scope, error mapping and
generated clients are verified. This page records that verification per surface.

## Remaining surfaces after #758

| Surface | Compatibility route | Generated contract | Shared operation | REST policy | Generated policy | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| Node discovery | `GET /api/v1/nodes/scan` | `NodeService.ScanNodes` | `nodescan.Scanner.Scan` | `nodes/read` on `*` | `nodes/read` on `*` | **Parity** |
| Provider key validation | `POST /api/v1/settings/validate-key` | `ConfigService.ValidateProviderKey` | `indexers.ValidateProviderKey` | `settings/read` on `*` | `settings/read` on `*` | **Parity** |
| Mod browse / versions / install | Retired: `GET/POST /api/v1/servers/{id}/mods/*` answer 410 with a successor | `ModBrowseService.{SearchMods,GetModVersions,InstallMods}` | `handlers.ModOnlineManager` | n/a (shim) | `mods/read` or `mods/create` on the **`server_id` in the request** (empty → `*`; `none` is a literal object only a `*` policy matches) | **Resolved** (M1 closed by `internal/rbac/mapping.go:160-162`) |
| Packwiz pack control | `/api/v1/packwiz/packs` and `/{id}` (`list/get/clone/refresh/updates/delete`, mod add/url/patch/delete/batch) | `PackwizService` (11 methods) | `handlers.PackwizOperations` | `modpacks/read` for GET, `modpacks/create` otherwise, on `*` | same resource/action on `*` | **Parity** |
| Staged server config | `/api/v1/staged-config/{server}/staged[/{id}/{apply,rollback}]` | `StagedConfigService` (5 methods) | `handlers.StagedConfigOperations` | `server_config/read`/`create` on the request server, then the record's real owner | same, with the service re-authorizing the owner | **Parity** |
| Metrics | `/api/v2/metrics/{host,servers/{id}}` | none | none | `servers/read` on `*` or the server | n/a | HTTP retained by ADR 0012 |
| Loader catalog bootstrap | `GET /api/v1/packwiz/loaders/{loader}/versions` | `MinecraftService.GetLoaderVersions` is a *separate* authenticated RPC | loader service | unauthenticated public route | authenticated-only | Intentional split; not a replacement |
| Pack content / binary | `/{id}/{file}`, upload/download sessions, pack archives | none | none | scoped session/user checks | n/a | HTTP retained by ADR 0012 |
| OpenAPI document | `GET /api/v1/openapi.yaml` | generated from `proto/carbonpanel/v1` | n/a | public | n/a | `schemav1.yaml` untracked in-tree; served handler filters unmounted `NodeControlService` (M3) |

Packwiz create/update/import, `datapacks`, `content`, `files`,
`datapack-folder`, `deploy`, `migrate` and `mc-version` remain adapter-only
(no generated method); that is the documented ADR 0012 boundary, not a parity
claim.

## Deterministic checks in the repository

| Check | Where | What it proves |
| --- | --- | --- |
| Generated RPC auth parity, every migrated method | `internal/rpc/{mod_browse,staged_config,packwiz,node_scan,config_validate_provider_key}_authz_test.go` (and `node_scan_test.go`) | Real interceptor + generated client: unauthenticated, anonymous, scoped, global, no-auth admin and nil-enforcer cases; denial happens before the service is called |
| Compatibility adapter auth parity | `internal/rpc/handlers/{fail_closed_policy_test,key_validator_test,node_scan_test,staged_config_test,packwiz_test}.go` | The same permission shapes through the JSON adapters, plus fail-closed behavior when policy dependencies are missing |
| Error mapping | `internal/rpc/services/mod_browse_test.go`, `staged_config_test.go`, `packwiz_test.go` | Legacy status → Connect code mapping and soft results (e.g. provider validation) |
| One shared implementation | `internal/rpc/server.go:308-320,380-384` | The adapter and generated service are wired to the same operation instance |
| Every proto procedure is classified fail-closed | `internal/rbac/mapping_test.go` (descriptor-driven) | No generated service/method can skip public / authenticated-only / permissioned classification |
| Mounted services match the reflection list | `internal/rpc/registered_services_test.go` | Registration drift guard |
| HTTP route inventory is classified | `internal/rpc/http_registration_conformance_test.go` | Every production REST/HTTP pattern names a public exception or a fail-closed policy |
| Served OpenAPI identity/version | `internal/rpc/handlers/openapi_parity_test.go` | Requires a built frontend and `CARBONPANEL_EXPECTED_OPENAPI_VERSION`; **skips otherwise** |

## Exact mismatches

> M1 is resolved. The three generated ModBrowse procedures now carry
> `ObjectIDField: "server_id"` (`internal/rbac/mapping.go:160-162`), the
> interceptor reads the request's server id, and the retired REST routes answer
> 410. The analysis below is kept as the record of the original divergence; the
> sentinel needs no normalization because the matcher already lets a global `*`
> policy match a requested `none` (`internal/rpc/mod_browse_authz_test.go`
> covers the global-grant and per-server-denied cases on `none`).


### M1 — ModBrowse authorization scope diverges for server-scoped grants

- REST authorizes the object in the path:
  `internal/rpc/handlers/mod_search.go:297-311` uses `objectID := serverID`
  (`none`/empty → `*`) with `mods/read`/`mods/create`.
  `internal/rpc/handlers/fail_closed_policy_test.go:101-108` pins the denial
  side of that path-scoped behavior; there is no positive scoped-grant case for
  ModBrowse in the adapter tests.
- The generated mapping authorizes the global object:
  `internal/rbac/mapping.go:151-158` maps all three methods with no
  `ObjectIDField`, so the interceptor enforces `*`.
  `internal/rpc/mod_browse_authz_test.go:116` explicitly pins
  "resource-scoped grant cannot browse globally".
- Consequence: a role granted `mods/read` (or `mods/create`) on one server can
  browse/install through the legacy route for that server but is denied through
  `ModBrowseService`. The generated check is a strict subset of the legacy one
  (a global grant satisfies both), so this is not a privilege escalation. The
  built-in `user` role holds global `mods/read`, so default browse is unchanged;
  it holds no `mods/create`, so default install is denied by both transports.
  Custom per-server grants are the affected case.
- A mechanical fix is not safe: `SearchMods`/`GetModVersions` use the sentinel
  `server_id: "none"` for Studio catalog mode
  (`web/carbon-panel/src/lib/features/modpacks/studio/mod-actions.ts:217,247`),
  which must still mean global `*`. Resolving this needs a decision on whether
  the sentinel is normalized in the interceptor or the service, or whether the
  generated contract is intentionally global.

### M2 — Transport inventory still described pre-#758 callers (corrected here)

`docs/product-transports.md:13` still said Studio `mod-actions.ts` and
`dependencies.ts` used the compatibility adapter, and
`docs/product-transports.md:19` said staged-config controls were adapter-first.
Both now call generated RPCs (`mod-actions.ts:215,245`,
`dependencies.ts:109`, `staged-config-view.svelte:96,122,148,174`). Corrected in
this change.

### M3 — OpenAPI parity cannot be verified in-tree

- The schema is generated to `web/carbon-panel/static/schemav1.yaml` and
  `docs/carbon-panel/public/schemav1.yaml` but neither is tracked; the served
  handler falls back to those paths and logs
  `Failed to read OpenAPI spec` in a plain checkout. The parity probe therefore
  skips (`internal/rpc/handlers/openapi_parity_test.go:21-24`).
- `bun scripts/proto-generate.mjs --check` compares only the generated Go/TS
  trees (`scripts/proto-generate.mjs:198-202`); it does not compare the schema
  even when `buf` is available.
- The raw generated spec still includes `NodeControlService`
  (`proto/carbonpanel/v1/node_control.proto:201-206`), which is an explicit
  non-panel descriptor exception (`internal/rbac/mapping_test.go:26-28`) served
  only on an opt-in dedicated TLS 1.3 / mTLS listener and never mounted on the
  main panel RPC mux. `internal/rpc/handlers/openapi.go` now filters
  `NodeControlService` paths, its tag, and schemas reachable only from those
  paths when serving `/api/v1/openapi.yaml`.
- Public-operation security stripping (`internal/rpc/handlers/openapi.go`) is
  now covered locally against a fixture schema in
  `internal/rpc/handlers/openapi_test.go`.

### M4 — Intentionally HTTP-only surfaces

Metrics exposition, upload/download byte streaming, public pack-file/loader
bootstrap, pack archives and OIDC redirects remain HTTP per ADR 0012. They are
not missing proto work; no generated control method is claimed for them.

## Checks run on this head

```
go test ./internal/rpc ./internal/rpc/handlers ./internal/rbac ./internal/mcp -count=1
  ok  internal/rpc  20.6s
  ok  internal/rpc/handlers  11.5s
  ok  internal/rbac  0.7s
  ok  internal/mcp  26.7s

go test ./internal/rpc/services -run 'TestStagedConfig|TestPackwiz|TestModBrowse|TestModOnline' -count=1
  ok  internal/rpc/services  1.0s

go vet ./internal/rpc/... ./internal/rbac/...
  clean
```

`go test ./internal/rpc/services -count=1` (whole package) fails only
`TestCreateServerAllowsModrinthProjectWithServerSupport` because
`port 25585/tcp is already in use on the local host`; the port is held by
`wslrelay.exe` (PID 35732) on this workstation. The test fails identically in
isolation and is unrelated to these surfaces.

Not run here: frontend `bun run check`/`bun run test` (no `node_modules` in this
checkout) and the served-OpenAPI probe (requires a built frontend plus the
release version). No browser review was performed, so no UI acceptance is
claimed.

## Bounded next steps

1. M1 is closed: the three ModBrowse mappings carry `server_id` scope and the
   legacy routes answer 410. Remaining follow-up is only the proto comment
   (`proto/carbonpanel/v1/mod_browse.proto:12-15`) plus regeneration, which
   still describes the adapter as live.
2. `NodeControlService` is now filtered from `/api/v1/openapi.yaml` at serve
   time (with local fixture tests); remaining follow-up is tracking or checking
   the generated `schemav1.yaml` in-tree so the release parity probe does not
   skip in a plain checkout.
3. Continue the remaining packwiz Studio mutations (create/import/content/
   files) under OSS-341; no other first-party ModBrowse or staged-config REST
   caller remains.
4. Re-run the release OpenAPI probe on a built frontend and run the frontend
   suites where dependencies are installed; this acceptance makes no claim for
   either in the current checkout.
