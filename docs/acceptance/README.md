# Acceptance evidence contract (OSS)

`oss-acceptance-evidence.json` is a machine-readable **opt-in record** of work
items whose acceptance has already been verified. Its `gate.scope` is
`record-auditor`: the validator and the scheduled workflow check the recorded
PR/CI/deploy/live chain for these candidates only. They **do not read Jira,
compare Done transitions, or prevent a Done click**. The native team-managed
workflow is the only blocking boundary.

An empty `candidates` array is a configuration failure, not a successful no-op:
validation fails closed and the drift job exits non-zero when nothing was
audited. A real reference run is also required so the scheduled audit proves it
can reach GitHub even when few candidates exist.

Each candidate declares `closure_state`:

- `proposed` (the default when omitted) — the live check must be fresh within
  `max_evidence_age_days`. This is the path for a closure being requested now.
- `recorded` — a historical record whose live observable was verified when it
  closed. Its recorded `checked_at` stays valid indefinitely; the scheduled
  audit rechecks immutable GitHub facts and the reference run, never the age of
  a past URL check. The recorded observable must remain byte-identical to the
  evidence artifact; refreshing it means updating both deliberately.

The weekly cron therefore does not turn red merely because a long-closed item's
URL check is older than seven days, and it needs no edits to closed history.

## Tiers

| Tier | Meaning |
| --- | --- |
| `CODE-MERGED` | Merged code only. Never sufficient for a public/live surface. |
| `CI-GREEN` | Merged code plus exact-commit green CI. Minimum for `internal`. |
| `BUILD-ONLY` | Build succeeded; no deploy/live proof. |
| `CAPTURE-ONLY` | A capture exists; live status not verified. |
| `DEPLOY-SKIPPED` | Deploy/publication job explicitly skipped. |
| `LIVE-VERIFIED` | Merge SHA + CI + the **named** deploy job at the exact qualified revision + fresh live URL status. |

An `internal` surface requires at least `CI-GREEN`; `build` requires
`BUILD-ONLY`; `public` and `live` require `LIVE-VERIFIED`. A weaker tier is
permitted only with an explicit, well-formed `exception` (kind, reason,
`recorded_at`, reviewer) whose kind matches the tier. The verifier must not
equal the merge author.

`LIVE-VERIFIED` is strict: `deploy.job` must name the publishing job, that job
must be present with `conclusion == success`, the deploy run SHA must equal the
recorded `revision_sha`, and the revision must be either the PR merge SHA or a
separately recorded `trusted_deploy_sha`. The GitHub audit verifies the run's
workflow name against `deploy.workflow` and uses GitHub's commit comparison to
confirm the trusted SHA descends from the PR merge. A skipped, failed or missing
named job and a build-only run all fail closed. Optional jobs may be skipped;
no job may fail, be cancelled or time out.

The offline validator also refuses a receipt that cannot name an exact run: PR,
CI, build and deploy identifiers must be positive where the receipt's tier
requires them; merge evidence must include a
full head SHA; a `LIVE-VERIFIED` receipt's contract and evidence live URL, status
and `checked_at` must agree; and a capture must be a non-empty regular file under
`docs/acceptance/evidence/`. A zero run id, an absolute/out-of-tree capture path,
or a placeholder file is a configuration failure, not a weaker tier.

## Surface profiles

The four generic surfaces are a minimum, not a substitute for the authoritative
per-surface gate. Choose the surface that matches the original acceptance; never
lower an item to `internal` or `build` to avoid a deploy or live check.

