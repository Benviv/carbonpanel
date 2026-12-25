---
type: Architecture
title: "Admin action audits"
description: "Which administrative mutations write bounded activity rows, and where the source-backed coverage inventory lives."
status: stable
owners: [oss-runtime]
code_refs:
  - internal/rpc/services
  - internal/activity
  - internal/docscheck
sources:
  - title: OSS-358 inventory
    resource: ../../docs/plans/oss358-admin-action-audit-inventory.md
  - title: Security audit events
    resource: ../../docs/adr/0032-security-audit-events.md
---
# Shape

Every audited admin mutation in the covered classes writes at most one activity
row after the store or runtime mutation succeeds. The actor comes from the
request context, never the request payload. `writeAudit` in
`internal/rpc/services` bounds string properties and `SubjectID`, and logs a
failed insert without returning it, so auditing never changes the operation
result. `activity.List` is newest first; on equal timestamps, the later insert first.

The inventory's **Deferred** rows are explicit gaps: those mutations do not
write an admin activity row in this slice and are not claimed as audited.

Added coverage in the OSS-358 bounded slice: node create/update/delete and TLS
credential clear; user create/update/delete; role create/update/delete,
permission replacement, assign and unassign; auth settings; invite create/delete;
API-token create/delete. Node TLS clearing records identity and endpoint
generation, never the certificate or key values.

Existing coverage includes server lifecycle, console command, mods, players,
world bind/unbind, world-view mutations, operation resolution and world export.
The inventory marks those as Covered rather than re-implementing them.

# Boundaries

Properties record identity and change shape only: names, ids, counts, booleans
and changed field names. Passwords, API-token plaintext, invite codes/PINs,
email addresses, TLS material and endpoint credentials never enter properties.

Read-only/list RPCs, bootstrap, upload transport and per-user preferences get no
per-call rows. Deferred classes (config, backups, tasks, modules, proxy, catalog,
world lifecycle, files, node credentials) are explicit gaps pending policy review.

`internal/docscheck` checks the inventory: cited entry points and write sites resolve to
declared symbols, event literals are declared by constants (including implicit const values),
and a covering test asserts a stored row. Naming a query, discarding it, asserting an
unrelated value or only an error, or guarding a skip is not coverage; assertions must read
rows from an `if`/`switch`/type-switch condition or range body. A range body needs rows
proven non-empty by an in-scope presence check resolving to the empty case (`rows == nil`,
`len(rows) == 0`/`< 1`/`<= 0`, `NotEmpty`/`NotNil`) whose body fails via the test handle or
`require` fail family. `NotEmpty`/`NotNil` are shape-matched, not placement-proven, so keep
them around the range; emptiness-only bodies (`require.Nil`/`require.Empty`/`assert.Len(_, 0)`)
are a known weak accept. Inverted checks, ordinary guards nested in another conditional or
loop, compound/helper checks and `assert.Error`/`fmt.Errorf` bodies do not count; indexing a
row or an exact count is evidence, and an **Added** row must name an event, its write site and test.
