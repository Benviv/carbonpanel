---
type: Failure Mode
title: Remote node fallback
description: Operations that cannot resolve a remote node must error instead of using the controller's Docker socket.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/docker
  - internal/module/hooks.go
  - internal/docker/freezer.go
  - internal/snapshot
  - internal/worldstore
  - internal/scheduler
sources:
  - title: Fail-closed node resolution change
    resource: https://github.com/carbon-mine/carbonpanel/pull/225
---

# Symptom

A module, snapshot, sleep or file operation succeeds against the wrong host, or
silently operates on the controller's local Docker socket.

# What was fixed

Module, snapshot and deep-sleep helpers now return an error when the target node
cannot be resolved, and a module records the server's node ID. A cached client
is not reused after that node's host or TLS material changes. `GetClient` does
not answer a named node with the local daemon.

Module EXEC hooks also resolve their assigned node through Locator before
executing. A missing or unavailable node fails without a local exec, including
when the manager has only remote pool clients. A two-daemon regression fixture
guards against a successful command on the wrong daemon.

# Remaining exposure

- Hibernation resolves through Locator via `SetFreezerResolver`; a nil freezer
  from that callback must not be treated as the local daemon for a remote node.
- Creating a server, deleting it, mod installation, packwiz bake, snapshot
  create/restore, scheduled backup archives, and scheduled modpack sync use
  the node's mapped storage root. CreateServer places a manual server pack
  through the instance-owned storage resolver and refuses a missing remote adapter. A
  remote node with no shared mount is refused unless `storage.worker_image`
  is configured and the call path uses the instance-owned storage resolver (Get/Rename/
  List/Update/Delete, CreateFolder, Copy/Move, uploads, InitFileDownload,
  `serverLatestLog`, staged content, zip extract, CreateArchive,
  DownloadArchive, ExportWorld, snapshot create/rollback, worldstore
  backup/restore, DownloadRemoteArchive, and that server-pack write).

# Detection

Add a test with a server whose node cannot be resolved. The operation must
return an error and must not touch the local socket.

# Read next

- [Node resolution](../architecture/node-resolution.md)
- [Known gaps](known-gaps.md)
