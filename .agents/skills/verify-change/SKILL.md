---
name: verify-change
description: Use when a change is finished and before its pull request opens, and again after every later commit. Runs the checks for the areas changed, proves new tests can fail, answers the review lenses, and records the evidence for one commit. Not for looking up a command.
---

# Verify a change

Output: `review/verification.md`, which git ignores. The
[open-pr](../open-pr/SKILL.md) skill copies from it.

## Steps

1. Commit, then note `git rev-parse HEAD`. Evidence belongs to one commit. After
   any later commit, repeat the steps it affects and update the record.
2. Write the criteria before running anything: one row for each thing the task
   says the change must do, including what it must refuse and how it treats
   existing data. Take them from the task, not from the tests you wrote.
3. Fetch `main` from `carbon-mine/carbonpanel`, and the target branch if it is
   another one; then set `VERIFY_BASE` to it. Run `make verify`, or
   `make verify-fast` and the tests for every area the diff touches. For those
   areas, also run the "Also run" column in
   [CONTRIBUTING.md](../../../CONTRIBUTING.md#checks-to-run). If nothing you ran
   covers a path, find the `ci.yml` job that does, or record the path as not
   checked.
   - Judge each check by its exit code, not its last line; a pipe can hide it.
     One that was missing, skipped, timed out or run on part of the code is not
     a pass. Record what ran.
   - If a check fails, run it on the merge base in a separate worktree and
     compare the individual failures. Record the ones that also happen there and
     leave them. Fix the rest and return to step 1.
4. For each test whose assertions are new or changed, take out the behaviour it
   covers and run it. It must fail, and for the reason in its name. Undo the
   edit and confirm that `git status --porcelain` shows nothing new. If the
   test still passed, rewrite it and return to step 1.
5. Answer the lenses in [REVIEW.md](../../../REVIEW.md) and the area file it
   names for your paths. Fix a gap and return to step 1, or record it.
6. If users can see the change, do the visual review in
   [AGENTS.md](../../../AGENTS.md#build-and-verification), and add what it asks
   for to the record.
7. Write the record. Every criterion gets a row, with `pass`, `fail` or
   `not run`:

   ```markdown
   Head checked: <full commit>

   | Criterion | Evidence | Result |
   | --- | --- | --- |

   ## Lens gaps left open
   ## Not verified
   ```

## Stop and ask when

- The same check fails twice after you tried to fix the cause.
- The task does not say what the change must do.

## Does not

- Push, or open a pull request.
- Weaken, skip or delete a test or check to get a pass.
- Claim live or release acceptance. That has its own
  [evidence rules](../../../knowledge/workflows/acceptance-evidence.md).
