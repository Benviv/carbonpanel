---
title: Introduction
description: What Carbon Panel is and what it does.
---
<!--
SPDX-License-Identifier: MIT AND MPL-2.0
This file includes DiscoPanel material under the MIT License,
Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
and still applies to that inherited material.
Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
If a copy of the MPL was not distributed with this file, You can obtain
one at https://mozilla.org/MPL/2.0/.
-->


Carbon Panel is a self-hosted control plane for Minecraft servers. It runs each
server in its own Docker container and gives you one web interface for creating
servers, routing players, building modpacks, backing up worlds, and controlling
who can do what.

## What you can do

**Run servers your way.** Vanilla, Paper, Purpur, Fabric, Quilt, Forge, NeoForge
and more, with per-server memory, CPU, ports, JVM flags and Docker overrides.
Servers can run on the local Docker host or on a remote node managed by the same
panel.

**Give every server a hostname.** The built-in proxy routes players by hostname
on a single port, so `survival.mc.example.com` and `creative.mc.example.com` can
share one address. See [Proxy routing](/guides/proxy-routing/).

**Build and deploy modpacks.** Modpack Studio edits packwiz projects: search
Modrinth and CurseForge for mods, add datapacks, resource packs and shader
packs, set every packwiz option, and export for launchers or deploy to a server.
See [Modpack Studio](/guides/modpack-studio/).

**Install datapacks directly.** The server's Datapacks tab browses Modrinth,
uploads archives, and manages the world's `datapacks/` folder. See
[Server datapacks](/guides/server-datapacks/).

**Schedule changes.** Staged updates collect configuration, mods,
datapacks and module changes and apply them together at the next restart, a UTC
time, or an idle window. See [Staged updates](/guides/staged-updates/).

**Let idle servers rest.** Native pause, cgroup freeze and deep sleep trade
startup time for CPU and memory, and wake on player join. See
[Sleep and wake](/guides/sleep-and-wake/).

**Back up and restore.** World-aware backups run on a schedule, pruned by
retention rules, with a documented restore path. See
[Server backups](/guides/backups/).

**Control access.** Local accounts, roles and server-scoped permissions, OIDC
single sign-on, API tokens and an audit log. See
[Configure sign-in](/guides/oidc/keycloak/).

**Automate routine work.** Use the [Connect RPC reference](/api/) for the documented build.

## Where to go next

[Install with Docker Compose](/getting-started/docker-compose/), [configure the panel](/configuration/), or [create a server](/guides/server-setup/). Use the [documentation version](/versions/) to match a guide to your installation.
