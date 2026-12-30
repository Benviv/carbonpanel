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

Packwiz deploys to one server run one at a time. From its first read of the
server until it returns, including any rollback, a sync or bake makes another
deploy to that server answer 409. On a mapped node a bake does not stop when its
client leaves, so deploys stay refused until it ends. The claim is in the memory
of one controller process and ends with it. A bake cut off that way is not rolled
back, and a later bake that fails restores the values it left.

A deploy does not hold the lifecycle transition, which would refuse a stop or a
backup for as long as a bake runs, so it saves no row it read earlier. A sync,
and a bake unless the server then has the pack's version and loader, write both
on the server row in one transaction with the type and version in the server
config. A sync also sets the packwiz URL there; a bake also copies the port and
player limit from the server row. The deploy leaves every other setting as it is
at that point. This does not protect the deploy: a request that read the server
or its config earlier and saves that copy afterwards can still replace values the
deploy wrote. If that transaction finds that the server was deleted after the
deploy read it, it writes nothing and the deploy answers 404.

A bake that fails puts back the version and loader it replaced, but only if the
server still has the ones it wrote, and copies the port and player limit again.
It does so even if its client has left by then. If that write fails, it is not
tried again and the store's error is logged. Unless the server is found gone, or
is read as having another version or loader, the answer adds that they could not
be put back and what the deploy set them to. A later deploy does not repeat
this. On a transport node, a bake whose client leaves during the downloads skips
the ones that are left and does not count as failed, so it puts nothing back.
A bake that succeeds reads the server again. If another request changed the
version or loader since, that change stays and the answer is 409.
