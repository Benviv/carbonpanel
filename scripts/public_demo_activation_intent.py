# SPDX-License-Identifier: MPL-2.0
"""Bind traffic changes and post-crash recovery to a retained activation intent."""

from pathlib import Path
import os
import shutil
import tempfile
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_artifact as artifact

SCHEMA = "carbon-panel-public-demo-activation-intent/v1"
RECOVERY_SCHEMA = "carbon-panel-public-demo-recovered-deployment/v1"
PROBES = ("demo.json", "version.json", "index.html")
IDENTITY = ("source_commit", "version_id", "archive_sha256", "manifest_sha256")
APPROVAL_IDS = ("repository_id", "rollout_run_id", "packaging_run_id", "package_artifact_id",
                "preflight_artifact_id", "approval_environment_id", "cd_artifact_id", "cd_run_id")
require = artifact.require


def validate_inputs(approval, decision, current):
    require(all(isinstance(approval.get(key), str) and artifact.ARTIFACT_ID.fullmatch(approval[key])
                for key in APPROVAL_IDS), "activation intent is missing immutable approval inputs")
    require(approval.get("run_attempt") == "1" and isinstance(approval.get("workflow_sha"), str)
            and artifact.SHA.fullmatch(approval["workflow_sha"]), "invalid approved workflow revision or attempt")
    require(isinstance(current.get("deployment_id"), str) and current["deployment_id"],
            "previous deployment transaction ID is required")
    require(current["source_commit"] == decision["previous_commit"]
            and current["archive_sha256"] == decision["previous_archive_sha256"]
            and current["manifest_sha256"] == decision["previous_manifest_sha256"],
            "previous transaction does not match qualified checkpoint")


def activation_intent(approval, selection, decision, current, previous_label, version_id, label):
    validate_inputs(approval, decision, current)
    require(version_id and version_id != current["version_id"], "invalid candidate version")
    return {
        "schema": SCHEMA, "approval": approval, "checkpoint": selection,
        "nightly_receipt": decision["nightly_receipt"],
        "previous": {**{key: current[key] for key in IDENTITY},
                     "deployment_id": current["deployment_id"], "version": previous_label},
        "candidate": {**{key: decision[key] for key in ("source_commit", "archive_sha256", "manifest_sha256")},
                      "version_id": version_id, "version": label},
    }


def marker(intent):
    require(intent.get("schema") == SCHEMA, "invalid activation intent")
    return "carbonpanel-demo-intent/v1 " + artifact.sha256_bytes(artifact.canonical_json(intent).encode())


def bundle(root, expected):
    source = expected["source_commit"]
    require(isinstance(source, str) and artifact.SHA.fullmatch(source), "invalid recovery bundle source")
    archive = root / f"public-demo-{source}.zip"
    manifest = root / artifact.MANIFEST_NAME
    sidecar = root / artifact.ARCHIVE_RECEIPT_NAME
    last_good, verified = artifact.verify_retained_rollback(manifest, archive, sidecar)
    require(last_good["source_commit"] == source and verified["sha256"] == expected["archive_sha256"]
            and verified["manifest_sha256"] == expected["manifest_sha256"]
            and verified["demo_version"] == expected["version"], "bundle differs from retained intent")
    return archive, manifest, sidecar


def verify_public(provider, expected, archive):
    public = promotion._identity(provider.public_identity(), "reconciliation")
    promotion.require_public(public == {"source_commit": expected["source_commit"], "version": expected["version"]},
                             "public stamps differ from the retained archive")
    with zipfile.ZipFile(archive) as files:
        for name in PROBES:
            expected_digest = artifact.sha256_bytes(files.read(name))
            observed = provider.public_file_digest("/" + name)
            if not isinstance(observed, str) or not artifact.DIGEST.fullmatch(observed):
                raise promotion.PublicObservationUnavailable(f"public /{name} digest is unavailable")
            promotion.require_public(observed == expected_digest,
                                     f"public /{name} bytes differ from the retained archive")


def matches_public(provider, expected, archive):
    """Return False for a confirmed mismatch. An inconclusive public read raises."""
    try:
        verify_public(provider, expected, archive)
    except promotion.PublicResponseMismatch:
        return False
    return True


