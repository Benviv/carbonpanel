---
type: Decision
title: Reviewed mod update client and scheduled policy
description: The Mods tab policy dialog gates read-only demos, preserves omitted settings, discards unsaved edits on close, and flags malformed enabled policies.
status: stable
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/components/server-mods.svelte
  - web/carbon-panel/src/lib/mod-update-ui.ts
  - internal/rpc/services/mod_update_policy.go
sources:
  - title: Parent concept
    resource: mod-update-apply.md
  - title: ADR 0053
    resource: ../../docs/adr/0053-reviewed-mod-update-application.md
---

# Choice

The policy editor mirrors `scheduler.DefaultModUpdatesPerRun` (10) for an
absent or zero `max_updates_per_run`, so the displayed and re-saved budget is
the one the scheduler applies. It likewise preserves an omitted
`skip_when_running`: the absent field loads as the scheduler's effective false,
an untouched save leaves the key out, and the editor only re-emits it after the
operator makes an explicit choice.

Malformed or non-object persisted JSON loads disabled with `malformed: true`
while preserving valid `cronExpr`/`timezone`, and appends
`"(policy unreadable; opt-in off)"` to `Enabled`, `Paused`, or `Disabled` status
labels. Empty legacy config remains a valid unset policy.

Closing the policy dialog without saving (Close button, header X, Escape, or
backdrop) resets draft fields, `policySkipRunningExplicit`, and validation
errors back to the last loaded/saved server state. Public demo `readOnly` mode
hides the policy trigger, omits the modal, and skips loading or saving tasks.

The Mods tab captures the selected server id and request generation across
loads, checks, staging, and policy saves; a response that lands after
navigation (`A -> B -> A` included) writes no status or selection and starts no
refresh for the newly selected server. A scheduled policy reads the
installed-mod inventory without creating the server data root, so a missing
directory reports an empty inventory instead of failing.
