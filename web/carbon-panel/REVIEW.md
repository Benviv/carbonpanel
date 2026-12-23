# Review lenses: console

Use these with the [lenses for every change](../../REVIEW.md), which also
explain how to answer them and what the numbers mean.

### While a request is pending

What if the user types, clicks again, cancels, or starts another request before
this one settles? For each flag, controller and dialog the request touches, ask
who clears it, and what happens if a newer request owns it by then. An edit made
during a save must survive, stay unsaved and not be reported as saved.

15 findings, for example #729, #847, #1034.

### After each `await`

If the server, world or player changed while waiting, what does the late result
overwrite? Then the reverse: does the guard that drops a late result also skip a
follow-up request that still has to be sent? And does an open form or
confirmation still act on the item it was opened for?

11 findings, for example #687, #711, #720.

### Failed and half-finished requests

For each request that fails or partly succeeds, what does the screen claim, and
what does a retry do? Keep data that was already known, tell "could not load"
apart from "none", and show a committed change even when the reload after it
fails.

12 findings, for example #711, #719, #720.

### Rules that live in Go

Which Go handler defines each rule this screen assumes, and did you read it?
Check defaults, omitted fields, partial success, permission scope, and lists that
the console copies.

12 findings, for example #687, #704, #978.

### What runs again

What reruns this effect, timer or cache, and what state does it fail to reset?
List what must trigger it and what must not. Include a parent passing a new
object with the same identity, and modes being switched off and on.

12 findings, for example #715, #720, #729.

### Keyboard focus

After the action completes, the dialog closes or the list reloads, where is
keyboard focus? It must be on an element that still exists, and not taken from
where the user has since moved it. Check overlapping dialogs, and page shortcuts
while a dialog is open.

9 findings, for example #719, #720, #1034.
