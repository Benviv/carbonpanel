# ADR 0005 — Node-aware file access

Date: 2026-10-27
Status: Accepted
Issue: OSS-232 (MINE-255)

## Context

File, configuration and content I/O assumed the controller's filesystem:
`FileService` joined `server.DataPath` with caller paths and read/wrote
directly. That is only correct when the server's node is the controller's own
Docker daemon. On a remote node the data lives on another machine, and
controller-local writes silently land in the wrong place; the restore path
already had a hand-written guard against exactly this
(`requireLocalRestoreStorage`), but the rest of the file surface did not.

## Decision

**Route file, configuration and content I/O through a node-aware accessor**
(`internal/nodestorage`):

- `Accessor` is confined to one server data root (`os.Root`), rejects
  absolute and escaping paths, and refuses symlink writes — the file
  service's long-standing safety rules, enforced in one place.
- `ForNode` resolves the owning node: local nodes (unix socket or loopback
  daemon — ADR-adjacent to the `IsLocal` derivation in node creation) get the
  confined local accessor; **remote nodes are refused with a typed
  `ErrUnavailable`** until their storage is reachable. There is no local-path
  fallback for remote nodes, ever.
- **Shared-storage mapping.** A node may declare `storage_root` (node-side
  root of the shared storage that holds its server data directories) and
  `controller_storage_root` (where the controller mounts the same storage;
  defaults to `storage_root` when the paths are identical on both sides).
  `MapDataPath` maps a server data root to the controller-side directory
  `Join(controller_root, Base(data_root))` for such remote nodes; local nodes
  keep the path unchanged. Remote nodes without a storage root keep the typed
  refusal — a controller-local path is never silently mistaken for the node's
  data.
- Before mapping or opening shared storage, the controller verifies that the
  export lists the configured node ID in the regular
  `.carbonpanel-shared-storage` file. A pre-existing controller directory on
  its own cannot distinguish a mounted export from an unmounted fallback.
  `EnsureDataRoot` creates a missing server directory using the same open
  storage root that passed the identity check. The operator places the
  marker on the verified export, as described in the
  [server lifecycle runbook](../runbook-server-operations.md#verify-a-remote-shared-storage-mount).
- `NodePath` provides the node-side view for the compute plane: Docker bind
  sources under a server data root map to the node-side storage root, so
  containers on that node bind its own layout.

Content RPCs (get/update/delete/rename) route through the accessor in this
change. Backup and restore resolve `server.DataPath` through the same mapping
(worldstore seam and the legacy zip/extract pipelines), and
`requireLocalRestoreStorage` now accepts remote nodes on shared storage. The
remaining direct-path pipelines — listing, upload, extraction, archives,
copy/move, content installs (mods, datapacks), proxy secret sync and support
bundles — resolve the mapped root through `dataRootFor` while keeping their
own staging and containment.

## Consequences

- A remote-node server now fails file operations *loudly* (503) instead of
  silently corrupting controller-local state.
- Remote nodes on shared storage (NFS and friends) serve file I/O,
  backup and restore through the controller's mount of that storage, without
  waiting for a remote adapter. Nodes without reachable storage keep the
  typed refusal.
- The storage-root columns are part of the node's create/update API and
  model. `Store.CreateNode` uses an explicit column whitelist for insert —
  new node columns must be added there or they are silently dropped.
- Path safety and symlink rules are enforced at one boundary instead of
  scattered per call site; the existing inline checks remain as defense in
  depth.
- Docker bind sources are translated to the node's layout: the server data
  bind and module volume binds under the server data root map to the
  node-side storage root on nodes that declare shared storage. Binds that
  cannot be represented there are skipped with a warning instead of mounting
  a controller-local path into a remote container.
- The remote adapter (per-node `carbon-storage` style channel over the node's
  Docker daemon) plugs into `ForNode` without further API change and remains
  the tracked remainder of OSS-232 for nodes without shared storage.
