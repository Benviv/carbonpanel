---
type: Decision
title: Reviewed mod update application
description: Manual reviewed mod updates extend UpdateMod and stage checked bytes into the server's open batch without writing the live mods directory.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/rpc/services/mod_update_apply.go
  - internal/rpc/services/mod.go
  - internal/rpc/services/stage_content.go
  - internal/staging/apply.go
  - internal/db/staged_content.go
  - internal/db/staged_config.go
  - internal/db/models.go
  - proto/carbonpanel/v1/mod.proto
  - web/carbon-panel/src/lib/components/server-mods.svelte
  - web/carbon-panel/src/lib/mod-update-ui.ts
sources:
  - title: ADR 0053
    resource: ../../docs/adr/0053-reviewed-mod-update-application.md
---

# Choice

An operator selects an already-previewed compatible release; `UpdateMod`
rechecks the installed fingerprint and provider release, downloads the exact
candidate bytes with a SHA-512 check, and stages them into the server's open
batch without writing the live mods directory or restarting the server.

Additive `UpdateMod` fields include optional `enabled` for same-name copies.
Scheduled `mod_update` policies reuse this pipeline via
[mod-update-scheduling.md](mod-update-scheduling.md) and
[mod-update-client.md](mod-update-client.md).

# Alternatives considered

- **Dedicated mod-only apply path writing directly to `mods/`**: rejected
  because it would duplicate backup, undo, apply-window, and per-server locking
  guarantees already provided by the journaled staged-batch pipeline.
- **New `ApplyModUpdates` RPC / MCP tool**: rejected because fail-closed
  catalog gates require a new auth scope/matrix/tool tuple, while additive
  fields on `UpdateMod` stay under `mods/update[server_id]` and keep this
  operator-review flow out of MCP.
- **Reading approved digest/identity from a mutable sidecar at publish time**:
  rejected because a sidecar edited after admission could swap release
  metadata; admission persists durable columns on `staged_content_changes`.

# Consequences

- Selections bind to both the installed file digest and offered candidate
  identity (version id, SHA-512, filename); drift or incompatibility refuses
  that item while other selected updates still stage.
- Re-reading already-staged rows returns `already_staged` without spending
  candidate download budget; the under-journal recheck blocks late duplicates.
- Duplicate normalized targets (except unfenced modpack refreshes) and
  modpack/file batch mixes are refused at admission. Due-batch publication
  ignores pre-existing `scheduled` cron config rows and parks the batch back
  to `next_restart` rather than applying them early.
- Publishing, backup, rollback, apply windows, and per-server serialization
  reuse the existing staged-batch pipeline and runtime-target guards.
