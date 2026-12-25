# SPDX-License-Identifier: MPL-2.0
"""Read-only public-demo workflow plumbing. A missing rollback checkpoint is a hold."""

import argparse
from http.client import HTTPException
import json
from pathlib import Path
import re
import subprocess
import sys
import zipfile
from urllib.request import HTTPRedirectHandler, Request, build_opener

from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact

DEMO_ORIGIN = "https://demo.carbonpanel.dev"
CHECKPOINT_SCHEMA = "carbon-panel-public-demo-checkpoint-selection/v1"
ROLLOUT_WORKFLOW = "public-demo-worker-rollout.yml"
CD_WORKFLOW = "cd.yml"
CD_EVENTS = ("workflow_run", "schedule", "workflow_dispatch")


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def publication(pages):
    """Resolve the published SHA from the CD run's own verified-receipt artifact name."""
    matches = []
    for page in pages:
        for item in page["artifacts"]:
            name = re.fullmatch(r"channel-receipt-([0-9a-f]{40})", item["name"])
            if name and item["expired"] is False:
                matches.append((name[1], item["id"]))
    if not matches:
        return {"published": "false"}
    artifact.require(len({sha for sha, _ in matches}) == 1,
                     "CD run has receipt artifacts for different source commits")
    sha, identifier = max(matches)
    artifact.require(type(identifier) is int and identifier > 0, "invalid CD receipt artifact ID")
    return {"published": "true", "source_commit": sha, "artifact_id": identifier}


def unique(root, name):
    paths = [path for path in root.rglob(name) if path.is_file()]
    artifact.require(len(paths) == 1, f"expected exactly one {name} in {root.name}")
    return paths[0]


def checkpoint(identifier, repository, repository_id):
    if not identifier:
        return {"hold": "No deployed rollback checkpoint is designated."}
    artifact.require(re.fullmatch("[1-9][0-9]*", identifier), "invalid checkpoint artifact ID")
    response = subprocess.run(["gh", "api", "--include", f"repos/{repository}/actions/artifacts/{identifier}"],
                              capture_output=True, text=True, check=False)
    header, separator, body = response.stdout.partition("\n\n")
    status = re.match(r"^HTTP/\S+ (\d{3})\b", header)
    if status and status[1] == "404":
        return {"hold": "Designated deployed rollback checkpoint is unavailable."}
    artifact.require(response.returncode == 0 and status and status[1] == "200" and separator,
                     "could not resolve designated checkpoint through GitHub")
    item = json.loads(body)
    run = item["workflow_run"]
    name = re.fullmatch(r"public-demo-last-good-([0-9a-f]{40})", item["name"])
    artifact.require(str(item["id"]) == identifier and str(run["head_repository_id"]) == repository_id
                     and run["head_branch"] == "main" and name, "checkpoint is not a designated main deployment bundle")
    if item["expired"] is True:
        return {"hold": "Designated deployed rollback checkpoint has expired."}
    artifact.require(item["expired"] is False and type(run["id"]) is int and run["id"] > 0,
                     "invalid retained checkpoint run metadata")
    return {"id": identifier, "run_id": run["id"], "source": name[1]}


def read_public_bytes(url):
    request = Request(url, headers={
        "Cache-Control": "no-cache",
        "User-Agent": "carbonpanel-public-demo-preflight/1.0",
    })
    with build_opener(NoRedirect()).open(request, timeout=20) as response:
        artifact.require(response.status == 200, "public release identity could not be observed")
        return response.read()


def read_public_json(url):
    return json.loads(read_public_bytes(url))


def observe_public():
    """Read the public demo identity with no deployment or GitHub credential."""
    stamp = read_public_json(DEMO_ORIGIN + "/demo.json")
    version = read_public_json(DEMO_ORIGIN + "/version.json")
    artifact.require(isinstance(stamp, dict) and isinstance(version, dict),
                     "public demo stamps must be JSON objects")
    source, label = stamp.get("sourceRevision"), stamp.get("version")
    artifact.require(stamp.get("profile") == artifact.PROFILE and
                     isinstance(source, str) and artifact.SHA.fullmatch(source),
                     "public demo has no verified source stamp")
    companion = version.get("version")
    artifact.require(isinstance(label, str) and label and label.strip() == label and
                     isinstance(companion, str) and companion and companion.strip() == companion,
                     "public demo has an invalid version stamp")
    if companion != label:
        return None  # A deployment can change between the two anonymous reads.
    return {"source_commit": source, "version": label}


