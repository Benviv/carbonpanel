---
type: Decision
title: Per-instance routing joins the shared staged batch as a typed patch
description: Routing hostname and listener changes use a presence-aware patch, a global hostname claim and proxy-domain authorization instead of a second schedule queue.
status: draft
owners: [oss-runtime]
code_refs:
  - internal/routingpatch
  - internal/db/routing.go
  - internal/rpc/services/proxy.go
  - docs/research/oss508-routing-schedule-adapter.md
sources:
  - title: Staged server updates
    resource: ../invariants/staged-updates-rule.md
  - title: Fail-closed authorization
    resource: ../invariants/authz-fail-closed.md
---
# Choice

Per-instance routing is one typed item in the server's one open update batch, not
a second queue. The item carries only `proxy_hostname` and `proxy_listener_id`
with field presence: an absent listener is not an empty one, and an explicit
empty hostname disables routing and clears the listener. The batch stores the
live values captured at stage time and refuses an apply after either value moved.

Hostnames are claimed globally across listeners because the proxy route map is
keyed by hostname alone. The claim compares the reviewed values and writes only
the routing columns in one conditional update; it never saves a whole server row
or touches ServerConfig. A hostname-only change does not recreate the container;
a proxy-mode or enabled-listener change keeps the direct path's recreation rule.

Routing items are authorized by the `proxy` domain in addition to the shared
batch endpoint permission: `proxy/read` to review and `proxy/update` to stage,
reschedule or remove. A `server_config` grant alone must neither alter nor expose
routing intent. The initial staged window is next restart only; active instances
are scheduled, and a confirmed-stopped instance may keep the existing immediate
path.

# Consequences

- The direct `UpdateServerRouting` path calls the same claim before removing a
  route, closing the concurrent pre-check window and the reused-hostname case
  across listeners.
- On a definite direct-path failure the handler restores the pre-claim routing
  only while the row still equals the values it claimed. A later edit or a
  hostname released and claimed by another server wins and is reported, never
  overwritten. An uncertain container outcome keeps the claim for
  reconciliation.
- Routing recreation persists only the container identity and status columns,
  and its completion write updates only status, so a concurrent routing claim
  made during the replacement window is not clobbered by a whole-row save.
- The staged publisher claims through the same write as the direct path.
- Both routing RPCs check a new hostname with the publisher's own rule. Server
  creation does not, so a stored one may break it: a live save may leave that name
  unchanged, and staging a change that keeps it is refused.
- The shared publisher still owns row creation, batch projection, discard and
  the staged definite/uncertain apply outcome. This subsystem does not add a
  second batch model, a second window or generic payload replay.
- Domain filtering of the batch projection is required before routing items can
  be exposed to config-only readers.
