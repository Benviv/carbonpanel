---
type: Architecture
title: TCP proxy
description: One public TCP port multiplexes Minecraft traffic by inspecting the handshake and routing on hostname.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/proxy
  - internal/proxy/plan.go
  - internal/config/config.go
  - config.example.yaml
  - pkg/routing
  - web/carbon-panel/src/lib/components/server-routing.svelte
sources:
  - title: Design specification
    resource: ../../DESIGN.md
---

# Shape

The proxy listens on `:25565`, reads the Minecraft handshake packet, extracts
the requested hostname, resolves the route and forwards the connection to the
right container port. SRV records are handled so clients do not need a port.

`proxy.bind_host` selects manager-created ingress interfaces, including module
ports and direct knocks. Empty retains the public production default;
`CARBONPANEL_PROXY_BIND_HOST=127.0.0.1` confines local development to loopback.
The address builder handles IPv6 hosts without losing their brackets.

# Rules

- An unknown or ambiguous host closes the connection. There is no default
  fallback server.
- Route lookup is owned by `pkg/routing`; the proxy does not invent a second
  routing model.
- Route mutation policy is `PlanFor` in `internal/proxy/plan.go`. The manager
  observes state, then applies the plan. See [runtime seams](runtime-seams.md).
- A route change must be reflected in the console and the proxy without a
  restart where the existing implementation allows it.
- An RPC or scheduled start or restart that replaces a server's container applies
  the stored route again before it reports success. A cleared hostname is applied
  too, which removes the old route from this controller's listeners. A failure
  only warns.
- The reconciler applies the stored route when it sees a status, container or
  address change. A failed update is tried again on each later pass that can
  observe the server. An unhealthy server's route waits for its recovery. An
  out-of-date hostname alone triggers nothing, and a resume saves its own status,
  so a refresh that fails there waits for the next change or refresh.
- TCP/UDP socket factories belong to each manager/proxy instance. Test adapters
  reject unintended public binds before the operating system sees them; backend
  UDP source-address selection stays independent from ingress binding.

# How to check

Exercise the handshake parser and the route registry with tests under
`internal/proxy`; do not validate only by starting a server.

# Read next

- [Runtime model](runtime.md)
- [Repository map](../repo-map.md)
