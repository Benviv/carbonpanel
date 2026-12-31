# Server lifecycle operations

The panel records a journal row before it creates, starts, stops, restarts,
deletes, or migrates a server container. The row holds a per-server lock until
the mutation finishes or startup has observed the container.

A repeat of the same client `request_id` for the same server and action does
not run that mutation twice. A new attempt after a failure uses a new
`request_id`. The same id is stored on the matching activity-feed row so the
journal and the audit trail join.

Open the server’s **Activity** tab to see both sources. **Lifecycle operations**
shows operation outcomes and recovery steps. **Audit log** shows recorded
actions, actors and any explicit outcomes. Expand **Details** to see the
request ID when present. An entry labeled **Recorded** carries no explicit
result. The log includes server-scoped player activity written after the
server ID was added to those audit records. Older player audit entries with
no server ID remain in the global audit API.

Each lifecycle row also shows its node, endpoint generation, request key and
durable phase, so it can be joined to a server or node. Where daemon identity
matters the row shows a derived correlation state: **matched**, **unmatched**
or **unknown**. A raw Docker daemon id is never shown. Recorded error text can
include a host or socket as evidence; credentials in it are still redacted. An
**unknown** correlation means the panel could not compare daemon identity, not
that the operation failed.

An **unknown** outcome with reason code `executing_stale` or
`uncertain_external_effect` may already have changed the world. Do not retry it
blindly. Check the container and world on the node first, then use **Release
lock** (or `-operations resolve`) if the lock still needs releasing.

## Verify a remote shared storage mount

Before upgrading a controller that uses remote shared storage, create a
plain-text file named `.carbonpanel-shared-storage` at the source of each
shared export. Put the immutable Panel node IDs for that export on separate
lines. Use the ID values from the authenticated node inventory. If several
nodes use an export, keep all of their IDs in the file.

Set the controller storage root explicitly for a shared export, even if it
uses the same path on the node and the controller. Create the file on the
verified remote export and confirm the controller can read it through that
root. A local folder left behind when a mount is absent must never receive
an identity file.
Keep the file readable by the controller and writable only by administrators
who manage the export. The panel reads at most 64 KiB and expects a regular
file. Local storage and nodes that use the dedicated remote storage worker
do not require this file. For a read-only controller mount, create the file
on the writable source export and confirm it is readable on the controller.

If Panel reports that it cannot verify the mount, restore the correct export,
then recheck the node ID and file permissions before retrying. Do not create
a replacement server world or copy the identity file into the fallback
directory. Schedule remounts with shared-storage operations paused.

## When a server stays locked

If the panel restarts while a mutation is in progress, startup reads the
container from Docker and releases the lock when that read succeeds. If the
daemon cannot be reached, the lock stays and the panel retries the read until
the daemon answers. Nothing is deleted while the outcome is unknown.

## List and release a lock

Both commands open the panel database and exit. They do not start the API and
they do not change containers.

```sh
carbon-panel -config config.yaml -operations list
carbon-panel -config config.yaml -operations resolve -operation-id <id> -operation-note "container was already stopped"
```

`list` prints the node, generation, request key and derived correlation state.
It never prints the Docker daemon id.

`resolve` is the operator escape hatch when the daemon will not return and the
container has been checked by hand. It records the note, marks the row
recovered, and clears the lock. It does not stop, remove, or prune containers.

An active staged discard (`discard-update-batch`) is the exception. Every
resolve surface refuses it: the CLI, the operation RPC and UI, and the world
RPC, UI and MCP tool. Clearing the lock cannot finish the discard or sweep the
bytes it left staged, so restart the panel and let startup reconciliation
finish the discard. If you have checked the batch by hand and accept releasing
without reconciliation, use the CLI force override:

```sh
carbon-panel -config config.yaml -operations resolve \
  -operation-id <id> -operation-note "checked the discarded batch by hand" -force
```

The RPC, UI and MCP paths have no force option.

## Release a port left by detach

Detaching a server removes its panel row and leaves the container, the world,
and the host port lease. After the container is stopped by hand, release the
lease so another server can use the port:

```sh
carbon-panel -config config.yaml -operations ports
carbon-panel -config config.yaml -operations release-port -server-id <server-id>
```

`release-port` refuses while that server row still exists. It does not stop
the container or delete the world.

Finished rows are deleted after 30 days. A row that still holds a lock is kept.
