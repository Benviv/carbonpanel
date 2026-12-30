# SPDX-License-Identifier: MPL-2.0
"""Retain an already acknowledged public demo checkpoint without moving traffic."""

import argparse
import base64
import binascii
import json
import os
from pathlib import Path
import shutil
import sys

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight
from scripts import public_demo_worker_rollout as rollout

REPOSITORY = "carbon-mine/carbonpanel"
REPOSITORY_ID = 1369132627
ACTIONS = f"repos/{REPOSITORY}/actions"
require = artifact.require


def read_only_transport(method, url, body, headers):
    require(method == "GET" and body is None, "checkpoint recovery only permits GET")
    return rollout.request(method, url, body, headers)


def run_provenance(github, run_id, workflow, source, events):
    # Legacy seed recovery is deliberately limited to first-attempt producers
    # whose event heads match the served source.
    run = github(f"{ACTIONS}/runs/{run_id}")
    workflow_id = github(f"{ACTIONS}/workflows/{workflow}")["id"]
    require(run["id"] == int(run_id) and run["workflow_id"] == workflow_id
            and run["head_branch"] == "main" and run["head_sha"] == source
            and run["event"] in events and run["status"] == "completed"
            and run["run_attempt"] == 1
            and run["repository"]["id"] == run["head_repository"]["id"] == REPOSITORY_ID,
            f"{workflow} recovery requires an exact trusted main producer at the served SHA on its first attempt")
    return run


def artifact_provenance(github, identifier, run_id, name, source):
    item = github(f"{ACTIONS}/artifacts/{identifier}")
    owner = item["workflow_run"]
    require(item["id"] == int(identifier) and item["name"] == name and item["expired"] is False
            and owner["id"] == int(run_id) and owner["head_branch"] == "main"
            and owner["head_sha"] == source
            and owner["repository_id"] == owner["head_repository_id"] == REPOSITORY_ID,
            f"{name} is not an immutable artifact of the expected trusted main run")


def verify_provenance(args, ci_run, github):
    source = args.source
    artifact_provenance(github, args.package_artifact, args.package_run,
                        f"public-demo-{source}", source)
    artifact_provenance(github, args.channel_artifact, args.channel_run,
                        f"channel-receipt-{source}", source)
    run_provenance(github, args.package_run, "public-demo-artifact.yml", source, ("workflow_run",))
    pages = github(f"{ACTIONS}/runs/{args.package_run}/attempts/1/jobs?per_page=100", paginate=True)
    package_jobs = [job for page in pages for job in page["jobs"]
                    if job["name"] == "Package and validate the demo candidate"]
    require(len(package_jobs) == 1 and package_jobs[0]["conclusion"] == "success",
            "the trusted packaging job did not successfully produce the package")
    cd = run_provenance(github, args.channel_run, "cd.yml", source, preflight.CD_EVENTS)
    ci = run_provenance(github, ci_run, "ci.yml", source, ("push",))
    require(cd["conclusion"] == ci["conclusion"] == "success",
            "historical Nightly publication and exact main CI must both pass")


