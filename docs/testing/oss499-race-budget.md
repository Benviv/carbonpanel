# OSS-499 race-detector budget

CI-only follow-up. No product code and no test list changes: every package and
test in the `Go Race Detector` job still runs.

## Measured durations (`internal/rpc/services`, `-race`)

| Date | Source | Result |
| --- | --- | --- |
| earlier green runs | `.github/workflows/ci.yml` comment history | 738-947s |
| 2026-12-09 | PR #929, run 48241970349 attempt 2 | green, 1365.204s (job wall 06:41:21Z-07:06:30Z) |
| 2026-12-09 | main c37ce2b75, run 48238977624 | failed: `panic: test timed out after 25m0s`, `FAIL internal/rpc/services 1500.127s` |
| 2026-12-09 | PR #929, run 48241970349 attempt 1 | failed: same 1500s timeout |

## Chosen budget

- Per-binary `go test -race -timeout`: **35m** (was 25m). That is ~1.54x the
  slowest green observation (1365s) and 2.1x the earlier 947s high-water mark.
- Job `timeout-minutes`: **60m** (was 40m), so module download, checkout and the
  remaining packages fit alongside the long pole.
- Timeout on the race step itself is unchanged (the `go test` flag governs each
  binary); the job-level limit is the outer backstop.

## Pull request sharding

PR #1011's race run took about 18 minutes, with 967 seconds in
internal/rpc/services. PR CI now splits its compiled race test inventory
into two service shards and runs all of the other race packages on a third
runner. The two service shards cover every top-level test, fuzz seed and
runnable example by name. Each shard retains the 35-minute per-binary
timeout. Main retains the original single job and all package test binaries
run uncached.

Compare the slowest shard with the baseline wall time and track total runner
minutes separately. Each service runner compiles or restores its own test
binary.

## Original sharding trigger

If `internal/rpc/services` reaches **30m** under `-race` (83% of the new 35m
per-binary budget, and 50% of the job limit), split that package's tests across
shards instead of raising the timeout again. The 30m line is deliberately below
the 35m cap so a shard plan lands before the timeout recurs.

## Validation performed

- YAML parse check of `.github/workflows/ci.yml`.
- Workflow/contract tests under `scripts/` that read `.github/workflows`
  (`acceptance-evidence-contract.test.mjs`, `check-toolchain-policy.test.mjs`).
- No repository test asserts the `ci.yml` race timeout values or job limit, so
  no contract test needed updating (see commit body).
