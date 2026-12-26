# SPDX-License-Identifier: MPL-2.0
"""Activate a gated public demo bundle through the protected rollout workflow."""

import argparse
import json
import os
from pathlib import Path
import shutil
import sys
import zipfile
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request, build_opener

from scripts import cloudflare_workers_promotion as promotion
from scripts import cloudflare_workers_upload_proof as upload
from scripts import cloudflare_workers_version_upload as versions
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight
from scripts import public_demo_activation_intent as intents

DEMO_ORIGIN = preflight.DEMO_ORIGIN
DEMO_WORKER = "carbonpanel-demo-static-host"
NIGHTLY_INDEX = "https://carbonpanel.dev/version-index.json"
API_HOST = urlsplit(promotion.API).netloc


def request(method, url, body, headers):
    """Carry authenticated requests only to the pinned Cloudflare HTTPS endpoint."""
    target = urlsplit(url)
    promotion.require(target.scheme == "https" and target.netloc in (
        API_HOST, urlsplit(DEMO_ORIGIN).netloc, urlsplit(NIGHTLY_INDEX).netloc),
        "rollout request is outside the configured HTTPS origins")
    if target.netloc != API_HOST:
        promotion.require(method == "GET" and body is None and
                          all(key.lower() != "authorization" for key in headers),
                          "public rollout observations cannot carry authorization")
    data = json.dumps(body).encode() if isinstance(body, dict) else body
    http = Request(url, method=method, headers=headers, data=data)
    try:
        with build_opener(preflight.NoRedirect()).open(http, timeout=30) as response:
            body = response.read()
            return {"status": response.status, "body": body.decode("utf-8") if target.netloc == API_HOST else body}
    except HTTPError as error:
        return {"status": error.code, "body": ""}
    except OSError as error:
        raise promotion.PromotionError("HTTPS rollout request failed") from error


def upload_transport(token):
    def authorized(method, url, body, headers):
        promotion.require(urlsplit(url).netloc == API_HOST, "upload must use the Workers API")
        return request(method, url, body, {"Authorization": "Bearer " + token, **headers})
    return authorized


def live_index():
    response = request("GET", NIGHTLY_INDEX, None, {
        "Cache-Control": "no-cache",
        "User-Agent": "carbonpanel-public-demo-rollout/1.0",
    })
    promotion.require(response["status"] == 200, "could not re-read the live Nightly index")
    return json.loads(response["body"])


def qualification_identity(qualification, source):
    decision = promotion.validate_qualification(qualification, source)
    rollback = qualification["rollback"]
    promotion.require(rollback.get("receipt_checked") is True,
                      "qualification does not verify a deployed rollback checkpoint")
    return (decision, qualification["candidate"], qualification["last_good"],
            {key: value for key, value in rollback["archive"].items() if key != "path"})


def matches_live_nightly(document, candidate):
    live = artifact.normalize_nightly(document)
    expected = candidate["nightly_receipt"]
    return (live["state"] == "final" and live["promoted"] is True and
            all(live[key] == expected[key] for key in ("commit", "digest", "receipt")))