def matches_identity(active, expected):
    return all(active.get(key) == expected[key] for key in IDENTITY)


def recover(intent, expected_marker, candidate_root, retained_root, provider, *,
            acknowledged=None, restore_owned=False):
    """Reconcile against an independently trusted, immutable intent under the rollout lock."""
    require(marker(intent) == expected_marker, "durable activation intent digest mismatch")
    candidate, previous = intent["candidate"], intent["previous"]
    archive, _, _ = bundle(candidate_root, candidate)
    prior_archive, _, _ = bundle(retained_root, previous)
    active = provider.active_deployment()
    deployment = active.get("deployment_id")
    if deployment == previous["deployment_id"] and matches_identity(active, previous):
        try:
            verify_public(provider, previous, prior_archive)
        except (promotion.PublicObservationUnavailable, promotion.PublicResponseMismatch) as error:
            return {"action": "hold", "reason": str(error)}
        if active == provider.active_deployment():
            return {"action": "previous", "deployment_id": deployment}
        return {"action": "hold", "reason": "previous deployment changed during observation"}
    if not (deployment and active.get("message") == expected_marker and matches_identity(active, candidate)):
        return {"action": "hold", "reason": "active transaction differs from the intended switch"}
    if acknowledged is not None and acknowledged != deployment:
        return {"action": "hold", "reason": "the acknowledged transaction has been replaced"}
    lineage = [deployment, previous["deployment_id"]]
    if provider.recent_deployment_ids() != lineage:
        return {"action": "hold", "reason": "the active transaction is not the direct successor"}
    try:
        verify_public(provider, candidate, archive)
    except promotion.PublicObservationUnavailable as error:
        return {"action": "hold", "reason": str(error)}
    except promotion.PublicResponseMismatch as error:
        if restore_owned:
            if active != provider.active_deployment() or provider.recent_deployment_ids() != lineage:
                return {"action": "hold", "reason": "deployment changed during the failed public probe"}
            pinned = {**previous, "metadata": "message"}
            promotion.restore(provider, pinned, candidate["version_id"], deployment)
            restored = provider.active_deployment()
            require(matches_identity(restored, previous) and matches_public(provider, previous, prior_archive)
                    and restored == provider.active_deployment(), "restored public bytes disagree with rollback archive")
            return {"action": "restored", "deployment_id": restored["deployment_id"],
                    "from_deployment_id": deployment, "intent": expected_marker}
        return {"action": "hold", "reason": str(error)}
    if active != provider.active_deployment() or provider.recent_deployment_ids() != lineage:
        return {"action": "hold", "reason": "deployment changed during recovery"}
    return {"schema": RECOVERY_SCHEMA, "action": "recover", "proof": "provider-and-public-readback",
            "source_commit": candidate["source_commit"], "candidate": candidate,
            "deployment_id": deployment, "previous_deployment_id": previous["deployment_id"],
            "intent": expected_marker, "approval": intent["approval"]}


def retain_recovered(root, candidate_root, record, intent):
    """Publish a complete recovery bundle exactly once, tolerating concurrent identical observations."""
    require(record.get("schema") == RECOVERY_SCHEMA and record.get("action") == "recover",
            "a verified recovery record is required")
    require(marker(intent) == record["intent"], "recovered checkpoint intent digest mismatch")
    paths = bundle(candidate_root, record["candidate"])
    root = Path(root)
    root.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=root.parent) as temporary:
        staged = Path(temporary) / "checkpoint"
        staged.mkdir()
        for path in paths:
            shutil.copyfile(path, staged / path.name)
        artifact.write_json(staged / "recovery-record.json", record)
        artifact.write_json(staged / "activation-intent.json", intent)
        try:
            os.rename(staged, root)
        except OSError:
            if not root.is_dir():
                raise
            require(artifact.read_json(root / "recovery-record.json") == record,
                    "conflicting recovered checkpoint already exists")
            require(artifact.read_json(root / "activation-intent.json") == intent,
                    "retained recovery intent disagrees")
        bundle(root, record["candidate"])
