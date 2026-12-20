# Panel database backup and restore

How to back up and restore the Carbon Panel database (`database.path`, the
SQLite file that holds servers, nodes, users and operation state).

`database.path` is independent of `storage.data_dir`: the database may live
outside the data directory, and daily snapshots are written under
`storage.data_dir/backups`. Resolve the path first and use it for every
copy, rollback and WAL/SHM cleanup.

## Durability model

What the panel promises, and what it does not:

- The database runs in **WAL mode with `synchronous=NORMAL`**. A hard crash
  (power loss, kernel panic) may lose the most recent writes. This is a
  deliberate durability/throughput trade-off.
- **Daily snapshots** (`database.panel_backup: daily`) are taken with
  `VACUUM INTO`, so each snapshot is a *crash-consistent* copy of a live
  database, integrity-checked before it replaces the previous snapshot. A
  restore therefore bounds data loss to the last snapshot.
- In-flight Docker operations are journaled separately: after any restore or
  crash, startup recovery reconciles interrupted mutations before releasing
  server lifecycle locks.

There is **no automatic restore**. Snapshots are not shipped off the host by
this mechanism (this is not Litestream); use the encrypted offsite backup
system for worlds, and ship panel snapshots with your own tooling if needed.

## Find the database path

Use the `database.path` the panel actually loads, not an assumed
`<data-dir>/carbon-panel.db`:

- Read `database.path` from the config file the panel starts with
  (`config.yaml`) or the `CARBONPANEL_DATABASE_PATH` environment variable.
- In Docker, that value is the path **inside the container**. Translate it
  through the bind mount to the host path before copying files. With the
  shipped Compose file (`/opt/carbon-panel/data:/app/data`),
  `/app/data/carbon-panel.db` in the container is
  `/opt/carbon-panel/data/carbon-panel.db` on the host.
- `storage.data_dir` is where daily snapshots go
  (`<storage.data_dir>/backups`); it does not override `database.path`.

The examples below use these host paths:

```sh
DB=/opt/carbon-panel/data/carbon-panel.db   # host path for database.path
DATA_DIR=/opt/carbon-panel/data             # host path for storage.data_dir
SNAPSHOT=/opt/carbon-panel/carbon-panel-db-YYYYMMDDTHHMMSSZ.sqlite  # file to restore
```

## Upgrade snapshot (named operator script)

Daily `VACUUM INTO` snapshots are the in-process durability mode (ADR 0007).
Before a controller image or schema upgrade, take an extra on-demand copy with
the named operator script. Ordinary `make test`, `scripts/web-build.sh`,
`make clean`, `docker compose up` and `docker compose down` never invoke it.
The named Compose image recreate is `scripts/compose-upgrade.sh` (see
`docs/deployment-modes.md`); that script snapshots first when you pass `--apply`.

```sh
bash scripts/snapshot-panel-db.sh --data-dir "$DATA_DIR" --db "$DB"
```

`--db` defaults to `<data-dir>/carbon-panel.db`; pass it whenever
`database.path` is somewhere else (for example when `storage.data_dir` is a
separate directory). From a repo checkout with the default `./data` layout:

```sh
make snapshot-panel-db
```

`make snapshot-panel-db` uses those same defaults, so it is only correct when
`database.path` is `./data/carbon-panel.db`.

The script writes `carbon-panel-db-<UTC timestamp>.sqlite` **beside** the data
directory (sibling of `data/`, not inside it). Worlds, backups and other bind
mounts are not read or written.

`scripts/compose-upgrade.sh --apply` snapshots `<data-dir>/carbon-panel.db`
only (it has no `--db` option). If `database.path` is elsewhere, take the
snapshot above with `--db` first, then recreate with
`docker compose up -d --pull always`; never use a volumes-delete flag.

## Restoring an upgrade snapshot

1. **Stop the panel** (`docker compose stop`, or `docker compose down` without
   a volumes-delete flag). Bind mounts and world directories stay on the host.

