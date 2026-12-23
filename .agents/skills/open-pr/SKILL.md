---
name: open-pr
description: Use to write, open or update a pull request title and description, and to tell the maintainer it is ready. Fills the template from recorded evidence for the exact commit, and says what was not verified.
---

# Open a pull request

Output: a description under every heading of the
[template](../../../.github/pull_request_template.md), whose `Head checked` is
the pull request's head commit. Once it is ready, one comment that tells the
maintainer so.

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
4. Unless the task asks only for the text, have the diff read by a reviewer that
   has not seen the description or your reasoning. Start a new subagent and give
   it only the diff and the lenses: [REVIEW.md](../../../REVIEW.md) and the area
   file it names for your paths.
   - Check each finding against the code. Fix the ones that hold, commit, and
     return to step 1.
   - Note in `review/verification.md` which commit was read. Next time, give the
     reviewer only the parts that step 8 finds need a new review, whoever changed
     them. If there are none, skip this step.
   - Two passes on one round of changes are enough. Put a finding you leave open
     under Review focus, and whatever no reviewer has read under Not verified.
5. Fill in the template:
   - Copy the verification rows as they are. A `fail` or `not run` stays one.
   - Compare the task with the diff. Anything the task asked for that the diff
     does not do goes in the description as not done.
   - Put open lens gaps under Review focus, and everything not run, or shown
     only with a fixture, under Not verified.
   - For each sentence about behaviour, find the line in the diff or the row in
     the table that shows it. Narrow or remove the sentence if there is none.
6. Remove credentials, private addresses, workstation paths and steps that would
   exploit an unfixed defect. The page is public.
7. Publish only what your task asks for:
   - To open it: push the branch, then use `gh pr create` with `--base`,
     `--title` and `--body-file`, and `--draft` if any criterion is `fail`.
   - To update it: push any new commits, then use `gh pr edit <number>` with
     `--title` or `--body-file`, even if the head has not moved.
   - If the task asks only for the text, hand over the title and description.
8. After every later push, by anyone, start again at step 1. A maintainer's
   update of the branch counts: it can resolve a conflict or change what the pull
   request does. Compare the diff with the last one reviewed, and read what
   changed in the same files, as
   [CONTRIBUTING.md](../../../CONTRIBUTING.md#after-a-later-commit) shows. Do
   step 4 for any part that it says needs a new review. If the pull request is a
   draft only because of a `fail`, mark it ready once none is left.
9. If your task includes asking for the merge, tell the maintainer when the pull
   request is ready, as
   [CONTRIBUTING.md](../../../CONTRIBUTING.md#saying-it-is-ready) describes:

   ```sh
   gh pr checks <number> --json name,bucket --jq '.[]
     | select(.name == "Merge Queue Gate" or (.bucket | IN("pass", "skipping") | not))
     | "\(.bucket) \(.name)"'
   gh pr view <number> --json isDraft,mergeable,headRefOid,commits,reviews,comments
   ```

   If you have already commented for this head, do not post again, but report a
   failed check or a conflict. A comment for an earlier head does not cover this
   one, whoever made the commits since: finish step 8 first. Then check that:
   - The first command prints only `pass Merge Queue Gate`. Any other line is a
     check that failed, was cancelled or is still running. No line for the gate
     means that it has not reported for this head, for example because CI is
     still running or a conflict blocks it.
   - It is not a draft, `mergeable` is `MERGEABLE`, and `headRefOid` is
     `Head checked`. If `mergeable` stays `UNKNOWN`, look at the page: it may
     already be in the merge queue, and then there is nothing to post.
   - The thread query in [respond-to-review](../respond-to-review/SKILL.md)
     prints nothing, and every finding in a review body or comment has an answer.

   If all of these hold, post one comment, ending with whichever is true:

   ```sh
   gh pr comment <number> --body "@<maintainer> ready at <headRefOid>. Checks pass. <Every review comment is answered. | Nobody has reviewed it on GitHub yet.>"
   ```

   If one does not, post nothing and report which. For a failed check, say
   whether it also fails without your change.

## Stop and ask when

- The diff has more than one purpose, or you cannot say why it is needed.
- A criterion is `fail` and the task does not say to publish it anyway.
- You would have to guess the maintainer's account name.

## Does not

- Merge, or add to the merge queue.
- Report a check it has no record of, or call a merged or built change live.
- Ask for a bot review on every push, or wait for one when the limit is reached.
  Reviews are [limited](../../../CONTRIBUTING.md#bot-review).
