---
type: Runbook
title: "Backup and restore — Use this when + Rules + Known gap + Read next"
description: "A backup, snapshot, restore or retention change is being made."
status: stable
owners: [oss-runtime]
sources:
  - title: Parent concept
    resource: backup-restore.md
---
# Use this when

A backup, snapshot, restore or retention change is being made.

# Rules

- Backups are native: the Backups tab, scheduled tasks and the CreateBackup
  RPC all run the same journaled pipeline (quiesce, manifest archive,
  verify, encrypt, upload, retain). The retired builtin-mc-backup sidecar is
  no longer seeded; its template row is removed only while no module
  references it, so existing installs keep working until their owners
  remove them.
- Supply S3 credentials and backup keys through configuration outside tracked source.
- The SDK addresses the configured bucket at the service endpoint. Object keys join the optional prefix, server ID and archive filename.
- Failure creating the backup row or recording an accepted PUT leaves the verified local archive and skips retention. A separate upload attempt binds the backup ID, backend, key and checksum before PUT. A later backup can verify those bytes and settle an existing catalog row. Retention can retire the local archive while preserving the attempt. An unsettled key is unavailable to remote restore and deletion.
- Retention protects the newest complete archive and checks its offsite witness with S3 before removing older remote copies. Manual deletion shares the backup transition and marks the row before removing any copy. Pending deletion permits retry and refuses lock or restore. Archive names include the backup ID, and deletion refuses artifacts shared by catalog rows.
- A restore must not overwrite a live world without an explicit confirmation.
- RestoreBackup checks World Library bindings and staged config, content and runtime work
  under the server journal lock; staging is refused while a restore holds it.
  Unbind, or clear the batch, then retry. A task already running also refuses it, and so does a command, script, modpack or pre-generation attempt still at work when the archive is ready. A panel file write, a staging step or a staged update that holds the server's data path then refuses it too; from then until the data is replaced, and a server that ran is started again, the restore holds that path, and a file write or staging step that asks for it is refused. A claim kept for a failed publication does not refuse the restore. An archive that the restore refuses for its manifest is refused before the server is stopped; one found wrong only while its files are extracted leaves a server that ran stopped.
- Streaming local/shared/worker backups enforce the same 4 GiB/file and 64 GiB
  total limits, plus 500,000 entries and a 128 MB manifest. Backup refuses a
  manifest restore would reject. Existing restore stage/old trees and failed
  commit temporaries require deliberate recovery; retries never erase them.

# Known gap
Scheduled backup archives, snapshot create/restore, and scheduled modpack
sync use the mapped world root, or the injected resolver's accessor when the node is
transport-only. Mod installation and packwiz bake write the mods folder on
that same root. Deleting a server still removes the stored data path. A backup of the whole data folder leaves out the top-level `.carbon-panel_modpack_git` clone; a backup of named paths archives what it names, the clone too. After a restore of a folder backup, the next run of each modpack task clones again and copies or stages the pack once more. A copy can overwrite restored files that the pack also provides, and the pre-update snapshot before it is best effort.

Panel database snapshots and the offline restore command are specified in
[ADR 0007](../../docs/adr/0007-panel-sqlite-snapshots.md) and
`docs/runbook-panel-db-restore.md`.

Before a controller upgrade, run the named operator script
`scripts/snapshot-panel-db.sh` (or `make snapshot-panel-db`). It writes
`carbon-panel-db-<timestamp>.sqlite` beside the data directory. Restore by
copying that file onto `database.path` with the panel stopped; do not touch
worlds or bind mounts. `make test`, `scripts/web-build.sh`, `make clean` and
`docker compose up`/`down` do not take or restore that snapshot.
`scripts/compose-upgrade.sh --apply` snapshots then recreates the panel
container with `up -d --pull always`; a failed snapshot stops before `up`.
Host data directories stay in place. Restore with
`scripts/compose-upgrade-rollback.sh` (copy-back, not a prune).

# Read next

- [Data safety](../invariants/data-safety.md)
- [Known failure modes](../failures/known-gaps.md)
