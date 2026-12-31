# Deployment modes

Supported ways to run Carbon Panel, what the repository encodes, and what still
needs a live host. This is the honest matrix for OSS-246: a green CI job is not
a create→join after upgrade.

## Shipped in this repository

| Mode | How | In-repo check | Live host still required |
| --- | --- | --- | --- |
| Docker Compose, host network (default) | `docker-compose.yml` `network_mode: host`; data bind-mounted at `/opt/carbon-panel/data` | `internal/docscheck` parses bind mounts, refuses privileged mode, and requires `scripts/compose-upgrade.sh` to recreate with `up -d --pull always` (never `down --volumes`) | Install from a pinned image, create a disposable server, join it, upgrade the panel image, confirm the world and SQLite file still exist and the server is joinable |
| Docker Compose, bridge | Commented alternative in the same compose file | File still bind-mounts data; ports stay comments until an operator uncomments them | Same join path on a host that cannot use host network |
| Native binary | `make prod` / `go build` with `./data` | `make clean` / `make test` / `make build` must not delete `./data` (`upgrade_safety_test.go`) | Process upgrade (stop, replace binary, start) with the same data directory |
| Operator DB snapshot | `scripts/snapshot-panel-db.sh` / `make snapshot-panel-db` | Script writes beside the data dir; restore is copy-back | Snapshot on a running install before a real image bump |
| Compose DB rollback | `scripts/compose-upgrade-rollback.sh` / `make compose-upgrade-rollback` | Copy-back onto `carbon-panel.db`; never a volumes-deleting compose down; worlds and backups dirs stay | Interrupted upgrade and disk-full while a world stays joinable |

The compose upgrade path is:

```sh
scripts/compose-upgrade.sh --data-dir /opt/carbon-panel/data
# review the printed commands, then:
scripts/compose-upgrade.sh --data-dir /opt/carbon-panel/data --apply
```

`--apply` snapshots the controller SQLite file, then runs
`docker compose up -d --pull always`. If the snapshot fails (disk-full or an
interrupted copy), the script **stops before compose up**. It does not run
`docker compose down`, does not pass `--volumes`, and does not `docker volume rm`.
Bind-mounted worlds and backups stay on the host.

Copy-back rollback (panel stopped):

```sh
scripts/compose-upgrade-rollback.sh \
  --data-dir /opt/carbon-panel/data \
  --snapshot /opt/carbon-panel/carbon-panel-db-YYYYMMDDTHHMMSSZ.sqlite
# review the printed commands, then:
scripts/compose-upgrade-rollback.sh \
  --data-dir /opt/carbon-panel/data \
  --snapshot /opt/carbon-panel/carbon-panel-db-YYYYMMDDTHHMMSSZ.sqlite \
  --apply
```

That copies the snapshot onto `carbon-panel.db` and drops WAL sidecars. It does
not prune Docker volumes and does not delete world or backups directories.
See `docs/runbook-panel-db-restore.md`.

## Legacy remote Docker daemon identity

Carbon Panel records the Docker daemon ID for a legacy remote node and keeps
that identity pin when you edit the host or TLS settings. If a connection
check reports an identity mismatch, use **Edit node** to restore the address
and TLS settings for the original daemon, then use **Ping** to check the
connection.

For a permanently different daemon, use **Add node** to register it separately.
There is no in-place pin reset. Existing workloads and their operation records
remain bound to the original node. Use a supported migration while the
original node is available, or restore a verified backup on the replacement.

## Status sidecar module

The built-in Status Panel module runs `cmd/status`, whose `/`, `/api/status`
and `/health` endpoints have **no request authentication**. The controller
itself defaults `HOST=127.0.0.1`; the shipped module template explicitly sets
`HOST=0.0.0.0` inside its container so the panel's port proxy can reach the
published port. Deployments that run `cmd/status` outside that module must set
`HOST` deliberately. Restrict the published port to trusted networks and never
treat the status endpoints as an authenticated API.

## Geyser / Bedrock UDP binding

The `cmd/geyser` entrypoint generates `bedrock.address: 127.0.0.1` when
`BEDROCK_ADDRESS` is unset. A standalone entrypoint therefore listens only on
loopback until an operator opts in to a wider bind by setting `BEDROCK_ADDRESS`
explicitly (for example `0.0.0.0` or a private interface address). An explicit
wildcard bind prints a warning; the published UDP port must still be restricted
to trusted networks.

The built-in Geyser module keeps an explicit `BEDROCK_ADDRESS=0.0.0.0` in its
default environment. That is intentional: the panel's UDP port proxy dials the
container IP, so a loopback-only listener inside the container would be
unreachable. Module instances created before this change already carry that
explicit value, so their behavior is unchanged. Only direct entrypoint runs that
relied on the old implicit `0.0.0.0` default need a migration: set
`BEDROCK_ADDRESS=0.0.0.0` (or a specific interface address) in the container
environment, or accept loopback-only exposure. Existing generated
`/data/config.yml` files are never rewritten unless `OVERWRITE_CONFIG=true`, so
changing the default does not silently rewrite a running Geyser configuration.

## Not shipped

| Mode | Status |
| --- | --- |
| Helm | **Not shipped.** There is no chart in this repository. Do not document or test a Helm upgrade path until a chart exists. |
| Terraform / OpenTofu | **Not shipped.** There is no Terraform root module for Carbon Panel. |
| Kubernetes manifests | **Not shipped.** |
| Windows containers | **Not supported.** A Windows controller talking to Linux Docker (Desktop/WSL) is a different mode from running the panel image as a Windows container. |

## Hosted Compose qualification

Run [Compose release qualification](../.github/workflows/compose-release-qualification.yml)
with the successful build-only Release run ID, full staged product SHA, and prior
published Stable release tag. To rehearse a harness PR, include a line in the
PR body in the form below.

```text
Compose staging: <run ID> <full staged product SHA> <prior Stable tag>
```

Each host/bridge runner assembles the candidate OCI image from verified staged
Linux amd64 bytes and uses an immutable digest on a loopback-only registry.
It runs a clean candidate install and a prior Stable install with a disposable
Minecraft world and auto-start enabled. Panel shutdown stops managed servers,
and the new controller starts the fixture from its persisted auto-start setting. It checks a real Minecraft login and online roster, the
snapshot-before-recreate path, real ENOSPC on an isolated snapshot filesystem,
interruption during image pull, privilege and mount parity, copy-back to the
prior image, and game restart with a persistent world gamerule. The run records
both the harness and product SHAs, archive and binary hashes, the tested image
digests, and each observed result. Use fresh staged artifacts from the final
product SHA for a final candidate decision.

## Live-host criteria (not claimed by CI)

These remain unqualified until run on an owned disposable host:

- Clean-machine install from a pinned release image with no sibling git
  checkout or workstation paths.
- Full user path in each claimed mode: create → join → edit → backup → restore
  → restart → export.
- Interrupted upgrade and disk-full rollback **on a live host** while a world
  stays joinable. In-repo policy: snapshot failure aborts before `up`; rollback
  is copy-back (`scripts/compose-upgrade-rollback.sh`), not a prune.
- Rootless Docker, Docker Desktop/WSL path translation, and remote Docker
  endpoints: engine capability is preflighted in `internal/docker`, but a real
  upgrade of the panel itself on those daemons is not CI.
- Effective container overrides after a panel image swap (no extra privilege
  compared with the previous image).