class AnonymousDemoObservation:
    def public_identity(self):
        observed = observe_public()
        artifact.require(observed is not None, "public demo identity stamps disagree")
        return {"profile": artifact.PROFILE, **observed}

    def public_file_digest(self, path):
        return artifact.sha256_bytes(read_public_bytes(DEMO_ORIGIN + path))


def verify_already_served(archive, candidate, retained):
    if (candidate["archive_sha256"] != retained["sha256"] or
            candidate["manifest_sha256"] != retained["manifest_sha256"]):
        return "hold", "The same source has a different verified retained archive."
    expected = {"source_commit": candidate["source_commit"], "version": candidate["demo_stamp"]["version"]}
    try:
        intents.verify_public(AnonymousDemoObservation(), expected, archive)
        artifact.require(observe_public() == expected, "public demo identity changed during archive verification")
    except (artifact.ArtifactError, HTTPException, OSError, ValueError) as error:
        return "hold", f"Could not verify the exact public candidate: {error}"
    return "already-served", "The public identity and all archived probes match the exact candidate."


def github_json(path, paginate=False):
    options = ["--paginate", "--slurp"] if paginate else []
    response = subprocess.run(["gh", "api", *options, path],
                              capture_output=True, text=True, check=False, timeout=30)
    artifact.require(response.returncode == 0, "could not read checkpoint provenance through GitHub")
    return json.loads(response.stdout)


def reconcile_publication(expected, repository, repository_id,
                          read_live=lambda: read_public_json(artifact.DEFAULT_NIGHTLY_URL), github=github_json):
    """Resolve the immutable CD receipt for the currently qualified Nightly."""
    artifact.require_qualified_nightly(expected)
    artifact.require(expected["receipt"] == f"final-{expected['commit']}",
                     "automatic rollout needs the canonical CD receipt")
    identifier = expected.get("artifact_id", "")
    artifact.require(isinstance(identifier, str) and artifact.ARTIFACT_ID.fullmatch(identifier),
                     "automatic rollout needs the immutable CD receipt artifact ID")
    live = artifact.normalize_nightly(read_live())
    if live["state"] != "final" or live["promoted"] is not True or any(
            live[key] != expected[key] for key in ("commit", "digest", "receipt")):
        return {"current": "false"}

    root = f"repos/{repository}/actions"
    item = github(f"{root}/artifacts/{identifier}")
    owner = item["workflow_run"]
    artifact.require(str(item["id"]) == identifier and item["expired"] is False and
                     item["name"] == f"channel-receipt-{expected['commit']}" and
                     owner["head_branch"] == "main" and all(
                         str(owner[key]) == repository_id for key in ("repository_id", "head_repository_id")),
                     "CD artifact does not identify the candidate's retained main publication")
    run_id = owner["id"]
    workflow_id = github(f"{root}/workflows/{CD_WORKFLOW}")["id"]
    artifact.require(type(run_id) is int and run_id > 0 and
                     type(workflow_id) is int and workflow_id > 0, "invalid CD publication metadata")
    run = github(f"{root}/runs/{run_id}")
    artifact.require(run["id"] == run_id and run["workflow_id"] == workflow_id and
                     run["head_branch"] == "main" and run["event"] in CD_EVENTS and
                     run["status"] == "completed" and run["conclusion"] == "success" and
                     str(run["repository"]["id"]) == repository_id and
                     str(run["head_repository"]["id"]) == repository_id,
                     "CD receipt producer is not a successful trusted main publication run")
    # Catch an update while reading Actions metadata as well as a queued older event.
    final = artifact.normalize_nightly(read_live())
    if final["promoted"] is not True or any(
            final[key] != live[key] for key in ("state", "commit", "digest", "receipt")):
        return {"current": "false"}
    return {"current": "true", "artifact_id": identifier, "run_id": run_id}


