<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

# Contributing to Carbon Panel

Start with the [contributing page](https://carbonpanel.dev/docs/contributing/)
for prerequisites, repository layout, the development loop and what a change
needs. [AGENTS.md](AGENTS.md) holds the project rules, for people and agents.
This file covers the checks to run and how a pull request is reviewed and merged.
Three skills give the same work as steps, written for agents but readable by
anyone: [verify-change](.agents/skills/verify-change/SKILL.md),
[open-pr](.agents/skills/open-pr/SKILL.md) and
[respond-to-review](.agents/skills/respond-to-review/SKILL.md).

## Finding work

The tracker is being opened. Until then, open a draft pull request that states
the intended change. You can already report bugs in a
[GitHub issue](https://github.com/carbon-mine/carbonpanel/issues). Keep tokens,
private addresses and world data out of them.

## Checks to run

Fetch `main` from `carbon-mine/carbonpanel`. In a fork clone, that is a separate
remote: add it if you have not, or `make verify` compares with your fork's
`main`. Then run one of these from the repository root, in Bash (Git Bash on
Windows):

```sh
make verify-fast  # formatting, static checks and lint
make verify       # the same, then the Go and console tests
```

If your pull request targets another branch, fetch that and set `VERIFY_BASE` to
it, as in `VERIFY_BASE=<remote>/<branch> make verify`.
[Checking a change locally](docs/development.md#checking-a-change-locally) says
what the command needs, how to run it without Make and what it leaves out.

After `make verify-fast`, also run the tests for every area you changed. After
either, run what the last column lists for those areas. Use the middle column to
run one check again by itself.

| Area | In `make verify` | Also run |
| --- | --- | --- |
| Go | `go vet ./...`<br>`golangci-lint run --new-from-merge-base=origin/main ./...`<br>`go test ./...` | |
| Console, in `web/carbon-panel` | `bun install --frozen-lockfile`<br>`bun run check`<br>`bun run lint`<br>`bun run test` | `bun run build` |
| Protobuf | `buf lint`, or `make proto-lint` to run it in Docker | `buf breaking --against '.git#branch=origin/main'` |
| `knowledge/` | `go run ./cmd/knowledge-lint -root .` | |
| Documentation and skills | `go test ./internal/docscheck` | |
| Website and docs site | | See [Documentation](https://carbonpanel.dev/docs/contributing/#documentation) on the contributing page |

If this list and [ci.yml](.github/workflows/ci.yml) differ, follow `ci.yml`. The
exception is the Go format step, which CI does not have: run `gofmt -w` on the
files it names.

When you run `golangci-lint` or Buf directly, use the versions pinned in
`ci.yml`, and in a fork clone replace `origin` with your remote for
`carbon-mine/carbonpanel`. `golangci-lint` reports only findings on lines you
changed; if your pull request targets another branch, give it that branch
instead. `buf breaking` always compares with `main`.

CI also runs Windows, race detector, browser, vulnerability and MCP jobs, among
others. The **Merge Queue Gate** check passes when every CI job that applies to
the change passes. Some paths start other workflows that are not part of that
check.

## Pull requests

- Fill in every heading of the template. Say what you did not verify.
- Give each pull request one purpose, and aim for under about 400 changed lines.
  This is guidance; no check enforces a size.
- Split a change that would add 1,000 lines or more if you can. Up to
  21 December 2026, pull requests of that size that drew bot findings had a
  median of 9, and smaller ones 1 or 2.

## Reviewing your own change

A bot may not review your pull request, so do this before you ask for a merge:

1. Answer the review questions in [REVIEW.md](REVIEW.md), and in the area file it
   names for your paths, against your diff.
2. Have the diff read by a reviewer who has not seen your description, so that it
   does not steer them. Give them the diff and the review questions. If you work
   with an agent, use a new subagent and give it only those two.
3. Check each finding against the code, and fix the ones that hold. If you change
   the diff after that, have the new part read too.

If nobody has read the diff, or a later part of it, say so under
**Not verified**.

## Bot review

A bot review is welcome, but it is not a condition of merging.

As of 22 December 2026, CodeRabbit does not review pull requests here
automatically, because the repository has fewer than 10 stars. Comment
`@coderabbitai review` to ask for a review.

Reviews are limited. On
[#1038](https://github.com/carbon-mine/carbonpanel/pull/1038) and
[#1039](https://github.com/carbon-mine/carbonpanel/pull/1039), CodeRabbit
reported an allowance of one included review per hour. Ask when the pull request
is ready, not after every push. If it replies that the limit is reached, do not
wait for it: carry on without a bot review.

## Answering review findings

Check each finding against the code. Then reply in its thread with one outcome,
and resolve the thread:

- **Fixed**, with the commit.
- **Declined**, with the reason.
- **Deferred**, with what is left to do.

If a finding appears only in the review summary, it has no thread, so answer it
in a comment. This is a convention; no check enforces it.

## Saying it is ready

When your pull request is ready, comment on it. Tag the maintainer, name the head
commit, and say whether anyone has reviewed it on GitHub yet. It is ready when:

- it is not a draft and has no conflict with its target branch;
- every check that ran has passed, and **Merge Queue Gate** is one of them;
- every review thread and review comment has an answer.

Comment once for each head commit.

### After a later commit

A ready comment covers the head commit it names and no other. After any later
commit, whoever made it, the comment only records what was ready then. This
includes a maintainer updating your branch: the merge can resolve a conflict or
change what your pull request does, and passing checks do not show that anyone
has read the result. Neither a person nor a tool should take an earlier comment
as covering the new head.

Before you comment for the new head:

1. Compare your pull request's diff now with the last one that was reviewed, in
   Bash. Fetch both branches first. `reviewed` is the last head whose diff was
   reviewed, even if there have been several commits since. `target` is the
   target branch on the remote for `carbon-mine/carbonpanel`:

   ```sh
   target='upstream/main'
   reviewed='<reviewed head>'
   new='<new head>'
   dir=$(mktemp -d) &&
     git rev-parse --verify "$target^{commit}" &&
     git rev-parse --verify "$reviewed^{commit}" &&
     git rev-parse --verify "$new^{commit}" &&
     git diff --binary --no-ext-diff --no-textconv --no-relative --no-color \
       "$target...$reviewed" >"$dir/reviewed" &&
     git diff --binary --no-ext-diff --no-textconv --no-relative --no-color \
       "$target...$new" >"$dir/new" &&
     test -s "$dir/reviewed" &&
     diff -I '^index ' -I '^@@ ' "$dir/reviewed" "$dir/new" &&
     echo unchanged
   ```

   The diff is unchanged only if the last line is `unchanged` and the exit status
   is 0. If `diff` finds a difference, it prints it and the status is 1. Any other
   ending means that nothing was compared: fix the cause and run it again. If it
   prints only the three commits, with status 1, the reviewed diff is empty, so
   check `target`.
2. Whatever the result, read what changed in the files you touch, with
   `git diff <reviewed head> <new head> -- <files>`. The comparison ignores line
   numbers, so only this shows an edit that a merge moved to another place. Run it
   from the repository root, with the file names that
   `git diff --name-only <target>...<new head>` prints, because a wrong path
   prints nothing.
3. If your diff changed, an edit moved, or something new in those files affects
   your change, have that part read as in
   [Reviewing your own change](#reviewing-your-own-change). If not, the earlier
   review still covers it.
4. Update **Head checked** and its evidence for the new head, and wait for the
   checks on it.

## Merging

A maintainer adds a pull request for `main` to the merge queue. The queue tests
it combined with the latest `main` and any changes ahead of it, so you do not
need to update your branch for routine changes to `main`. The queue does not
repeat the Windows, race detector and browser jobs.

If the queue run fails, open the **Merge Queue Gate** log to see which job
failed, then push a fix. Once checks pass, a maintainer adds it to the queue
again. See [Merging to main](docs/development.md#merging-to-main) for details.
