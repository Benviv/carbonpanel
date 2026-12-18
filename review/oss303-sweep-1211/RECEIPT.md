# OSS-303 runtime acceptance — Kreatopolis-server (evidence lane)

Date: 2026-12-11 (UTC) · Worktree: `C:/carbonpanel-wt/oss303-sweep-1211` (detached)
Head: `7b6758b9edbdc6640b40b81ef5de510880bfa208`
Tree at start: clean (`git status --porcelain` empty). No repo source was edited, nothing pushed, Jira/GitHub untouched.

## Verdict

**PASS** for the panel runtime with a manifest-bearing fixture built from the published pack content.
OSS-303's original blocker is confirmed as a **pack packaging defect** (no `manifest.json` in the published zip); the panel's rejection is correct, and the same content runs cleanly once a manifest is supplied.

| Criterion | Result | Evidence |
|---|---|---|
| Import accepted | PASS (fixture) | `ModpackService/ImportUploadedModpack` returned manual pack `375ab38c-8d7e-4d93-99a0-1193e63a0808`, NeoForge, MC 1.21.1 |
| RUNNING within 15 min | PASS — ~57 s | Start 12:17:42Z → `SERVER_STATUS_RUNNING` 12:18:39Z (poll log `status-poll.log`) |
| No crash / OOM / mod-resolution error | PASS | 0 matches for `OutOfMemory`, `Missing or unsupported mandatory`, `mod resolution`, `crash report`; `OOMKilled=false`; only 4 ERROR lines, all from the synthetic login probe (below) |
| Join succeeds | PASS via protocol handshake | SLP status ping on `172.25.139.80:25565` twice: MC 1.21.1, protocol 767, `isModded: true`, 0/20; panel recorded `joinObservationKind: playable` at 12:18:37.194Z. No Minecraft client is installed. |
| TPS ≥ 18 after warmup | PASS — 20.000 | `neoforge tps` after ~5 min uptime: Overworld/Nether/End/Overall 20.000 TPS, 0.168 ms/tick |
| Clean stop | PASS | RCON graceful stop, all chunks saved, `mc-server-runner Done`, `ExitCode=0`, `OOMKilled=false`, panel `SERVER_STATUS_STOPPED` |

Extra observation (not part of the pack verdict): a fresh API-only panel starts with **zero registered nodes**. The first `CreateServer` failed `resource_exhausted: placement failed: no reachable Docker node has capacity for 2048 MB memory and 0 MB disk ...` (`internal/rpc/services/server.go:584`). Calling `NodeService/ScanNodes`, then `NodeService/CreateNode` with `unix:///var/run/docker.sock`, made the node online and the same request succeeded. The message is misleading when no node exists at all, but this is setup/UX, not an OSS-303 blocker (the UI onboarding normally enrolls the node).

## Fixture substitution (explicit)

The published artifact `D:/carbonpanel-resume-1126/review/oss303312-kreatopolis-1210/Kreatopolis-server.zip` has **no `manifest.json`**; that is why OSS-303 blocked (`invalid_argument: no manifest.json found in modpack`). The claimed OSS-440 "generated manifest-bearing pack" does **not** exist as an archive: `D:/carbonpanel-resume-1126/review/oss440-kreatopolis-generated-1210/` contains `generated-world/` and screenshot tiles only. A repo-wide search under `D:/carbonpanel-resume-1126/review` found no `*.mrpack`, `manifest.json`, or `modrinth.index.json`.

Therefore the import fixture was **rebuilt from the same published pack content**:

