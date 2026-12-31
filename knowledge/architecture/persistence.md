---
type: Architecture
title: Persistence
description: SQLite is the controller's single-writer store, with embedded migrations and durable user data.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/db
  - internal/snapshot
  - internal/s3
  - scripts/snapshot-panel-db.sh
  - scripts/compose-upgrade-rollback.sh
sources:
  - title: Panel SQLite snapshots
    resource: ../../docs/adr/0007-panel-sqlite-snapshots.md
  - title: Superseded SQLite durability ADR
    resource: ../../docs/adr/0003-sqlite-durability.md
---

# Shape

The controller uses SQLite through GORM. The database file is the controller's
state; server worlds and backups live outside it and are persistent user data.
Migrations are embedded and run at startup. The shipped durability mode is a
daily `VACUUM INTO` snapshot with an integrity check and an explicit offline
restore (ADR 0007). It is not continuous replication. An extra on-demand
operator snapshot (`scripts/snapshot-panel-db.sh`) writes a timestamped file
beside the data directory and is restored by `scripts/compose-upgrade-rollback.sh`
(copy-back, not a prune); worlds stay on their bind mounts.

Worlds, snapshots and remote archives are handled by `internal/snapshot` and
`internal/s3`. The database holds metadata about them, never the world data
itself.

# Rules

- Migrations are forward-only. Do not drop or rewrite user data in a migration
  without an explicit, separately named destructive operation.
- A new table or column needs a test that covers a fresh database and an
  upgrade from the previous schema.
- Do not hold a write transaction while calling Docker or the network.
- A row that was read before a long step can be out of date when the step ends.
  Save only the columns that the step changed, as `UpdateServerFields` and
  `MoveServerToNode` do.
- A change that depends on the current row reads and saves it in one
  transaction that takes the writer lock first. `EditNode` writes the changed
  settings and endpoint generation while leaving enrollment state to its owner.
- `UpdateServer` saves only the fields it changes, on the rows as they are then.
  It saves nothing and answers `aborted` if it sets the version, loader, loader
  build or modpack and one of the first three has changed since it read the
  server, or if it needs a recreation and the proxy was switched on or off.
- `GetServerConfig` in the config service writes only to repair: when the config
  is missing, or its type, version, port or player limit is not the server's.
- A server is created on or moves to a node only while the node's row is there; a
  node is deleted only while no server or module is on it. Overlaps are refused.

# Read next

- [Database migration workflow](../workflows/db-migration.md)
- [Data safety](../invariants/data-safety.md)
