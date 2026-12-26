#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Package and validate host-neutral public-demo artifacts.

The public demo is a separately compiled SvelteKit output written to
``web/carbon-panel/demo-build`` by ``scripts/web-demo-build.sh``. This module
only reads that completed tree and the public Nightly receipt; it never writes a
registry, Pages site, release, DNS record or deployment. The manifest is
immutable with respect to the compiled files: the artifact tree hash excludes
the manifest itself, the demo gate identity is verified before and after
packaging, and the archive receipt pins the manifest bytes.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.request
import zipfile
from datetime import datetime, timezone

SCHEMA = "carbon-panel-public-demo-artifact/v2"
ARCHIVE_SCHEMA = "carbon-panel-public-demo-archive/v1"
RECHECK_SCHEMA = "carbon-panel-public-demo-recheck/v1"
VERIFICATION_SCHEMA = "carbon-panel-public-demo-promotion-verification/v1"
MANIFEST_NAME = "public-demo-manifest.json"
ARCHIVE_RECEIPT_NAME = "public-demo-archive.json"
PROFILE = "public-demo"
# The foundation selects the demo modules at compile time and writes a separate
# output directory. Packaging a plain `build/` tree would ship the ordinary
# Panel, so the gate identity below is mandatory and never inferred.
BUILD_SELECTION = {
    "variable": "CARBONPANEL_BUILD_PROFILE",
    "value": "demo",
    "script": "scripts/web-demo-build.sh",
    "output": "web/carbon-panel/demo-build",
}
GATE_MANIFEST_NAME = "demo-manifest.json"
GATE_SCHEMA = "carbon-panel-demo-gate/v2"
# The JS gate (scripts/demo-gate/artifact.mjs) excludes exactly these identity
# files from the digest. They carry the digest they describe; compiled bytes and
# every other file stay covered.
GATE_METADATA_FILES = (GATE_MANIFEST_NAME, MANIFEST_NAME)
DEMO_STAMP_NAME = "demo.json"
DEFAULT_NIGHTLY_URL = "https://carbonpanel.dev/version-index.json"
REPOSITORY = "https://github.com/carbon-mine/carbonpanel"
SHA = re.compile(r"[0-9a-f]{40}")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
GATE_DIGEST = re.compile(r"[0-9a-f]{64}")
RUN_ID = re.compile(r"[1-9][0-9]*")
# Numeric GitHub Actions artifact identity. This is deliberately distinct from
# the canonical index promotion receipt (`final-<sha>`): the artifact id names
# the immutable upload, while the semantic receipt names the published channel
# revision.
ARTIFACT_ID = re.compile(r"[1-9][0-9]*")
# Exact-main CI identity recorded in source.ci. Every field is evidence a
# caller must supply; none is defaulted to a success claim.
CI_WORKFLOW = "ci.yml"
CI_EVENT = "push"
CI_REF = "refs/heads/main"
CI_STATUS = "completed"
CI_CONCLUSION = "success"
CI_FIELDS = ("workflow", "run_id", "sha", "event", "ref", "status", "conclusion")
# The compiled app is emitted for a root mount. A host may choose its own
# origin, but it must preserve this empty base and serve the SPA fallback.
REQUIRED_FILES = ("index.html", "version.json", DEMO_STAMP_NAME, GATE_MANIFEST_NAME)


class ArtifactError(ValueError):
    """A package or manifest that does not satisfy the public-demo contract."""


def require(condition, message):
    if not condition:
        raise ArtifactError(message)


def canonical_json(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True)