def recover(args, acknowledged, provider, account, github=preflight.github_json):
    require(artifact.SHA.fullmatch(args.source), "expected a full served source SHA")
    inputs = (args.package_run, args.package_artifact, args.channel_run, args.channel_artifact)
    require(all(artifact.ARTIFACT_ID.fullmatch(value) for value in inputs),
            "expected positive immutable producer and artifact IDs")
    require(artifact.DIGEST.fullmatch(args.record_sha256)
            and artifact.sha256_bytes(acknowledged) == args.record_sha256,
            "acknowledgement differs from its approved digest")
    record = json.loads(acknowledged)
    require(isinstance(record, dict) and record.get("schema") == "carbon-panel-public-demo-cf-promotion/v1"
            and record.get("account_id") == account and record.get("script_name") == rollout.DEMO_WORKER
            and record.get("origin") == rollout.DEMO_ORIGIN,
            "acknowledgement is outside the configured public demo")

    archive = preflight.unique(args.package, f"public-demo-{args.source}.zip")
    receipt = preflight.unique(args.package, artifact.ARCHIVE_RECEIPT_NAME)
    manifest = preflight.unique(args.package, artifact.MANIFEST_NAME)
    last_good, archived = artifact.verify_retained_rollback(manifest, archive, receipt)
    deployment = artifact.check_retained_receipt(record, last_good, archived)
    require(last_good["source_commit"] == args.source, "retained package does not match the approved source")
    candidate = record["candidate"]
    recorded_ids = ("packaging_run_id", "package_artifact_id", "cd_run_id", "cd_receipt_artifact_id")
    require(tuple(str(candidate.get(key)) for key in recorded_ids) == inputs,
            "acknowledgement names different producer inputs")

    data = artifact.read_manifest(manifest)
    build = data["build"]
    require(build.get("run_id") == args.package_run and build.get("run_attempt") == "1"
            and build.get("workflow_ref") ==
            f"{REPOSITORY}/.github/workflows/public-demo-artifact.yml@refs/heads/main",
            "package manifest names a different build")
    ci_run = data["source"]["ci"]["run_id"]
    require(artifact.ARTIFACT_ID.fullmatch(ci_run), "package does not identify immutable exact main CI")
    expected = artifact.manifest_nightly(data)
    channel = artifact.pin_channel_receipt(argparse.Namespace(
        receipt=args.channel_receipt, expect_commit=args.source, expect_digest=expected["digest"],
        expect_publication_run=args.channel_run, artifact_id=args.channel_artifact, output=None))
    require(all(channel[key] == expected.get(key) for key in ("commit", "digest", "receipt", "artifact_id")),
            "downloaded channel receipt differs from the archived Nightly identity")
    verify_provenance(args, ci_run, github)

    deployed_id = deployment.get("deployment_id") if isinstance(deployment, dict) else None
    require(isinstance(deployed_id, str) and deployed_id, "acknowledgement lacks its deployment ID")
    active = provider.active_deployment()
    observed = {
        "source_commit": args.source, "version_id": deployment["version_id"],
        "archive_sha256": archived["sha256"], "manifest_sha256": archived["manifest_sha256"],
    }
    require(intents.matches_identity(active, observed) and active.get("metadata") == "message"
            and active.get("deployment_id") == deployed_id,
            "current Workers deployment differs from the acknowledged checkpoint")
    public = {"source_commit": args.source, "version": archived["demo_version"]}
    intents.verify_public(provider, public, archive)
    require(promotion._identity(provider.public_identity(), "rechecked") == public
            and active == provider.active_deployment(),
            "public demo deployment or identity changed during recovery")

    args.output.mkdir(parents=True, exist_ok=False)
    for path in (archive, receipt, manifest):
        shutil.copyfile(path, args.output / path.name)
    (args.output / "promotion-record.json").write_bytes(acknowledged)
    return {
        "schema": "carbon-panel-public-demo-checkpoint-recovery/v1",
        "deployment_id": deployed_id, **observed,
        "ci_run_id": ci_run, "packaging_run_id": args.package_run, "package_artifact_id": args.package_artifact,
        "cd_run_id": args.channel_run, "cd_receipt_artifact_id": args.channel_artifact,
        "acknowledgement_sha256": args.record_sha256, "deployment_performed": False,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("source", "package-run", "package-artifact", "channel-run", "channel-artifact", "record-sha256"):
        parser.add_argument("--" + name, required=True)
    for name in ("package", "channel-receipt", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        account = os.environ.get("PUBLIC_DEMO_WORKERS_ACCOUNT_ID")
        provider = promotion.CloudflareWorkersProvider(
            account, rollout.DEMO_WORKER, rollout.DEMO_ORIGIN,
            os.environ.get("PUBLIC_DEMO_WORKERS_READ_TOKEN"),
            transport=read_only_transport)
        acknowledged = base64.b64decode(
            os.environ.get("PUBLIC_DEMO_ACKNOWLEDGED_RECOVERY_RECORD", ""), validate=True)
        evidence = recover(args, acknowledged, provider, account)
        print(json.dumps(evidence, indent=2, sort_keys=True))
    except (artifact.ArtifactError, binascii.Error, OSError, ValueError, TypeError, KeyError) as error:
        print(f"checkpoint recovery refused: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
