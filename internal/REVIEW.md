# Review lenses: Go backend

Use these with the [lenses for every change](../REVIEW.md), which also explain
how to answer them and what the numbers mean. They apply to Go code in `cmd/`
and `pkg/` too, but a review tool that scopes this file by directory uses it only
for `internal/`.

### Check, then write

Between each check and the write it permits, what else can write this state, and
is the write conditional on what was checked? List every writer of the row, file
or container. Each one needs the same lock or transaction, or a predicate that
names the revision or identity that was read. A save writes only the fields the
request changed.

31 findings, for example #687, #707, #1031.

### After the first side effect

If the next step fails or the context is cancelled, what is left behind, what is
recorded, and does the same request, sent again, finish the job? Ask it at each
step after the first write. Audit and outcome writes must survive the caller
going away.

19 findings, for example #720, #846, #1031.

### What kind of failure

For each call that can fail, is the failure transient, definitive or unknown?
Check that a read error is not treated as "empty" or "absent", that a temporary
failure does not disable or discard anything, and that a timeout is not taken as
proof that nothing happened. A retry must not repeat work that partly succeeded.

17 findings, for example #687, #694, #1031.

### Variants

Which variants does this code meet, and is each handled: local, shared-storage
and transport-only nodes ([node resolution](../knowledge/architecture/node-resolution.md));
each deployment mode; each mod loader; every status value; special values such as
"latest"; running and stopped servers?

12 findings, for example #719, #729, #916.

### What the caller is told

Which status code does the caller get for each refusal, invalid input, duplicate
and contention? An expected refusal must not reach the caller as `Internal`.

8 findings, for example #687, #694.

### Data that already exists

What happens to the rows, files, labels and recovery records already on disk,
across upgrade, restart and interruption? Include values that an older version
wrote and work that was half finished when the process stopped.

6 findings, for example #7, #687.

### Limits and lifetimes

What bounds the time and memory of each external call, parse and buffer, and
does a timeout stop the work or only stop waiting for it? What removes each entry
added to a long-lived map? Is everything started before it is needed, and stopped
after its last user?

10 findings, for example #687, #707, #712.
