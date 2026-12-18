<!--
SPDX-License-Identifier: MIT AND MPL-2.0
This file includes DiscoPanel material under the MIT License,
Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
and still applies to that inherited material.
Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
If a copy of the MPL was not distributed with this file, You can obtain
one at https://mozilla.org/MPL/2.0/.
-->

<div align="center">
  <img src="https://raw.githubusercontent.com/carbon-mine/carbonpanel/main/assets/readme/hero.png?v=20261219" alt="Carbon Panel. Beautiful, enterprise-grade Minecraft server management. Self-hosted and open-source." width="100%" />

  <p><strong>A home for the worlds you make.</strong></p>
  <p>Build your modpacks, look after your servers, and keep every block on your own terms.<br />
  Free, open-source Minecraft server management. Your machines. Your data.</p>

  <p>
    <a href="#quick-start"><strong>Get started ↗</strong></a> &nbsp; · &nbsp;
    <a href="https://carbonpanel.dev/">Explore the website</a> &nbsp; · &nbsp;
    <a href="https://carbonpanel.dev/docs/">Documentation</a> &nbsp; · &nbsp;
    <a href="https://github.com/carbon-mine/carbonpanel/releases">Releases</a> &nbsp; · &nbsp;
    <a href="https://hub.docker.com/r/carbonmine/carbon-panel">Docker image</a>
  </p>

  <p>
    <a href="https://github.com/carbon-mine/carbonpanel/actions/workflows/ci.yml"><img src="https://github.com/carbon-mine/carbonpanel/actions/workflows/ci.yml/badge.svg" alt="Continuous Integration" /></a>
    <a href="https://github.com/carbon-mine/carbonpanel/releases"><img src="https://img.shields.io/github/v/release/carbon-mine/carbonpanel?include_prereleases&label=release&color=555555" alt="Latest release" /></a>
    <a href="LICENSE.MPL-2.0"><img src="https://img.shields.io/badge/license-MPL--2.0-555555" alt="License: MPL-2.0" /></a>
  </p>

</div>

[![Full Carbon Panel dashboard in dark mode with navigation, host resources and named Minecraft servers](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-dashboard-full.png)](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-dashboard-full.png)

[Open the full-resolution dashboard ↗](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-dashboard-full.png) · [View it in light mode ↗](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-dashboard.png)

## Modpack Studio. Modpacks, made simple.

Bring your pack together, choose your export format, and get it ready to share
with your players. **Modpack Studio** keeps the workflow in one place.

- **Find your next addition.** Search Modrinth and CurseForge, choose versions,
  and work through dependencies.
- **Shape the pack.** Manage client and server sides, pin versions, and keep
  overrides and configuration alongside your mods.
- **Take it with you.** Export `.mrpack`, CurseForge or packwiz formats, share
  with friends, or deploy to a server.

