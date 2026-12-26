#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Offline promotion adapter for the Cloudflare Workers Static Assets demo.

``scripts/public_demo_artifact.py`` decides *whether* a packaged tree may be
promoted. This module is the host seam that decides *how* the swap is
rehearsed: it binds the uploaded Workers version to the digests verified by
``verify-promotion``, pins the version currently serving traffic, proves the
public demo identity still names that version, activates the qualified version,
and proves the public identity changed to the candidate. Any disagreement rolls
the active deployment back to the pinned version and re-verifies that identity.

The provider is a port. ``CloudflareWorkersProvider`` speaks the documented
Workers versions/deployments API through an injected transport, so the seam is
fully testable offline; the account, token and public origin are host inputs
that are never read or mutated by the tests.

Workers only supports the ``workers/tag``, ``workers/message`` and
``workers/triggered_by`` version annotations, so source identity is carried in
``workers/message`` as a versioned JSON document (with a commit-only
``workers/tag`` fallback for display). A version without that metadata is the
pre-annotation legacy deployment and is refused as a rollback target: pinning
it would mean trusting a mutable public page instead of verified bytes.

Two writes exist - the candidate activation and the rollback activation - and
both use the documented ``strategy: percentage`` deployment body. A write whose
response was lost is *ambiguous*: the adapter observes the active deployment
before deciding whether it landed, and only rolls back when the candidate is
still active. It never overwrites a different deployment that intervened, and it
prefers the acknowledged deployment id over the version id when the API returns
one. An ambiguous rollback response is reconciled with a bounded authenticated
read-only re-read (never a retried mutation); restoration is reported only when
the provider deployment and the public identity independently match the pinned
version. Observe-then-write is still not atomic, so the caller must serialize
promotions for one script; that remaining requirement is documented rather than
pretended away.
"""

import argparse
import hashlib
from http.client import HTTPException
import json
import os
from pathlib import Path
import re
import sys
import urllib.error
import urllib.request

try:  # ``python3 -m unittest scripts...`` and normal imports.
    from scripts.public_demo_artifact import (
        ArtifactError,
        DIGEST,
        PROFILE,
        SHA,
        VERIFICATION_SCHEMA,
        utc_now,
        write_json,
    )
except ImportError:  # pragma: no cover - direct ``python3 scripts/...`` execution.
    from public_demo_artifact import (  # type: ignore[no-redef]
        ArtifactError,
        DIGEST,
        PROFILE,
        SHA,
        VERIFICATION_SCHEMA,
        utc_now,
        write_json,
    )

SCHEMA = "carbon-panel-public-demo-cf-promotion/v1"
API = "https://api.cloudflare.com/client/v4"
VERSION_METADATA_PREFIX = "carbonpanel-public-demo/v1 "
VERSION_TAG_PREFIX = "public-demo-"
ACCOUNT = re.compile(r"[0-9a-f]{32}")
FULL_TRAFFIC = 100
# A gateway, proxy or rate limiter can produce these responses without a
# completed request reaching the Worker. They cannot establish a bad version.
INCONCLUSIVE_PUBLIC_STATUSES = {407, 408, 425, 429, 502, 504, *range(520, 528), 530}
# Bounded, read-only attempts after an ambiguous rollback write. A mutation is
# never retried; the adapter only observes whether the first write landed.
RECONCILE_ATTEMPTS = 2


class PromotionError(ArtifactError):
    """A qualification, deployment or rollback that does not satisfy the seam."""


class PublicResponseMismatch(PromotionError):
    """A completed public response failed the expected HTTP or content contract."""


class PublicObservationUnavailable(PromotionError):
    """The public probe did not supply a usable HTTP response."""


def require_public(condition, message):
    if not condition:
        raise PublicResponseMismatch(message)


def require(condition, message):
    if not condition:
        raise PromotionError(message)


def read_json(path):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8-sig"))
    except (OSError, UnicodeError, json.JSONDecodeError) as error:
        raise PromotionError(f"cannot read JSON from {path}: {error}") from error


def version_message(source_commit, archive_sha256, manifest_sha256):
    """Return the supported ``workers/message`` annotation for a qualified version.

    The value stays well under the 1000-byte Workers message limit and carries
    all three identities the adapter binds before it will activate the version.
    """
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "version metadata source commit must be a full 40-hex SHA")
    require(isinstance(archive_sha256, str) and DIGEST.fullmatch(archive_sha256),
            "version metadata archive digest must be a sha256 digest")
    require(isinstance(manifest_sha256, str) and DIGEST.fullmatch(manifest_sha256),
            "version metadata manifest digest must be a sha256 digest")
    payload = {
        "source_commit": source_commit,
        "archive_sha256": archive_sha256,
        "manifest_sha256": manifest_sha256,
    }
    return VERSION_METADATA_PREFIX + json.dumps(payload, sort_keys=True, separators=(",", ":"))


def _version_metadata(annotations, label):
    """Parse supported Workers annotations, distinguishing legacy from corrupt."""
    require(isinstance(annotations, dict), f"{label} has no annotations object")

    message = annotations.get("workers/message")
    if isinstance(message, str) and message.startswith(VERSION_METADATA_PREFIX):
        try:
            metadata = json.loads(message[len(VERSION_METADATA_PREFIX):])
        except json.JSONDecodeError as error:
            raise PromotionError(f"{label} has malformed workers/message metadata: {error}") from error
        require(isinstance(metadata, dict), f"{label} workers/message metadata is not an object")
        commit = metadata.get("source_commit")
        archive = metadata.get("archive_sha256")
        manifest = metadata.get("manifest_sha256")
        require(isinstance(commit, str) and SHA.fullmatch(commit),
                f"{label} workers/message has no full 40-hex source commit")
        require(isinstance(archive, str) and DIGEST.fullmatch(archive),
                f"{label} workers/message has no archive sha256 digest")
        require(isinstance(manifest, str) and DIGEST.fullmatch(manifest),
                f"{label} workers/message has no manifest sha256 digest")
        return {
            "source_commit": commit,
            "archive_sha256": archive,
            "manifest_sha256": manifest,
            "metadata": "message",
        }

    tag = annotations.get("workers/tag")
    if isinstance(tag, str) and tag.strip() == tag and tag:
        candidate = tag[len(VERSION_TAG_PREFIX):] if tag.startswith(VERSION_TAG_PREFIX) else tag
        if SHA.fullmatch(candidate):
            return {
                "source_commit": candidate,
                "archive_sha256": None,
                "manifest_sha256": None,
                "metadata": "tag",
            }

    if not annotations:
        return {
            "source_commit": None,
            "archive_sha256": None,
            "manifest_sha256": None,
            "metadata": "legacy",
        }
    raise PromotionError(
        f"{label} has no supported workers/tag or workers/message source identity")


def validate_qualification(qualification, source_commit):
    """Return the normalized decision or refuse a stale/mismatched one.

    Byte verification belongs to ``verify_promotion``. This adapter re-checks
    the contract it is about to act on: the decision must be the schema that
    ``verify-promotion`` produces, eligible, for this exact commit, freshly
    qualified by that commit's Nightly receipt, and carrying a different
    retained last-good archive to roll back to. The archive and manifest
    digests are then bound to the uploaded Workers version before activation.
    """
    require(isinstance(qualification, dict), "qualification must be a JSON object")
    require(qualification.get("schema") == VERIFICATION_SCHEMA,
            f"qualification schema is {qualification.get('schema')!r}, not {VERIFICATION_SCHEMA}")
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "source commit must be a full 40-hex SHA")
    require(qualification.get("eligible") is True,
            "qualification is not eligible; refusing to activate a deployment")
    require(qualification.get("action") == "promote",
            f"qualification action is {qualification.get('action')!r}, not 'promote'")

    candidate = qualification.get("candidate")
    require(isinstance(candidate, dict), "qualification has no candidate")
    require(candidate.get("source_commit") == source_commit,
            f"qualification candidate is {candidate.get('source_commit')}, not {source_commit}")
    require(isinstance(candidate.get("archive_sha256"), str) and
            DIGEST.fullmatch(candidate["archive_sha256"]),
            "qualification candidate archive digest must be a sha256 digest")
    require(isinstance(candidate.get("manifest_sha256"), str) and
            DIGEST.fullmatch(candidate["manifest_sha256"]),
            "qualification candidate manifest digest must be a sha256 digest")

    nightly = candidate.get("nightly_receipt")
    require(isinstance(nightly, dict), "qualification has no packaged Nightly receipt")
    require(nightly.get("commit") == source_commit,
            f"qualification is stale: Nightly receipt names {nightly.get('commit')}, not {source_commit}")
    require(isinstance(nightly.get("receipt"), str) and nightly["receipt"].strip(),
            "qualification has no qualified Nightly receipt id")

    rollback = qualification.get("rollback")
    require(isinstance(rollback, dict), "qualification has no rollback identity")
    require(rollback.get("strategy") == "restore-retained-last-good",
            f"qualification rollback strategy is {rollback.get('strategy')!r}")
    last_good = rollback.get("last_good")
    require(isinstance(last_good, dict), "qualification has no retained last-good identity")
    previous_commit = last_good.get("source_commit")
    require(isinstance(previous_commit, str) and SHA.fullmatch(previous_commit),
            "retained last-good commit must be a full 40-hex SHA")
    require(previous_commit != source_commit,
            "retained last-good commit must differ from the candidate")
    require(isinstance(qualification.get("last_good"), dict) and
            qualification["last_good"].get("source_commit") == previous_commit,
            "qualification top-level last-good disagrees with its rollback identity")
    archive = rollback.get("archive")
    require(isinstance(archive, dict), "qualification retained last-good archive is missing")
    require(isinstance(archive.get("sha256"), str) and DIGEST.fullmatch(archive["sha256"]),
            "qualification retained last-good archive digest must be a sha256 digest")
    require(isinstance(archive.get("manifest_sha256"), str) and
            DIGEST.fullmatch(archive["manifest_sha256"]),
            "qualification retained last-good manifest digest must be a sha256 digest")

    return {
        "source_commit": source_commit,
        "archive_sha256": candidate["archive_sha256"],
        "manifest_sha256": candidate["manifest_sha256"],
        "nightly_receipt": nightly["receipt"],
        "previous_commit": previous_commit,
        "previous_archive_sha256": archive["sha256"],
        "previous_manifest_sha256": archive["manifest_sha256"],
    }


def _deployment(value, label, allow_legacy=False):
    require(isinstance(value, dict), f"{label} deployment is not an object")
    version_id = value.get("version_id")
    require(isinstance(version_id, str) and version_id.strip() == version_id and version_id,
            f"{label} deployment has no version id")

    deployment_id = value.get("deployment_id")
    if deployment_id is None:
        deployment_id = value.get("id")
    if deployment_id is not None:
        require(isinstance(deployment_id, str) and
                deployment_id.strip() == deployment_id and deployment_id,
                f"{label} deployment id must be a non-empty string")

    metadata = value.get("metadata")
    archive = value.get("archive_sha256")
    manifest = value.get("manifest_sha256")
    if archive is not None:
        require(isinstance(archive, str) and DIGEST.fullmatch(archive),
                f"{label} deployment archive digest is not a sha256 digest")
    if manifest is not None:
        require(isinstance(manifest, str) and DIGEST.fullmatch(manifest),
                f"{label} deployment manifest digest is not a sha256 digest")
    require((archive is None) == (manifest is None),
            f"{label} deployment must carry both archive and manifest digests or neither")

    if metadata is None:
        metadata = "message" if archive and manifest else ("tag" if value.get("source_commit") else "legacy")
    if metadata == "legacy":
        require(allow_legacy,
                f"{label} deployment is the first legacy rollout without supported version metadata")
        require(value.get("source_commit") is None,
                f"{label} legacy deployment unexpectedly carries a source commit")
        return {
            "version_id": version_id,
            "deployment_id": deployment_id,
            "source_commit": None,
            "archive_sha256": None,
            "manifest_sha256": None,
            "metadata": "legacy",
        }

    require(metadata in ("message", "tag"),
            f"{label} deployment version metadata kind is {metadata!r}, not message/tag")
    commit = value.get("source_commit")
    require(isinstance(commit, str) and SHA.fullmatch(commit),
            f"{label} deployment version is not annotated with a 40-hex source commit")
    if metadata == "message":
        require(archive is not None and manifest is not None,
                f"{label} deployment is not bound to archive and manifest digests")
    else:
        require(archive is None and manifest is None,
                f"{label} tag-only deployment unexpectedly carries archive digests")
    return {
        "version_id": version_id,
        "deployment_id": deployment_id,
        "source_commit": commit,
        "archive_sha256": archive,
        "manifest_sha256": manifest,
        "metadata": metadata,
    }


def _is_owned(deployment, version_id, deployment_id):
    """Report whether an observed deployment is the write this adapter made.

    Always match the version. If a previous acknowledgement or observation
    supplied a deployment id, require the same id on this observation.
    """
    return (deployment["version_id"] == version_id and
            (deployment_id is None or deployment.get("deployment_id") == deployment_id))


def _identity(value, label):
    require_public(isinstance(value, dict), f"{label} public identity is not an object")
    require_public(value.get("profile") == PROFILE, f"{label} public profile differs from {PROFILE}")
    commit = value.get("source_commit")
    require_public(isinstance(commit, str) and SHA.fullmatch(commit),
                   f"{label} public identity has no 40-hex source commit")
    version = value.get("version")
    require_public(isinstance(version, str) and version.strip() == version and version,
                   f"{label} public identity has no version")
    return {"source_commit": commit, "version": version}


def _preflight_candidate(provider, version_id, decision):
    """Bind the uploaded UUID to the verified archive and manifest digests."""
    raw = provider.version_identity(version_id)
    candidate = _deployment(raw, "candidate", allow_legacy=True)
    require(candidate["metadata"] == "message",
            f"candidate Workers version {version_id} has no workers/message archive and "
            "manifest digests; refusing to activate a digest-unverified version")
    require(candidate["source_commit"] == decision["source_commit"],
            f"uploaded Workers version {version_id} is annotated {candidate['source_commit']}, "
            f"not {decision['source_commit']}")
    require(candidate["archive_sha256"] == decision["archive_sha256"],
            f"uploaded Workers version {version_id} archive digest does not match the "
            "verified qualification")
    require(candidate["manifest_sha256"] == decision["manifest_sha256"],
            f"uploaded Workers version {version_id} manifest digest does not match the "
            "verified qualification")
    return candidate


def _require_pinned_identity(pinned, decision):
    """Require the captured rollback target to be the verified retained archive."""
    require(pinned["metadata"] != "legacy",
            "active deployment is the first legacy rollout without v2 version metadata; "
            "refusing to pin a digest-unverified rollback")
    require(pinned["source_commit"] == decision["previous_commit"],
            f"active deployment serves {pinned['source_commit']}, not the qualified "
            f"last-good {decision['previous_commit']}; refusing a stale qualification")
    require(pinned["metadata"] == "message",
            f"active deployment version {pinned['version_id']} is annotated only with "
            "workers/tag; refusing to pin a rollback without archive and manifest digests")
    require(pinned["archive_sha256"] == decision["previous_archive_sha256"],
            "active deployment archive digest does not match the retained last-good archive")
    require(pinned["manifest_sha256"] == decision["previous_manifest_sha256"],
            "active deployment manifest digest does not match the retained last-good archive")


def _restored_result(deployment, identity):
    return {
        "version_id": deployment["version_id"],
        "source_commit": deployment["source_commit"],
        "archive_sha256": deployment["archive_sha256"],
        "manifest_sha256": deployment["manifest_sha256"],
        "version": identity["version"],
        "verified": True,
    }


def _matches_pinned(deployment, identity, pinned):
    return (
        deployment["version_id"] == pinned["version_id"] and
        deployment["source_commit"] == pinned["source_commit"] and
        deployment["archive_sha256"] == pinned["archive_sha256"] and
        deployment["manifest_sha256"] == pinned["manifest_sha256"] and
        identity["source_commit"] == pinned["source_commit"]
    )


def _reconcile_rollback(provider, pinned):
    """Bounded authenticated read-only check after an ambiguous rollback write.

    The mutation is never retried. Only GETs are made, at most
    ``RECONCILE_ATTEMPTS`` times, and the rollback is reported restored only
    when the provider deployment and the public identity independently match the
    pinned version.
    """
    last_error = None
    for _ in range(RECONCILE_ATTEMPTS):
        try:
            deployment = _deployment(
                provider.active_deployment(), "reconciled", allow_legacy=True)
            identity = _identity(provider.public_identity(), "reconciled")
        except Exception as error:
            last_error = error
            continue
        if _matches_pinned(deployment, identity, pinned):
            return deployment, identity, None
        last_error = PromotionError(
            f"reconciled deployment serves {deployment['version_id']} "
            f"({deployment['source_commit']}) and the public demo serves "
            f"{identity['source_commit']}, not the pinned {pinned['version_id']} "
            f"({pinned['source_commit']})")
    return None, None, last_error


def restore(provider, pinned, expected_version_id, expected_deployment_id=None):
    """Roll back to the pinned version without clobbering an intervening deployment.

    ``expected_version_id`` and, when the API returned one, the acknowledged
    ``expected_deployment_id`` identify the write this adapter just made. The
    active deployment is read again immediately before the rollback write: if it
    is no longer that write, a different deployment intervened and the rollback
    refuses rather than overwriting it. If it already names the pinned version,
    no second write is made. An ambiguous rollback response triggers a bounded
    read-only reconciliation (never a retried mutation), and restoration is
    reported only when the deployment and public identity independently match
    the pinned version. This narrows the race but cannot remove it; callers must
    still serialize promotions for one script.
    """
    pinned = _deployment(pinned, "pinned")
    current = _deployment(provider.active_deployment(), "current", allow_legacy=True)
    if current["version_id"] == pinned["version_id"]:
        deployment = current
        identity = _identity(provider.public_identity(), "restored")
    else:
        require(expected_version_id is not None and
                _is_owned(current, expected_version_id, expected_deployment_id),
                "refusing to roll back over intervening deployment "
                f"{current.get('deployment_id') or current['version_id']}; expected "
                f"{expected_deployment_id or expected_version_id}")
        try:
            provider.activate(pinned["version_id"])
        except Exception as error:
            deployment, identity, reconcile_error = _reconcile_rollback(provider, pinned)
            if deployment is None:
                raise PromotionError(
                    f"rollback activation write to {pinned['version_id']} was ambiguous "
                    f"({error}); read-only reconciliation could not confirm the pinned "
                    f"version is restored: {reconcile_error}"
                ) from error
        else:
            deployment = _deployment(provider.active_deployment(), "restored", allow_legacy=True)
            identity = _identity(provider.public_identity(), "restored")

    require(deployment["version_id"] == pinned["version_id"],
            f"restored deployment is {deployment['version_id']}, not {pinned['version_id']}")
    require(deployment["source_commit"] == pinned["source_commit"],
            "restored deployment source disagrees with the pinned version")
    require(deployment["archive_sha256"] == pinned["archive_sha256"],
            "restored deployment archive digest disagrees with the pinned version")
    require(deployment["manifest_sha256"] == pinned["manifest_sha256"],
            "restored deployment manifest digest disagrees with the pinned version")
    require(identity["source_commit"] == pinned["source_commit"],
            f"public demo after rollback serves {identity['source_commit']}, "
            f"not {pinned['source_commit']}")
    require(_matches_pinned(deployment, identity, pinned),
            "restored deployment and public identity do not both match the pinned version")
    return _restored_result(deployment, identity)


def _rollback_after_failure(provider, pinned, candidate_id, failure,
                            candidate_deployment_id=None):
    try:
        rolled_back = restore(provider, pinned, candidate_id, candidate_deployment_id)
    except Exception as rollback_error:
        raise PromotionError(
            f"{failure}; rollback to {pinned['version_id']} also failed: {rollback_error}"
        ) from rollback_error
    raise PromotionError(
        f"{failure}; rolled back to {pinned['version_id']} "
        f"({rolled_back['source_commit']})"
    )


def promote(qualification, version_id, provider, source_commit, recorded_at=None, *,
            expected_previous_version=None, expected_previous_public_version=None,
            expected_demo_version=None, intent_message=None, expected_previous_deployment=None,
            verify_public=None):
    """Pin the active version, activate the candidate, and prove both swaps.

    The active deployment must already serve the qualification's retained
    last-good commit *and* be bound to the retained archive and manifest
    digests. That is the staleness and rollback-identity gate: if another
    promotion happened after the qualification was written, or the active
    version is the pre-annotation legacy rollout, nothing is activated.
    Intent-backed activation also verifies public archive bytes and the active
    transaction immediately before recording an acknowledgement.
    """
    decision = validate_qualification(qualification, source_commit)
    require(isinstance(version_id, str) and version_id.strip() == version_id and version_id,
            "candidate Workers version id is required")

    pinned = _deployment(provider.active_deployment(), "active", allow_legacy=True)
    if intent_message is not None:
        require(callable(verify_public) and isinstance(expected_demo_version, str) and expected_demo_version,
                "activation intent requires public archive verification")
        require(expected_previous_deployment and pinned["deployment_id"] == expected_previous_deployment,
                "previous deployment transaction differs from the activation intent")
    require(version_id != pinned["version_id"],
            "candidate Workers version is already active; nothing to promote")
    if expected_previous_version is not None:
        require(pinned["version_id"] == expected_previous_version,
                "active Workers version differs from the retained checkpoint")
    _require_pinned_identity(pinned, decision)

    candidate = _preflight_candidate(provider, version_id, decision)
    before = _identity(provider.public_identity(), "active")
    require(before["source_commit"] == pinned["source_commit"],
            f"public demo serves {before['source_commit']}, not the active "
            f"deployment {pinned['source_commit']}; refusing to pin")
    if expected_previous_public_version is not None:
        require(before["version"] == expected_previous_public_version,
                "active public version differs from the retained checkpoint")

    acknowledged = False
    activation_error = None
    written_deployment_id = None
    try:
        if intent_message is None:
            written_deployment_id = provider.activate(version_id)
        else:
            written_deployment_id = provider.activate(version_id, message=intent_message)
        acknowledged = True
    except Exception as error:
        activation_error = error

    try:
        active = provider.active_deployment()
        observed = _deployment(active, "observed", allow_legacy=True)
    except Exception as observe_error:
        write = ("activation was acknowledged" if acknowledged
                 else f"activation write was ambiguous ({activation_error})")
        raise PromotionError(
            f"{write}; cannot observe the active deployment to decide whether rollback is safe: "
            f"{observe_error}"
        ) from (activation_error or observe_error)

    if intent_message is not None and observed["version_id"] == version_id:
        require(active.get("message") == intent_message and observed["deployment_id"],
                "active deployment does not confirm the durable intent; hold for reconciliation")
        require(acknowledged and written_deployment_id == observed["deployment_id"],
                "activation response lacks the confirmed transaction ID; reconcile the retained intent")
        require(provider.recent_deployment_ids() == [written_deployment_id, expected_previous_deployment],
                "another deployment intervened before the intended switch; reconcile the retained intent")

    if not acknowledged:
        if observed["version_id"] == pinned["version_id"]:
            raise PromotionError(
                f"activation write was ambiguous ({activation_error}) and pinned version "
                f"{pinned['version_id']} is still active; refusing to retry or roll back a "
                "write that did not take effect"
            ) from activation_error
        if observed["version_id"] != version_id:
            raise PromotionError(
                f"activation write was ambiguous ({activation_error}) and active deployment is "
                f"{observed['version_id']}, not the candidate {version_id}; refusing to "
                "overwrite an intervening deployment"
            ) from activation_error
        _rollback_after_failure(
            provider, pinned, version_id,
            f"activation write was ambiguous ({activation_error})",
            observed["deployment_id"])

    if observed["version_id"] == pinned["version_id"]:
        raise PromotionError(
            f"activation was acknowledged but {pinned['version_id']} is still active; "
            "refusing to retry or roll back a deployment that did not switch"
        )
    if observed["version_id"] != version_id:
        raise PromotionError(
            f"activation was acknowledged but active deployment is {observed['version_id']}, "
            f"not the candidate {version_id}; refusing to overwrite an intervening deployment"
        )
    require(_is_owned(observed, version_id, written_deployment_id),
            "active deployment "
            f"{observed.get('deployment_id') or observed['version_id']} is not the "
            f"deployment this adapter activated ({written_deployment_id}); refusing to "
            "overwrite an intervening deployment")

    try:
        require(observed["source_commit"] == source_commit,
                f"activated version is annotated {observed['source_commit']}, not {source_commit}")
        require(observed["archive_sha256"] == candidate["archive_sha256"],
                "activated version archive digest disagrees with the uploaded version")
        require(observed["manifest_sha256"] == candidate["manifest_sha256"],
                "activated version manifest digest disagrees with the uploaded version")
        if intent_message is None:
            after = _identity(provider.public_identity(), "activated")
            require(after["source_commit"] == source_commit,
                    f"public demo serves {after['source_commit']}, not {source_commit}")
            if expected_demo_version is not None:
                require(after["version"] == expected_demo_version,
                        "activated public version differs from the candidate archive")
    except Exception as error:
        _rollback_after_failure(
            provider, pinned, version_id,
            f"activation was acknowledged but verification failed: {error}",
            written_deployment_id)

    if intent_message is not None:
        try:
            healthy = verify_public()
        except PromotionError as error:
            raise PromotionError(
                f"cannot confirm public archive bytes; reconcile the retained intent: {error}") from error
        if not healthy:
            _rollback_after_failure(provider, pinned, version_id,
                                    "activated public content disagrees with the candidate archive",
                                    written_deployment_id)
        lineage = provider.recent_deployment_ids()
        final = provider.active_deployment()
        require(lineage == [written_deployment_id, expected_previous_deployment]
                and final.get("message") == intent_message
                and _deployment(final, "final", allow_legacy=True) == observed,
                "deployment changed during public verification; reconcile the retained intent")
        after = {"source_commit": source_commit, "version": expected_demo_version}
    return {
        "schema": SCHEMA,
        "recorded_at": recorded_at or utc_now(),
        "action": "promote",
        "profile": PROFILE,
        "source_commit": source_commit,
        "activation": "acknowledged",
        "serialization": "caller",
        "candidate": {
            "version_id": version_id,
            "archive_sha256": candidate["archive_sha256"],
            "manifest_sha256": candidate["manifest_sha256"],
            "metadata": "workers/message",
            "nightly_receipt": decision["nightly_receipt"],
        },
        "previous": {
            "version_id": pinned["version_id"],
            "source_commit": pinned["source_commit"],
            "archive_sha256": pinned["archive_sha256"],
            "manifest_sha256": pinned["manifest_sha256"],
            "version": before["version"],
        },
        "deployment": {
            "version_id": observed["version_id"],
            **({"deployment_id": observed["deployment_id"], "intent": intent_message}
               if intent_message is not None else {}),
            "source_commit": observed["source_commit"],
            "archive_sha256": observed["archive_sha256"],
            "manifest_sha256": observed["manifest_sha256"],
            "write": "acknowledged",
        },
        "public": {
            "source_commit": after["source_commit"],
            "version": after["version"],
        },
        "rollback": {
            "strategy": "pinned-workers-version",
            "version_id": pinned["version_id"],
            "archive_sha256": pinned["archive_sha256"],
            "manifest_sha256": pinned["manifest_sha256"],
            "identity_verified": True,
        },
    }


def _http(method, url, body, headers):
    data = None if body is None else json.dumps(body).encode("utf-8")
    request = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return {"status": response.status, "body": response.read()}
    except urllib.error.HTTPError as error:
        return {"status": error.code, "body": error.read().decode("utf-8", "replace")}
    except OSError as error:
        raise PromotionError(f"{method} {url} failed: {error}") from error


class CloudflareWorkersProvider:
    """Workers versions/deployments binding with an injected HTTP transport.

    No request is made at import time or while validating a qualification; the
    constructor only records the host inputs. A transport receives
    ``(method, url, body, headers)`` and returns ``{"status", "body"}``.
    """

    def __init__(self, account_id, script_name, origin, token, transport=None):
        require(isinstance(account_id, str) and ACCOUNT.fullmatch(account_id),
                "Cloudflare account id must be 32 lowercase hex characters")
        require(isinstance(script_name, str) and script_name.strip() == script_name and script_name,
                "Workers script name is required")
        require(isinstance(origin, str) and origin.startswith("https://"),
                "public demo origin must be an https URL")
        require(isinstance(token, str) and token.strip(), "Cloudflare API token is required")
        self.script_url = f"{API}/accounts/{account_id}/workers/scripts/{script_name}"
        self.origin = origin.rstrip("/")
        self.token = token
        self.transport = transport or _http

    def _api(self, method, path, body=None):
        response = self.transport(
            method, self.script_url + path, body,
            {"Authorization": f"Bearer {self.token}", "Content-Type": "application/json"})
        status = response.get("status")
        require(status in (200, 201),
                f"Workers API {method} {path} returned HTTP {status}")
        text = response.get("body") or ""
        try:
            payload = json.loads(text) if text else {}
        except json.JSONDecodeError as error:
            raise PromotionError(f"Workers API {method} {path} returned invalid JSON: {error}") from error
        require(payload.get("success") is True,
                f"Workers API {method} {path} failed: {payload.get('errors')}")
        return payload.get("result")

    def _public_body(self, path):
        try:
            response = self.transport("GET", self.origin + path, None, {
                "Cache-Control": "no-cache", "User-Agent": "carbonpanel-public-demo-promotion"})
        except (OSError, HTTPException, PromotionError) as error:
            raise PublicObservationUnavailable(f"public {path} could not be observed") from error
        status = response.get("status") if isinstance(response, dict) else None
        if type(status) is not int or not 200 <= status <= 599:
            raise PublicObservationUnavailable(f"public {path} has no HTTP status")
        if status in INCONCLUSIVE_PUBLIC_STATUSES:
            raise PublicObservationUnavailable(f"public {path} observation inconclusive after HTTP {status}")
        require_public(status == 200, f"public {path} returned HTTP {status}")
        body = response.get("body")
        if not isinstance(body, (str, bytes)):
            raise PublicObservationUnavailable(f"public {path} response body is unavailable")
        return body.encode("utf-8") if isinstance(body, str) else body

    def _public_json(self, path):
        body = self._public_body(path)
        try:
            return json.loads(body.decode("utf-8"))
        except (UnicodeError, json.JSONDecodeError) as error:
            raise PublicResponseMismatch(f"public {path} returned invalid JSON") from error

    def version_identity(self, version_id):
        version = self._api("GET", f"/versions/{version_id}")
        require(isinstance(version, dict), f"Workers version {version_id} is not an object")
        metadata = _version_metadata(version.get("annotations"), f"Workers version {version_id}")
        return {"version_id": version_id, **metadata}

    def active_deployment(self):
        # Cloudflare lists deployments newest first, so per_page=1 is the active one.
        result = self._api("GET", "/deployments?per_page=1")
        deployments = result.get("deployments") if isinstance(result, dict) else result
        require(isinstance(deployments, list) and deployments,
                "Workers script has no active deployment to pin")
        deployment = deployments[0]
        require(isinstance(deployment, dict), "active deployment is not an object")
        versions = deployment.get("versions") or []
        require(len(versions) == 1,
                "active deployment does not serve exactly one version")
        entry = versions[0]
        require(isinstance(entry, dict), "active deployment version is not an object")
        version_id = entry.get("version_id")
        require(isinstance(version_id, str) and version_id.strip(),
                "active deployment has no version id")
        percentage = entry.get("percentage")
        require(isinstance(percentage, (int, float)) and not isinstance(percentage, bool)
                and percentage == FULL_TRAFFIC,
                f"active deployment gives version {version_id} {percentage!r}% of traffic; "
                "refusing unless it is explicitly 100")
        deployment_id = deployment.get("id")
        if deployment_id is not None:
            require(isinstance(deployment_id, str) and
                    deployment_id.strip() == deployment_id and deployment_id,
                    "active deployment id must be a non-empty string")
        active = {**self.version_identity(version_id), "deployment_id": deployment_id}
        if deployment.get("annotations"):
            active["message"] = deployment["annotations"].get("workers/message")
        return active

    def recent_deployment_ids(self):
        result = self._api("GET", "/deployments?per_page=2")
        entries = result.get("deployments") if isinstance(result, dict) else result
        require(isinstance(entries, list) and entries, "Workers deployment history is unavailable")
        return [row["id"] for row in entries[:2]]

    def public_file_digest(self, path):
        require(path in ("/demo.json", "/version.json", "/index.html"), "unknown public recovery probe")
        return "sha256:" + hashlib.sha256(self._public_body(path)).hexdigest()

    def activate(self, version_id, *, message=None):
        # The deployment strategy is required by the documented API and is used
        # for the candidate promotion and the rollback POST alike. Return the
        # deployment id when the response carries one so ownership checks can
        # prefer it over the version id.
        result = self._api("POST", "/deployments", {
            "strategy": "percentage",
            "versions": [{"version_id": version_id, "percentage": FULL_TRAFFIC}],
            **({"annotations": {"workers/message": message}} if message is not None else {}),
        })
        if isinstance(result, dict):
            deployment_id = result.get("id")
            if (isinstance(deployment_id, str) and
                    deployment_id.strip() == deployment_id and deployment_id):
                return deployment_id
        return None

    def public_identity(self):
        demo = self._public_json("/demo.json")
        require_public(isinstance(demo, dict), "public demo.json must be a JSON object")
        identity = {"profile": demo.get("profile"), "source_commit": demo.get("sourceRevision"),
                    "version": demo.get("version")}
        _identity(identity, "demo.json")
        version = self._public_json("/version.json")
        require_public(isinstance(version, dict), "public version.json must be a JSON object")
        require_public(version.get("version") == identity["version"], "public demo.json and version.json disagree")
        return identity


def promote_command(args):
    token = os.environ.get(args.token_env, "")
    require(token, f"{args.token_env} is not set; the live Cloudflare binding needs a host token")
    provider = CloudflareWorkersProvider(
        args.account_id, args.script_name, args.origin, token)
    result = promote(read_json(args.qualification), args.version_id, provider,
                     args.source_commit, args.recorded_at)
    if args.output:
        write_json(args.output, result)
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    promote_parser = commands.add_parser(
        "promote", help="Pin, activate and positively verify one qualified Workers version")
    promote_parser.add_argument("--qualification", required=True,
                                help="verify-promotion output for the candidate")
    promote_parser.add_argument("--source-commit", required=True,
                                help="Exact 40-hex candidate commit")
    promote_parser.add_argument("--version-id", required=True,
                                help="Uploaded Workers version bound to the candidate digests")
    promote_parser.add_argument("--account-id", required=True)
    promote_parser.add_argument("--script-name", required=True)
    promote_parser.add_argument("--origin", required=True,
                                help="Public https origin serving demo.json and version.json")
    promote_parser.add_argument("--token-env", default="CLOUDFLARE_API_TOKEN")
    promote_parser.add_argument("--recorded-at")
    promote_parser.add_argument("--output")
    promote_parser.set_defaults(function=promote_command)
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    try:
        args.function(args)
    except PromotionError as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
