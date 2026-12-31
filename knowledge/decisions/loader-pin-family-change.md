---
type: Decision
title: Loader build pins clear on a loader family change
description: A loader pin belongs to the loader family that produced it; a family change clears an omitted pin, applies an explicit destination pin, and never restores a historical pin.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/db/loader_version.go
  - internal/db/staged_runtime.go
  - internal/db/server_runtime.go
  - internal/rpc/services/server.go
  - internal/rpc/handlers/packwiz_ops.go
  - proto/carbonpanel/v1/server.proto
sources:
  - title: OSS-524
    resource: https://carbonpanel.atlassian.net/browse/OSS-524
  - title: Typed runtime patches in the one staged batch
    resource: staged-runtime-patch.md
---
# Choice

A pinned loader build belongs to the loader family that accepts it. Every
pin-aware write validates an explicit `loader_version` against the loader that
will actually apply: a non-empty value replaces the pin; empty, `latest` or
`none` clears it. An omitted pin clears when the family changes and otherwise
preserves the stored value.

The immediate `UpdateServer` path compares the live row with the request. The
typed `StageServerRuntimeUpdate` path resolves the batch's effective loader in
its staging transaction by overlaying the live row, the staged payloads and the
incoming patch. An explicit pin is validated against that destination. An
omitted pin clears when the patch moves the batch to another family and
otherwise keeps the staged pin. A pin sent without a loader cannot name its
family; when the batch already stages a different loader, staging refuses it
and requires the destination loader with the pin. The staged payload records
`loader_version: ""` against the old value in `base_payload` for the normal
compare-and-set and rollback path.

Switching away and back does not resurrect a cleared pin; only an explicit
destination pin with its loader restores a build. A pin for a loader that takes
no build (for example Paper) is refused before any live or staged write. The
Overview control clears the pin on a family change and sends either that clear
or a deliberate replacement.

# Consequences

- A Fabric build cannot silently become Forge, NeoForge or Quilt, and a switch
  to a pin-free loader drops the hidden pin.
- A later typed patch cannot carry the live family's stale pin into a staged
  family; it is validated against the staged destination or refused.
- Historical pins do not reappear after a round trip through another loader.
- Existing admission, batch window/revision, base-value and rollback rules are
  unchanged; only omitted-pin meaning during a real family change is defined.

# Scope and follow-up

This covers both edit paths and a packwiz deploy, which clears the pin when changing the
loader and does not apply the pack's. [A failed bake](packwiz-incomplete-bake.md) puts the
loader and pin back only if it changed no file and the version and loader still match. Modpack
attachment (`UpdateServer`) still assigns `ModLoader` and can leave a stale pin: OSS-524 follow-up.
