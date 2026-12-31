---
type: Runbook
title: Backup and restore
description: Where panel database snapshot, backup storage, restore and retention are specified.
status: stable
owners: [oss-runtime]
code_refs: [internal/s3, internal/snapshot, internal/scheduler, internal/worldstore, scripts/snapshot-panel-db.sh, scripts/compose-upgrade.sh, scripts/compose-upgrade-rollback.sh, scripts/qualify_packaged_panel_restore.py, .github/workflows/panel-restore-qualification.yml, docker-compose.yml, web/carbon-panel/src/lib/components/server-backups.svelte]
sources:
  - title: Streaming limits and recovery
    resource: ../../docs/storage-streaming.md
  - title: Backup confirmation issue
    resource: ../../docs/issues/013-UI-5-backup-confirmation-dialogs.md
  - title: Snapshot integrity issue
    resource: ../../docs/issues/015-DEP-3-snapshot-integrity-concurrency-retention.md
  - title: Packaged Panel database restore workflow
    resource: ../../.github/workflows/panel-restore-qualification.yml
---

# Parts

- [Backup and restore — Use this when + Rules + Known gap + Read next](backup-restore-use-this-when.md) — A backup, snapshot, restore or retention change is being made.

# Key facts

- A backup, snapshot, restore or retention change is being made.
- Scheduled backup archives, snapshot create/restore, and scheduled modpack
- Panel database snapshots and the offline restore command are specified in
- A backup is not complete until it can be restored. Test the restore path. It is recorded as verified stopped only when the server was down; one of a server that is up, or may be, and was not flushed is crash-consistent. `stop_for_backup` reads the container and leaves alone a paused server, one marked as failed that Docker still tries to start, and one in an unknown state.
- `docs/runbook-panel-db-restore.md`.
- Dispatch the Packaged Panel database restore workflow with the exact release
  build run and product commit. It uses the staged Linux archive to verify daily
  snapshot restore, retained pre-restore state, and authenticated inventory after
  restart on a disposable hosted runner.
- Before a controller upgrade, run the named operator script
- `scripts/snapshot-panel-db.sh` (or `make snapshot-panel-db`). It writes
- `carbon-panel-db-<timestamp>.sqlite` beside the data directory. Restore by
- copying that file onto `database.path` with the panel stopped; do not touch
- `docker compose up`/`down` do not take or restore that snapshot.
- `scripts/compose-upgrade.sh --apply` snapshots then recreates the panel
- container with `up -d --pull always`; a failed snapshot stops before `up`.
- verify, encrypt, upload, retain). The retired builtin-mc-backup sidecar is
- S3 credentials and any backup keys come from configuration, never from
- A restore must not overwrite a live world without an explicit confirmation.
- The delete confirmation keeps the table mounted behind the loading state so keyboard focus returns to the matching Retry delete button if deletion remains pending.
- RestoreBackup writes an Activity row for some outcomes, not for every attempt.
  It writes `backup.restore` after a restore completes. It writes
  `backup.restore.refused` with a stable reason when its own authorization check
  fails, staged work is pending, a task is running or working on the server, a
  panel file write, a staging step or a staged update holds its data path, the
  backup record is still marked `restoring`, a World Library binding is active,
  or another operation owns the server. Any other error writes no row, for
  example a backup or server that is not found, a check or storage lookup that
  errors, a lifecycle transition in flight (where a restore that overlaps
  another restore of the server ends), or a restore that fails. An audit write
  that fails does not change the restore result.
- total limits, plus 500,000 entries and a 128 MB manifest. Backup refuses a
- manifest restore would reject. Existing restore stage/old trees and failed
- [ADR 0007](../../docs/adr/0007-panel-sqlite-snapshots.md) and
- Host data directories stay in place. Restore with
- `scripts/compose-upgrade-rollback.sh` (copy-back, not a prune).