[![Modpack Studio with installed mods, version and side settings, and export controls](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-studio.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-studio.png)

[Explore Modpack Studio ↗](https://carbonpanel.dev/docs/guides/modpack-studio/)

## Look after what you build.

Give each server its own Docker container. Keep the console, live logs, files,
backups and settings within reach. Run on a machine at home, a dedicated host,
or compatible remote Docker nodes, all through one panel.

[![Server overview in dark mode with the running status, rendered World View, resource telemetry and server tabs](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-worlds-list.png)](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-worlds-list.png)

[![Live server console with filtered startup logs and command controls](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-server-detail.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-server-detail.png)

Export a stopped server as a portable ZIP or tar.gz archive, with the prepared filename, size and credential disclosure shown before you download.

[![Export server archive dialog in dark mode for the stopped review-creative server, with ZIP and tar.gz format choices, stopped-server consistency, the prepared archive filename and size, and the credential disclosure](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-server-archive.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-server-archive.png)

### Worlds, kept as revisions.

Keep a world snapshot as an immutable library revision, then review its
provenance before binding it to a server.

[![World Library list with a seeded real revision entry](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-library.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-library.png)

[![Immutable world revision with version, size and provenance](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-library-revisions.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-library-revisions.png)

### Look inside a world.

Open a rendered map of a world in the panel, with real terrain tiles and the renderer's own pan and zoom controls.

[![In-app World View with real rendered BlueMap terrain and renderer controls](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-world-view.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-world-view.png)

[View the full-resolution World View capture ↗](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-world-view.png)

### Decide who connects.

Review the players a server has observed and manage access from its Players tab.

[![Server Players tab showing the observed ReviewGuest fixture and player access controls](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-server-players.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-server-players.png)

Look up an exact Minecraft username or UUID from the panel-wide Players page.

[![Player lookup showing Notch's public Minecraft username, UUID, and skin](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-player-lookup.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-player-lookup.png)

Open a player's profile for identity details, presence, and server-scoped moderation history.

[![Notch's server-scoped player profile showing his 3D skin, identity, and presence](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-server-player-profile.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-server-player-profile.png)

Add a player to a server's allowlist before they have joined, with a typed,
auditable action.

[![Add player to allowlist dialog with a username or UUID field](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-player-allowlist.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-player-allowlist.png)

### The next update. When you're ready.

Prepare compatible configuration and content changes in one batch. Review
them together, then choose the next restart, a scheduled time or an idle window.
Staging leaves the live files alone; applying to a running server includes a restart.

[![Server Configuration in dark mode with a staged MOTD edit and the shared Schedule changes dialog offering Next restart, When empty and Pick a time, with the unchanged live-server statement](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-schedule-dialog.png)](https://github.com/carbon-mine/carbonpanel/blob/showcase-assets/assets/showcase/showcase-schedule-dialog.png)

[Read the update guide ↗](https://carbonpanel.dev/docs/guides/staged-updates/)

### Small additions. New adventures.

Browse and install datapacks from the panel, or upload your own ZIP. Manage
the packs in a world's datapacks directory, with pack-format warnings to help
identify compatibility issues.

[Explore datapacks ↗](https://carbonpanel.dev/docs/guides/server-datapacks/)

### Let quiet worlds rest.

Choose how an empty server rests:

| Mode         | What it does                                                              |
| ------------ | ------------------------------------------------------------------------- |
| Native pause | Stops ticking on supported Minecraft versions while retaining memory.     |
| Freeze       | Suspends the process in memory on supported hosts.                        |
| Deep sleep   | Stops the JVM to release its memory; a player connection triggers a wake. |

The panel and proxy continue using their own resources. Cold starts take time,
and a player may need to retry while a server becomes ready. Support and setup
depend on the server version, host and idle-mode configuration.

[How sleep and wake work ↗](https://carbonpanel.dev/docs/guides/sleep-and-wake/)

<details>
<summary><strong>A closer look: dashboard and modpack library</strong></summary>

### Dashboard in light mode

![Full Carbon Panel dashboard in light mode with navigation, server state and host resources](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-dashboard.png)

### A home for your packs

![Modpack browser with provider filters and real catalog results](https://raw.githubusercontent.com/carbon-mine/carbonpanel/showcase-assets/assets/showcase/showcase-modpacks.png)

</details>

<sub>UI captures come from a packaged build in an isolated installation with seeded review data. Images are published to a dedicated `showcase-assets` branch so these URLs stay stable; [capture notes, manifest and source revision](assets/showcase/README.md).</sub>

### Considered down to the controls.

Quiet surfaces, clear states and a shared set of foundations.
[Explore the Carbon design system ↗](https://carbonpanel.dev/design-system/)

## Features

| Area                   | Included capabilities                                                                                                |
| ---------------------- | -------------------------------------------------------------------------------------------------------------------- |
| Server management      | Vanilla, Paper, Purpur, Fabric, Quilt, Forge, NeoForge, Bedrock and more; per-server containers and resource limits. |
| Player routing         | Hostname-aware proxy routing, Velocity forwarding, PROXY protocol and Bedrock UDP support.                           |
| Modpacks and content   | Create and share modpacks in multiple formats; search for and add datapacks.                                         |
| Updates and scheduling | Staged configuration/content batches, scheduled or idle apply windows, task chains and webhooks.                     |
| Everyday operations    | Live console and RCON, file browsing/editing, archive handling and resumable transfers.                              |
| Backups                | World-aware server backups, retention and S3-compatible offsite storage.                                             |
| Your machines          | Place servers on compatible local or remote Docker nodes and manage them through one panel.                          |
| Access                 | Local accounts, roles and server-scoped permissions, OIDC, API tokens and an audit log.                              |
| Integrations           | Protocol Buffers, Connect RPC/gRPC, an API reference and Prometheus metrics.                                         |

## Release channels

Carbon Panel publishes two image channels from the same source.

- **Stable** — `:stable` and `:latest` follow tested releases on Docker Hub and GHCR. Pin an exact version tag
  for an exact release; see the [Stable documentation](https://carbonpanel.dev/docs/)
  and [releases](https://github.com/carbon-mine/carbonpanel/releases).
- **Nightly** — `:nightly` follows qualified main builds as a
  preview and may contain changes ahead of Stable; see the
  [Nightly documentation](https://carbonpanel.dev/docs/nightly/).

The Current Stable shown on the Docker Hub page comes from the verified release
contract. Prereleases never move `stable` or `latest`.

## Quick start

Use the published Stable image on a Linux Docker host with Docker Compose.

1. Save the example from the [Docker Compose guide](https://carbonpanel.dev/docs/getting-started/docker-compose/) as `compose.yaml`.
2. Check the host paths for data and backups. The example uses host networking. See the guide for bridge networking, port changes, and optional configuration.
3. Run these commands from the directory with your Compose file:

   ```bash
   docker compose config --quiet
   docker compose up -d
   docker compose ps carbon-panel
   ```

Open `http://YOUR-HOST:8080` using the Docker host's address and create the first local administrator. Keep the data and backup bind mounts when updating the panel. Use the guide's database snapshot and upgrade steps before pulling a newer image. When running the upgrade helper from a repository checkout, pass your standalone file with `--compose` and the host path mounted at `/app/data` with `--data-dir`.

For another installation method, see [prebuilt binaries](https://carbonpanel.dev/docs/getting-started/prebuilt-binaries/), [Proxmox](https://carbonpanel.dev/docs/getting-started/proxmox/), or [building from source](https://carbonpanel.dev/docs/getting-started/build-from-source/). Product release tags and checksums are listed in [release downloads](docs/releases.md).

Stable images are available on [Docker Hub](https://hub.docker.com/r/carbonmine/carbon-panel) and [GitHub Container Registry](https://github.com/orgs/carbon-mine/packages/container/package/carbonpanel).

## AI assistant integration (MCP)

Carbon Panel includes a read-first MCP stdio gateway for self-hosted panels.
The gateway has its own versioned GHCR image and MCP Registry identity.

**Public installation is pending.** Use the setup template once the registry
has an exact version with a publicly pullable GHCR digest. The guide includes
client configuration and build compatibility. [MCP server guide](docs/carbon-panel/src/content/docs/guides/mcp-server.mdx)

The gateway mounts the generated **218-tool combined catalogue**. The
controller has 257 declared RPCs across 28 proto services and
247 mounted/reachable RPCs across 27 services. The strict gate verifies the
207 supported operations. The audit matrix documents 78 excluded operations
and their equivalents where available.

Tool availability depends on the build behind `CARBONPANEL_URL` and the grants
of the account that owns the API token. The compatibility matrix identifies
the evidence for each published panel build. [MCP server guide](docs/carbon-panel/src/content/docs/guides/mcp-server.mdx#compatibility-matrix)

Copy this into your assistant once the public package is available.

```text
Connect my assistant to an authentication-enabled Carbon Panel using the
official Carbon Panel MCP image.

1. Look up io.github.athNdev/carbon-panel in the official MCP Registry. Pin its
   exact version and GHCR sha256 digest. Stop if the listing or anonymous pull
   is unavailable. Follow the guide's Docker setup for my operating system
   (Windows, macOS or Linux).
2. Use my existing panel. If I requested a new installation, follow the
   Carbon Panel Stable installation guide and set up authentication on a
   separate instance. Preserve all existing services, worlds and databases.
   Ask before changing the installed panel version or channel.
3. Use a dedicated account with servers:read for the chosen servers. Add
   files:read or backups:read on those servers only if I need them. Use that
   account's expiring dp_ API token through CARBONPANEL_TOKEN. Keep its value
   out of arguments, logs and source control.
4. Set CARBONPANEL_URL to a panel address reachable from the MCP container.
   On a shared Compose bridge network use the service name, for example
   http://carbon-panel:8080. Container loopback reaches the MCP process's
   own container. Use no panel data mounts or Docker socket mounts.
5. From the MCP network check /healthz, /readyz and /health/detail. Call
   tools/list and then list_servers with the configured token. Report the
   actual health and tool results. Use only read-only tools during the check.
6. Use the guide's compatibility matrix for the recorded controller build.
   If a call returns error.kind=capability_unavailable in structuredContent,
   report the tool, procedure and minimum_panel_build.
```

## Documentation and help

| You want to...               | Start here                                                                                                       |
| ---------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| Understand the panel         | [Introduction](https://carbonpanel.dev/docs/introduction/)                                                       |
| Install it                   | [Docker Compose](https://carbonpanel.dev/docs/getting-started/docker-compose/)                                   |
| Install on Proxmox           | [Proxmox guide (prepared CT preview / existing guest)](docs/carbon-panel/src/content/docs/getting-started/proxmox.mdx) and [CT archive preview](https://github.com/carbon-mine/carbonpanel/releases/download/controller-ct-v0.1.0/carbonpanel-controller-ct.tar.zst) |
| Connect an AI assistant      | [MCP server guide](docs/carbon-panel/src/content/docs/guides/mcp-server.mdx) (build-bound tool compatibility)     |
| Configure it                 | [Configuration](https://carbonpanel.dev/docs/configuration/) and [config.example.yaml](config.example.yaml)      |
| Back up a server             | [Server backups](https://carbonpanel.dev/docs/guides/backups/)                                                   |
| Configure sign-in            | [OIDC guides](https://carbonpanel.dev/docs/guides/oidc/keycloak/)                                                |
| Use the API                  | [API reference](https://carbonpanel.dev/docs/api/); authenticated requests are required for protected operations |
| Resolve a problem            | [Troubleshooting](https://carbonpanel.dev/docs/troubleshooting/) and [FAQ](https://carbonpanel.dev/docs/faq/)    |
| Check what the docs describe | [Documentation version](https://carbonpanel.dev/docs/versions/)                                                  |

Operator references in this repository include
[server operations](docs/runbook-server-operations.md),
[idle-mode setup](docs/runbook-sleep-baseline.md), and
[panel database recovery](docs/runbook-panel-db-restore.md).

For help or a bug report, include the application commit/version, relevant
configuration and redacted logs in an
[issue](https://github.com/carbon-mine/carbonpanel/issues). Keep tokens, private
addresses and world data out of public reports.

## Development

The backend is Go; the console is SvelteKit with Bun. See
[the contributing guide](https://carbonpanel.dev/docs/contributing/) for contribution and verification guidance.
Current CI uses Go 1.26 and Bun 1.4.2.

<details>
<summary><strong>Build and run from source</strong></summary>

Build the frontend before compiling a binary that embeds it:

```bash
bash scripts/web-build.sh
go build -o carbon-panel ./cmd/carbon-panel
./carbon-panel
```

For live development:

```bash
bun run dev
# Or use make dev, scripts/dev.ps1, or scripts/dev.sh.
```

The development frontend runs at <http://localhost:5174> and proxies API/RPC
requests to the backend at <http://localhost:8080>.
The default development profile binds to loopback. Use `bun run dev --lan` for
intentional LAN exposure, and Ctrl+C to stop only that session's process trees.
See [development commands](docs/development.md) for tool selection and shutdown.

</details>

## Acknowledgments and credits

Carbon Panel (formerly MineServer) is built upon the open-source foundation of the original
[DiscoPanel](https://github.com/discohaus/discopanel) project created by
[nickheyer](https://github.com/nickheyer).

## License

Carbon Panel's own code is licensed under the **Mozilla Public License 2.0**
([LICENSE.MPL-2.0](LICENSE.MPL-2.0)).

Material inherited from DiscoPanel remains under the **MIT License**
([LICENSE](LICENSE)), Copyright (c) 2025 Nicholas W. Heyer.
[LICENSING.md](LICENSING.md) documents the file-by-file boundary between the two.
