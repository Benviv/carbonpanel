# Coordination pass 25 — 2026-12-12 00:05–00:20 AEDT

Owner instruction: read `D:/carbonpanel-resume-1126/OPENCODE-CARBON-HANDOFF.md` in full, then run the
coordination pass. No new owner reply in Jira or the handoff; the merge hold, priorities and owner
decisions from passes 11–24 were kept. Nothing was merged, no draft was toggled and no release or
publish workflow was dispatched.

## State at start

| Item | Value |
|---|---|
| `origin/main` | `a4eb0eb91` (pass-23 receipt; unchanged since 2026-12-10) |
| Open PRs | 45 (25 draft); heads unchanged from pass 24 |
| Jira open OSS items | 72 (24 In Progress / 22 In Review / 15 Blocked / 4 Decision / 6 To Do / 1 Backlog) |
| Watchdog | PID 44456, alive; demo coordinator PID 46244 alive (its lanes are out of scope here) |
| Disk | C: 19.7 GiB free, D: 26.1 GiB free |
| Merge freeze | still on (owner merge hold) |

## Verified rollups

- `#985` `0418e87f5` — 46 checks, 41 success, 5 expected fail-closed skips, 0 failing or pending;
  `mergeable=clean`. This is the Go 1.26.12 patch that clears Govulncheck (`fixable []`, `unfixed []`).
- `#977` `9b5d4e6ee` — 47 checks, 42 success, 0 failing or pending; `mergeable=clean` (Go 1.27.5 + x/net).
- `#970` `fa047636d` 18/18, `#972` `1d9fcc98f` 19/19, `#958` `6a9cda7d8` 30 success — green.
- `#987` `fdce916e4` and `#978` `ba62907f0` — 18 success, only Govulncheck red.
- Main CI `48783046944` (`a4eb0eb91`) failed on Govulncheck; every later Docker Hub CD run
  (`48785703137`, `48787441433`) was skipped by `workflow_run` after that failure. Nightly publication
  is therefore still blocked exactly as pass 24 recorded; nothing since then changed it.

## Work done

### The OSS-548 preserve-gate fix is now in PR #951

`#951` (`fix/oss548-seam-guard-1210`) was held at `d516434df` with two follow-up commits sitting in a
local worktree (`C:/carbonpanel-wt/oss548-retention-1211`). The reason for holding the push was to avoid
trading the PR's green rollup for a red one while Govulncheck was failing across the repo. That reason is
stale: `#951` is already Govulncheck-red, so the push costs nothing and is required for the unfreeze plan
to publish at all — without it every scheduled run after the freeze would still read an artifact that
`upload-pages-artifact` deleted after one day.

Pushed (fast-forward, no force, history preserved) `d516434df..c9e873e5c`; PR head is now `c9e873e5c` and
`mergeable=clean`.

| Commit | Change |
|---|---|
| `d6ddd5053` | bounds the artifact-list queries and keeps the final live recheck last (pass-11 CodeRabbit fixes) |
| `c9e873e5c` | pins every Pages upload to `retention-days: 90` in `cd.yml`, `landing.yml`, `release.yml` (including the three Nightly recovery trees) and adds a test that keeps uploads and retention in lockstep |

Local verification in the worktree: `python -m pytest scripts/test_release.py -q` → **233 passed, 254
subtests passed**; the focused retention/pages selection → 22 passed, 34 subtests passed.

Residual, for the owner: artifacts uploaded before the freeze used the one-day default and are already
gone, so the first scheduled run after unfreeze can still fail the preserve gate until one deployment
writes a 90-day artifact. The SHA/tree or bounded-refusal fallback in that gate is still an open decision
(OSS-548 comment 15600/15627).

### Jira

- `OSS-548` — comment recording that the retention fix is now in `#951` at `c9e873e5c`, with the expiry
  root cause and the post-unfreeze caveat above. No transition.

## Lanes

None launched. Every unowned general item is still gated: `OSS-368/378/379/380` need runtime infrastructure,
`OSS-411` is a process change, `OSS-492` is tied to `#687`, `OSS-421/423/451/470/473` are blocked on `#687`,
and `OSS-516–522/534/541/547` belong to the demo coordinator. Research and test-only acceptance remain
exhausted (passes 21–24).

## Still waiting on the owner

1. **Toolchain: `#985` (Go 1.26.12) or `#977` (Go 1.27.5).** One must merge before any green rollup exists
   for the rest of the queue. Recommendation unchanged: `#985` (single patch-level move on the supported
   1.26 line; `#977`'s 1.27 jump is optional follow-up).
2. Merge order after (1): `#978 → #987 → queue by lane → #984`, with a fresh queue audit immediately before
   the first merge.
3. Decisions posted and unanswered: `OSS-535` (15599), `OSS-548` (15600/15627), `OSS-443` (15622),
   `OSS-466` (15621), `OSS-505`.
4. `#986` retarget onto `#970` after it merges; publish `OSS-558` after unfreeze.

With (1) answered the same pass can verify the chosen head, merge it, run the queue audit and start the
ordered landing sequence.
