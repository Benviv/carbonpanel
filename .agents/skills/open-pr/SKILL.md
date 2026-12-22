---
name: open-pr
description: Use to write, open or update a pull request title and description. Fills the template from recorded evidence for the exact commit, and says what was not verified.
---

# Open a pull request

Output: a description under every heading of the
[template](../../../.github/pull_request_template.md), whose `Head checked` is
the pull request's head commit.

## Steps

1. If the pull request already exists, fetch its branch and compare its head
   with `git rev-parse HEAD`:

   ```sh
   gh pr view <number> --json headRefOid,body
   ```

   If your branch is behind, fast-forward it. If it is ahead, those commits must
   be pushed before the description covers them. If the two have diverged, stop
   and ask.
2. Check that no part of the change is uncommitted, and that `Head checked` in
   `review/verification.md` is `git rev-parse HEAD`. If not, use the
   [verify-change](../verify-change/SKILL.md) skill first. Leave unrelated files
   alone.
3. Read the whole diff against the target branch, not your memory of it. Check
   it against the size and purpose guidance in
   [CONTRIBUTING.md](../../../CONTRIBUTING.md#pull-requests), and look for files
   that do not belong.
4. Fill in the template:
   - Copy the verification rows as they are. A `fail` or `not run` stays one.
   - Compare the task with the diff. Anything the task asked for that the diff
     does not do goes in the description as not done.
   - Put open lens gaps under Review focus, and everything not run, or shown
     only with a fixture, under Not verified.
   - For each sentence about behaviour, find the line in the diff or the row in
     the table that shows it. Narrow or remove the sentence if there is none.
5. Remove credentials, private addresses, workstation paths and steps that would
   exploit an unfixed defect. The page is public.
6. Publish only what your task asks for:
   - To open it: push the branch, then use `gh pr create` with `--base`,
     `--title` and `--body-file`, and `--draft` if any criterion is `fail`.
   - To update it: use `gh pr edit <number>` with `--title` or `--body-file`,
     even if the head has not moved.
   - If the task asks only for the text, hand over the title and description.
7. After every later push, by anyone, start again at step 1. If it is a draft
   only because of a `fail`, mark it ready once none is left.

## Stop and ask when

- The diff has more than one purpose, or you cannot say why it is needed.
- A criterion is `fail` and the task does not say to publish it anyway.

## Does not

- Merge, or add to the merge queue.
- Report a check it has no record of, or call a merged or built change live.
- Ask for a bot review on every push. Reviews are
  [limited](../../../CONTRIBUTING.md#bot-review).