2. **Verify the snapshot** before copying it (see
   [Verifying snapshots without restoring](#verifying-snapshots-without-restoring)).
   Do not restore a file that does not report `ok`.

3. **Copy the snapshot over `database.path` only** with the named rollback
   script (preferred; it is dry-run unless you pass `--apply`) or by hand:

   ```sh
   bash scripts/compose-upgrade-rollback.sh \
     --data-dir "$DATA_DIR" \
     --db "$DB" \
     --snapshot "$SNAPSHOT"
   # review the printed copy-back, then repeat with --apply
   ```

   Equivalent copy-back:

   ```sh
   cp "$SNAPSHOT" "$DB" && rm -f "$DB-wal" "$DB-shm"
   ```

   Keep the panel stopped if copying the snapshot or removing the stale sidecars fails.
   The sidecars are named after the full database path
   (`<database.path>-wal`, `<database.path>-shm`), so a database named
   `panel.db` has `panel.db-wal` and `panel.db-shm`. Do not copy the snapshot
   onto worlds, `servers/`, or the backups mount. Do not `docker volume prune`.
   Rollback is this copy-back, not a destructive compose down.

4. **Start the panel** and confirm the server list matches the snapshot.

Interrupted upgrade / disk-full: `scripts/compose-upgrade.sh --apply` does not
run `compose up` if the snapshot failed. The previous panel image is still the
one that is running (or last running). Use copy-back only if the live SQLite
file is damaged; worlds stay on the bind mount either way.

You can also feed the same file to `carbon-panel -restore-panel-backup` if the
binary is available; that path keeps the previous database at
`<database.path>.pre-restore`. Run it with the same config (and mounts) as the
panel so it resolves the same `database.path`. Copy-back is the documented
rollback when you only have the snapshot file.

## Restoring a daily snapshot

1. **Stop the panel.** The restore swaps database files and must not race a
   running process.

2. **Verify the snapshot, then restore it:**

   ```sh
   SNAP="$DATA_DIR/backups/panel-YYYYMMDD.sqlite"
   test -s "$SNAP" || { echo "missing or empty: $SNAP" >&2; exit 1; }
   sqlite3 -readonly "$SNAP" "PRAGMA integrity_check;"
   # or the Python 3 form in
   # "Verifying snapshots without restoring" below
   carbon-panel -config /opt/carbon-panel -restore-panel-backup "$SNAP"
   ```

   The integrity check must print `ok` before you restore. `-config` takes the
   panel's configuration file or the directory that contains `config.yaml`
   (here `/opt/carbon-panel`). If nothing is found at that path the command
   stops with an error, so a mistyped path cannot restore into the default
   `database.path`.
   Run the restore with the same working directory and environment as the
   panel, so relative paths and `CARBONPANEL_*` overrides resolve to the same
   `database.path`. When the panel runs in Docker, the configured path is the
   container path: run the restore in an equivalent container with the same
   config and bind mounts, or set `CARBONPANEL_DATABASE_PATH` to the host path.

   The command:
   - refuses to install a snapshot that fails `PRAGMA integrity_check`;
   - keeps the previous database at `<database.path>.pre-restore`;
   - removes stale `-wal` / `-shm` sidecars left by the previous database
     (a leftover `-wal` would be replayed over the restored file and corrupt
     it on the next start);
   - re-checks the installed file before exiting.

3. **Start the panel** and verify: log in, check the dashboard loads and the
   server list matches the snapshot date.

If the restore command reports that a stale sidecar could not be removed,
delete `<database.path>-wal` and `<database.path>-shm` manually **before**
starting the panel.

### Manual fallback

If the binary cannot run on the host: stop the panel, verify the snapshot
first (see [Verifying snapshots without restoring](#verifying-snapshots-without-restoring)),
use the same verified `$SNAP` path from the daily restore steps. Move the current
database aside, install the snapshot, then remove the stale sidecars:

```sh
test -s "$SNAP" && test ! -e "$DB.pre-restore" &&
  mv "$DB" "$DB.pre-restore" &&
  cp "$SNAP" "$DB" &&
  rm -f "$DB-wal" "$DB-shm"
```

If `$DB.pre-restore` already exists, preserve it under a separate name before
retrying. Keep the panel stopped until the snapshot is installed and stale
sidecar cleanup succeeds.

## Rolling back a mistaken restore

The replaced database is kept at `<database.path>.pre-restore`. Stop the
panel, move it back to `database.path`, and remove any
`<database.path>-wal` / `<database.path>-shm` sidecars again:

```sh
mv "$DB.pre-restore" "$DB" && rm -f "$DB-wal" "$DB-shm"
```

Keep the panel stopped if either command fails. A failed move leaves the
current database and its sidecars in place.

## Verifying snapshots without restoring

Both forms below open the snapshot read-only, and both refuse a missing or
empty file: SQLite treats an empty file as an empty database and
`integrity_check` would print `ok`.

With the `sqlite3` CLI:

```sh
snapshot=/path/to/snapshot.sqlite
test -s "$snapshot" || { echo "missing or empty: $snapshot" >&2; exit 1; }
sqlite3 -readonly "$snapshot" "PRAGMA integrity_check;"
```

Or with Python 3's built-in `sqlite3` module (no CLI install needed):

```sh
python3 - /path/to/snapshot.sqlite <<'PY'
import sqlite3, sys
from pathlib import Path
path = Path(sys.argv[1])
if not path.is_file() or path.stat().st_size == 0:
    sys.exit(f"error: missing or empty: {path}")
uri = path.resolve().as_uri() + "?mode=ro"
con = None
try:
    con = sqlite3.connect(uri, uri=True)
    print(con.execute("PRAGMA integrity_check").fetchone()[0])
except sqlite3.DatabaseError as err:
    print(f"error: {err}")
finally:
    if con is not None:
        con.close()
PY
```

`ok` means the snapshot is readable and consistent. Any other output
(including an `error:` line) means do not restore it: keep the current
database and the snapshot for inspection.

Snapshots older than `database.panel_backup_keep` days are pruned
automatically at the next backup.
