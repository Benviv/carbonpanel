#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Offline one-time bootstrap plan for the pre-annotation legacy demo Worker.

``scripts/cloudflare_workers_promotion.py`` refuses to pin a legacy deployment
because it has no v2 archive and manifest digests. That refusal is the correct
steady state and this module does not change it. This is a separate, offline
design and test seam for the single transition that gives the demo its first
digest-bound deployment:

* bind a read-only legacy deployment capture to the public identity bytes, so
  the restore target is a Workers version id plus exact served bytes rather than
  a mutable public page;
* preserve the candidate's source, archive, manifest and served-byte digests and
  re-check all of them at the provider target before and after activation;
* require an explicit, single-use, expiring human authorization scoped to one
  script, one legacy version, one candidate commit and one target, with a
  recorded risk and refusal-criteria list;
* rehearse bootstrap and restore against a disposable in-memory target whose
  served bytes follow the deployed version, so a restore is byte-identical
  rather than a relabelled response.

There is no network transport, credential read, live deployment or automatic
promotion path here. ``plan`` and ``rehearse`` only write the explicit output
and ledger paths. The orchestrator owns the real read-only capture,
authorization, retention check and hosted transition.
"""

import argparse
import json
import re
import sys
from datetime import datetime, timezone
from pathlib import Path

try:  # ``python3 -m unittest scripts...`` and normal imports.
    from scripts.public_demo_artifact import (
        ArtifactError,
        DIGEST,
        PROFILE,
        SHA,
        canonical_json,
        read_json,
        sha256_bytes,
        utc_now,
        write_json,
    )
except ImportError:  # pragma: no cover - direct ``python3 scripts/...`` execution.
    from public_demo_artifact import (  # type: ignore[no-redef]
        ArtifactError,
        DIGEST,
        PROFILE,
        SHA,
        canonical_json,
        read_json,
        sha256_bytes,
        utc_now,
        write_json,
    )

SCHEMA = "carbon-panel-public-demo-cf-legacy-bootstrap/v1"
CAPTURE_SCHEMA = "carbon-panel-public-demo-cf-legacy-capture/v1"
AUTHORIZATION_SCHEMA = "carbon-panel-public-demo-cf-legacy-bootstrap-authorization/v1"
LEDGER_SCHEMA = "carbon-panel-public-demo-cf-legacy-bootstrap-ledger/v1"
TICKET = re.compile(r"[A-Z][A-Z0-9_]+-\d+")
NONCE = re.compile(r"[0-9a-f]{16,64}")
FULL_TRAFFIC = 100
BYTES_PROVENANCE = ("live-read-only", "recorded-handoff", "synthetic-fixture")
TARGETS = ("disposable", "hosted")
AUTOMATED_APPROVERS = frozenset(
    {"automation", "automated", "bot", "ci", "github-actions", "system"})

RISKS = (
    {
        "id": "retention",
        "risk": "Cloudflare may not retain the legacy version id, so the captured "
                "rollback target cannot be restored.",
        "mitigation": "Read the version and deployment again immediately before the "
                      "write; abort when the version is absent or the traffic split "
                      "is not 100%.",
    },
    {
        "id": "transcription",
        "risk": "The recorded legacy identity may be stale or transcribed rather "
                "than freshly observed.",
        "mitigation": "Take a new read-only capture in the same operation and require "
                      "its source revision, version id and served-byte digest to match "
                      "the plan; refuse a handoff record that cannot be re-bound.",
    },
    {
        "id": "no-v2-last-good",
        "risk": "The restored legacy bytes have no v2 archive or receipt, so they "
                "cannot satisfy ordinary promotion after the transition.",
        "mitigation": "Retain the bootstrapped candidate's real v2 archive, manifest "
                      "and receipt; keep ordinary promotion unavailable until that "
                      "retention and verify-promotion succeed.",
    },
    {
        "id": "propagation",
        "risk": "The edge or public origin may serve the previous bytes after the "
                "deployment switches.",
        "mitigation": "Read the deployment and public identity back; fail closed and "
                      "restore the captured legacy version instead of retrying the "
                      "mutation.",
    },
    {
        "id": "authorization",
        "risk": "A blanket or reused approval could authorize more than one transition.",
        "mitigation": "Require a nonce, an expiry, a ticket, a human approver and a "
                      "scope; record the nonce in a per-script ledger before the write.",
    },
    {
        "id": "serialization",
        "risk": "Two operators could claim the same authorization or race another "
                "deployment between the read and the write.",
        "mitigation": "Serialize transitions for one script, use one ledger per script "
                      "and re-read the active deployment immediately before writing.",
    },
    {
        "id": "rebuild",
        "risk": "Someone might rebuild legacy bytes to fake a restore.",
        "mitigation": "Restore only by re-pointing traffic at the captured version id "
                      "and prove the served-byte digest; never rebuild a historical "
                      "artifact to claim byte identity.",
    },
)

REFUSAL_CRITERIA = (
    "the capture provenance is not read-only or reports a mutation attempt",
    "the capture served-byte digest does not hash its own served body",
    "the public identity bytes differ from the captured legacy deployment",
    "the public demo profile or source revision disagrees with the capture",
    "the captured deployment is not at an explicit 100% traffic split",
    "the candidate commit or version id is missing, or equals the legacy identity",
    "the candidate lacks archive, manifest or served-byte digests, or evidence",
    "the candidate served bytes are identical to the captured legacy bytes",
    "the authorization is absent, automatic, expired, not yet valid, reused, or "
    "scoped to another target, script, legacy version or candidate commit",
    "the ledger is missing, for another script, or cannot record the nonce",
    "the staged version metadata or bytes disagree with the candidate proofs",
    "the public identity does not switch to the candidate after activation",
    "the restored deployment or served bytes do not match the bound capture",
)


class BootstrapError(ArtifactError):
    """A one-time legacy bootstrap plan or rehearsal that does not satisfy the seam."""


def require(condition, message):
    if not condition:
        raise BootstrapError(message)


def _text(value, label):
    require(isinstance(value, str) and value.strip() == value and value,
            f"{label} must be a non-empty trimmed string")
    return value


def _time(value, label):
    text = _text(value, label)
    try:
        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError as error:
        raise BootstrapError(f"{label} is not an ISO-8601 timestamp: {error}") from error
    require(parsed.tzinfo is not None, f"{label} must carry a timezone")
    return parsed.astimezone(timezone.utc)


def _now(value):
    if value is None:
        return _time(utc_now(), "current time")
    if isinstance(value, datetime):
        require(value.tzinfo is not None, "current time must carry a timezone")
        return value.astimezone(timezone.utc)
    return _time(value, "current time")


def normalize_capture(capture):
    """Normalize a read-only deployment capture and prove its own byte digest."""
    require(isinstance(capture, dict), "legacy capture must be a JSON object")
    require(capture.get("schema") == CAPTURE_SCHEMA,
            f"legacy capture schema is {capture.get('schema')!r}, not {CAPTURE_SCHEMA}")

    provenance = capture.get("provenance")
    require(isinstance(provenance, dict), "legacy capture has no provenance object")
    require(provenance.get("mode") == "read-only",
            "legacy capture provenance must be read-only")
    source = _text(provenance.get("source"), "legacy capture provenance source")
    observed_at = _text(provenance.get("observed_at"), "legacy capture observed_at")
    _time(observed_at, "legacy capture observed_at")
    mutations = provenance.get("mutations", 0)
    require(mutations == 0,
            "legacy capture reports a mutation attempt; refusing a non-read-only capture")

    version_id = _text(capture.get("version_id"), "legacy capture version id")
    deployment_id = capture.get("deployment_id")
    if deployment_id is not None:
        _text(deployment_id, "legacy capture deployment id")
    source_commit = capture.get("source_commit")
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "legacy capture source commit must be a full 40-hex SHA")
    package = _text(capture.get("package"), "legacy capture package")
    require(capture.get("profile") == PROFILE,
            f"legacy capture profile is {capture.get('profile')!r}, not {PROFILE}")
    created_at = _text(capture.get("deployment_created_at"),
                       "legacy capture deployment_created_at")
    _time(created_at, "legacy capture deployment_created_at")
    percentage = capture.get("traffic_percentage")
    require(isinstance(percentage, (int, float)) and not isinstance(percentage, bool) and
            percentage == FULL_TRAFFIC,
            f"legacy capture serves {percentage!r}% of traffic; refusing unless it is "
            "explicitly 100")

    body = capture.get("served_body")
    require(isinstance(body, str) and body,
            "legacy capture has no served_body string to prove")
    digest = sha256_bytes(body.encode("utf-8"))
    require(capture.get("served_sha256") == digest,
            "legacy capture served_sha256 does not hash its served_body")
    bytes_provenance = capture.get("bytes_provenance")
    require(bytes_provenance in BYTES_PROVENANCE,
            f"legacy capture bytes provenance {bytes_provenance!r} is not one of "
            f"{', '.join(BYTES_PROVENANCE)}")

    return {
        "version_id": version_id,
        "deployment_id": deployment_id,
        "source_commit": source_commit,
        "package": package,
        "profile": PROFILE,
        "deployment_created_at": created_at,
        "traffic_percentage": FULL_TRAFFIC,
        "served_sha256": digest,
        "served_body": body,
        "bytes_provenance": bytes_provenance,
        "provenance": {
            "source": source,
            "mode": "read-only",
            "observed_at": observed_at,
        },
    }


def bind_capture(capture, public_body):
    """Bind the captured deployment to independently read public identity bytes.

    The capture is only a rollback target when the public demo serves exactly
    the bytes that were captured and those bytes name the captured source
    revision and the public-demo profile. A digest, profile or revision
    disagreement refuses the binding.
    """
    bound = normalize_capture(capture)
    require(isinstance(public_body, str) and public_body,
            "public identity body must be a non-empty string")
    public_sha256 = sha256_bytes(public_body.encode("utf-8"))
    require(public_sha256 == bound["served_sha256"],
            "public identity bytes do not match the captured legacy deployment; "
            "refusing to bind a rollback target")
    try:
        document = json.loads(public_body)
    except json.JSONDecodeError as error:
        raise BootstrapError(f"public identity body is not JSON: {error}") from error
    require(isinstance(document, dict), "public identity body must be a JSON object")
    require(document.get("profile") == PROFILE,
            f"public identity profile is {document.get('profile')!r}, not {PROFILE}")
    require(document.get("sourceRevision") == bound["source_commit"],
            "public identity source revision does not match the captured deployment")
    stamp = _text(document.get("version"), "public identity version stamp")

    bound["binding"] = {
        "served_sha256": public_sha256,
        "stamp": stamp,
        "profile": PROFILE,
        "bytes_identical": True,
        "hosted_verified": bound["bytes_provenance"] == "live-read-only",
    }
    return bound


def normalize_candidate(candidate):
    """Normalize the candidate identity while preserving every byte proof."""
    require(isinstance(candidate, dict), "bootstrap candidate must be a JSON object")
    source_commit = candidate.get("source_commit")
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "candidate source commit must be a full 40-hex SHA")
    version_id = _text(candidate.get("version_id"), "candidate Workers version id")
    for field in ("archive_sha256", "manifest_sha256", "served_sha256"):
        value = candidate.get(field)
        require(isinstance(value, str) and DIGEST.fullmatch(value),
                f"candidate {field} must be a sha256 digest")
    evidence = candidate.get("evidence")
    require(isinstance(evidence, dict), "candidate byte proofs have no evidence object")
    normalized_evidence = {}
    for field in ("verification", "served_capture"):
        value = evidence.get(field)
        require(isinstance(value, str) and value.strip() == value and value,
                f"candidate evidence {field} must be a non-empty string")
        normalized_evidence[field] = value
    return {
        "source_commit": source_commit,
        "version_id": version_id,
        "archive_sha256": candidate["archive_sha256"],
        "manifest_sha256": candidate["manifest_sha256"],
        "served_sha256": candidate["served_sha256"],
        "evidence": normalized_evidence,
    }


def validate_authorization(authorization, capture, candidate, script_name, target, now):
    """Return the normalized explicit one-time authorization or refuse it."""
    require(isinstance(authorization, dict), "bootstrap authorization must be a JSON object")
    require(authorization.get("schema") == AUTHORIZATION_SCHEMA,
            f"authorization schema is {authorization.get('schema')!r}, "
            f"not {AUTHORIZATION_SCHEMA}")
    require(authorization.get("mode") == "explicit-one-time",
            "authorization mode must be 'explicit-one-time'; refusing an automatic or "
            "blanket approval")
    approved_by = _text(authorization.get("approved_by"), "authorization approver")
    require(approved_by.lower() not in AUTOMATED_APPROVERS,
            f"authorization approver {approved_by!r} looks automated; a human approval "
            "is required")
    ticket = _text(authorization.get("ticket"), "authorization ticket")
    require(TICKET.fullmatch(ticket),
            "authorization ticket must be a Jira issue key such as PROJ-123")
    reason = _text(authorization.get("reason"), "authorization reason")
    require(len(reason) >= 10,
            "authorization reason is too short to review the transition")
    nonce = _text(authorization.get("nonce"), "authorization nonce")
    require(NONCE.fullmatch(nonce),
            "authorization nonce must be 16-64 lowercase hex characters")
    issued_at = _time(authorization.get("issued_at"), "authorization issued_at")
    expires_at = _time(authorization.get("expires_at"), "authorization expires_at")
    require(issued_at < expires_at,
            "authorization expires_at must be after its issued_at")
    require(now >= issued_at, "authorization is not valid yet")
    require(now < expires_at, "authorization has expired")

    scope = authorization.get("scope")
    require(isinstance(scope, dict), "authorization has no scope object")
    require(scope.get("target") in TARGETS,
            f"authorization target is {scope.get('target')!r}, not disposable or hosted")
    require(scope.get("target") == target,
            f"authorization target is {scope.get('target')!r}, not {target!r}")
    require(scope.get("script") == script_name,
            f"authorization script is {scope.get('script')!r}, not {script_name!r}")
    require(scope.get("from_version_id") == capture["version_id"],
            "authorization from_version_id does not name the captured legacy version")
    require(scope.get("to_source_commit") == candidate["source_commit"],
            "authorization to_source_commit does not name the candidate commit")

    return {
        "approved_by": approved_by,
        "ticket": ticket,
        "reason": reason,
        "nonce": nonce,
        "issued_at": authorization["issued_at"],
        "expires_at": authorization["expires_at"],
        "scope": {
            "target": target,
            "script": script_name,
            "from_version_id": capture["version_id"],
            "to_source_commit": candidate["source_commit"],
        },
    }


def plan_bootstrap(capture, public_body, candidate, authorization, script_name,
                   target="disposable", created_at=None):
    """Build the offline plan for one explicitly authorized legacy transition.

    ``target`` defaults to ``disposable``: a rehearsal authorization cannot be
    replayed as a hosted transition, and a hosted plan must say so explicitly.
    """
    require(target in TARGETS, f"bootstrap target must be one of {', '.join(TARGETS)}")
    script_name = _text(script_name, "Workers script name")
    now = _now(created_at)
    bound = bind_capture(capture, public_body)
    candidate = normalize_candidate(candidate)
    require(candidate["source_commit"] != bound["source_commit"],
            "candidate source commit equals the legacy revision; nothing to bootstrap")
    require(candidate["version_id"] != bound["version_id"],
            "candidate Workers version equals the legacy version; nothing to bootstrap")
    require(candidate["served_sha256"] != bound["served_sha256"],
            "candidate served bytes are identical to the captured legacy bytes; the "
            "transition would not be observable")
    authorization = validate_authorization(
        authorization, bound, candidate, script_name, target, now)

    scope = ("hosted" if target == "hosted" and bound["binding"]["hosted_verified"]
             else "offline-rehearsal")
    return {
        "schema": SCHEMA,
        "action": "legacy-bootstrap",
        "created_at": now.isoformat().replace("+00:00", "Z"),
        "scope": scope,
        "target": target,
        "script": script_name,
        "profile": PROFILE,
        "capture": {
            "version_id": bound["version_id"],
            "deployment_id": bound["deployment_id"],
            "source_commit": bound["source_commit"],
            "package": bound["package"],
            "deployment_created_at": bound["deployment_created_at"],
            "traffic_percentage": bound["traffic_percentage"],
            "served_sha256": bound["served_sha256"],
            "bytes_provenance": bound["bytes_provenance"],
            "provenance": dict(bound["provenance"]),
        },
        "binding": dict(bound["binding"]),
        "candidate": dict(candidate),
        "authorization": authorization,
        "restore": {
            "strategy": "restore-captured-legacy",
            "version_id": bound["version_id"],
            "source_commit": bound["source_commit"],
            "served_sha256": bound["served_sha256"],
            "byte_identical_required": True,
            "metadata": "legacy",
        },
        "guard": {
            "module": "scripts/cloudflare_workers_promotion.py",
            "ordinary_promotion": "unchanged; still refuses the pre-annotation legacy "
                                   "deployment and still requires a retained v2 "
                                   "last-good archive and manifest",
            "bypass": "none; this plan is not an ordinary promotion decision",
        },
        "next_transition": "ordinary-promote-after-retaining-v2-last-good",
        "risks": [dict(item) for item in RISKS],
        "refusal_criteria": list(REFUSAL_CRITERIA),
    }


def claim_authorization(plan, ledger, now=None):
    """Record the authorization nonce before a write, or refuse a replay.

    The ledger is mutated in place so the caller can persist it immediately.
    A nonce is consumed by the write attempt, not by a successful outcome: a
    failed attempt needs a fresh authorization.
    """
    require(isinstance(plan, dict) and plan.get("schema") == SCHEMA and
            plan.get("action") == "legacy-bootstrap",
            "plan is not a legacy bootstrap plan")
    require(isinstance(ledger, dict) and ledger.get("schema") == LEDGER_SCHEMA,
            f"ledger schema must be {LEDGER_SCHEMA}")
    require(ledger.get("script") == plan["script"],
            "ledger belongs to another Workers script")
    nonces = ledger.get("nonces")
    require(isinstance(nonces, list) and all(isinstance(item, str) for item in nonces),
            "ledger nonces must be a list of strings")
    current = _now(now)
    require(current < _time(plan["authorization"]["expires_at"], "authorization expires_at"),
            "authorization has expired")
    nonce = plan["authorization"]["nonce"]
    require(nonce not in nonces,
            f"authorization nonce {nonce} was already consumed; obtain a new one-time "
            "authorization")
    nonces.append(nonce)
    return nonce


class DisposableWorkersTarget:
    """In-memory Workers target whose served bytes follow the deployed version.

    Each version owns immutable bytes, so switching traffic changes what the
    public identity serves. The target has no transport, credential or file
    access; it is the offline double for the provider port and the rehearsal
    proof that a restore is byte-identical to the captured legacy deployment.
    """

    def __init__(self, stale_public_reads=0):
        self._versions = {}
        self._bodies = {}
        self._active = None
        self._previous = None
        self._deployment_id = None
        self._stale_reads = stale_public_reads
        self.history = []

    def upload(self, version_id, body, source_commit=None, archive_sha256=None,
               manifest_sha256=None, metadata=None):
        version_id = _text(version_id, "target version id")
        require(isinstance(body, str) and body, "target version body must be a string")
        if metadata is None:
            metadata = ("message" if archive_sha256 and manifest_sha256
                        else ("tag" if source_commit else "legacy"))
        require(metadata in ("message", "tag", "legacy"),
                f"target version metadata {metadata!r} is not message/tag/legacy")
        if metadata == "message":
            require(isinstance(source_commit, str) and SHA.fullmatch(source_commit) and
                    isinstance(archive_sha256, str) and DIGEST.fullmatch(archive_sha256) and
                    isinstance(manifest_sha256, str) and DIGEST.fullmatch(manifest_sha256),
                    "a message version needs a 40-hex commit and both digests")
        elif metadata == "tag":
            require(isinstance(source_commit, str) and SHA.fullmatch(source_commit) and
                    archive_sha256 is None and manifest_sha256 is None,
                    "a tag version needs a commit and no archive digests")
        else:
            require(source_commit is None and archive_sha256 is None and
                    manifest_sha256 is None,
                    "a legacy version has no supported metadata")
        record = {
            "version_id": version_id,
            "source_commit": source_commit,
            "archive_sha256": archive_sha256,
            "manifest_sha256": manifest_sha256,
            "metadata": metadata,
        }
        if version_id in self._versions:
            require(self._versions[version_id] == record and self._bodies[version_id] == body,
                    f"target version {version_id} is immutable; refusing a re-upload "
                    "with different metadata or bytes")
            return record
        self._versions[version_id] = record
        self._bodies[version_id] = body
        return dict(record)

    def activate(self, version_id):
        require(version_id in self._versions,
                f"target version {version_id} was never uploaded")
        self._previous = self._active
        self._active = version_id
        self._deployment_id = f"deploy-{len(self.history) + 1}"
        self.history.append(version_id)
        return self._deployment_id

    def version(self, version_id):
        require(version_id in self._versions,
                f"target version {version_id} was never uploaded")
        return dict(self._versions[version_id])

    def body(self, version_id):
        require(version_id in self._bodies,
                f"target version {version_id} was never uploaded")
        return self._bodies[version_id]

    def active_deployment(self):
        require(self._active is not None, "disposable target has no active deployment")
        return {**self._versions[self._active],
                "deployment_id": self._deployment_id}

    def public_body(self):
        require(self._active is not None, "disposable target has no public identity")
        if self._stale_reads > 0 and self._previous is not None:
            self._stale_reads -= 1
            return self._bodies[self._previous]
        return self._bodies[self._active]


def _served_sha256(body):
    return sha256_bytes(body.encode("utf-8"))


def _require_captured_legacy(plan, target):
    capture = plan["capture"]
    current = target.active_deployment()
    require(current["version_id"] == capture["version_id"],
            f"active deployment is {current['version_id']}, not the captured legacy "
            f"{capture['version_id']}; refusing a transition from a moved deployment")
    body = target.public_body()
    require(_served_sha256(body) == capture["served_sha256"],
            "public identity no longer serves the captured legacy bytes; refusing to "
            "bind a mutable page as the restore target")
    return current


def _preflight_candidate(plan, target):
    candidate = plan["candidate"]
    staged = target.version(candidate["version_id"])
    require(staged["metadata"] == "message",
            f"candidate version {candidate['version_id']} has no workers/message "
            "archive and manifest digests")
    require(staged["source_commit"] == candidate["source_commit"],
            "staged candidate source commit disagrees with the candidate proof")
    require(staged["archive_sha256"] == candidate["archive_sha256"],
            "staged candidate archive digest disagrees with the candidate proof")
    require(staged["manifest_sha256"] == candidate["manifest_sha256"],
            "staged candidate manifest digest disagrees with the candidate proof")
    require(_served_sha256(target.body(candidate["version_id"])) ==
            candidate["served_sha256"],
            "staged candidate served bytes disagree with the candidate proof")
    return staged


def _verify_candidate(plan, target):
    candidate = plan["candidate"]
    deployment = target.active_deployment()
    require(deployment["version_id"] == candidate["version_id"],
            f"active deployment is {deployment['version_id']}, not the candidate "
            f"{candidate['version_id']}")
    require(deployment["source_commit"] == candidate["source_commit"],
            "active candidate source commit disagrees with the candidate proof")
    require(deployment["archive_sha256"] == candidate["archive_sha256"],
            "active candidate archive digest disagrees with the candidate proof")
    require(deployment["manifest_sha256"] == candidate["manifest_sha256"],
            "active candidate manifest digest disagrees with the candidate proof")
    require(_served_sha256(target.public_body()) == candidate["served_sha256"],
            "public identity does not serve the candidate byte proof")
    return deployment


def _restore_capture(plan, target):
    capture = plan["capture"]
    target.activate(capture["version_id"])
    deployment = target.active_deployment()
    body = target.public_body()
    require(deployment["version_id"] == capture["version_id"],
            f"restored deployment is {deployment['version_id']}, not the captured "
            f"legacy {capture['version_id']}")
    require(_served_sha256(body) == capture["served_sha256"],
            "restored served bytes are not byte-identical to the captured legacy "
            "deployment")
    require(deployment["metadata"] == "legacy",
            "restored deployment is not the captured pre-annotation legacy version")
    return {
        "strategy": "restore-captured-legacy",
        "version_id": capture["version_id"],
        "source_commit": capture["source_commit"],
        "served_sha256": _served_sha256(body),
        "byte_identical": True,
        "verified": True,
    }


def _transition(plan, target, ledger, now):
    require(isinstance(plan, dict) and plan.get("schema") == SCHEMA and
            plan.get("action") == "legacy-bootstrap",
            "plan is not a legacy bootstrap plan")
    current = _now(now)
    require(current < _time(plan["authorization"]["expires_at"], "authorization expires_at"),
            "authorization has expired")
    require(plan["candidate"]["served_sha256"] != plan["capture"]["served_sha256"],
            "candidate and legacy served bytes are identical; the transition cannot be "
            "observed")
    _require_captured_legacy(plan, target)
    _preflight_candidate(plan, target)
    # Narrow the read-to-write race as far as this seam can without a lock.
    _require_captured_legacy(plan, target)
    claim_authorization(plan, ledger, current)
    try:
        target.activate(plan["candidate"]["version_id"])
        return _verify_candidate(plan, target)
    except Exception as error:
        try:
            restored = _restore_capture(plan, target)
        except Exception as restore_error:
            raise BootstrapError(
                f"candidate transition failed ({error}); restoring the captured legacy "
                f"version also failed: {restore_error}") from restore_error
        raise BootstrapError(
            f"candidate transition failed ({error}); restored the captured legacy "
            f"version {restored['version_id']} with byte proof "
            f"{restored['served_sha256']}") from error


def _receipt(plan, disposition, deployment=None, restored=None):
    return {
        "schema": SCHEMA,
        "action": "legacy-bootstrap",
        "disposition": disposition,
        "completed_at": utc_now(),
        "scope": plan["scope"],
        "target": plan["target"],
        "script": plan["script"],
        "profile": PROFILE,
        "plan_sha256": sha256_bytes(canonical_json(plan).encode("utf-8")),
        "capture": dict(plan["capture"]),
        "binding": dict(plan["binding"]),
        "candidate": {
            "version_id": plan["candidate"]["version_id"],
            "source_commit": plan["candidate"]["source_commit"],
            "archive_sha256": plan["candidate"]["archive_sha256"],
            "manifest_sha256": plan["candidate"]["manifest_sha256"],
            "served_sha256": plan["candidate"]["served_sha256"],
            "evidence": dict(plan["candidate"]["evidence"]),
        },
        "authorization": {
            "ticket": plan["authorization"]["ticket"],
            "approved_by": plan["authorization"]["approved_by"],
            "nonce": plan["authorization"]["nonce"],
            "expires_at": plan["authorization"]["expires_at"],
            "scope": dict(plan["authorization"]["scope"]),
            "consumed": True,
        },
        "deployment": (None if deployment is None else {
            "version_id": deployment["version_id"],
            "source_commit": deployment["source_commit"],
            "archive_sha256": deployment["archive_sha256"],
            "manifest_sha256": deployment["manifest_sha256"],
        }),
        "rollback": dict(plan["restore"]),
        "restore": restored,
        "guard": dict(plan["guard"]),
        "next_transition": plan["next_transition"],
    }


def apply_bootstrap(plan, target, ledger, now=None):
    """Apply a hosted-scope plan at an injected provider target.

    The target is the provider port: ``active_deployment()``,
    ``public_body()``, ``version(version_id)``, ``body(version_id)`` and
    ``activate(version_id)``. No network implementation is shipped here; the
    orchestrator supplies it after review. A verification failure restores the
    captured legacy version and raises with both outcomes.
    """
    scope = plan.get("authorization", {}).get("scope", {})
    require(scope.get("target") == "hosted",
            "apply_bootstrap requires an authorization scoped to the hosted target; "
            "a disposable rehearsal authorization cannot drive a hosted write")
    require(plan.get("scope") == "hosted",
            "apply_bootstrap requires live-read-only capture bytes; a recorded or "
            "synthetic capture only supports an offline rehearsal")
    deployment = _transition(plan, target, ledger, now)
    return _receipt(plan, "activated", deployment=deployment)


def rehearse_bootstrap(plan, target, ledger, now=None):
    """Rehearse the transition and verified restore on a disposable target."""
    scope = plan.get("authorization", {}).get("scope", {})
    require(scope.get("target") == "disposable",
            "rehearse_bootstrap requires an authorization scoped to the disposable "
            "target")
    deployment = _transition(plan, target, ledger, now)
    restored = _restore_capture(plan, target)
    return _receipt(plan, "rehearsed-restore", deployment=deployment,
                    restored=restored)


def load_ledger(path, script_name):
    """Read a ledger, creating an empty one only when the file is absent."""
    ledger = read_json(path) if path.exists() else {
        "schema": LEDGER_SCHEMA,
        "script": script_name,
        "nonces": [],
    }
    require(isinstance(ledger, dict) and ledger.get("schema") == LEDGER_SCHEMA,
            f"ledger {path} is not a {LEDGER_SCHEMA} document")
    require(ledger.get("script") == script_name,
            f"ledger {path} belongs to script {ledger.get('script')!r}, not "
            f"{script_name!r}")
    return ledger


def plan_command(args):
    plan = plan_bootstrap(
        read_json(args.capture), Path(args.public_body).read_text(encoding="utf-8"),
        read_json(args.candidate), read_json(args.authorization), args.script_name,
        target=args.target, created_at=args.created_at)
    if args.output:
        write_json(args.output, plan)
    print(json.dumps(plan, indent=2, sort_keys=True))
    return plan


def rehearse_command(args):
    capture_document = read_json(args.capture)
    plan = plan_bootstrap(
        capture_document, Path(args.public_body).read_text(encoding="utf-8"),
        read_json(args.candidate), read_json(args.authorization), args.script_name,
        target="disposable", created_at=args.now or args.created_at)
    candidate_body = Path(args.candidate_body).read_text(encoding="utf-8")
    require(_served_sha256(candidate_body) == plan["candidate"]["served_sha256"],
            "candidate body file does not hash to the candidate served_sha256 proof")

    target = DisposableWorkersTarget()
    target.upload(plan["capture"]["version_id"], capture_document["served_body"],
                  metadata="legacy")
    target.upload(plan["candidate"]["version_id"], candidate_body,
                  source_commit=plan["candidate"]["source_commit"],
                  archive_sha256=plan["candidate"]["archive_sha256"],
                  manifest_sha256=plan["candidate"]["manifest_sha256"])
    target.activate(plan["capture"]["version_id"])

    ledger = load_ledger(Path(args.ledger), plan["script"])
    receipt = rehearse_bootstrap(plan, target, ledger, args.now)
    write_json(args.ledger, ledger)
    if args.output:
        write_json(args.output, receipt)
    print(json.dumps(receipt, indent=2, sort_keys=True))
    return receipt


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    plan_parser = commands.add_parser(
        "plan", help="Bind a read-only legacy capture and build an offline plan")
    plan_parser.add_argument("--capture", required=True,
                             help="Read-only legacy deployment capture JSON")
    plan_parser.add_argument("--public-body", required=True,
                             help="File containing the exact served demo.json bytes")
    plan_parser.add_argument("--candidate", required=True,
                             help="Candidate proofs JSON")
    plan_parser.add_argument("--authorization", required=True,
                             help="Explicit one-time authorization JSON")
    plan_parser.add_argument("--script-name", required=True)
    plan_parser.add_argument("--target", choices=TARGETS, default="disposable")
    plan_parser.add_argument("--created-at")
    plan_parser.add_argument("--output")
    plan_parser.set_defaults(function=plan_command)

    rehearse_parser = commands.add_parser(
        "rehearse", help="Run bootstrap and verified restore in the disposable target")
    rehearse_parser.add_argument("--capture", required=True)
    rehearse_parser.add_argument("--public-body", required=True)
    rehearse_parser.add_argument("--candidate", required=True)
    rehearse_parser.add_argument("--candidate-body", required=True)
    rehearse_parser.add_argument("--authorization", required=True)
    rehearse_parser.add_argument("--script-name", required=True)
    rehearse_parser.add_argument("--ledger", required=True,
                                 help="Per-script nonce ledger JSON (created if absent)")
    rehearse_parser.add_argument("--now", help="ISO-8601 time used for expiry checks")
    rehearse_parser.add_argument("--created-at")
    rehearse_parser.add_argument("--output")
    rehearse_parser.set_defaults(function=rehearse_command)
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    try:
        args.function(args)
    except BootstrapError as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