def utc_now():
    return datetime.now(timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def sha256_bytes(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def sha256_file(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return "sha256:" + digest.hexdigest()


def write_json(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + ".tmp")
    temporary.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    os.replace(temporary, path)


def read_json(path):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8-sig"))
    except (OSError, UnicodeError, json.JSONDecodeError) as error:
        raise ArtifactError(f"cannot read JSON from {path}: {error}") from error


def validate_relative_path(value):
    path = PurePosixPath(value)
    require(value and "\\" not in value, f"artifact path is not POSIX-relative: {value!r}")
    require(not path.is_absolute(), f"artifact path is absolute: {value!r}")
    require(".." not in path.parts, f"artifact path escapes the root: {value!r}")
    require(path.parts and path.parts[0] not in ("", "."), f"artifact path is empty: {value!r}")
    return path.as_posix()


def artifact_files(root, exclude=()):
    """Return sorted (relative_path, absolute_path) pairs, refusing symlinks."""
    root = Path(root)
    require(root.is_dir(), f"artifact directory does not exist: {root}")
    found = []
    for directory, names, files in os.walk(root, followlinks=False):
        current = Path(directory)
        for name in list(names):
            candidate = current / name
            require(not candidate.is_symlink(), f"artifact contains a symlinked directory: {candidate}")
        for name in files:
            candidate = current / name
            require(not candidate.is_symlink(), f"artifact contains a symlink: {candidate}")
            require(candidate.is_file(), f"artifact entry is not a regular file: {candidate}")
            relative = validate_relative_path(candidate.relative_to(root).as_posix())
            if relative not in exclude:
                found.append((relative, candidate))
    return sorted(found)


def artifact_tree(root):
    """Hash every file except the manifest, in a stable path order."""
    entries = []
    for relative, path in artifact_files(root, exclude=(MANIFEST_NAME,)):
        entries.append({"path": relative, "sha256": sha256_file(path), "size": path.stat().st_size})
    digest = sha256_bytes(canonical_json(entries).encode("utf-8"))
    return entries, digest


def gate_artifact_digest(root):
    """Match scripts/demo-gate/artifact.mjs hashArtifact.

    The digest covers the schema and sorted path, size and file digest records.
    Both manifest files are excluded so packaging preserves build identity.
    """
    digest = hashlib.sha256((GATE_SCHEMA + "\n").encode("utf-8"))
    files = artifact_files(root, exclude=GATE_METADATA_FILES)
    for relative, path in sorted(files, key=lambda entry: entry[0].encode("utf-16-be")):
        record = [relative, path.stat().st_size, sha256_file(path).removeprefix("sha256:")]
        digest.update((json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n").encode("utf-8"))
    return digest.hexdigest()


def read_demo_stamp(root, expected_source=None):
    """Read the build-written demo.json identity and check its source revision."""
    path = Path(root) / DEMO_STAMP_NAME
    require(path.is_file(),
            f"artifact is missing {DEMO_STAMP_NAME}; build it with scripts/web-demo-build.sh")
    stamp = read_json(path)
    require(isinstance(stamp, dict), f"{DEMO_STAMP_NAME} must be a JSON object")
    require(stamp.get("profile") == PROFILE,
            f"{DEMO_STAMP_NAME} must declare profile {PROFILE}")
    source = stamp.get("sourceRevision")
    require(isinstance(source, str) and SHA.fullmatch(source),
            f"{DEMO_STAMP_NAME} sourceRevision must be full 40-hex")
    if expected_source:
        require(source == expected_source,
                f"demo build source {source} is not expected {expected_source}")
    version = stamp.get("version")
    require(isinstance(version, str) and version.strip(),
            f"{DEMO_STAMP_NAME} must contain a non-empty version")
    return stamp


def read_gate_manifest(root, expected_source=None):
    """Verify the demo-gate manifest and recompute its compiled-bytes digest."""
    path = Path(root) / GATE_MANIFEST_NAME
    require(path.is_file(),
            f"artifact is missing {GATE_MANIFEST_NAME}; build it with scripts/web-demo-build.sh")
    gate = read_json(path)
    require(isinstance(gate, dict), f"{GATE_MANIFEST_NAME} must be a JSON object")
    require(gate.get("schema") == GATE_SCHEMA,
            f"{GATE_MANIFEST_NAME} schema must be {GATE_SCHEMA}")
    require(gate.get("buildProfile") == PROFILE,
            f"{GATE_MANIFEST_NAME} buildProfile must be {PROFILE}")
    source = gate.get("sourceCommit")
    require(isinstance(source, str) and SHA.fullmatch(source),
            f"{GATE_MANIFEST_NAME} sourceCommit must be full 40-hex")
    if expected_source:
        require(source == expected_source,
                f"demo gate source {source} is not expected {expected_source}")
    declared = gate.get("assetDigest")
    require(isinstance(declared, str) and GATE_DIGEST.fullmatch(declared),
            f"{GATE_MANIFEST_NAME} assetDigest must be a 64-character SHA-256")
    actual = gate_artifact_digest(root)
    require(declared == actual,
            f"demo build bytes changed after {GATE_MANIFEST_NAME} was stamped")
    return {
        "path": GATE_MANIFEST_NAME,
        "schema": GATE_SCHEMA,
        "source_commit": source,
        "build_profile": PROFILE,
        "asset_sha256": actual,
    }


def demo_identity(root, expected_source=None):
    """Require a real demo build, not an ordinary Panel tree with a manifest."""
    root = Path(root)
    require(root.is_dir(), f"artifact directory does not exist: {root}")
    for name in REQUIRED_FILES:
        path = root / name
        require(path.is_file() and path.stat().st_size > 0,
                f"artifact is missing non-empty {name}")
    version = read_json(root / "version.json")
    require(isinstance(version.get("version"), str) and version["version"].strip(),
            "version.json must contain a non-empty version")
    stamp = read_demo_stamp(root, expected_source)
    require(stamp["version"] == version["version"],
            f"{DEMO_STAMP_NAME} version disagrees with version.json")
    gate = read_gate_manifest(root, expected_source)
    return {
        "version": version["version"],
        "gate_manifest": gate,
        "demo_stamp": {
            "path": DEMO_STAMP_NAME,
            "profile": stamp["profile"],
            "source_revision": stamp["sourceRevision"],
            "version": stamp["version"],
        },
    }


def normalize_nightly(document):
    """Accept a version index, a nightly channel object or a compact receipt."""
    require(isinstance(document, dict), "Nightly receipt must be a JSON object")
    node = document
    channels = document.get("channels")
    if isinstance(channels, dict):
        require(isinstance(channels.get("nightly"), dict), "version index has no Nightly channel")
        node = channels["nightly"]
    elif isinstance(document.get("nightly"), dict):
        node = document["nightly"]
    commit = node.get("commit")
    require(isinstance(commit, str) and SHA.fullmatch(commit), "Nightly receipt needs a full 40-hex commit")
    image = node.get("image") if isinstance(node.get("image"), dict) else {}
    digest = image.get("digest") or node.get("digest")
    require(isinstance(digest, str) and DIGEST.fullmatch(digest), "Nightly receipt needs a sha256 digest")
    revision = image.get("revision")
    if revision is not None:
        require(isinstance(revision, str) and SHA.fullmatch(revision),
                "Nightly image revision must be a full 40-hex commit")
        require(revision == commit, "Nightly image revision disagrees with the commit")
    promotion = node.get("promotion") if isinstance(node.get("promotion"), dict) else {}
    state = promotion.get("state") or node.get("state") or "unknown"
    promoted = promotion.get("promoted", node.get("promoted"))
    receipt = promotion.get("receipt") or node.get("receipt")
    normalized = {
        "channel": "nightly",
        "commit": commit,
        "digest": digest,
        "state": state,
        "promoted": promoted,
        "receipt": receipt,
    }
    # A pinned channel receipt carries the numeric GitHub artifact identity as
    # durable provenance. Keep it separate from the semantic receipt above and
    # only surface it when present, so a live index is normalized unchanged.
    artifact_id = node.get("artifact_id")
    if artifact_id is not None:
        require(isinstance(artifact_id, str) and ARTIFACT_ID.fullmatch(artifact_id),
                "Nightly receipt artifact id must be a positive numeric id")
        normalized["artifact_id"] = artifact_id
    return normalized


def fetch_json(source, url=None):
    if source:
        return read_json(source)
    target = url or DEFAULT_NIGHTLY_URL
    request = urllib.request.Request(target, headers={"User-Agent": "carbonpanel-public-demo-artifact"})
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.loads(response.read().decode("utf-8"))
    except (OSError, UnicodeError, json.JSONDecodeError) as error:
        raise ArtifactError(f"cannot read Nightly receipt from {target}: {error}") from error


def load_nightly(receipt_path=None, url=None):
    source = str(receipt_path) if receipt_path else (url or DEFAULT_NIGHTLY_URL)
    return normalize_nightly(fetch_json(receipt_path, url)), source


def read_manifest(path):
    manifest = read_json(path)
    require(isinstance(manifest, dict), "manifest must be a JSON object")
    require(manifest.get("schema") == SCHEMA, f"manifest schema must be {SCHEMA}")
    require(manifest.get("build_profile") == PROFILE, f"build profile must be {PROFILE}")
    return manifest


def manifest_nightly(manifest):
    receipt = manifest.get("nightly_receipt")
    require(isinstance(receipt, dict), "manifest has no nightly_receipt object")
    normalized = normalize_nightly(receipt)
    source = manifest.get("source") if isinstance(manifest.get("source"), dict) else {}
    source_commit = source.get("commit")
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "manifest source commit must be full 40-hex")
    if "matches_source" in receipt:
        require(isinstance(receipt["matches_source"], bool), "nightly_receipt.matches_source must be boolean")
        require(receipt["matches_source"] == (normalized["commit"] == source_commit),
                "nightly_receipt.matches_source disagrees with the source commit")
    return normalized


def validate_ci_evidence(ci, source_commit=None):
    """Require a complete exact-main CI run identity, never a success claim.

    ``source.ci`` must describe the concrete workflow run that qualified the
    source commit: workflow, run id, the SHA that CI ran on, push event, main
    ref, completed status and success conclusion. Missing, mismatched or
    non-success evidence is refused.
    """
    require(isinstance(ci, dict), "source.ci must be an object")
    missing = [name for name in CI_FIELDS if name not in ci]
    extra = sorted(set(ci) - set(CI_FIELDS))
    require(not missing and not extra,
            "source.ci must contain exactly " + ", ".join(CI_FIELDS)
            + (f" (missing: {', '.join(missing)})" if missing else "")
            + (f" (unexpected: {', '.join(extra)})" if extra else ""))
    require(ci.get("workflow") == CI_WORKFLOW, f"source.ci.workflow must be {CI_WORKFLOW}")
    run_id = ci.get("run_id")
    require(isinstance(run_id, str) and RUN_ID.fullmatch(run_id),
            "source.ci.run_id must be a positive workflow run id")
    sha = ci.get("sha")
    require(isinstance(sha, str) and SHA.fullmatch(sha),
            "source.ci.sha must be a full 40-hex commit")
    if source_commit:
        require(sha == source_commit,
                f"source.ci.sha {sha} does not match source commit {source_commit}")
    require(ci.get("event") == CI_EVENT, f"source.ci.event must be {CI_EVENT}")
    require(ci.get("ref") == CI_REF, f"source.ci.ref must be {CI_REF}")
    require(ci.get("status") == CI_STATUS, f"source.ci.status must be {CI_STATUS}")
    require(ci.get("conclusion") == CI_CONCLUSION,
            f"source.ci.conclusion must be {CI_CONCLUSION}")
    return ci


def manifest_source(manifest):
    """Read and validate the source identity shared by every manifest consumer."""
    source = manifest.get("source")
    require(isinstance(source, dict), "manifest has no source object")
    commit = source.get("commit")
    require(isinstance(commit, str) and SHA.fullmatch(commit), "source commit must be full 40-hex")
    require(source.get("ref") == CI_REF, "source ref must be the trusted main branch")
    validate_ci_evidence(source.get("ci"), commit)
    return source, commit


def validate_manifest(manifest_path, artifact, *, expected_source=None,
                      expect_nightly_commit=None, expect_nightly_digest=None,
                      require_nightly_match=False):
    manifest_path = Path(manifest_path)
    artifact = Path(artifact)
    manifest = read_manifest(manifest_path)
    require(artifact.is_dir(), f"artifact directory does not exist: {artifact}")

    _, commit = manifest_source(manifest)
    if expected_source:
        require(commit == expected_source, f"artifact source {commit} is not expected {expected_source}")

    selection = manifest.get("build_selection")
    require(selection == BUILD_SELECTION,
            "build selection must be CARBONPANEL_BUILD_PROFILE=demo from scripts/web-demo-build.sh")

    nightly = manifest_nightly(manifest)
    if require_nightly_match:
        require(nightly["commit"] == commit,
                "artifact source is not the published Nightly commit")
    if expect_nightly_commit:
        require(nightly["commit"] == expect_nightly_commit,
                f"Nightly commit {nightly['commit']} is not expected {expect_nightly_commit}")
    if expect_nightly_digest:
        require(nightly["digest"] == expect_nightly_digest,
                f"Nightly digest {nightly['digest']} is not expected {expect_nightly_digest}")

    artifact_record = manifest.get("artifact")
    require(isinstance(artifact_record, dict), "manifest has no artifact object")
    require(artifact_record.get("base_path") == "", "host-neutral artifact must use an empty base path")
    require(artifact_record.get("routing") == "spa-fallback", "artifact must declare the SPA fallback")
    require(artifact_record.get("host_neutral") is True, "artifact must be marked host-neutral")
    require(artifact_record.get("entrypoint") == "index.html", "artifact entrypoint must be index.html")
    require(artifact_record.get("fallback") == "index.html", "artifact fallback must be index.html")

    distribution = manifest.get("distribution")
    require(isinstance(distribution, dict), "manifest has no distribution object")
    require(distribution.get("mode") == "workflow-artifact", "distribution mode must be workflow-artifact")
    require(distribution.get("artifact_name") == f"public-demo-{commit}",
            "distribution artifact name must be pinned to the source commit")
    require(distribution.get("base_path") == "", "distribution base path must be empty")
    require(distribution.get("routing") == "spa-fallback", "distribution must declare the SPA fallback")
    require(distribution.get("host_neutral") is True, "distribution must be host-neutral")

    identity = demo_identity(artifact, commit)
    require(manifest.get("gate_manifest") == identity["gate_manifest"],
            "manifest gate identity disagrees with the packaged demo build")
    require(manifest.get("demo_stamp") == identity["demo_stamp"],
            "manifest demo stamp disagrees with the packaged demo build")

    actual_entries, actual_digest = artifact_tree(artifact)
    declared_entries = artifact_record.get("files")
    require(isinstance(declared_entries, list), "manifest artifact.files must be a list")
    require(declared_entries == actual_entries, "artifact file hashes or paths changed after packaging")
    require(artifact_record.get("file_count") == len(actual_entries),
            "artifact file count disagrees with the manifest")
    require(artifact_record.get("asset_sha256") == actual_digest,
            "artifact tree hash disagrees with the manifest")

    return {
        "valid": True,
        "source_commit": commit,
        "nightly_commit": nightly["commit"],
        "nightly_digest": nightly["digest"],
        "nightly_matches_source": nightly["commit"] == commit,
        "asset_sha256": actual_digest,
        "file_count": len(actual_entries),
        "manifest_sha256": sha256_file(manifest_path),
        "gate_manifest": identity["gate_manifest"],
        "demo_stamp": identity["demo_stamp"],
    }


def package(args):
    source_commit = args.source_commit
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "source commit must be a full 40-hex SHA")
    require(args.source_ref == CI_REF, "only the trusted main ref may be packaged")
    ci = validate_ci_evidence({
        "workflow": args.ci_workflow,
        "run_id": args.ci_run_id,
        "sha": args.ci_sha,
        "event": args.ci_event,
        "ref": args.ci_ref,
        "status": args.ci_status,
        "conclusion": args.ci_conclusion,
    }, source_commit)
    site = Path(args.site)
    output = Path(args.output)
    nightly, nightly_source = load_nightly(args.nightly_receipt, args.nightly_url)
    require(not (site / MANIFEST_NAME).exists(), f"source tree already contains {MANIFEST_NAME}")
    # Verify the build identity before copying, then again after adding the
    # publication manifest. An ordinary `build/` tree cannot satisfy this.
    demo_identity(site, source_commit)

    if output.exists():
        require(args.replace, f"output directory already exists: {output}")
        shutil.rmtree(output)
    output.parent.mkdir(parents=True, exist_ok=True)
    staging = Path(tempfile.mkdtemp(prefix=output.name + ".", dir=output.parent))
    try:
        for relative, path in artifact_files(site):
            destination = staging / relative
            destination.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, destination)
        identity = demo_identity(staging, source_commit)
        entries, tree_digest = artifact_tree(staging)
        captured_at = args.captured_at or utc_now()
        manifest = {
            "schema": SCHEMA,
            "build_profile": PROFILE,
            "build_selection": dict(BUILD_SELECTION),
            "gate_manifest": identity["gate_manifest"],
            "demo_stamp": identity["demo_stamp"],
            "source": {
                "repository": REPOSITORY,
                "commit": source_commit,
                "ref": args.source_ref,
                "ci": ci,
            },
            "nightly_receipt": {
                **nightly,
                "source": nightly_source,
                "read_at": captured_at,
                "matches_source": nightly["commit"] == source_commit,
            },
            "artifact": {
                "base_path": "",
                "routing": "spa-fallback",
                "host_neutral": True,
                "entrypoint": "index.html",
                "fallback": "index.html",
                "file_count": len(entries),
                "asset_sha256": tree_digest,
                "files": entries,
            },
            "distribution": {
                "mode": "workflow-artifact",
                "artifact_name": f"public-demo-{source_commit}",
                "base_path": "",
                "routing": "spa-fallback",
                "host_neutral": True,
                "note": "Serve the artifact root on any static HTTPS origin that preserves the SPA fallback.",
            },
            "build": {
                "captured_at": captured_at,
                "run_id": args.run_id or os.environ.get("GITHUB_RUN_ID", ""),
                "run_attempt": args.run_attempt or os.environ.get("GITHUB_RUN_ATTEMPT", ""),
                "workflow_ref": args.workflow_ref or os.environ.get("GITHUB_WORKFLOW_REF", ""),
            },
        }
        write_json(staging / MANIFEST_NAME, manifest)
        if output.exists():
            shutil.rmtree(output)
        os.replace(staging, output)
    except Exception:
        shutil.rmtree(staging, ignore_errors=True)
        raise

    validation = validate_manifest(output / MANIFEST_NAME, output,
                                   expected_source=source_commit)
    result = {
        "manifest": str(output / MANIFEST_NAME),
        "artifact": str(output),
        **validation,
    }
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def archive(args):
    artifact = Path(args.artifact)
    manifest_path = artifact / MANIFEST_NAME
    validation = validate_manifest(manifest_path, artifact)
    output = Path(args.output)
    output.parent.mkdir(parents=True, exist_ok=True)
    temporary = output.with_name(output.name + ".tmp")
    with zipfile.ZipFile(temporary, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as bundle:
        for relative, path in artifact_files(artifact):
            info = zipfile.ZipInfo(relative, date_time=(1980, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = 0o100644 << 16
            bundle.writestr(info, path.read_bytes(), compress_type=zipfile.ZIP_DEFLATED, compresslevel=9)
    os.replace(temporary, output)
    receipt = {
        "schema": ARCHIVE_SCHEMA,
        "source_commit": validation["source_commit"],
        "manifest": {"path": MANIFEST_NAME, "sha256": validation["manifest_sha256"]},
        "artifact": {"asset_sha256": validation["asset_sha256"],
                     "file_count": validation["file_count"]},
        "archive": {"name": output.name, "sha256": sha256_file(output),
                    "size": output.stat().st_size},
    }
    receipt_path = Path(args.receipt) if args.receipt else output.with_name(ARCHIVE_RECEIPT_NAME)
    write_json(receipt_path, receipt)
    print(json.dumps(receipt, indent=2, sort_keys=True))
    return receipt


def validate_archive(args):
    result = validate_archive_files(Path(args.archive), Path(args.receipt))
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def validate_archive_files(archive_path, receipt_path):
    """Validate a v2 archive and return the embedded manifest evidence."""
    receipt = read_json(receipt_path)
    require(receipt.get("schema") == ARCHIVE_SCHEMA, f"archive receipt schema must be {ARCHIVE_SCHEMA}")
    require(receipt.get("archive", {}).get("sha256") == sha256_file(archive_path),
            "archive hash disagrees with the receipt")
    require(receipt.get("archive", {}).get("size") == archive_path.stat().st_size,
            "archive size disagrees with the receipt")
    require(receipt.get("source_commit"), "archive receipt has no source commit")
    with tempfile.TemporaryDirectory(prefix="public-demo-archive-") as temporary:
        root = Path(temporary)
        with zipfile.ZipFile(archive_path) as bundle:
            for info in bundle.infolist():
                relative = validate_relative_path(info.filename)
                require(not info.is_dir(), f"archive contains a directory entry: {relative}")
                mode = (info.external_attr >> 16) & 0o170000
                require(mode != 0o120000, f"archive contains a symlink: {relative}")
                destination = root / relative
                destination.parent.mkdir(parents=True, exist_ok=True)
                destination.write_bytes(bundle.read(info))
        manifest_path = root / MANIFEST_NAME
        require(manifest_path.is_file(), f"archive has no {MANIFEST_NAME}")
        require(receipt.get("manifest", {}).get("sha256") == sha256_file(manifest_path),
                "archive manifest hash disagrees with the receipt")
        manifest = read_manifest(manifest_path)
        require(manifest.get("artifact", {}).get("asset_sha256") ==
                receipt.get("artifact", {}).get("asset_sha256"),
                "archive artifact hash disagrees with the receipt")
        validation = validate_manifest(
            manifest_path, root, expected_source=receipt["source_commit"],
            expect_nightly_commit=manifest.get("nightly_receipt", {}).get("commit"),
            expect_nightly_digest=manifest.get("nightly_receipt", {}).get("digest"))
    return {"valid": True, "archive_sha256": sha256_file(archive_path), **validation,
            "nightly_receipt": manifest.get("nightly_receipt")}


def require_qualified_nightly(receipt):
    """Require an explicit, eligible, immutable Nightly promotion identity.

    ``normalize_nightly`` only checks field shapes, so a mutable index can name
    a candidate that was never promoted. A promotion decision needs the
    qualified receipt instead: final state, recorded as promoted, and a receipt
    id that the packaged artifact can be bound to.
    """
    require(receipt["state"] == "final",
            "Nightly receipt state must be final, not " + repr(receipt["state"]))
    require(receipt["promoted"] is True,
            "Nightly receipt must be recorded as promoted")
    qualified = receipt["receipt"]
    require(isinstance(qualified, str) and qualified.strip() and qualified == qualified.strip(),
            "Nightly receipt needs a non-empty qualified receipt id")
    return receipt


def read_last_good(path):
    """Describe the retained rollback identity, refusing anything but a v2 pair."""
    previous = read_manifest(path)
    _, previous_commit = manifest_source(previous)
    previous_nightly = manifest_nightly(previous)
    asset_sha256 = previous.get("artifact", {}).get("asset_sha256")
    require(isinstance(asset_sha256, str) and DIGEST.fullmatch(asset_sha256),
            "last-good manifest needs the artifact asset_sha256")
    return {
        "source_commit": previous_commit,
        "asset_sha256": asset_sha256,
        "manifest_sha256": sha256_file(path),
        "nightly_commit": previous_nightly["commit"],
    }


def check_retained_receipt(receipt, last_good, rollback_archive):
    """Bind the retained identity to the receipt recorded when it was promoted.

    This is independent of the candidate: the receipt is the prior promotion's
    record, while the manifest hash and asset hash are re-derived from the
    retained bytes on disk.
    """
    require(isinstance(receipt, dict), "retained last-good receipt must be a JSON object")
    require(receipt.get("schema") != "carbon-panel-public-demo-staging/v1"
            and receipt.get("deployment_performed") is not False,
            "a staging receipt is not a retained deployment receipt")
    if receipt.get("schema") == "carbon-panel-public-demo-cf-promotion/v1":
        candidate = receipt.get("candidate")
        deployment = receipt.get("deployment")
        public = receipt.get("public")
        require(all(isinstance(value, dict) for value in (candidate, deployment, public)),
                "Workers promotion receipt lacks deployment or public evidence")
        require(receipt.get("action") == "promote" and receipt.get("profile") == PROFILE
                and receipt.get("activation") == deployment.get("write") == "acknowledged",
                "Workers promotion receipt lacks an acknowledged activation")
        require(receipt.get("source_commit") == deployment.get("source_commit") ==
                public.get("source_commit") == last_good["source_commit"],
                "Workers promotion receipt disagrees with the retained source")
        require(public.get("version") == rollback_archive["demo_version"],
                "Workers promotion receipt public version disagrees with the retained demo stamp")
        version_id = candidate.get("version_id")
        require(isinstance(version_id, str) and version_id and deployment.get("version_id") == version_id,
                "Workers promotion receipt disagrees on the deployed version")
        require(candidate.get("archive_sha256") == deployment.get("archive_sha256") == rollback_archive["sha256"]
                and candidate.get("manifest_sha256") == deployment.get("manifest_sha256") == last_good["manifest_sha256"],
                "Workers promotion receipt disagrees with retained bytes")
        return deployment
    node = receipt.get("last_good") if isinstance(receipt.get("last_good"), dict) else receipt
    require(node.get("source_commit") == last_good["source_commit"],
            "retained last-good receipt names a different source commit")
    require(node.get("asset_sha256") == last_good["asset_sha256"],
            "retained last-good receipt asset digest disagrees with the retained manifest")
    require(node.get("manifest_sha256") == last_good["manifest_sha256"],
            "retained last-good receipt manifest digest disagrees with the retained manifest")
    return node


def verify_retained_rollback(manifest_path, archive_path, receipt_path):
    """Prove the retained rollback bytes match the retained v2 manifest pair.

    The archive is validated through the same path as ``validate-archive``: its
    sidecar archive receipt pins the archive hash and size, and the embedded
    manifest is re-validated against the extracted bytes. The canonical
    retained manifest must then be the same file the archive carries, so the
    manifest hash, artifact tree hash and source commit all agree. Missing
    bytes are refused outright; a legacy or unretained demo is never synthesized
    into a rollback archive.
    """
    manifest_path = Path(manifest_path)
    archive_path = Path(archive_path)
    last_good = read_last_good(manifest_path)
    require(archive_path.is_file(),
            f"retained last-good archive does not exist: {archive_path}")
    archived = validate_archive_files(archive_path, Path(receipt_path))
    require(archived["source_commit"] == last_good["source_commit"],
            "retained last-good archive source disagrees with the retained manifest")
    require(archived["manifest_sha256"] == last_good["manifest_sha256"],
            "retained last-good archive manifest disagrees with the retained manifest")
    require(archived["asset_sha256"] == last_good["asset_sha256"],
            "retained last-good archive artifact digest disagrees with the retained manifest")
    return last_good, {
        "path": str(archive_path),
        "sha256": archived["archive_sha256"],
        "manifest_sha256": archived["manifest_sha256"],
        "asset_sha256": archived["asset_sha256"],
        "demo_version": archived["demo_stamp"]["version"],
    }


def verify_promotion(args):
    """Pure/offline promotion verification over a v2 archive and qualified receipt.

    No network fetch and no deployment: every input is a local file. The
    candidate archive, its receipt, the embedded manifest, the explicit Nightly
    receipt and the retained last-good manifest/archive/receipt trio must all
    agree before this reports ``promote``. Any disagreement raises
    ``ArtifactError``; in particular the retained rollback bytes are re-hashed
    here, so a missing or mismatched last-good archive fails closed instead of
    being assumed.
    """
    source_commit = args.source_commit
    require(isinstance(source_commit, str) and SHA.fullmatch(source_commit),
            "source commit must be a full 40-hex SHA")
    require(args.last_good_manifest, "--last-good-manifest is required for promotion")
    require(args.last_good_archive, "--last-good-archive is required for promotion")
    require(args.last_good_archive_receipt,
            "--last-good-archive-receipt is required for promotion")

    archive_path = Path(args.archive)
    archive = validate_archive_files(archive_path, Path(args.receipt))
    require(archive["source_commit"] == source_commit,
            f"archive source {archive['source_commit']} is not expected {source_commit}")

    nightly = require_qualified_nightly(
        normalize_nightly(read_json(args.nightly_receipt)))
    require(nightly["commit"] == source_commit,
            f"candidate source {source_commit} is not the Nightly revision {nightly['commit']}")
    require(archive["nightly_commit"] == nightly["commit"],
            "the packaged Nightly commit disagrees with the qualified receipt")
    require(archive["nightly_digest"] == nightly["digest"],
            "the packaged Nightly digest disagrees with the qualified receipt")

    packaged = normalize_nightly(archive["nightly_receipt"])
    require(packaged["receipt"] == nightly["receipt"],
            "the packaged Nightly receipt id disagrees with the qualified receipt")

    last_good, rollback_archive = verify_retained_rollback(
        args.last_good_manifest, args.last_good_archive, args.last_good_archive_receipt)
    require(last_good["source_commit"] != source_commit,
            "the last-good manifest must name a different source commit than the candidate")
    retained = None
    if args.last_good_receipt:
        retained = check_retained_receipt(read_json(args.last_good_receipt), last_good, rollback_archive)

    result = {
        "schema": VERIFICATION_SCHEMA,
        "verified_at": args.verified_at or utc_now(),
        "eligible": True,
        "action": "promote",
        "candidate": {
            "source_commit": source_commit,
            "archive_sha256": archive["archive_sha256"],
            "manifest_sha256": archive["manifest_sha256"],
            "asset_sha256": archive["asset_sha256"],
            "nightly_receipt": {
                "commit": nightly["commit"],
                "digest": nightly["digest"],
                "receipt": nightly["receipt"],
            },
        },
        "nightly": {**nightly, "source": str(args.nightly_receipt)},
        "last_good": last_good,
        "rollback": {
            "strategy": "restore-retained-last-good",
            "last_good": last_good,
            "archive": rollback_archive,
            "receipt_checked": retained is not None,
        },
        "note": ("Offline verification only. No live Nightly fetch, no deployment; "
                 "the swap still must re-run recheck against the live index."),
    }
    if args.output:
        write_json(args.output, result)
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def ancestor_relation(first, second):
    """Describe a git relationship by the first commit, or unknown."""
    if first == second:
        return "same"
    try:
        ahead = subprocess.run(["git", "merge-base", "--is-ancestor", first, second],
                               check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        behind = subprocess.run(["git", "merge-base", "--is-ancestor", second, first],
                                check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except OSError:
        return "unknown"
    if ahead.returncode == 0:
        return "first_older"
    if behind.returncode == 0:
        return "first_newer"
    if ahead.returncode == 1 and behind.returncode == 1:
        return "diverged"
    return "unknown"


def recheck(args):
    manifest_path = Path(args.manifest)
    if args.artifact:
        require(Path(args.artifact).is_dir(), f"artifact directory does not exist: {args.artifact}")
    manifest = read_manifest(manifest_path)
    # The source identity, including structured CI evidence, is validated even
    # when recheck runs without the artifact bytes.
    _, candidate_commit = manifest_source(manifest)
    manifest_validation = validate_manifest(
        manifest_path, args.artifact) if args.artifact else None
    recorded = manifest_nightly(manifest)
    live, live_source = load_nightly(args.nightly_receipt, args.nightly_url)
    checked_at = args.checked_at or utc_now()

    eligible = False
    if live["state"] != "final" or live["promoted"] is not True:
        reason = "The live Nightly receipt is not a final promoted revision."
    elif live["commit"] == candidate_commit:
        if recorded["commit"] == candidate_commit and recorded["digest"] != live["digest"]:
            reason = ("The live Nightly commit matches, but its digest differs from the receipt "
                      "packaged with this artifact.")
        else:
            eligible = True
            reason = "The candidate source is still the live Nightly commit."
    else:
        relation = ancestor_relation(candidate_commit, live["commit"])
        if relation == "first_older":
            reason = "The live Nightly advanced to a newer commit; this candidate is stale."
        elif relation == "first_newer":
            reason = ("The candidate source is newer than the live Nightly; wait for the verified "
                      "Nightly publication before promoting.")
        elif relation == "diverged":
            reason = "The candidate source and the live Nightly have diverged."
        else:
            reason = "The candidate source is not the live Nightly commit and ancestry is unavailable."

    last_good = None
    if args.last_good_manifest:
        previous = read_manifest(args.last_good_manifest)
        _, previous_commit = manifest_source(previous)
        previous_nightly = manifest_nightly(previous)
        last_good = {
            "source_commit": previous_commit,
            "asset_sha256": previous["artifact"]["asset_sha256"],
            "manifest_sha256": sha256_file(args.last_good_manifest),
            "nightly_commit": previous_nightly["commit"],
        }
        if eligible and previous_commit != candidate_commit:
            relation = ancestor_relation(previous_commit, candidate_commit)
            if relation != "first_older":
                eligible = False
                reason = "The candidate does not descend from the retained last-good artifact."
    else:
        last_good = {
            "source_commit": live["commit"],
            "asset_sha256": None,
            "manifest_sha256": None,
            "nightly_commit": live["commit"],
            "retained_manifest": False,
        }

    result = {
        "schema": RECHECK_SCHEMA,
        "checked_at": checked_at,
        "candidate": {
            "source_commit": candidate_commit,
            "asset_sha256": manifest["artifact"]["asset_sha256"],
            "manifest_sha256": sha256_file(manifest_path),
            "nightly_receipt": recorded,
        },
        "live_nightly": {**live, "source": live_source},
        "eligible": eligible,
        "reason": reason,
        "last_good": last_good,
        "promotion": {
            "action": "promote" if eligible else "hold",
            "requires_retained_last_good": last_good is None or not last_good.get("manifest_sha256"),
            "note": "This command performs no deployment; a held candidate keeps the last-good artifact.",
        },
        "rollback": {
            "strategy": "restore-last-good-artifact",
            "candidate": {"source_commit": candidate_commit,
                          "asset_sha256": manifest["artifact"]["asset_sha256"]},
            "last_good": last_good,
            "instruction": ("Promote only an eligible manifest/archive pair. On a failed preview or "
                            "verification, restore the retained last-good archive and re-run validate "
                            "and this recheck; never rebuild a historical SHA as proof of its bytes."),
        },
    }
    if manifest_validation is not None:
        result["candidate"]["validation"] = manifest_validation
    output = Path(args.output) if args.output else None
    if output:
        write_json(output, result)
    print(json.dumps(result, indent=2, sort_keys=True))
    if args.require_eligible and not eligible:
        raise ArtifactError(f"candidate is not eligible for promotion: {reason}")
    return result


def nightly_receipt(args):
    receipt, source = load_nightly(args.receipt, args.url)
    result = {**receipt, "source": source}
    if args.expect_commit:
        require(receipt["commit"] == args.expect_commit,
                f"Nightly commit {receipt['commit']} is not expected {args.expect_commit}")
    if args.expect_digest:
        require(receipt["digest"] == args.expect_digest,
                f"Nightly digest {receipt['digest']} is not expected {args.expect_digest}")
    if args.output:
        write_json(args.output, result)
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def pin_channel_receipt(args):
    """Pin one immutable Nightly channel receipt as the demo receipt.

    Automatic packaging must not trust a mutable index or a fresh lookup. The
    publisher uploads ``channel-receipt-<sha>`` only after the live pair has
    been verified, so this helper requires that verified receipt to describe the
    same commit and digest it is pinned to. The numeric GitHub artifact id is
    retained as immutable provenance, while the canonical promotion receipt is
    the index semantic identity ``final-<sha>``; the two formats are kept
    separate so later promotion checks compare like with like.
    """
    document = read_json(args.receipt)
    require(isinstance(document, dict), "channel receipt must be a JSON object")
    node = document.get("receipt") if isinstance(document.get("receipt"), dict) else document
    require(node.get("channel") == "nightly",
            "channel receipt must name the nightly channel")
    require(node.get("verified") is True, "channel receipt must be verified")
    revision = node.get("revision")
    digest = node.get("digest")
    require(isinstance(revision, str) and SHA.fullmatch(revision),
            "channel receipt revision must be a full 40-hex commit")
    require(isinstance(digest, str) and DIGEST.fullmatch(digest),
            "channel receipt digest must be a sha256 digest")
    if args.expect_commit:
        require(revision == args.expect_commit,
                f"channel receipt is for {revision}, not {args.expect_commit}")
    if args.expect_digest:
        require(digest == args.expect_digest,
                f"channel receipt digest is {digest}, not {args.expect_digest}")
    seq = node.get("seq")
    require(isinstance(seq, int) and not isinstance(seq, bool) and seq >= 1,
            "channel receipt sequence must be a positive integer")
    registries = node.get("registries")
    require(isinstance(registries, dict) and registries,
            "channel receipt has no registry digests")
    for registry, recorded in registries.items():
        require(recorded == digest,
                f"channel receipt {registry} digest disagrees with the Nightly digest")
    run_ids = node.get("run_ids") if isinstance(node.get("run_ids"), dict) else {}
    if args.expect_publication_run:
        require(str(run_ids.get("publication")) == str(args.expect_publication_run),
                "channel receipt publication run is "
                f"{run_ids.get('publication')}, not {args.expect_publication_run}")
    artifact_id = (args.artifact_id or "").strip()
    require(artifact_id, "channel receipt needs the numeric GitHub artifact id")
    require(ARTIFACT_ID.fullmatch(artifact_id),
            "channel receipt GitHub artifact id must be a positive numeric id")
    receipt_id = f"final-{revision}"
    recorded_receipt = node.get("receipt")
    if recorded_receipt is not None:
        require(recorded_receipt == receipt_id,
                f"channel receipt names {recorded_receipt}, not {receipt_id}")
    result = {
        "channel": "nightly",
        "commit": revision,
        "digest": digest,
        "state": "final",
        "promoted": True,
        "receipt": receipt_id,
        "artifact_id": artifact_id,
        "source": str(args.receipt),
        "publication": {
            "run_id": run_ids.get("publication"),
            "artifact_id": artifact_id,
            "receipt": receipt_id,
            "seq": seq,
            "timestamp": node.get("timestamp"),
            "registries": sorted(registries),
        },
    }
    if args.output:
        write_json(args.output, result)
    print(json.dumps(result, indent=2, sort_keys=True))
    return result


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    nightly = commands.add_parser("nightly-receipt", help="Read and normalize the public Nightly receipt")
    nightly.add_argument("--receipt", help="Local version-index or receipt JSON")
    nightly.add_argument("--url", default=DEFAULT_NIGHTLY_URL)
    nightly.add_argument("--expect-commit")
    nightly.add_argument("--expect-digest")
    nightly.add_argument("--output")
    nightly.set_defaults(function=nightly_receipt)

    pinned = commands.add_parser(
        "pin-channel-receipt",
        help="Pin an immutable Nightly channel receipt for automatic packaging")
    pinned.add_argument("--receipt", required=True,
                        help="Downloaded channel-receipt-<sha> JSON")
    pinned.add_argument("--artifact-id", required=True,
                        help="Numeric GitHub artifact id of the immutable channel receipt")
    pinned.add_argument("--expect-commit")
    pinned.add_argument("--expect-digest")
    pinned.add_argument("--expect-publication-run")
    pinned.add_argument("--output", required=True)
    pinned.set_defaults(function=pin_channel_receipt)

    package_parser = commands.add_parser("package", help="Copy a built demo tree and write its manifest")
    package_parser.add_argument("--site", required=True)
    package_parser.add_argument("--output", required=True)
    package_parser.add_argument("--source-commit", required=True)
    package_parser.add_argument("--source-ref", default="refs/heads/main")
    package_parser.add_argument("--ci-workflow", default=CI_WORKFLOW,
                                help="Workflow that produced the exact-main CI run")
    package_parser.add_argument("--ci-run-id", required=True,
                                help="Exact CI workflow run id observed for the source commit")
    package_parser.add_argument("--ci-sha", required=True,
                                help="Full SHA that CI ran on; must equal --source-commit")
    package_parser.add_argument("--ci-event", required=True,
                                help="CI event; must be push")
    package_parser.add_argument("--ci-ref", required=True,
                                help="CI ref; must be refs/heads/main")
    package_parser.add_argument("--ci-status", required=True,
                                help="CI status; must be completed")
    package_parser.add_argument("--ci-conclusion", required=True,
                                help="CI conclusion; must be success")
    package_parser.add_argument("--nightly-receipt")
    package_parser.add_argument("--nightly-url", default=DEFAULT_NIGHTLY_URL)
    package_parser.add_argument("--captured-at")
    package_parser.add_argument("--run-id")
    package_parser.add_argument("--run-attempt")
    package_parser.add_argument("--workflow-ref")
    package_parser.add_argument("--replace", action="store_true")
    package_parser.set_defaults(function=package)

    validate = commands.add_parser("validate", help="Validate an artifact and its immutable manifest")
    validate.add_argument("--artifact", required=True)
    validate.add_argument("--manifest")
    validate.add_argument("--expect-source-commit")
    validate.add_argument("--expect-nightly-commit")
    validate.add_argument("--expect-nightly-digest")
    validate.add_argument("--require-nightly-match", action="store_true")
    validate.set_defaults(function=lambda args: print(json.dumps(validate_manifest(
        args.manifest or Path(args.artifact) / MANIFEST_NAME, args.artifact,
        expected_source=args.expect_source_commit,
        expect_nightly_commit=args.expect_nightly_commit,
        expect_nightly_digest=args.expect_nightly_digest,
        require_nightly_match=args.require_nightly_match), indent=2, sort_keys=True)))

    archive_parser = commands.add_parser("archive", help="Create a deterministic archive and receipt")
    archive_parser.add_argument("--artifact", required=True)
    archive_parser.add_argument("--output", required=True)
    archive_parser.add_argument("--receipt")
    archive_parser.set_defaults(function=archive)

    validate_archive_parser = commands.add_parser(
        "validate-archive", help="Validate an archive against its receipt and embedded manifest")
    validate_archive_parser.add_argument("--archive", required=True)
    validate_archive_parser.add_argument("--receipt", required=True)
    validate_archive_parser.set_defaults(function=validate_archive)

    recheck_parser = commands.add_parser(
        "recheck", help="Recheck the live Nightly and produce a promotion/rollback decision")
    recheck_parser.add_argument("--manifest", required=True)
    recheck_parser.add_argument("--artifact")
    recheck_parser.add_argument("--nightly-receipt")
    recheck_parser.add_argument("--nightly-url", default=DEFAULT_NIGHTLY_URL)
    recheck_parser.add_argument("--last-good-manifest")
    recheck_parser.add_argument("--checked-at")
    recheck_parser.add_argument("--require-eligible", action="store_true")
    recheck_parser.add_argument("--output")
    recheck_parser.set_defaults(function=recheck)

    verify_parser = commands.add_parser(
        "verify-promotion",
        help="Offline verification of a v2 archive, qualified Nightly receipt and retained rollback identity")
    verify_parser.add_argument("--archive", required=True)
    verify_parser.add_argument("--receipt", required=True,
                               help="Archive receipt written by the archive subcommand")
    verify_parser.add_argument("--source-commit", required=True,
                               help="Expected candidate source commit (external anchor)")
    verify_parser.add_argument("--nightly-receipt", required=True,
                               help="Explicit immutable Nightly receipt; never fetched")
    verify_parser.add_argument("--last-good-manifest", required=True,
                               help="Retained last-good v2 manifest used for rollback")
    verify_parser.add_argument("--last-good-archive", required=True,
                               help="Retained last-good v2 zip; its bytes are re-hashed, never rebuilt")
    verify_parser.add_argument("--last-good-archive-receipt", required=True,
                               help="Archive receipt written when the last-good zip was produced")
    verify_parser.add_argument("--last-good-receipt",
                               help="Optional receipt recorded when the last-good artifact was promoted")
    verify_parser.add_argument("--verified-at")
    verify_parser.add_argument("--output")
    verify_parser.set_defaults(function=verify_promotion)
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    try:
        args.function(args)
    except ArtifactError as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