def discover_checkpoint(repository, repository_id, bootstrap_id,
                        public=observe_public, github=github_json, seed=checkpoint):
    """Select a verified rollout for the observed source or an explicit operator seed."""
    observed = public()
    if observed is None:
        return {"hold": "The public demo identity stamps disagree; retry after the deployment settles."}
    source = observed["source_commit"]
    root = f"repos/{repository}/actions"
    name = f"public-demo-last-good-{source}"
    pages = github(f"{root}/artifacts?name={name}&per_page=100", paginate=True)
    matches = {}
    workflow_id = None
    for page in pages:
        for item in page["artifacts"]:
            if item["name"] != name or item["expired"] is not False:
                continue
            owner = item["workflow_run"]
            if owner["head_branch"] != "main" or any(
                    str(owner[key]) != repository_id for key in ("repository_id", "head_repository_id")):
                continue
            run_id, identifier = owner["id"], item["id"]
            artifact.require(type(run_id) is int and run_id > 0 and
                             type(identifier) is int and identifier > 0,
                             "checkpoint artifact has invalid run metadata")
            if workflow_id is None:
                workflow_id = github(f"{root}/workflows/{ROLLOUT_WORKFLOW}")["id"]
                artifact.require(type(workflow_id) is int and workflow_id > 0,
                                 "checkpoint rollout workflow has invalid metadata")
            attempt = github(f"{root}/runs/{run_id}/attempts/1")
            if not (attempt["id"] == run_id and attempt["run_attempt"] == 1 and
                    attempt["workflow_id"] == workflow_id and attempt["event"] == "workflow_run" and
                    attempt["head_branch"] == "main" and attempt["status"] == "completed" and
                    attempt["conclusion"] == "success" and
                    str(attempt["repository"]["id"]) == repository_id and
                    str(attempt["head_repository"]["id"]) == repository_id):
                continue
            approvals = github(f"{root}/runs/{run_id}/approvals")
            if not any(review["state"] == "approved" and
                       any(env["name"] == "public-demo" for env in review["environments"])
                       for review in approvals):
                continue
            identifier = str(identifier)
            matches[identifier] = {"id": identifier, "run_id": run_id, "source": source}

    if len(matches) > 1:
        selected = matches.get(bootstrap_id)
        if selected is None:
            return {"hold": "Multiple approved checkpoints match the public source; pin a matching artifact."}
        mode = "recovery"
    elif matches:
        selected = next(iter(matches.values()))
        mode = "rollout"
    else:
        selected = seed(bootstrap_id, repository, repository_id)
        if selected.get("source") != source:
            return {"hold": "The public demo has no retained approved checkpoint or matching bootstrap seed."}
        mode = "bootstrap"
    if public() != observed:
        return {"hold": "The public demo changed during checkpoint discovery."}
    return {"schema": CHECKPOINT_SCHEMA, **selected, "mode": mode, "public": observed}


def checkpoint_identity(selection):
    artifact.require(selection.get("schema") == CHECKPOINT_SCHEMA and
                     selection.get("mode") in ("rollout", "bootstrap", "recovery"),
                     "checkpoint selection is missing or invalid")
    public = selection.get("public", {})
    source, label = selection.get("source"), public.get("version")
    artifact.require(isinstance(source, str) and artifact.SHA.fullmatch(source) and
                     public.get("source_commit") == source and isinstance(label, str) and
                     label and label.strip() == label, "checkpoint selection and public stamp disagree")
    identifier, run_id = selection.get("id"), selection.get("run_id")
    artifact.require(isinstance(identifier, str) and artifact.ARTIFACT_ID.fullmatch(identifier) and
                     type(run_id) is int and run_id > 0, "checkpoint selection has invalid metadata")
    return identifier, run_id, source, label


