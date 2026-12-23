# Review lenses

A lens is a question about a diff that has a checkable answer. These come from
review findings that recurred in this repository. Answer them against your own
diff before opening a pull request, and use the same list when reviewing.

| The diff touches | Read |
| --- | --- |
| Anything | This file |
| Go code in `internal/`, `cmd/` or `pkg/` | [internal/REVIEW.md](internal/REVIEW.md) |
| The console, `web/carbon-panel/` | [web/carbon-panel/REVIEW.md](web/carbon-panel/REVIEW.md) |

There are no lenses yet for workflow and release changes.

## How to use them

1. Go through the diff once per lens, not once for all of them.
2. Answer with a file and line, or "does not apply" and the reason. "Looks fine"
   is not an answer.
3. When the answer is a gap, fix it, and add a test if the gap is in code. If you
   leave it, say so in the pull request.
4. When a second finding lands on the same mechanism, stop patching. Write down
   the rule the code must keep, then check every path against it.

The numbers are how many inline review-bot findings match each lens, out of 545
examined up to 21 December 2026. They show where to look first, not how serious a
finding is, and #687 and #729 hold 200 of the 545. Together the lenses match 334
of them, so a clean pass is not a complete review. They do not replace the checks
in [AGENTS.md](AGENTS.md).

## Every change

### Siblings

Which other callers, entry points, writers and copies need the same guard,
rename or rule? Search for the old name, the other spellings and aliases of a
value, the create path beside the update path, and the early returns that skip
the new step.

23 findings, for example #7, #707, #729.

### Accepted input

Which values does this code accept that the code after it cannot use, or reads
as something else? Try a blank or missing value, zero, a number outside the
range of the wire type, an unknown enum or stored value, the wrong shape, and a
value that a later step refuses. Refuse it where it enters, and do not let a
value the code cannot read fall back to a permissive default.

22 findings, for example #720, #846, #848.

## Tests and check scripts

### Would it fail?

Would each new test or check fail if the behaviour were removed? Remove it and
run the test. Then confirm that the test reaches the branch in its name, that it
waits on an event and not on a sleep, and that no assertion is already true
before the change.

40 findings, for example #687, #701, #705.

### Is it run?

Is every case the pull request claims to cover executed, in the mode, theme,
width, role and fixture it names? Point to the line that runs each one.

10 findings, for example #706, #938, #949.

### Does the fake refuse what the server refuses?

Does each fake check the request it receives, keep the change it accepts, and
apply the real server's refusals? A fake that ignores its input cannot show that
the input was right.

6 findings, already counted in the 40, for example #687, #847, #910.

## Documentation and decision records

### Absolute claims

For every "always", "never", "only", "every" and "guarantees": which line
enforces it, and which path bypasses it? Look at early returns, ignored write
errors and other callers. Narrow the sentence or fix the code.

17 findings, for example #687, #729, #917.

### Agreement

Does the named function or field do what the sentence says at this commit? After
changing a rule, search the same file and the record it cites for every other
statement of it.

18 findings, for example #729, #872, #909.

### Procedures

Does every documented step work as written, from a clean install, in the stated
directory, with non-default storage paths? When one guide is fixed, fix the
guides that repeat the same step.

15 findings, for example #705, #729, #988.

### Exceptions

Which exception or precondition is missing from each rule? Consider empty
values, older rows, scoped permissions, automatic callers and dependencies that
are not configured.

8 findings, for example #707, #711, #769.

### Citations

Does each citation support the claim it is attached to, and does each "covered"
or "done" follow from its evidence? Open the cited line, test or run, and ask
whether it would look different if the claim were false.

7 findings, for example #706, #919, #942.