| Work item kind | Contract surface | Refusal rule |
| --- | --- | --- |
| Documentation deploy | `public` or `live` | A merged docs change, a green build or a skipped deploy is never enough. Record the named publishing workflow (`Deploy Website to GitHub Pages` or `Docs-only guide publication`), its run/job, the exact deployed revision and a canonical `https://carbonpanel.dev/...` URL. The deploy workflow remains authoritative for byte and guide checks. |
| Browser UI | `public`, `live`, or a genuinely internal-only surface | `internal`/`CI-GREEN` proves only merged code plus CI; it does not prove a browser journey. Keep the exact-head browser review receipt (routes, states, viewports, themes) required by `AGENTS.md`, and do not mark the item Done from a tab, test name or source presence. For a public claim, use `public`/`live` so deploy and URL linkage are checked. |
| Package release | `live` | `build` is build-only and never a published package. Name the publishing workflow/job, the exact qualified revision and the registry/release artifact receipt (including digest), not just a successful build. Existing release, CD, MCP distribution and runtime-artifact gates remain authoritative. |
| Live acceptance | `live` | The live URL must be the exact surface under acceptance, not an unrelated homepage or docs index. Record the user-path capture under `docs/acceptance/evidence/` and keep the named deploy/live chain; URL availability alone is not a journey. |

## Adding a Done candidate

1. Add a candidate to `candidates[]` with the issue key, surface, tier, PR
   number, full merge SHA, CI run id, the named deploy job and revision, live
   reference, verifier and verification time.
2. Add `docs/acceptance/evidence/<ISSUE>.json` with the observed merge, CI,
   build, deploy and live facts. Keep the live capture in
   `docs/acceptance/evidence/` and reference it from the artifact.
3. Run `go run ./cmd/acceptance-evidence validate`. It fails closed on missing,
   stale (wrong SHA), skipped/failed/missing named deploy, unrecorded exception,
   a verifier who is also the author, non-positive run/PR identifiers, a blank
   deploy workflow, a live receipt that disagrees with the contract, or a capture
   that is empty, not a regular file, absolute or outside
   `docs/acceptance/evidence/`.

```sh
go run ./cmd/acceptance-evidence validate
go run ./cmd/acceptance-evidence verify-github   # scheduled record audit; GITHUB_TOKEN from the runner
```

## Qualified record in this repository

OSS-409 is a `recorded` historical public-docs rollout: PR #575 merged at
`dbbd22e25ee55f8bc0624eeb45801765819fa6db`; exact-commit CI run `44517658883`
and Pages deploy run `44522728666` both at the trusted descendant
`69ddb46d596aea8ed117a3dba6a1f63521572664`; job `deploy` succeeded and the
optional `notify-indexnow` job was skipped; the authoritative public index at
`https://carbonpanel.dev/version-index.json` returned 200. Its evidence is in
`docs/acceptance/evidence/OSS-409.*`. This record is audited, not re-litigated:
the audit proves the verifier path works against real GitHub runs.

## Native guard and its limit

The live OSS team-managed workflow (project 10001) has a blocking `ALL` condition
group on the global Done edge: most-recent status must be In Review, and only the
Administrator project role may move to Done. A validator requires the description
to **end with a well-formed http(s) URL (durable by policy) that is the next
non-whitespace content after a `Completion Evidence:` marker**, on the same line
or on a following line; one blank line is allowed. Narrative text after the URL
is refused, and the URL must be the final content. An accepted minimal form is:

```text
Completion Evidence: https://github.com/carbon-mine/carbonpanel/commit/<sha>
```

A marker line followed by the URL on a following line, with one blank line allowed
between them, is also accepted. Non-blank text between the marker and the URL is
not covered by these docs. A `## Completion Evidence` heading followed only by
bulleted URLs is likewise refused. For example, this is refused:

```text
Completion Evidence: https://github.com/carbon-mine/carbonpanel/commit/<sha> — see notes
```

A description with no `Completion Evidence:` marker is refused as well. Reopening
and all non-Done transitions are unchanged.

Limits stated plainly:

- OSS has a single human actor, so the role condition proves *who may close*, not
  author/reviewer independence. A distinct reviewer actor must be added before
  claiming separation.
- A dedicated custom field could not be created through the field API; the
  native evidence check is a structured Description section, not a purpose-built
  field, and cannot judge truthfulness or freshness of the URL.
- GitHub Actions cannot gate a Jira transition. This workflow audits an opt-in
  record and reports drift; it does not read Jira, compare Done closures, or
  undo a transition. A fabricated but well-formed URL can pass the native check;
  only the separately recorded evidence makes that detectable.
