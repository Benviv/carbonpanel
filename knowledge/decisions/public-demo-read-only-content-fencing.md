---
type: Decision
title: Public demo read-only content gating and stale-request fencing
description: Read-only demo content hides mutations and fences every listing by request and server so a stale response cannot own the view.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/components/server-ui/ServerModules.svelte
  - web/carbon-panel/src/lib/components/server-backups.svelte
  - web/carbon-panel/src/lib/components/server-mods.svelte
  - web/carbon-panel/src/lib/features/files/server-files.svelte
  - web/carbon-panel/src/lib/public-demo/content
---

# Choice

The public demo registers only list/read handlers for server content. Files,
backups, modules and installed mods render read-only affordances: write actions,
drag-to-move and keyboard delete/edit shortcuts are absent or inert, and an
empty read-only list describes the seed instead of offering a create action.
Read-only headers describe seeded records without promising refused restore or lock actions, announce a refusal once, and keep wide tables in a keyboard-reachable scroller.
Every mutation that has no handler stays out of the registration so Connect
fails it closed with typed `Unimplemented`; no adapter reports a fake success.
A read-only Files tree swallows Delete/Backspace so they cannot navigate the
browser instead of acting on a selection. Mod browse fixtures declare
loader/version compatibility for the versions the fleet seed actually serves:
the shipped Paper and NeoForge servers each return their own compatible
results, and neither receives another loader's fixtures.

Each listing is owned by a monotonic request token plus the server id it was
issued for. Only the newest request for the still-selected server may replace
rows, set an error or toast. Server changes bump the token and reset rows,
errors and loading before the next load starts. Loading is released by
ownership, not recency: a non-silent load releases the spinner even when a
newer silent poll has already rendered fresher rows, and a current silent
success releases a spinner left by an older in-flight non-silent load. Silent
polling therefore cannot strand the spinner over current data.

# Alternatives

- Trusting response arrival order would let a previous server overwrite the
  selected server's rows or error state.
- Clearing loading only from a current non-silent response strands the spinner
  when a silent poll takes a newer token and resolves first.
- Hiding only some write controls would leave drag/drop or keyboard shortcuts
  able to attempt an unregistered mutation.
- Registering a mutation with a local-only success would claim an install,
  restore or edit the demo cannot read back.

# Consequence

New read-only content surfaces need both a registration subset and read-only
UI gating. New listings need a request token, a server-id check and a loading
owner; regression tests must interleave silent and non-silent loads in both
orders and assert that a stale success cannot replace newer rows. Browse
regressions read the loader and Minecraft version from the fleet seed instead
of hard-coding a request version the demo server never sends. Mutation
controls require an explicit registered handler and read-back evidence, not a
success response.
