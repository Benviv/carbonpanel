---
type: Architecture
title: "Server lifecycle policy — Policy (part 2)"
description: "scheduled staged publication retain the AutoCurseForge name-derived slug"
status: stable
owners: [oss-runtime]
code_refs: [internal/serverruntime, internal/db/server_runtime.go, internal/rpc/services/server.go, internal/rpc/services/config.go, internal/rpc/handlers/packwiz.go, internal/scheduler/scheduler.go, internal/scheduler/staged_config.go, cmd/carbon-panel/main.go]
sources:
  - title: Parent concept
    resource: server-lifecycle.md
---
scheduled staged publication retain the AutoCurseForge name-derived slug
default when neither a slug nor page URL is explicit. Config-only recreation
retains its explicit source and does not infer one from the server name.
Scheduled staged publication resolves the server's node before any module or
container mutation. Plans that start a server also pass shared admission first;
an unavailable remote node never substitutes the controller daemon.

Server settings updates recreate only when an effective runtime field changes.
Unchanged whole-form values (max players, additional ports, Docker overrides and
loader pins) are saved or echoed without recreation, and a display-name or
additional-port label edit never recreates a container.

An update that needs a recreation stores the requested values and, in the same
write, the container ID they have to replace. If the recreation fails and that
container is kept, sending the same runtime values again retries the replacement
while the server is in error, or stopped and still tracking that ID. This is an
exception to the rule above. Tracking another container ends the retry, and so
does a stop that finds the container gone: the next start then creates one from
the stored values. In any other status the same values are saved without a retry.

A packwiz deploy reads the server outside the lifecycle transition, so it saves
no row it read earlier. A sync, and a bake that changes the runtime, write the
Minecraft version and mod loader of the server row in one transaction with the
type and version in the server config. A sync also sets the packwiz URL there; a
bake also copies the port and player limit from the server row. Every other
setting keeps the value it has at that point. A bake that fails puts the
replaced version and loader back only if the server still has the ones it wrote;
it cannot tell another deploy of the same version and loader apart.