def rollout(args, read_live, upload_provider, provider):
    """Requalify the approved bytes, upload a version, then activate only it."""
    source = args.source_commit
    approved_checkpoint = artifact.read_json(preflight.unique(args.evidence, "checkpoint.json"))
    current_checkpoint = artifact.read_json(args.checkpoint_selection)
    if preflight.checkpoint_identity(approved_checkpoint) != preflight.checkpoint_identity(current_checkpoint):
        return {"action": "hold", "source_commit": source,
                "reason": "the served rollback checkpoint changed after packaging; requalify the candidate"}
    upstream = artifact.read_json(preflight.unique(args.evidence, "promotion-verification.json"))
    identity = qualification_identity(upstream, source)
    args.scratch.mkdir(parents=True, exist_ok=True)
    live_index_path = args.scratch / "live-index.json"
    artifact.write_json(live_index_path, read_live())
    action, reason = preflight.preflight(argparse.Namespace(
        candidate=args.candidate, source_commit=source, live_index=live_index_path,
        retained=args.retained, retained_source=args.retained_source, hold_reason=None,
        checkpoint_selection=args.checkpoint_selection, output=args.scratch / "decision.json"))
    if action != "promote":
        return {"action": "hold", "source_commit": source, "reason": reason}

    qualified = artifact.read_json(args.scratch / "promotion-verification.json")
    promotion.require(qualification_identity(qualified, source) == identity,
                      "fresh candidate or retained checkpoint differs from approved preflight")
    previous_record = artifact.read_json(preflight.unique(args.retained, "promotion-record.json"))
    last_good_version = previous_record["deployment"]["version_id"]
    last_good_public_version = qualified["rollback"]["archive"]["demo_version"]
    current = promotion._deployment(provider.active_deployment(), "active", allow_legacy=True)
    promotion.require(current["version_id"] == last_good_version,
                      "active Workers version differs from the retained checkpoint")
    promotion._require_pinned_identity(current, identity[0])
    observed = promotion._identity(provider.public_identity(), "active")
    promotion.require(observed == {"source_commit": args.retained_source,
                                   "version": last_good_public_version},
                      "public demo differs from the retained checkpoint")

    archive = preflight.unique(args.candidate, f"public-demo-{source}.zip")
    receipt = preflight.unique(args.candidate, artifact.ARCHIVE_RECEIPT_NAME)
    manifest = preflight.unique(args.candidate, artifact.MANIFEST_NAME)
    # Prepare the next immutable checkpoint before modifying the host. Until an
    # acknowledged activation adds its record, these files are staging only.
    args.checkpoint.mkdir(parents=True, exist_ok=args.phase == "activate")
    archived, sidecar, packaged = (args.checkpoint / file.name for file in (archive, receipt, manifest))
    for file, target in zip((archive, receipt, manifest), (archived, sidecar, packaged)):
        shutil.copyfile(file, target)
    approval = artifact.read_json(args.scratch / "approved-inputs.json")
    intents.validate_inputs(approval, identity[0], current)
    label = artifact.read_manifest(packaged)["demo_stamp"]["version"]
    if args.phase == "prepare":
        version_id = upload.upload_qualified_version(qualified, source, archived, sidecar, packaged, upload_provider)
    else:
        durable = artifact.read_json(args.intent)
        version_id = durable["candidate"]["version_id"]
    intent = intents.activation_intent(approval, current_checkpoint, identity[0], current,
                                       last_good_public_version, version_id, label)
    message = intents.marker(intent)
    if args.phase == "prepare":
        artifact.write_json(args.checkpoint / "activation-intent.json", intent)
        return {"action": "prepared", "source_commit": source, "intent": message}
    promotion.require(durable == intent and message == args.expected_marker,
                      "immutable activation intent does not match requalified approved inputs")
    verified_archive, _, _ = intents.bundle(args.intent.parent, durable["candidate"])
    if not matches_live_nightly(read_live(), qualified["candidate"]):
        return {"action": "hold", "source_commit": source,
                "reason": "live Nightly changed after upload and before activation"}
    result = promotion.promote(
        qualified, version_id, provider, source, expected_previous_version=last_good_version,
        expected_previous_public_version=last_good_public_version,
        expected_demo_version=label, intent_message=message, expected_previous_deployment=current["deployment_id"],
        verify_public=lambda: intents.matches_public(provider, durable["candidate"], verified_archive))
    artifact.write_json(args.checkpoint / "promotion-record.json", result)
    return {"action": "promote", "source_commit": source, "version_id": version_id}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--phase", choices=("prepare", "activate", "recover"), required=True)
    parser.add_argument("--intent", type=Path)
    parser.add_argument("--expected-marker")
    parser.add_argument("--acknowledged-record", type=Path)
    parser.add_argument("--restore-owned", action="store_true",
                        help="during serialized operator recovery, restore only a proven owned unhealthy switch")
    parser.add_argument("--source-commit", required=True)
    parser.add_argument("--retained-source", required=True)
    parser.add_argument("--host-commit")
    parser.add_argument("--checkpoint-selection", type=Path)
    for name in ("candidate", "evidence", "repository"):
        parser.add_argument("--" + name, type=Path)
    for name in ("retained", "scratch", "checkpoint"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args(argv)
    if args.phase != "recover" and (args.acknowledged_record or args.restore_owned):
        parser.error("recovery options require --phase recover")
    if args.phase != "prepare" and (not args.intent or not args.expected_marker):
        parser.error("activation and recovery require a retained intent and expected marker")
    if args.phase != "recover" and not all((args.host_commit, args.checkpoint_selection, args.candidate,
                                            args.evidence, args.repository)):
        parser.error("prepare and activate require a host commit, checkout, checkpoint selection, package and evidence")
    args.scratch.mkdir(parents=True, exist_ok=True)
    token = os.environ.get("PUBLIC_DEMO_WORKERS_TOKEN", "")
    account = os.environ.get("PUBLIC_DEMO_WORKERS_ACCOUNT_ID", "")
    try:
        promotion.require(token.strip(), "protected public-demo Workers token is required")
        provider = promotion.CloudflareWorkersProvider(account, DEMO_WORKER, DEMO_ORIGIN, token, request)
        if args.phase == "recover":
            intent = artifact.read_json(args.intent)
            promotion.require(intent["candidate"]["source_commit"] == args.source_commit and
                              intent["previous"]["source_commit"] == args.retained_source,
                              "recovery source does not match retained intent")
            acknowledged = None
            if args.acknowledged_record:
                record = artifact.read_json(args.acknowledged_record)
                write = record["deployment"]
                promotion.require(record["schema"] == promotion.SCHEMA and record["activation"] == "acknowledged"
                                  and write["write"] == "acknowledged" and write["intent"] == args.expected_marker
                                  and write["deployment_id"], "acknowledgement does not bind the retained intent")
                acknowledged = write["deployment_id"]
            result = intents.recover(intent, args.expected_marker, args.intent.parent, args.retained, provider,
                                     acknowledged=acknowledged, restore_owned=args.restore_owned)
            if result["action"] == "recover":
                intents.retain_recovered(args.checkpoint, args.intent.parent, result, intent)
        else:
            uploader = versions.VersionUploadProvider(account, DEMO_WORKER, upload_transport(token),
                                                      repository=args.repository, host_commit=args.host_commit)
            result = rollout(args, live_index, uploader, provider)
    except (artifact.ArtifactError, OSError, ValueError, TypeError, KeyError, AttributeError,
            zipfile.BadZipFile) as error:
        reason = str(error).replace(token, "[redacted]") if token else str(error)
        result = {"action": "error", "source_commit": args.source_commit, "reason": reason}
    artifact.write_json(args.scratch / "rollout.json", result)
    print(json.dumps(result, sort_keys=True))
    return int(result["action"] == "error")


if __name__ == "__main__":
    sys.exit(main())
