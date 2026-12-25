# One-time bootstrap from the legacy demo Worker

Status: proposed, offline design and test slice only. Not an authorization to
change the hosted demo.

Owner: oss-runtime. Review: a second reviewer must approve this plan and the
authorization record before the orchestrator runs any hosted step.

## Problem

The public demo's active Workers deployment is the pre-annotation
`review-fix-3` rollout. It has no `carbonpanel-public-demo/v1` metadata, no v2
archive and no manifest digest. `scripts/cloudflare_workers_promotion.py`
correctly refuses it as a rollback identity and refuses ordinary promotion from
it, because promoting would pin a digest-unverified page as "last good". That
guard is the steady state and this plan does not change it.

The demo still needs one explicitly authorized transition to get its first
digest-bound deployment. The transition must not weaken the guard, invent a
legacy archive, or treat the mutable public page as a rollback target.

The recorded handoff identifies legacy version
`bdbe23bc-a374-421f-b613-9b9acbffe4b7` at source revision
`56f7db26721eecaafe928ed4fa0ef4b5a7392826`, package `review-fix-3`, deployment
created `2026-12-04T10:17:35.550Z`. That transcription is useful for planning
and a disposable rehearsal, but it is not hosted proof: the orchestrator must
take a fresh read-only capture before any transition and label a reused record
`recorded-handoff`, which cannot support a hosted apply.

## Decision

Add a separate offline seam, `scripts/cloudflare_workers_legacy_bootstrap.py`,
plus tests and this plan. Ordinary promotion stays untouched and keeps
refusing the legacy deployment (proved by a cross-test in the new suite).

The seam has two halves:

1. `plan` binds a read-only legacy deployment capture to independently read
   public identity bytes, pins the candidate's byte proofs and validates an
   explicit one-time authorization. It writes nothing except its output file.
2. `rehearse` runs the plan and a verified restore against an in-memory
   provider target whose public bytes follow the deployed version. It consumes
   the authorization nonce in a per-script ledger and writes a receipt.

A provider port (`DisposableWorkersTarget`) and `apply_bootstrap` are exposed
for the orchestrator, but no network transport, credential read or hosted
command ships in this slice. The orchestrator wires the real provider only
after this plan is reviewed.

## Capture contract

The capture is `carbon-panel-public-demo-cf-legacy-capture/v1`:

- `provenance.mode` must be `read-only` and `provenance.mutations` must be `0`.
  The source and observation time are recorded.
- `version_id`, `deployment_id`, `source_commit` (full 40-hex), `package`,
  `profile`, `deployment_created_at` and an explicit `traffic_percentage` of
  `100` describe the deployment.
- `served_body` is the exact bytes the public identity served, and
  `served_sha256` must hash those bytes. A capture that cannot prove its own
  bytes is refused.
- `bytes_provenance` is `live-read-only`, `recorded-handoff` or
  `synthetic-fixture`. Only `live-read-only` can support a hosted transition.

Binding requires the public body to hash to the same digest, parse as JSON,
name the `public-demo` profile and the captured `sourceRevision`, and carry a
version stamp. A digest, profile or revision disagreement refuses the binding:
a mutable page is not a restore target.

## Candidate proofs

The candidate record preserves `source_commit`, Workers `version_id`,
`archive_sha256`, `manifest_sha256`, `served_sha256` and two evidence
locations (`verification`, `served_capture`). The candidate commit and version
must differ from the capture, and its served bytes must differ from the legacy
bytes or the transition would be unobservable. Every digest is re-checked
against the staged version and the public identity before and after activation.

## Authorization contract

`carbon-panel-public-demo-cf-legacy-bootstrap-authorization/v1` requires:

- `mode: explicit-one-time`, a human `approved_by` (automation, bot, CI and
  system identities are refused), a Jira `ticket`, a reviewable `reason` and a
  16-64 hex `nonce`;
- `issued_at`/`expires_at`, with the current time inside the window;
- a scope naming exactly one target (`disposable` or `hosted`), script, legacy
  `version_id` and candidate `source_commit`.

