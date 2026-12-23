# Carbon Panel contributor guide

Carbon Panel is a Go service and SvelteKit application for managing isolated
Minecraft servers through Docker. The project is developed and deployed in
multiple environments; changes must not depend on one developer workstation or
cluster.

## Build and verification

- Backend tests: `go test ./...` (`make test`).
- Backend static checks: `go vet ./...` and
  `golangci-lint run --new-from-merge-base=origin/main ./...`, which like CI
  reports only findings on lines the branch changes. Fetch first. If the PR
  targets a branch other than `main`, compare with that branch; in a fork clone,
  use the remote for `carbon-mine/carbonpanel` instead of `origin`. Use the
  linter version pinned in `.github/workflows/ci.yml`.
- Frontend: `cd web/carbon-panel && bun install --frozen-lockfile && bun run check && bun run lint && bun run test`.
- Production frontend build: `bash scripts/web-build.sh`.
- Proto lint: `make proto-lint`.
- Merge gate checks that run locally, in one command: `make verify-fast`, or
  `make verify` with the tests. See
  [checking a change locally](docs/development.md#checking-a-change-locally).

Run the narrowest relevant checks while iterating, then run the checks for every
affected surface before merging. Add regression coverage for fixed bugs at the
closest practical integration seam.

**Merge gate.** At the exact head, review the scoped diff, exercise the normal
entry point over representative pre-existing data and refusal cases, inspect
promised rendered output, and require applicable checks to pass on that head.
Record head, commands, results and receipt in the PR. Name fixture-only limits
plainly; isolate unrelated failures. Claim live acceptance only from the
intended channel, and move Jira to Done after that evidence exists. See
[Merging to main](docs/development.md#merging-to-main) for the merge queue.

**Review.** Before asking for a merge, answer the questions in
[REVIEW.md](REVIEW.md) and the area file it names for your paths, and have a
reviewer that has not seen the description read the diff. A bot review is not a
condition of merging. See
[Reviewing your own change](CONTRIBUTING.md#reviewing-your-own-change).

**Visual review.** For any PR that changes user-visible UI, exercise the affected
routes and workflows in a browser at the exact PR head. This includes changes
driven by the backend or generated output. Inspect screenshots of the affected
states at representative desktop and narrow widths in relevant themes. Check
Carbon design consistency, layout, overflow, and keyboard interactions. Use the
[browser review harness](scripts/review/README.md) where applicable. Include the
reviewed head, routes and states, viewport and theme coverage, screenshot links,
and fixture limits in the PR receipt. Refresh the evidence before merging if
the head changes.

## Skills

Step-by-step procedures for work that repeats. Some agents load these
themselves. If yours does not, open the file when its description matches. The
text after each link is the skill's own description; change both together.

- [verify-change](.agents/skills/verify-change/SKILL.md): Use when a change is
  finished and before its pull request opens, and again after every later
  commit. Runs the checks for the areas changed, proves new tests can fail,
  answers the review lenses, and records the evidence for one commit. Not for
  looking up a command.
- [open-pr](.agents/skills/open-pr/SKILL.md): Use to write, open or update a
  pull request title and description, and to tell the maintainer it is ready.
  Fills the template from recorded evidence for the exact commit, and says what
  was not verified.
- [respond-to-review](.agents/skills/respond-to-review/SKILL.md): Use when a
  pull request has review comments from a person or a bot. Checks each finding
  against the code, fixes by cause in one push, and leaves every thread answered
  as fixed, declined or deferred, and resolved.

## Project boundaries

- Keep developer workstation configuration, credentials, generated state, and
  deployment-specific addresses out of tracked source and examples.
- Document stable architectural choices in `docs/adr/` and user-facing
  operations in `docs/`.
- Treat Minecraft server worlds and databases as persistent user data. Build,
  development, and cleanup commands must preserve them unless a separately
  named destructive command is explicitly invoked.
- Do not broaden container privileges beyond the capabilities required by the
  server image. Test the effective Docker configuration, including operator
  overrides.
- Keep authentication and authorization fail-closed. Add coverage for new RPCs
  and resource scopes.

## Code and deployment changes

- Keep changes portable across supported operating systems and deployment
  modes; use configuration instead of machine-specific paths or addresses.
- Update Compose, Docker, and release documentation when their behavior changes.
- When documentation and code disagree, follow the code and report the conflict.
  Code that breaks a project boundary above or an `Invariant` concept is a bug
  to report, not behavior to follow.
- Keep generated files reproducible from the checked-in source and pinned tool
  versions where feasible.
- Never commit secrets, local databases, server worlds, or build artifacts.

## Context knowledge base

The repository keeps durable, agent-facing context in `knowledge/`. It is a
versioned knowledge base, not task state and not a second documentation site.

- Start at `knowledge/index.md` and search before reading:
  `make knowledge-search q="remote node docker client"`.
- Before editing a path, run `go run ./cmd/knowledge-lint -root . -for-path <path>`
  to see the concepts that govern it, constraints first.
- When behavior changes, update or create the governing concept in the same
  commit as the code change.
- Keep concepts short and link to the authoritative `docs/` page, ADR or issue.
  Durable facts only; no task state, secrets, private endpoints or workstation
  paths.
- Before finishing: `go run ./cmd/knowledge-lint -root . -fix`, then run it
  again without `-fix` (or `make knowledge-index && make knowledge-lint`).
  The lint also runs the fixed retrieval questions in `knowledge/queries.yaml`.
- In a conflict, merge concept bodies semantically and union list fields. Never
  hand-merge generated `index.md`; run `make knowledge-index`. Re-verify any
  `Invariant` whose review was invalidated.
- Record a non-obvious decision in the same commit: an ADR under
  `docs/adr/` plus a row in `knowledge/decisions/adrs.md` when it is
  project-wide, or a `Decision` concept when it is local to a subsystem.
- Do not keep an activity log in `knowledge/`. Commit messages record what
  changed; the tracker owns status.
