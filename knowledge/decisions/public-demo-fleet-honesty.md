---
type: Decision
title: Public demo fleet honesty
description: The demo applies only fleet metadata, reports proxy not enabled, and leaves unsupported mutations typed Unimplemented.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/public-demo/fleet
  - web/carbon-panel/src/lib/public-demo/proxy
  - web/carbon-panel/src/lib/features/settings/node-settings.svelte
  - web/carbon-panel/src/routes/servers
---

# Choice

`UpdateServer` applies the Overview editor's metadata diff: name and
description only. It rejects a blank name, advances `updatedAt`, and the same
model reads back through `GetServer` and `ListServers`. Runtime fields it cannot
apply (memory, port, loader, Docker overrides and similar) fail as
`Unimplemented` instead of succeeding as a no-op. An unknown ID stays `NotFound`.
Restart-bound memory scheduling is the separate `StageServerRuntimeUpdate` path:
it joins the Settings batch and applies only at the fleet start/restart/recreate
seam, while immediate `UpdateServer` still refuses memory. The stage is admitted
only for a decrease or an increase the owning node's reported capacity can still
fit at stage time, and publication re-checks the allocation current when the
batch applies, so a later staged increase cannot overcommit a node after an
earlier one lands. A refusal keeps the batch open and leaves the live allocation
unchanged. Staging the live allocation reports `staged:false` instead of creating
an empty batch, unless a different value is already pending; that case is
`FailedPrecondition` so the pending change is not left looking accepted.

A minimal read-only `ProxyService` adapter reports `enabled:false`, no routes or
listeners, a not-configured fleet route and no forwarding secret. The Routing
tab renders one disabled not-available-in-demo state instead of an un-saveable
enable toggle, and the create wizard hides proxy ingress; neither mount produces
an Unimplemented toast. `GetServerRouting` resolves the current fleet and
returns `NotFound` for an unknown or deleted server id. Proxy mutations and
Velocity secret reads/writes stay absent from the handler and are therefore
typed `Unimplemented`.

The Docker node settings page refuses Edit and Delete on seeded demo nodes before
any dialog opens, one sentence each ("Editing Docker nodes…", "Deleting Docker
nodes…"), with no form, TLS credential fields or node RPC; zero demo nodes say
management is unavailable instead of only omitting Add. Ordinary builds keep the full flows.

# Alternatives

- A catch-all `UpdateServer` success would let the demo claim runtime edits it
  never applies.
- Leaving `ProxyService` unregistered makes every page and create-wizard mount
  show a false "not supported" toast.
- Faking listeners, routes or a forwarding secret would expose demo state the
  operator cannot actually configure.

# Consequence

Demo metadata writes must stay model-local and read back from the registered
fleet. New editable fields need an explicit handler branch and tests; they must
not be swallowed by a generic success. Proxy support beyond the not-enabled
read model requires its own adapter and evidence, not a silent registration.
