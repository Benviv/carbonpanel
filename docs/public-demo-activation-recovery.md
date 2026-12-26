# Recover an interrupted public demo activation

A qualified rollout uploads a candidate Worker version while the last-good deployment continues serving. Before requesting a traffic switch, it retains the candidate archive, manifest, archive sidecar and `activation-intent.json` as one immutable Actions artifact. The run summary records the artifact ID, digest and activation marker. Every switch carries that marker on the Workers deployment. An acknowledged rollout also records the returned deployment ID.

## Recover the original inputs

Use the original approved rollout on the repository's maintained workflow. Verify the repository, workflow revision, first run attempt, environment approval, package and CD receipt IDs. Obtain its activation-intent artifact by immutable ID and verify its digest against the run metadata. Fetch the verified previous checkpoint named in the intent. A failed producing run can have a valid intent created before the failure. Artifact expiry or unverifiable provenance requires an operator hold.

Run recovery with the Worker rollout serialized, using its scoped credential and the trusted checkout. Supply the marker from the verified run. If an acknowledged promotion record survived, supply its path with `--acknowledged-record`.

```sh
python3 -m scripts.public_demo_worker_rollout --phase recover \
  --source-commit "$CANDIDATE_SHA" --retained-source "$PREVIOUS_SHA" \
  --intent "$INTENT_ARTIFACT/activation-intent.json" --expected-marker "$MARKER" \
  --retained "$PREVIOUS_CHECKPOINT" --scratch "$RECOVERY_RECORDS" \
  --checkpoint "$RECOVERED_CHECKPOINT"
```

Recovery reads the active transaction, its immediate predecessor, version metadata, both archived packages, and the public demo stamp, version stamp and index bytes. If the original deployment is still active and its bytes match, its existing checkpoint remains in force. If the owned switch is active and its bytes match, the command emits a distinct readback-derived recovery record and the verified candidate archive. Repeated observations preserve the same recovered bundle. A conflicting output or an intervening deployment holds. The original provider write can remain unacknowledged even when recovery proves its effect.

Recovery defaults to observations. During an explicitly authorized, serialized restore, `--restore-owned` permits one rollback only when the candidate transaction is the intended switch and its public content disagrees. The adapter rechecks transaction ownership immediately before rollback and verifies the previous archive's public bytes afterwards. An unrelated deployment, including a redeployment of the same version, must be reconciled separately.

A missing route, a completed service failure, malformed JSON or invalid identity fields in a 200 stamp, or a served digest that differs from the archive establishes a failed public check. Recovery records the failing route or stamp detail. A timeout, connection failure, incomplete response, or unavailable status or body leaves the result inconclusive. Proxy authentication, request timeout, early-request rejection, rate limiting, bad gateway, gateway timeout and Cloudflare origin connectivity errors also leave the result inconclusive. Recovery holds traffic in place in those cases, including when the operator supplied `--restore-owned`.

The resulting `recovery-record.json` is evidence for controlled recovery. Routine discovery at this revision accepts successful rollout receipts. Admitting a recovered bundle as a routine seed also requires verification of its original intent and trusted recovery producer.
