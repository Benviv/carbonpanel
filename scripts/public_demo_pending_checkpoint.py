# SPDX-License-Identifier: MPL-2.0
"""Read-only initial packaging lookup across the short activation/receipt gap."""

import argparse
from pathlib import Path
import sys
import time

from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight
from scripts.public_demo_requalification import PENDING

ACTIVATE_STEP = "Requalify and activate the durably recorded version"
MAX_WAITS = 6
WAIT_SECONDS = 5


def intent_name(source, version):
    artifact.require(isinstance(source, str) and artifact.SHA.fullmatch(source) and
                     isinstance(version, str) and version and version.strip() == version,
                     "invalid public identity for activation intent")
    stamp = artifact.canonical_json({"source_commit": source, "version": version})
    digest = artifact.sha256_bytes(stamp.encode("utf-8")).removeprefix("sha256:")
    return f"public-demo-activation-intent-{digest}"


def pending_rollout(repository, repository_id, observed, github=preflight.github_json):
    """Identify a unique approved first attempt already switching to the exact observed stamp."""
    root = f"repos/{repository}/actions"
    name = intent_name(observed["source_commit"], observed["version"])
    pages = github(f"{root}/artifacts?name={name}&per_page=100", paginate=True)
    owners = {}
    for page in pages:
        for item in page["artifacts"]:
            run = item["workflow_run"]
            if (item["name"] == name and item["expired"] is False and run["head_branch"] == "main" and
                    all(str(run[key]) == repository_id for key in ("repository_id", "head_repository_id"))):
                artifact.require(type(item["id"]) is int and item["id"] > 0 and
                                 type(run["id"]) is int and run["id"] > 0, "invalid intent artifact provenance")
                owners[item["id"]] = run["id"]
    if not owners:
        return None
    workflow = github(f"{root}/workflows/{preflight.ROLLOUT_WORKFLOW}")["id"]
    artifact.require(type(workflow) is int and workflow > 0, "invalid trusted rollout workflow ID")
    pending = []
    for identifier, run_id in owners.items():
        run_path = f"{root}/runs/{run_id}"
        run = github(run_path)
        if not (run["id"] == run_id and run["run_attempt"] == 1 and run["workflow_id"] == workflow and
                run["event"] == "workflow_run" and run["head_branch"] == "main" and
                str(run["repository"]["id"]) == repository_id == str(run["head_repository"]["id"]) and
                run["status"] == "in_progress" and run["conclusion"] is None):
            continue
        approvals = github(run_path + "/approvals")
        if not any(review["state"] == "approved" and any(env["name"] == "public-demo"
                   for env in review["environments"]) for review in approvals):
            continue
        jobs = github(run_path + "/attempts/1/jobs?per_page=100", paginate=True)
        for page in jobs:
            for job in page["jobs"]:
                if job["run_id"] != run_id or job["status"] not in ("in_progress", "completed"):
                    continue
                if job["status"] == "completed" and job["conclusion"] != "success":
                    continue
                for step in job["steps"]:
                    if (step["name"] == ACTIVATE_STEP and (step["status"] == "in_progress" or
                            (step["status"] == "completed" and step["conclusion"] == "success"))):
                        artifact.require(type(job["id"]) is int and job["id"] > 0, "invalid activation job ID")
                        pending.append({"run_id": run_id, "intent_artifact_id": identifier, "job_id": job["id"]})
    if len(pending) > 1:
        return {"hold": "Multiple pending activations match the observed public demo."}
    return pending[0] if pending else None


def initial_checkpoint(args, lookup=preflight.discover_checkpoint, public=preflight.observe_public,
                       pending=pending_rollout, publication=preflight.reconcile_publication, wait=time.sleep):
    selection = lookup(args.repository, args.repository_id, args.seed)
    if selection.get("hold") != PENDING or args.attempt != "1" or not args.cd_artifact or not args.cd_run:
        return selection
    manifest = artifact.read_manifest(preflight.unique(args.package, artifact.MANIFEST_NAME))
    expected = artifact.manifest_nightly(manifest)
    artifact.require(expected["commit"] == manifest["source"]["commit"] and
                     expected.get("artifact_id") == args.cd_artifact, "package differs from the originating CD artifact")
    observed = public()
    if not observed or artifact.ancestor_relation(observed["source_commit"], expected["commit"]) not in (
            "same", "first_older"):
        return selection
    producer = None
    waits = 0
    final_lookup = False
    while True:
        cd = publication(expected, args.repository, args.repository_id)
        if (cd.get("current") != "true" or cd["artifact_id"] != args.cd_artifact or
                str(cd["run_id"]) != args.cd_run):
            return {"hold": "The packaged CD publication is no longer current."}
        if public() != observed:
            return {"hold": "Public demo identity changed while resolving the pending receipt."}
        if producer is not None or final_lookup:
            selection = lookup(args.repository, args.repository_id, args.seed)
            if "id" in selection:
                if (selection["mode"] == "rollout" and selection["public"] == observed and
                        (producer is None or selection["run_id"] == producer["run_id"])):
                    return selection
                return {"hold": "The selected checkpoint differs from the expected pending producer."}
            if selection.get("hold") != PENDING:
                return selection
            if final_lookup:
                return selection
        if waits == MAX_WAITS:
            return {"hold": "The approved rollout did not produce a verified checkpoint within the bounded wait."}
        evidence = pending(args.repository, args.repository_id, observed)
        if evidence and "hold" in evidence:
            return evidence
        if evidence is None:
            # Completion can precede even the first in-progress observation.
            # Recheck the trusted receipt once without waiting; preserve any known producer.
            final_lookup = True
            continue
        if producer is not None and evidence != producer:
            return selection
        producer = evidence
        wait(WAIT_SECONDS)
        waits += 1


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    name = commands.add_parser("intent-name")
    name.add_argument("--intent", type=Path, required=True)
    check = commands.add_parser("resolve")
    for key in ("repository", "repository-id", "attempt", "cd-run", "cd-artifact", "seed"):
        check.add_argument("--" + key, required=True)
    for key in ("package", "output"):
        check.add_argument("--" + key, type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        if args.command == "intent-name":
            intent = artifact.read_json(args.intent)
            artifact.require(intent.get("schema") == intents.SCHEMA, "invalid durable activation intent")
            candidate = intent["candidate"]
            print(intent_name(candidate["source_commit"], candidate["version"]))
        else:
            selected = initial_checkpoint(args)
            artifact.write_json(args.output, selected)
            for key in ("id", "run_id", "source", "hold"):
                if key in selected:
                    print(f"{key}={selected[key]}")
    except (artifact.ArtifactError, OSError, ValueError, KeyError, TypeError) as error:
        print(f"Initial demo checkpoint lookup failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