- Source zip: `Kreatopolis-server.zip`, 179,852,749 bytes, SHA-256 `A67D50C37452BA3D94E67C2E63650F58BE985756C9299920A5DEAC32262B6F1A`
- Fixture: `Kreatopolis-server-manifest-fixture.zip`, 180,142,037 bytes, SHA-256 `7C28FD7D6187EC222A210BF4C7B16D0CBC362D4C85924DA46392C5FD5A01DE69`
- Layout: generated CurseForge `manifest.json` at root + every original pack path moved under `overrides/` (no `files[]` downloads; all content bundled). Manifest: `manifestType=minecraftModpack`, `minecraft.version=1.21.1`, `modLoaders=[{"id":"neoforge-21.1.265","primary":true}]`, name `Kreatopolis-server`, version `1.9.1+oss303-manifest-fixture`.
- An `.mrpack` would **not** work with this importer: it requires a file named `manifest.json` (Modrinth packs ship `modrinth.index.json`), so the CurseForge-schema wrapper was chosen.
- The OSS-440 saved world was **not** bundled; the pack's own `world/datapacks/kreatopolis_settings` shipped, and the server generated a fresh world (normal first-run behavior). Published pack content is otherwise unchanged (55 mods, configs, `server.properties`, ops/whitelist).

This substitution tests the panel path exactly (manual import → `TYPE=AUTO_CURSEFORGE` + `CF_MODPACK_ZIP=/data/modpack.zip`); it does not assert anything about the unmanifested zip, which remains unimportable.

## Environment

- Docker engine: `DOCKER_HOST=tcp://172.25.139.80:2375` (WSL2, 29.3.0, 20 CPU, 31,912 MB); default npipe dead.
- Panel network: `carbon-panel-network` (172.18.0.0/16, gateway 172.18.0.1). Egress probe from that network: `maven.neoforged.net` + `api.modrinth.com` HTTPS OK; no DNS/NAT workaround was needed.
- Panel image `oss303-panel:7b6758b9` (manifest digest `sha256:cb79d1481e573202327c34718b168d3db009bc5722813051be7d916c81683e60`, 48,784,536 bytes) = `carbon-panel:review` with a head-built Linux binary (`Version=oss303-review`, `Commit=7b6758b9...`, `Date=2026-12-11`). The head build is API-only: `web/carbon-panel/build` in the tree contains only `.gitkeep`, so the embedded UI has no assets. API behavior is head code; no frontend assertions were made.
- Panel container `16b765abaa12` (name `oss303-panel`), network `carbon-panel-network`, `-p 18093:8080`, `--memory 1g`, host `/var/run/docker.sock`, named volumes `oss303-data|backups|tmp` at `/app/{data,backups,tmp}`, config `/app/config.yaml`.
- Data path translation proven at startup: `Server data directory /app/data maps to /var/lib/docker/volumes/oss303-data/_data on the Docker host (container volume)`.

## Exact steps / IDs

1. Panel: `http://172.25.139.80:18093` (health `{"status":"ok"}`). Admin `oss303review` registered as first user (role admin).
2. Import:
   - `UploadService/InitUpload` (5 MiB chunks — server max 10 MiB) → session `ac9cedb3-5101-45ba-aa1b-9bac8833a471`, 35 chunks, 180,142,037 bytes.
   - `ModpackService/ImportUploadedModpack` → id `375ab38c-8d7e-4d93-99a0-1193e63a0808`, indexer `manual`, `mcVersion=1.21.1`, `modLoaders=["neoforge"]`, `recommendedRam=6144`.
