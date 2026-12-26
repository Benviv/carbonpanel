---
type: Failure Mode
title: "Known gaps — Current gaps + How to use this"
description: "A bind-mounted world is not quota-limited by Docker. storage.container_writable_mb"
status: stable
owners: [oss-runtime]
sources:
  - title: Parent concept
    resource: known-gaps.md
---
# Current gaps

- A bind-mounted world is not quota-limited by Docker. `storage.container_writable_mb`
  caps only the container writable layer when the root is writable.
  `storage.world_quota_mb` is portable panel admission: when set, create/recreate
  fails closed at the configured cap. Bytes are measured at
  the controller-visible server data path (or the controller mount of a node's
  shared storage), never at the daemon bind source. An unreadable root is
  unmeasured and refuses; an empty readable root can admit as zero. This is not
  an xfs/project or volume quota and is not `WorldDiskEnforced`. World growth
  stays unbounded at the node filesystem until a filesystem or volume quota
  exists. The collector also reports free inodes, backup staging and image-cache
  bytes as separate budgets; none is a hard world quota. It exposes
  `WorldLimitBytes` and `WorldQuotaExceeded` so the configured cap is comparable.
  Placement reserves configured writable/world caps plus a backup staging copy
  (and module sidecar memory) against measured node capacity, and refuses a
  disk-reserving request on an unmeasured node. That prevents panel over-commit,
  not filesystem growth.

- Daemon `/info` qualification warns when cgroup or storage-opt limits may be
  ignored (for example rootless on cgroup v1) and zeros the matching effective
  limit fields. A configured `storage.container_writable_mb` on the real
  container-create path now fails closed with a named capability reason when
  `/info` is unavailable, the daemon is rootless or userns-remapped, the storage
  driver is not overlay2, or the backing filesystem is not xfs; a read-only root
  needs no writable-layer cap. In-repo tests map `/info` payloads to those
  outcomes. Live confirmation that a target rootless or Desktop daemon actually
  honors or ignores cgroup and storage-opt flags remains OSS-247; the panel does
  not claim kernel enforcement from `/info` flags alone.

- Remote nodes without a controller-side storage mount can use the
  `carbon-storage` JSON accessor worker when `storage.worker_image` is set
  (Docker one-shot attach). File RPCs that open the injected storage resolver use it
  (list/get/update/delete/rename, folder create, copy/move, uploads,
  InitFileDownload, latest-log, zip extract, CreateArchive,
  DownloadArchive, ExportWorld, CreateServer manual pack).
  Snapshot create/rollback and worldstore backup/restore also use that
  accessor. `DownloadRemoteArchive` downloads to a controller temp file
  then writes or extracts through ForNode. Metrics still require shared
  storage or a further streaming worker path.

# How to use this

This concept is a map, not a backlog. The live tracker and
the reliability plan is authoritative for status. If a gap is fixed, update
this file in the same change.
