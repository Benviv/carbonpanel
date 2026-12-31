---
type: Decision
title: Protected public demo Worker rollout
description: Promote a specific successful Nightly demo package through a protected Worker rollout.
status: stable
owners: [oss-runtime]
code_refs: [.github/workflows/public-demo-checkpoint-recovery.yml, scripts/public_demo_checkpoint_recovery.py, .github/workflows/public-demo-worker-rollout.yml, .github/workflows/public-demo-serialized-activation.yml, scripts/public_demo_requalification.py, scripts/public_demo_worker_rollout.py, scripts/public_demo_activation_intent.py, scripts/public_demo_pending_checkpoint.py, scripts/test_public_demo_worker_rollout.py, scripts/test_public_demo_activation_intent.py]
sources:
  - title: Interrupted activation recovery
    resource: ../../docs/public-demo-activation-recovery.md
  - title: Public demo artifact and rollout
    resource: ../../docs/public-demo-artifact.md
  - title: Public demo Nightly artifact ADR
    resource: ../../docs/adr/0059-public-demo-nightly-artifact.md
---

# Decision

The rollout workflow is opt-in. Its read-only job binds the exact successful
CD-triggered main package attempt and browser gate to immutable artifacts.
The immutable channel receipt must belong to a successful main CD run and
match the current qualified Nightly source and digest. A separate
job uses explicit protected-environment approval and a scoped Workers token.
A rollout rerun cannot reuse an earlier approval. The job rechecks candidate,
rollback bytes and live Nightly before uploading, then checks Nightly again
before activating. Only qualified packages join the bounded Worker queue,
which covers requalification, environment review and activation. A newly served
checkpoint permits one preflight on the same CD receipt and archive before
approval. An out-of-order event must still match qualified Nightly after waiting.
Worker-only serialization and the adapter's deployment
ownership check keep unrelated releases outside the transaction.

Read-only discovery selects an immutable checkpoint from a successful,
approved rollout whose record matches the observed public source and version.
The operator seed is reserved for bootstrap or controlled recovery. Ambiguous
approved receipts require a pin from the vetted set. The protected job
re-resolves the selection and checks the Worker UUID, source and archive and
manifest hashes against the retained receipt before upload. An absent or
stale checkpoint holds the rollout.
A manual, protected main recovery run may retain an explicitly approved seed
from the original acknowledgement, exact GitHub artifacts and matching live
Worker and public reads. It changes no traffic or rollout configuration.
A later operator pin is separate from recovery and routine discovery.
Initial CD packaging can briefly wait for a single approved activation already
in progress when its retained intent identifies the exact public stamp. It
rechecks the same Nightly publication and accepts only that producer's verified
checkpoint within the original packaging run.

Before traffic activation, the workflow retains the candidate bytes and intent
as an immutable artifact, reads them back, and rechecks the previous transaction.
The new deployment carries the intent digest. Recovery binds the direct successor,
public stamp and index bytes to the archived package and preserves readback provenance.
Explicit recovery can restore a still-owned unhealthy deployment after a completed
HTTP or stamp mismatch. An inconclusive public read, including a rate-limited
probe or a gateway that cannot reach the origin, holds traffic in place.
