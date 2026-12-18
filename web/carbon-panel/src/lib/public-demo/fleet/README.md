# Public-demo synthetic fleet

Browser-only, deterministic fleet model for the public Carbon Panel demo
(OSS-516). Nothing in this package performs a network request, opens a socket,
touches storage or starts a container.

## Entry point

```ts
import { createDemoFleet } from '$lib/public-demo/fleet';

const fleet = createDemoFleet();
```

`createDemoFleet()` returns one independent session:

- `state` — cloned snapshots: nodes, servers, one server, logs, metrics,
  generation and revision.
- `nodeService` — typed explicit subset: `listNodes`, `getNode`, `pingNode`.
- `serverService` — typed explicit subset: `listServers`, `getServer`,
  `getServerLogs`, `clearServerLogs`, `getNextAvailablePort`, `createServer`,
  `deleteServer`, `startServer`, `stopServer`, `pauseServer`,
  `deepSleepServer`, `restartServer`, `recreateServer`, `sendCommand`,
  `listServerPlayers`.
- `events` — browser-side event bus for a socket adapter.
- `reset()` — rebuild the seed, invalidate created IDs and emit `reset`.

Each object is assignable to
`Partial<ServiceImpl<typeof NodeService>>` / `Partial<ServiceImpl<typeof
ServerService>>` from `@connectrpc/connect`. Mount only the explicit methods; a
foundation adapter must answer every other method with a typed
`ConnectError(..., Code.Unimplemented)`. Do not fall through to production
fetch and do not turn missing methods into success responses.

## Seed

Fixed epoch `DEMO_FLEET_EPOCH_MS` (2026-12-04T12:00:00Z). All names, addresses
and IDs are synthetic (`.invalid`, TEST-NET and demo-only IDs).

Nodes:

| ID                | Name       | Status | Limit               | Seeds          |
| ----------------- | ---------- | ------ | ------------------- | -------------- |
| `demo-node-local` | Demo Local | online | 16 GiB / 20 servers | vanilla, paper |
| `demo-node-edge`  | Demo Edge  | online | 8 GiB / 10 servers  | modded         |

Servers:

| ID                    | Name         | Loader           | Status             | Node  |
| --------------------- | ------------ | ---------------- | ------------------ | ----- |
| `demo-server-vanilla` | Demo Vanilla | vanilla 1.21.1   | running, 3 players | local |
| `demo-server-paper`   | Demo Paper   | Paper 1.21.1     | stopped            | local |
| `demo-server-modded`  | Demo Modded  | NeoForge 21.1.84 | stopped            | edge  |

Node allocation, counts and available memory are derived from the same server
records the handlers mutate.

New servers use `demo-server-created-N` / `demo-container-created-N`. IDs are
deterministic for the operation order inside one fleet instance, never global.
`createServer` is idempotent per trimmed `requestId`; replay returns the
original record without allocating again.

## Lifecycle contract

- Handlers are synchronous, state-committing and return the generated response
  message shape. A transport may `await` them.
- `createServer` returns `STOPPED` with a synthetic container when
  `startImmediately` is false, or `RUNNING` with running metrics when true.
  This avoids an async provision state that a timer-free demo could never
  finish, while still matching the stopped/running read-back the wizard waits
  for.
- Start, stop, pause, deep sleep, restart, recreate, create, delete and command
  all update the one record read by `listServers`, `getServer`, logs and metrics.
- Start is idempotent on `RUNNING`; stop is idempotent on `STOPPED`.
  Pause/deep sleep require a running server. Console commands require a running
  server and reject paused/deep-sleep/stopping states with the production-style
  `FailedPrecondition` wording.
- `sendCommand` supports only `list`, `tps` and `say <1-200 chars>`.
  `list`/`tps`/`say` mutate no external state. Unsupported commands return a
  soft failure (`success: false`) and never reach an interpreter.
- `recreateServer` replaces the container id, clears that log stream and starts
  a fresh synthetic log.
- Start, restart and recreate commit `RUNNING` synchronously and then notify
  `onServerRunning` listeners with the server id and reason. Settings uses that
  local seam to apply only `NEXT_RESTART` batches; the listeners survive
  `reset()` because the registered handlers do. Before replacing the server's
  memory, the seam revalidates the owning node's allocation current at
  publication. If an earlier staged increase already used the headroom, the
  later batch is refused, stays open and leaves the live allocation unchanged
  instead of claiming an apply. A published batch also invalidates the shared
  scheduled-batch view for that server only, so the card and configuration form
  refresh without a route remount.
- `deleteServer` removes only that record and its idempotency keys. Settings
  consults the fleet on every access, including by-id task, execution and
  scheduler reads, so a deleted server's config, tasks, next run and batch stop
  resolving instead of surviving until reset.
- Create validation covers required name/MC version, non-proxy port, duplicate
  port, known/enabled/online node and node slot/memory capacity. Errors use
  `InvalidArgument`, `NotFound`, `FailedPrecondition` or `ResourceExhausted`.
- Logs are bounded to `DEMO_MAX_LOG_LINES` (250) per server.

## Event contract

`onServerRunning(listener)` receives `{ serverId, reason }` after a start,
restart or recreate commits `RUNNING`. It is a local registration seam for demo
adapters, not a WebSocket event.

`events.subscribe(listener)` receives:

- `log` — one live `LogEntry` after it is appended.
- `logs` — a snapshot (`source: 'snapshot'`, only from `subscribeLogs`) or an
  explicit clear (`source: 'clear'`).
- `metrics` — `DemoServerMetrics` after a server lifecycle change or create.
- `commandResult` — every command attempt, including soft refusals.
- `reset` — the model was replaced.

`events.subscribeLogs(serverId, tail, listener)` first delivers the bounded
history snapshot, then log/metric/command-result events for that ID plus
`reset`. An unknown server throws `NotFound`. Subscribers are isolated: a
throwing listener cannot break a handler or another listener.

A socket adapter can translate these events into the generated
`WebSocketServerMessage` envelopes (`LogsMessage`, `LogMessage`,
`CommandResultMessage`) and keep its own auth/pong handling. This package does
not import or instantiate a browser `WebSocket`.

## Reset and isolation

`reset()` replaces the model with a fresh seed, increments `state.generation()`,
drops all created IDs/idempotency keys and emits `reset`. There are no timers,
sockets, object URLs or storage handles to cancel. Each `createDemoFleet()` call
owns separate server records, logs, counters and listeners; two tabs or visitors
cannot observe each other's writes.

## Verification

Package-local tests: `bun test src/lib/public-demo/fleet` from
`web/carbon-panel`, or the repository-level frontend test command.