The nonce is recorded in a per-script ledger before the write. A reused nonce
is refused, and a failed attempt burns the authorization rather than retrying.
A rehearsal authorization cannot drive a hosted write, and a hosted
authorization is refused for rehearsal.

## Restore and rehearsal

The restore strategy is `restore-captured-legacy`: re-point traffic at the
captured version id and prove the served digest, never rebuild historical
bytes. The disposable target keeps immutable bytes per version, so the
rehearsal proves that

- the transition serves the candidate bytes;
- the restore serves exactly the captured legacy bytes;
- the restored digest differs from the candidate digest;
- a failed public switch restores the captured version and raises with both
  outcomes.

This reuses the invariants of the prior mock rehearsal
(`review/demo-legacy-rollback-rehearsal-1210`) — version-backed public bytes,
an edge/version stamp, byte-identical restore, fail-closed identity rejection —
but it is a new slice with a provider-target port and an authorization ledger,
not a re-run of `mock-worker.mjs`.

## Risks and mitigations

| Risk | Mitigation |
| --- | --- |
| Cloudflare no longer retains the legacy version | Re-read the version and deployment immediately before the write; abort if absent or not at 100% |
| Recorded identity is stale or transcribed | Require a fresh read-only capture whose revision, version and byte digest match the plan |
| Restored legacy has no v2 last-good | Retain the bootstrapped candidate's real archive, manifest and receipt; ordinary promotion stays unavailable until retention and verify-promotion succeed |
| Edge or origin serves stale bytes | Read deployment and public identity back; fail closed and restore instead of retrying the mutation |
| Blanket or reused approval | Nonce, expiry, ticket, human approver and scope, recorded before the write |
| Two operators or a concurrent deploy | Serialize per script, one ledger per script, re-read the active deployment just before writing |
| Someone rebuilds legacy bytes | Restore only by version id plus byte proof |

## Refusal criteria

The seam refuses when: the capture is not read-only or reports a mutation; the
capture digest does not hash its body; public bytes, profile or revision
disagree with the capture; the deprecated deployment is not at an explicit
100%; the candidate commit/version is missing or equals the legacy identity;
the candidate lacks archive, manifest or served-byte proofs or evidence; the
candidate bytes equal the legacy bytes; the authorization is absent,
automatic, expired, not yet valid, reused or scoped elsewhere; the ledger is
missing or for another script; staged or active metadata and bytes disagree
with the proofs; the public identity does not switch; or the restored
deployment and bytes do not match the bound capture.

## Mockable prerequisites for the orchestrator

1. Take a new read-only capture of the legacy deployment (version id,
   deployment, 100% split, served body) in the same operation as the
   transition. Do not reuse the recorded handoff transcription as hosted proof.
2. Build the candidate proofs from the retained nightly verification and
   served capture; retain the real v2 archive and manifest with its receipt.
3. Obtain a human one-time authorization scoped to this script, legacy version,
   candidate commit and target. Put the nonce ledger outside the working tree
   and serialize transitions per script.
4. Run `plan --target hosted`, have the second reviewer check the capture
   binding, candidate proofs, risks and refusal criteria, then have the
   orchestrator supply a real provider implementing the injected port.
5. After a successful transition, prove the public identity serves the
   candidate, retain the v2 last-good archive/manifest, then verify ordinary
   promotion works. If any step fails, restore the captured legacy version and
   stop; do not retry the mutation with the same authorization.

## Offline verification

```
python3 -m unittest scripts.test_cloudflare_workers_legacy_bootstrap -v
python3 -m unittest scripts.test_cloudflare_workers_promotion -v
```

The new suite covers capture/binding refusals, candidate proof refusals,
authorization scope and expiry, nonce replay, moved deployments, metadata and
byte mismatches, byte-identical restore, restore after a stale public switch,
hosted-scope gating, and the unchanged ordinary-promotion legacy refusal.

## Non-goals

No credentials, API calls, live deployment, GitHub/Jira action, hosted
workflow, archive fabrication, automatic promotion bypass or fallback that
accepts missing proof. A missing v2 last-good remains a refusal, not a reason
to treat legacy bytes as retention.