def preflight(args):
    root = args.candidate
    sha = args.source_commit
    artifact.require(artifact.SHA.fullmatch(sha), "invalid candidate source")
    archive = unique(root, f"public-demo-{sha}.zip")
    sidecar = unique(root, artifact.ARCHIVE_RECEIPT_NAME)
    manifest = unique(root, artifact.MANIFEST_NAME)
    nightly = unique(root, "nightly-receipt.json")
    candidate = artifact.validate_archive_files(archive, sidecar)
    artifact.require(candidate["source_commit"] == sha and candidate["manifest_sha256"] == artifact.sha256_file(manifest),
                     "candidate package and extracted manifest disagree")
    captured = artifact.normalize_nightly(artifact.read_json(nightly))
    artifact.require(captured == artifact.normalize_nightly(candidate["nightly_receipt"]),
                     "downloaded Nightly receipt differs from the packaged receipt")
    retained = args.retained
    previous_manifest = unique(retained, artifact.MANIFEST_NAME) if retained else None
    if retained:
        record = unique(retained, "promotion-record.json")
        proof = artifact.read_json(record)
        artifact.require(proof.get("schema") == "carbon-panel-public-demo-cf-promotion/v1",
                         "checkpoint must contain the acknowledged Workers promotion record")
        previous_sha = artifact.read_last_good(previous_manifest)["source_commit"]
        artifact.require(previous_sha == args.retained_source, "checkpoint artifact name disagrees with its source")
        previous_archive = unique(retained, f"public-demo-{previous_sha}.zip")
        previous_sidecar = unique(retained, artifact.ARCHIVE_RECEIPT_NAME)
        last_good, verified = artifact.verify_retained_rollback(previous_manifest, previous_archive, previous_sidecar)
        artifact.check_retained_receipt(proof, last_good, verified)
        selection = getattr(args, "checkpoint_selection", None)
        if selection:
            _, _, selected_source, public_version = checkpoint_identity(artifact.read_json(selection))
            artifact.require(selected_source == previous_sha and public_version == verified["demo_version"],
                             "deployed checkpoint does not match the observed public demo version")
    check = artifact.recheck(argparse.Namespace(
        manifest=manifest, artifact=manifest.parent, nightly_receipt=args.live_index, nightly_url=None,
        last_good_manifest=previous_manifest, checked_at=None, require_eligible=False,
        output=args.output.parent / "preflight-recheck.json"))
    if not retained:
        return "hold", args.hold_reason or "No retained deployment checkpoint has been designated."
    if not check["eligible"]:
        return "hold", check["reason"]
    # The old recheck supports candidate-only packaging. A promotion requires all
    # three live Nightly identity fields to match the qualified receipt.
    if any(captured[key] != check["live_nightly"][key] for key in ("commit", "digest", "receipt")):
        return "hold", "The qualified receipt differs from the current live Nightly identity."
    if previous_sha == sha:
        return verify_already_served(archive, candidate, verified)
    artifact.verify_promotion(argparse.Namespace(
        archive=archive, receipt=sidecar, source_commit=sha, nightly_receipt=nightly,
        last_good_manifest=previous_manifest, last_good_archive=previous_archive,
        last_good_archive_receipt=previous_sidecar, last_good_receipt=record,
        verified_at=None, output=args.output.parent / "promotion-verification.json"))
    return "promote", "Qualified Nightly and retained deployed rollback bytes verified."


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    select = commands.add_parser("select-publication")
    select.add_argument("--listing", type=Path, required=True)
    lookup = commands.add_parser("checkpoint")
    lookup.add_argument("--id", required=True)
    lookup.add_argument("--repository", required=True)
    lookup.add_argument("--repository-id", required=True)
    discover = commands.add_parser("discover-checkpoint")
    discover.add_argument("--bootstrap-id", required=True)
    discover.add_argument("--repository", required=True)
    discover.add_argument("--repository-id", required=True)
    discover.add_argument("--output", type=Path, required=True)
    reconcile = commands.add_parser("reconcile-publication")
    reconcile.add_argument("--manifest", type=Path, required=True)
    reconcile.add_argument("--repository", required=True)
    reconcile.add_argument("--repository-id", required=True)
    run = commands.add_parser("decide")
    run.add_argument("--candidate", type=Path, required=True)
    run.add_argument("--source-commit", required=True)
    run.add_argument("--live-index", type=Path, required=True)
    run.add_argument("--retained", type=Path)
    run.add_argument("--retained-source")
    run.add_argument("--checkpoint-selection", type=Path)
    run.add_argument("--hold-reason")
    run.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    if args.command == "reconcile-publication":
        try:
            expected = artifact.manifest_nightly(artifact.read_manifest(args.manifest))
            publication_state = reconcile_publication(expected, args.repository, args.repository_id)
        except (artifact.ArtifactError, OSError, ValueError, TypeError, KeyError, AttributeError,
                subprocess.TimeoutExpired) as error:
            print(f"could not verify qualified CD publication: {error}", file=sys.stderr)
            return 1
        for key, value in publication_state.items():
            print(f"{key}={value}")
        return 0
    if args.command == "discover-checkpoint":
        try:
            selection = discover_checkpoint(args.repository, args.repository_id, args.bootstrap_id)
        except (artifact.ArtifactError, OSError, ValueError, TypeError, KeyError, AttributeError,
                subprocess.TimeoutExpired) as error:
            print(f"could not discover the current demo checkpoint: {error}", file=sys.stderr)
            return 1
        artifact.write_json(args.output, selection)
        for key in ("id", "run_id", "source", "hold"):
            if key in selection:
                print(f"{key}={selection[key]}")
        return 0
    if args.command in ("select-publication", "checkpoint"):
        fields = (publication(artifact.read_json(args.listing)) if args.command == "select-publication"
                  else checkpoint(args.id, args.repository, args.repository_id))
        for key, value in fields.items():
            print(f"{key}={value}")
        return 0
    try:
        action, reason = preflight(args)
    except (artifact.ArtifactError, OSError, ValueError, TypeError, KeyError, AttributeError, zipfile.BadZipFile) as error:
        action, reason = "error", str(error)
    artifact.write_json(args.output, {"schema": "carbon-panel-public-demo-preflight/v1",
                        "source_commit": args.source_commit, "action": action, "reason": reason})
    return int(action == "error")


if __name__ == "__main__":
    sys.exit(main())
