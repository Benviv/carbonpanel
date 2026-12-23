# Knowledge base

This directory is the repository's agent-facing context database. It is not a
second documentation site.

## What goes where

The knowledge base holds durable context. It is not a diary and not a tracker.

| Record | Lives in |
| --- | --- |
| What changed, per commit | the commit message and `git log` |
| A decision that constrains future work | a `Decision` concept, or an ADR when project-wide |
| Status, ownership, sprint | the issue tracker |
| How to perform a recurring change | a `Workflow` concept |
| Steps an agent runs that leave evidence, such as verifying a change | a skill in `.agents/skills/`, linking to the rules |
| A rule that must not be violated | an `Invariant` concept |
| Which concept governs which path | `code_refs` on the concept |

## What does not belong here

- An activity log, changelog or "what I did" file. See
  [Recording actions](#recording-actions).
- Task state, assignees or sprint status. The live tracker is authoritative.
- Long prose, API tables or configuration reference. Link to `docs/`.
- Secrets, credentials, customer data, private endpoints or workstation paths.
- Generated inventories. Run the command instead.

## Concept types

| Type | Use |
| --- | --- |
| `Overview` | What the project or repository is, and its boundaries |
| `Architecture` | A component, data flow or seam |
| `Invariant` | A rule that must not be violated |
| `Workflow` | How to perform a recurring change |
| `Runbook` | A pointer to an operational procedure |
| `Decision` | A decision that constrains future work, or an ADR index |
| `Domain Term` | Vocabulary with a project-specific meaning |
| `Failure Mode` | A known failure or open gap |

## Frontmatter

```yaml
---
type: Architecture
title: Runtime model
description: How the daemon starts and which components it owns.
status: stable
owners: [oss-runtime]
code_refs:
  - cmd/carbon-panel
  - internal/rpc
sources:
  - title: Design specification
    resource: ../../DESIGN.md
---
```

Rules:

- One concept per file. The path is the stable ID; do not rename a concept.
  Deprecate it with `status: deprecated` and link to the replacement.
- A concept is at most **60 lines** including frontmatter; `knowledge/index.md`
  and every other generated index are at most **150 lines**. Both limits are
  fail-closed in `cmd/knowledge-lint`. If a topic is larger, keep a bounded hub
  at the original path and split the detail into linked sub-concepts. Link to
  `docs/` for long reference material instead of copying it here.
- `description` is one sentence and at most 240 characters.
- `code_refs` are repository-relative. Use a directory for a subsystem.
- `verified` records who confirmed a rule: `human:` for a human review, `agent:`
  or `process:` for a machine check. A **stable** `Invariant` requires a
  `verified` entry. The linter reports the trust tier and warns when a
  verification predates the last change to the file.
- `governance` is optional: `constraint`, `hold` or `context`. It defaults to
  `constraint` for invariants and `context` otherwise, and it orders the
  `-for-path` results.
- `review_after` is optional; the linter warns when it has passed.

## Writing protocol

1. Search before writing: `rg -n "remote node docker client" knowledge`
   (or `make knowledge-search q="remote node docker client"`).
2. Read the governing concepts first: `go run ./cmd/knowledge-lint -root . -for-path internal/docker`.
3. Create or update the concept in the same change as the behavior.
4. Run `go run ./cmd/knowledge-lint -root . -fix`, then run it again without
   `-fix`.
5. Commit the concept with the code change.

A subagent writes only inside its assigned section. Shared concepts
(`overview`, `glossary`, `invariants`) are supervisor-owned.

## Recording decisions

Record a decision when a future agent could plausibly choose the opposite and be
wrong. That is the bar: a decision constrains later work, it is not a note about
what you did.

- **Project-wide or architectural** — add `docs/adr/NNNN-<slug>.md` and a row in
  [decisions/adrs.md](decisions/adrs.md). The ADR is authoritative for rationale.
  The corpus is flat: `docs/adr/` must contain only ADR files, subdirectories are
  rejected rather than scanned, and any file whose name is not
  `NNNN-<slug>.md` with a four-digit numeric prefix fails the lint.
  `knowledge-lint` rejects a new ADR that repeats an existing number under any
  slug. The historical 0004 and 0005 collisions predate that guard and are
  allowlisted by exact filename in `cmd/knowledge-lint/adr.go`. The allowlist
  only exempts a duplicate group when every member is one of those exact files,
  so a new ADR cannot reuse 0004 or 0005 while any historical file with that
  number remains. It does not pin the historical files: if every file with a
  number is deleted, a solitary new ADR with that number passes the ADR check.
- **Local to a subsystem** — add a `Decision` concept under `decisions/`, or
  extend the one that already governs the area. Do not open an ADR for a
  reversible implementation call.

A decision concept records:

- the choice, in one sentence;
- the alternatives rejected, and why;
- the consequence: what it forbids or forces later;
- `code_refs` for the code it binds, so `-for-path` surfaces it.

Use `status: draft` until it has been reviewed, then `stable`. When a decision is
superseded, update the concept and mark the old one `deprecated`; never add a
second entry that contradicts the first.

## Recording actions

There is no activity log, deliberately. A chronological "I did X" file
duplicates the commit history, goes stale as soon as the next commit lands, and
conflicts on every append.

- Write the commit message so it answers what changed and why. That is the
  record of the action.
- If the action changed behaviour, update the governing concept. The durable
  consequence belongs in the knowledge base; the action itself does not.
- Leave status and ownership to the tracker.

## Retrieval smoke test

`knowledge/queries.yaml` fixes ten questions and their expected concept. The
linter scores each question against IDs, titles, descriptions and bodies and
fails if the expected concept is not in the top three. Add a query when a new
subsystem becomes load-bearing.

## MCP protocol smoke test

```sh
node scripts/mcp-smoke.mjs
```

It starts the pinned filesystem and git servers in temporary directories,
exercises read/write/edit/search and status/add/commit/log, and does not touch
the repository. It needs Node 24+ and network access on the first run.

## Conflict resolution

Conflicts are expected and are resolved in git, not in a service.

1. Merge the body semantically; keep the newer verified claim.
2. Union list fields (`code_refs`, `sources`); do not duplicate entries.
3. Set `status: draft` if the change is provisional.
4. For an `Invariant`, keep `verified` current: the linter warns when a
   verification predates the last change to the file, and re-review is required.
5. Never hand-merge `index.md`. Run `make knowledge-index`.
6. Run `make knowledge-lint` and commit the resolution.

`index.md` is generated; never hand-merge it. There is no `log.md`: the
chronology is `git log -- knowledge/`.

## MCP access

The committed `.mcp.json` exposes two pinned servers:

- `carbon-knowledge` — `@modelcontextprotocol/server-filesystem@2.0.0`, scoped
  to `knowledge/`. Read, write, edit, move and list concepts. Requires Node 24+.
- `carbon-git` — `@cyanheads/git-mcp-server@2.15.3`. Status, diff, add, commit,
  merge and rebase. Requires Node 20+.

Launch the client from the repository root so the relative `knowledge` path
resolves. On Windows, if the client cannot spawn `npx`, use `cmd /c npx ...`.
If a client ignores project-level MCP settings, add the same entries to its
user configuration with an absolute path.

`node scripts/mcp-smoke.mjs` proves read, write, edit, commit, merge and
conflict resolution against the pinned servers over real stdio in disposable
temporary directories. [The capability matrix](../docs/knowledge-mcp-capability-matrix.md)
records the exact tool calls and the remaining external step: Zed's CLI has no
headless MCP mode, so "works in Zed" still requires interactive verification
with the project context servers trusted. Do not substitute the stdio proof
for an editor-level claim.

## CLI fallback

The Go command is the portable path; `make` is a convenience wrapper.

```sh
go run ./cmd/knowledge-lint -root .        # validate
go run ./cmd/knowledge-lint -root . -fix   # regenerate indexes
rg -n --heading "world preservation" knowledge
```

On systems with `make`:

```sh
make knowledge-search q="world preservation"
make knowledge-index
make knowledge-lint
make knowledge-mcp        # filesystem server on knowledge/
make knowledge-mcp-git    # git server for this repository
```

The CLI path is authoritative. MCP is an accelerator and must not be required
to build, test or merge a change.