3. Node: `ScanNodes` then `CreateNode` → `a7bc2d64-bf6f-4c50-a1ce-481d43ad72af`, `unix:///var/run/docker.sock`, max 8192 MB / 4 servers, status ONLINE.
4. `ServerService/CreateServer`: name `OSS-303 Kreatopolis`, `modLoader=MOD_LOADER_NEOFORGE`, `mcVersion=1.21.1` (the pack's newest/only advertised version), `memory=2048`, port 25565, modpack ids above → server `a4968aaa-7a18-4a6b-82cf-dcaf7c902325` (`/app/data/servers/oss-303_kreatopolis_a4968aaa-...`).
5. `StartServer` at 12:17:42Z → container `fcb77f0e8679c81cd6b1c431f01818886ab4a64a9cc691b335e4b77434277375`, image `itzg/minecraft-server:java21`, memory limit 2,147,483,648 B, ports `0.0.0.0:25565→25565`, `127.0.0.1:25575→25575`, IP 172.18.0.8, env `TYPE=AUTO_CURSEFORGE`, `CF_MODPACK_ZIP=/data/modpack.zip`, `VERSION=1.21.1`, `EULA=TRUE`, generated `RCON_PASSWORD`.
6. Warmup + verification: ~5 min after RUNNING, `SendCommand` `neoforge tps`, `list`; SLP handshake from Windows.
7. `StopServer` at 12:23:08Z; `DeleteServer` afterwards (returned `{}`; server container gone). Panel container and all three volumes removed.

## Console excerpts (ANSI stripped)

Boot (12:18:15–27):
```
NeoForge mod loading, version 21.1.265, for MC 1.21.1
Starting minecraft server version 1.21.1
Starting Minecraft server on *:25565
Preparing level "world"
Preparing spawn area: 89%
Done (4.681s)! For help, type "help"
Successfully initialized permission handler neoforge:default_handler
```

TPS at ~12:22:55:
```
Overworld: 20.000 TPS (0.145 ms/tick)
The Nether: 20.000 TPS (0.005 ms/tick)
The End: 20.000 TPS (0.003 ms/tick)
Overall: 20.000 TPS (0.168 ms/tick)
```
`list`: `There are 0 of a max of 20 players online:` (no client was connected; join was verified by SLP, not by a player session).

Only error present (12:18:56 and 12:22:55, one per synthetic probe):
```
[Netty Epoll Server IO #4/ERROR] [minecraft/PacketEncoder]: Error sending packet clientbound/minecraft:disconnect
io.netty.handler.codec.EncoderException: Sending unknown packet 'clientbound/minecraft:disconnect'
```
Both timestamps match the two `mcping.py` login-state probes (the script completed the SLP status exchange, then sent a bare login-start and the server closed the connection). This is a probe artifact, not a pack or panel defect; the server stayed RUNNING and TPS 20.0.

Shutdown:
```
[RCON Client /...] [minecraft/MinecraftServer]: [Rcon: Stopping the server]
Saving chunks for level 'ServerLevel[world]'/minecraft:overworld
ThreadedAnvilChunkStorage (world): All chunks are saved
ThreadedAnvilChunkStorage: All dimensions are saved
mc-server-runner Done
```

Live samples during run: memory 1229→1362 MB of 2048, CPU ~0.11–0.12 %, world 446 KB→475 KB, no restarts.

## Cleanup proof

```
$ docker ps -a --filter name=oss303 --format '{{.ID}} {{.Names}} {{.Status}}'
(empty)
$ docker volume ls --filter name=oss303 --format '{{.Name}}'
(empty)
$ docker images --filter reference=oss303* --format '{{.Repository}}:{{.Tag}} {{.ID}}'
(empty)
$ docker ps -a --filter name=carbon-panel-server-a4968aaa...
(empty after DeleteServer)
```
Server container exit: `running=false exit=0 oom=false finished=2026-12-11T12:23:09.336059953Z`.
No `oss303` container, volume, or image remains; the only engine state touched outside these was read-only inspection.

## Focused tests (head, no source changes)

```
go test ./internal/minecraft -run 'ModLoader|Modloader' -count=1
ok  github.com/athNdev/carbon-panel/internal/minecraft  0.168s

go test ./internal/rpc/services -run 'Modpack.*Import|Import.*Modpack' -count=1
ok  github.com/athNdev/carbon-panel/internal/rpc/services  1.108s
```

## Artifacts in this directory

- `RECEIPT.md` (this file)
- `Kreatopolis-server-manifest-fixture.zip` — import fixture (hash above)
- `server-console-full.txt`, `server-console-tail200-pre-stop.txt`, `server-console-tail200-post-stop.txt`, `server-console-tail200.txt`
- `server-inspect.json`, `panel-image-inspect.json`, `status-poll.log`, `panel-tail100.txt`
- `upload.py`, `mcping.py`, `Dockerfile`, `config.yaml`, `carbon-panel-linux` (head binary)
- `server-id.txt`, `node-id.txt`

## Unblock recommendation

Pack side: ship `manifest.json` (CurseForge schema, NeoForge `21.1.265`, MC `1.21.1`) with the pack content under `overrides/`, or publish a proper `.mrpack` **and** teach the importer to accept `modrinth.index.json`. Panel side is not implicated by this run; the original rejection is the correct manifest check.
