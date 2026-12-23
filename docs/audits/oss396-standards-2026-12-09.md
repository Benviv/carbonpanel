# OSS-396 standards drift audit — build, docs, CI and provenance

Date: 2026-12-09
Audit tip: `a529443efe1961c2dced7ce6b6b453d0499ff2e1`
Current main at audit time: `83addcd468a57a27c3a569541c3b6cb9d292f1dd`
Range: `f88748be6a216b187e675bbb1f110df07e544148..a529443e` (317 commits, 825 changed paths)

## Scope and method

In-scope pathspec:

```
docs/ .github/ scripts/ Makefile 'Dockerfile*' 'docker-compose*' go.mod
web/carbon-panel/package.json .golangci* .goreleaser*
```

Generated code, lockfiles and vendored trees were skipped. The in-scope diff
touched the release/CI workflows, toolchain policy, release-history and
versioning docs, node runtime/installer docs, MCP distribution docs, ADR
0034/0035/0036/0039–0042, dependency review and the Docker readable-alias
material.

Governing rules read first: `AGENTS.md` (build/verification 8–18, boundaries
20–25, merge gate and knowledge rules further down), [the archived agent notes](https://github.com/carbon-mine/carbonpanel/blob/345c4e1fcd19e7a9d5c30e6209c057c24cdd9781/docs/agents/README.md),
`knowledge/index.md` and the ADRs it points to for release, CI, docs and
website policy (ADR 0033 release gates, 0034 MCP distribution, 0035/0036 node
runtime, 0039 Docker aliases, 0040 docs contract, 0041 nightlies, 0042 landing).
ADRs 0043 and later exist only on main and were not treated as governing at this
tip.

Method: read each in-scope diff hunk, then re-read the cited file at the audit
tip to confirm the line and current state; re-checked the same paths at main
`83addcd4` to mark whether each item persists. Every finding was tested against
its governing rule. Pending/aspirational policy is reported as **pending**, not
as a defect. No fixes were made.

Focused tests at main (working tree clean before and after):

| Command | Result |
| --- | --- |
| `python -m unittest scripts.test_release scripts.test_docker_readable_aliases scripts.test_runtime_artifacts` | 279 tests, OK (1 skipped) |
| `python -m unittest discover -s scripts -p "test_node_vm_*.py"` | 37 tests, OK |
| `bun test scripts/check-toolchain-policy.test.mjs scripts/workflow-contract.test.mjs` | 11 pass, 0 fail |

Checks that came back clean (not findings): every workflow `uses:` is pinned to
a full commit SHA; the only scheduled trigger is the 18:00 UTC cd.yml schedule
that ADR 0041 describes; `continue-on-error` appears only in the MCP
full-coverage gate and is immediately followed by a blocking gate, matching
`docs/evidence/mcp-gate-separation.md`; `docs.yml`/`landing.yml` path filters
cover the docs inputs and scripts they consume; all relative Markdown links in
the changed docs resolve; `make` targets and `scripts/release.py`,
`scripts/node_vm_*.py` and Docker alias CLI verbs referenced by changed docs
exist.

## Summary counts

| Severity | Findings | Defect | Pending |
| --- | --- | --- | --- |
| High | 0 | 0 | 0 |
| Medium | 2 | 2 | 0 |
| Low | 6 | 3 | 3 |
| **Total** | **8** | **5** | **3** |

Two defects (M1, L3) are fixed at main and are reported for tips/branches that
still carry `a529443e`. Overlaps with OSS-395 and OSS-389/392 are listed
separately and not duplicated as findings.

## Findings

| # | Severity | Status | File:line at tip (exists at main?) | What drifted | Governing rule |
| --- | --- | --- | --- | --- | --- |
| M1 | Medium | Defect (fixed at main) | `.github/workflows/release.yml:107-117` (no) | The "Verify trusted ref and exact main CI" step sets `RELEASE_COMMIT`/`RELEASE_REF` but not `GH_TOKEN`. `scripts/release.py verify_publication_ref` calls `exact_main_ci_verified` (`scripts/release.py:1177`), which queries run history through the `gh` CLI and fails closed with "CI API unavailable" when unauthenticated. On tips at or behind `a529443e` the explicit publication path cannot verify CI and therefore cannot publish. Main supplies `GH_TOKEN: ${{ github.token }}` in the `.trusted-release` working tree (post-tip ADR 0052 change). Fail-closed, so no unauthorised publication — the cost is a blocked release. | ADR 0033 publication gate (ref + exact-commit main CI); workflow header comment "trusted publish gate … exact-commit main CI". |
| M2 | Medium | Defect | `docs/release-history.md:4-7,10-12`; `docs/release-history.json:5-9` (yes) | The history doc says the 84-tag catalogue is evidenced by five named "basis" documents in the release evidence folder: `carbon-panel-version-migration-2026-11-19.md`, `migration-compatibility-audit.md`, `migration-provenance-audit.md`, `git-tag-inventory.md`, `registry-downstream-inventory.md`. No folder path is given and none of the five exists anywhere in the tree at the tip or at main. The doc also says `verify-release-history` "checks both against the first-party inventory and the independent audits without network access"; `scripts/release.py:219 verify_release_history()` only checks internal, hard-coded expectations (84 records, category counts 57/22/1/1/2/1, provenance 79/1/4, stable identity, alias count 19, next stable). It never reads an audit. Provenance is therefore not reconstructable from the repository and the verification claim is overstated. | `AGENTS.md:24-25` (document stable choices/operations); docs/README "authoritative source" map; JSON self-description of evidence. |
| L1 | Low | Defect | `docs/release-history.md:19`; `docs/release-history.json:1298` (main: `:1301`) (yes) | Both cite `docs/releases.md:11` as the definition of a Major release. At the tip (and at main) line 11 is "historical stable; `v3.0.0-alpha.1` was a GHCR-only preview…"; the Major bullet is line 16. A reader following the citation lands on the wrong sentence. | `AGENTS.md:16-18` (checks before merging); documentation map authority. |
| L2 | Low | Defect | `scripts/test_docker_readable_aliases.py:1`; `scripts/test_node_vm_*.py` (yes) | Two new script-level suites are never executed by CI. `docker-readable-aliases.yml:63` only runs `docker_readable_aliases.py gate/validate/apply`, and `ci.yml:28` runs only `test_release`, `test_go_mod_download` and `test_runtime_artifacts`. The node VM suites are cited as release evidence in ADR 0035:141-143 (30 tests at the time; 37 now) but nothing runs them; the only main-side reference is an `upgrade-rehearsal.yml` path trigger for the implementation script. Tests exist, drift regression is not gated. | `AGENTS.md:16-18` ("run the checks for every affected surface before merging"); ADR 0035 verification. |
| L3 | Low | Defect (fixed at main) | `docs/dependency-security-review.md:22` (no) | The weekly Dependabot review command targets `repos/athNdev/carbon-panel/dependabot/alerts`, while ADR 0034:48 declares `github.com/athNdev/carbonpanel` as the canonical repository (also `docs/release-history.json:3`). API calls do not reliably follow GitHub rename redirects; the documented command can 404. Main now uses `athNdev/carbonpanel`. Website links elsewhere still use the old slug and are tolerant of the redirect. | ADR 0034:48 canonical repository identity. |
| L4 | Low | Pending | `scripts/check-toolchain-policy.mjs:17-22` (yes, unchanged) | The policy enforces `go.mod`, the carbon-panel/geyser/status Dockerfiles, the carbon-panel Bun/Buf args, the Makefile Buf image and workflow Buf/Bun setup. It never checks `docker/Dockerfile.mcp`, which pins `golang:1.26.11-alpine` with `GOTOOLCHAIN=local`, nor `docker/Dockerfile.mcp-mock`. Current values happen to agree (Go 1.26.11, Bun 1.4.2, Buf 1.50.0), so nothing is broken today; the gap is enforcement. | ADR 0034:50-52 (MCP built from pinned toolchain); `docs/development.md:33-36` ("Go also appears in go.mod, Docker builder arguments and CI"); ADR 0040 image-build contract. |
| L5 | Low | Pending | `docs/node-runtime/verified-artifacts-install.md:43-44` (resolved at main) | The page says the build entry points "are allowlisted per kind (`scripts/build-runtime-qcow2.sh`, `scripts/build-runtime-lxc.sh`, `scripts/build-runtime-installer.sh`)". The names are in the allowlist (`scripts/runtime_artifacts.py:56-58`) and `runtime-artifacts.yml:129-138` would dispatch them, but no such scripts exist at the tip; the workflow would fail at dispatch. The page's status block already says the lane is implemented but no artifact has been built or published, and ADR 0035/0036 are design plus fixtures. Present-tense script names are ahead of the code, not a policy breach. Scripts appear at main. | ADR 0035 (design-only runtime artifact lane) and ADR 0036 (fixture-only installer evidence). |
| L6 | Low | Pending | `docs/README.md:26-30` (yes) | The MCP server guide is authored but deliberately not registered in the site sidebar or home-page cards because the pinned website source does not contain the page; registration waits for a reviewed source-pin advance. Pending by design, correctly disclosed. Overlaps OSS-395 (below). | ADR 0040 docs/website contract; docs/README website source pin note. |

## Not covered (deferred)

- **Spec axis** — entirely out of scope for this slice. No check that the changes
  match OSS-396 (or any other issue) requirements; only Standards review.
- **Post-tip policy** — ADRs 0043–0058 and the workflows they govern are not
  judged as drift at `a529443e`. Where main already contains the fix, the
  finding says so (M1, L3); those are historical tips only.
- **Non-scope paths** — `knowledge/`, `web/`, Go/TypeScript source, lockfiles,
  generated schemas, vendored trees, `.goreleaser*`/`.golangci*` (unchanged in
  the range).
- **Live evidence** — no network, registry or hosted-CI observation; the report
  is repository-only and no CI run IDs were checked.
- **Screenshots and BlueMap presentation** — left to OSS-389/392.

## Overlap with other tickets

- **OSS-395 (version sync / multi-version docs)** — finding L6 and the
  `docs/README.md` statement about the MCP guide waiting on a website source-pin
  advance are the same "pinned source vs. new docs content" problem. Also,
  `docs/releases.md` next-stable/version statements and the release-history
  catalogue are version-sync surfaces already owned by OSS-395. Not duplicated
  here as new work.
- **OSS-389/392 (screenshots / BlueMap)** — this range adds BlueMap seeding to
  the review devstack (`scripts/review/devstack.sh`, `seed_showcase_bluemap`,
  `scripts/review/test-bluemap-ownership.sh`, `plan-showcase.json`). That is
  presentation/test-fixture work owned by those tickets; no standards finding is
  raised, and `scripts/review/README.md` is unchanged by the range.

No overlap was found with the rest of OSS-396's other axes.

## What a fix owner should do next

1. **M2 + L1 (docs-only, safe first fix).** Give the release evidence documents a
   real path or attach them; if they cannot be checked in, state that they are
   external and soften `verify-release-history` to "validates the checked-in
   catalogue against recorded expectations". Fix both `releases.md:11` citations
   to point at the Major bullet (line 16) and prefer anchoring on the heading
   rather than a line number.
2. **M1.** Only needed for branches still at/behind `a529443e`: add
   `GH_TOKEN: ${{ github.token }}` to the `verify-publication-ref` step (or run
   it from the trusted checkout as main does). Do not lift this onto main as new
   work; main already has it.
3. **L2.** Add `scripts.test_docker_readable_aliases` to the `ci.yml:28`
   release-tools unit list, and run the `test_node_vm_*` discovery in the
   toolchain/release job so ADR 0035's evidence is gated. Update ADR 0035's test
   count only if the record is meant to track the current suite.
4. **L4.** Extend `check-toolchain-policy.mjs` (and its test) to
   `docker/Dockerfile.mcp`'s `GO_IMAGE`/`GOTOOLCHAIN=local`, and decide whether
   the Python mock image belongs in the policy. Keep the current values as the
   baseline.
5. **L5.** Resolved on main by the new build scripts; for the audit tip, add a
   "planned" qualifier to the script sentence or land the scripts with the build
   lane. Do not treat it as a defect.
6. **L3.** No action on main (already canonical); only update any still-live docs
   on older branches.
7. **L6.** Leave pending until OSS-395 advances the website source pin; then
   register the guide in one reviewed change.
8. After any doc edit re-run the link checker and the focused commands in the
   table above; no application code change is required for any finding in this
   slice.
