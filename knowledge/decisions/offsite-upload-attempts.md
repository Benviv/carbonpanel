---
type: Decision
title: Offsite upload attempts survive backup retention
description: A private upload attempt preserves uncertain S3 object identity outside the backup catalog.
status: stable
owners: [oss-runtime]
code_refs: [internal/db/backups.go, internal/db/models.go, internal/s3/s3.go, internal/scheduler/backup.go]
sources:
  - title: Backups operator guide
    resource: ../../docs/carbon-panel/src/content/docs/guides/backups.mdx
  - title: Backup and restore runbook
    resource: ../operations/backup-restore-use-this-when.md
---

# Choice

Persist the backup ID, server, backend, exact key, size and checksum before
PUT. Publish a successful PUT through the normal catalog path. Recover an
uncertain PUT only by checking the size and checksum of the exact object on
the same backend. Settlement requires the matching existing backup row and
clears the attempt in the same SQLite transaction.

# Consequence

Keeping the attempt outside the backup row allows normal retention to retire
that row without losing the uncertain object identity. A detached attempt
cannot create a restorable backup or authorize provider deletion. When GET
is denied, later successful PUTs can still be cataloged normally.
