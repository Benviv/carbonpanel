# SPDX-License-Identifier: MPL-2.0
"""Requalify an existing qualified package once against a preceding rollout."""

import argparse
from contextlib import redirect_stdout
from pathlib import Path
import sys
import time
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight

PENDING = "The public demo has no retained approved checkpoint or matching bootstrap seed."


def discover(repository, repository_id, seed, lookup=preflight.discover_checkpoint, wait=time.sleep):
    # A preceding job can release the queue just before its successful run
    # conclusion becomes visible to checkpoint discovery.
    for attempt in range(3):
        selected = lookup(repository, repository_id, seed)
        if selected.get("hold") != PENDING or attempt == 2:
            return selected
        wait(5)


def requalify(args, live):
    package, output = args.package, args.output
    artifact.require(all(isinstance(identifier, str) and artifact.ARTIFACT_ID.fullmatch(identifier)
                         for identifier in (args.cd_artifact, args.cd_run, args.package_id, args.evidence_id)),
                     "invalid immutable publication or packaging reference")
    original = artifact.read_json(args.evidence / "promotion-verification.json")
    original_decision = promotion.validate_qualification(original, args.source)
    old = artifact.read_json(args.evidence / "checkpoint.json")
    selected = artifact.read_json(args.selection)
    old_key = preflight.checkpoint_identity(old)
    current_key = preflight.checkpoint_identity(selected)
    artifact.require(old_key[2] == original_decision["previous_commit"],
                     "original rollback source differs from packaging evidence")
    manifest = preflight.unique(package, artifact.MANIFEST_NAME)
    qualified = artifact.manifest_nightly(artifact.read_manifest(manifest))
    now = artifact.normalize_nightly(live)
    if not (now["state"] == "final" and now["promoted"] is True and
            all(qualified[key] == now[key] for key in ("commit", "digest", "receipt"))):
        return "obsolete", "The package no longer matches the current qualified Nightly."
    artifact.require(qualified["commit"] == args.source and qualified.get("artifact_id") == args.cd_artifact,
                     "packaged qualification differs from the pinned CD publication")
    if old_key == current_key:
        return "unchanged", "The original preflight still names the served checkpoint."
    if selected["mode"] != "rollout" or old_key[0] == current_key[0] or old_key[2] == current_key[2]:
        return "hold", "The changed checkpoint does not identify a new unambiguous approved rollout."
    current_source = current_key[2]
    if current_source == args.source:
        archive = preflight.unique(package, f"public-demo-{args.source}.zip")
        artifact.require(artifact.sha256_file(archive) == original_decision["archive_sha256"] and
                         artifact.sha256_file(manifest) == original_decision["manifest_sha256"],
                         "already-served check would use a different immutable candidate")
    output.mkdir(parents=True, exist_ok=False)
    live_path = output / "nightly.json"
    artifact.write_json(live_path, live)
    action, reason = preflight.preflight(argparse.Namespace(
        candidate=package, source_commit=args.source, live_index=live_path,
        retained=args.retained, retained_source=current_source, checkpoint_selection=args.selection,
        hold_reason=None, output=output / "decision.json"))
    if action == "already-served":
        return action, reason
    if action != "promote":
        return "hold", reason
    if (artifact.ancestor_relation(old_key[2], current_source) != "first_older" or
            artifact.ancestor_relation(current_source, args.source) != "first_older"):
        return "hold", "The new checkpoint is outside forward progress from the packaged checkpoint."
    replacement = artifact.read_json(output / "promotion-verification.json")
    promotion.validate_qualification(replacement, args.source)
    artifact.require(replacement["candidate"] == original["candidate"],
                     "requalification changed the immutable candidate or Nightly receipt")
    artifact.write_json(output / "checkpoint.json", selected)
    artifact.write_json(output / "decision.json", {"schema": "carbon-panel-public-demo-preflight/v1",
                        "source_commit": args.source, "action": "promote", "reason": reason})
    artifact.write_json(output / "requalification.json", {
        "packaged_checkpoint": old, "current_checkpoint": selected,
        "cd_artifact_id": args.cd_artifact, "cd_run_id": args.cd_run,
        "package_artifact_id": args.package_id, "original_preflight_artifact_id": args.evidence_id,
        "candidate": original["candidate"]})
    return "requalified", "The unchanged package passed one preflight against the newly served checkpoint."


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    locate = commands.add_parser("discover")
    for name in ("repository", "repository-id", "seed"):
        locate.add_argument("--" + name, required=True)
    locate.add_argument("--selection", type=Path, required=True)
    check = commands.add_parser("requalify")
    for name in ("source", "cd-artifact", "cd-run", "package-id", "evidence-id"):
        check.add_argument("--" + name, required=True)
    for name in ("package", "evidence", "selection", "retained", "output"):
        check.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        if args.command == "discover":
            result = discover(args.repository, args.repository_id, args.seed)
            artifact.write_json(args.selection, result)
            if "hold" in result:
                print(result["hold"], file=sys.stderr)
            else:
                identifier, run_id, _, _ = preflight.checkpoint_identity(result)
                print(f"id={identifier}\nrun_id={run_id}")
        else:
            # preflight also prints its JSON on stdout. Keep step outputs
            # strictly typed and emit diagnostic details on stderr.
            with redirect_stdout(sys.stderr):
                action, reason = requalify(args, preflight.read_public_json(artifact.DEFAULT_NIGHTLY_URL))
            print(reason, file=sys.stderr)
            print(f"action={action}")
    except (artifact.ArtifactError, OSError, ValueError, KeyError, TypeError, zipfile.BadZipFile) as error:
        print(f"Could not requalify demo package: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
