# SPDX-License-Identifier: MPL-2.0
"""Prepare a qualified Nightly upload and bind the returned version to its bytes.

The provider is injected. Its upload_static_version must upload the supplied
static files with SPA fallback and the supplied annotations, without activation,
and return the authenticated version creation result. Its version_identity must
read that version back from the same authenticated script. No live uploader,
credential lookup or command-line entry point is provided here.
"""

import json
from pathlib import Path, PureWindowsPath
import shutil
import tempfile
from uuid import UUID
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_artifact as artifact


def upload_qualified_version(qualification, source_commit, archive_path, receipt_path,
                             manifest_path, provider):
    """Upload one verified snapshot and return the ID consumed by promotion."""
    decision = promotion.validate_qualification(qualification, source_commit)
    # Verify and upload the same private snapshot even if a caller replaces its
    # input paths during this operation. The sidecar and qualification must
    # independently identify these bytes before the provider is invoked.
    with tempfile.TemporaryDirectory(prefix="public-demo-upload-") as temporary:
        snapshot = Path(temporary) / "candidate.zip"
        shutil.copyfile(archive_path, snapshot)
        promotion.require(artifact.sha256_file(snapshot) == decision["archive_sha256"],
                          "archive bytes disagree with qualification")
        with zipfile.ZipFile(snapshot) as bundle:
            names = bundle.namelist()
            promotion.require(len(set(names)) == len(names),
                              "candidate archive contains duplicate paths")
            for name in names:
                promotion.require(artifact.validate_relative_path(name) == name
                                  and not PureWindowsPath(name).drive
                                  and ":" not in name,
                                  "candidate archive contains a noncanonical path")
            promotion.require(artifact.MANIFEST_NAME in names, "archive has no packaged manifest")
            manifest_bytes = bundle.read(artifact.MANIFEST_NAME)
            promotion.require(manifest_bytes == Path(manifest_path).read_bytes(),
                              "separate manifest differs from the embedded manifest")
            validated = artifact.validate_archive_files(snapshot, Path(receipt_path))
            for field in ("source_commit", "archive_sha256", "manifest_sha256", "asset_sha256"):
                promotion.require(validated[field] == qualification["candidate"].get(field),
                                  f"verified {field} disagrees with qualification")
            nightly = artifact.require_qualified_nightly(
                artifact.normalize_nightly(validated["nightly_receipt"]))
            for field in ("commit", "digest", "receipt"):
                promotion.require(nightly[field] == qualification["candidate"]["nightly_receipt"].get(field),
                                  f"packaged Nightly {field} disagrees with qualification")
            files = {name: bundle.read(name) for name in names if name != artifact.MANIFEST_NAME}
            # Bind the provider input itself to every manifest entry. An
            # extraction filesystem can alias otherwise distinct ZIP names.
            entries = [{"path": name, "size": len(data), "sha256": artifact.sha256_bytes(data)}
                       for name, data in sorted(files.items())]
            promotion.require(entries == json.loads(manifest_bytes)["artifact"]["files"],
                              "upload files differ from the verified manifest entries")

    annotations = {"workers/message": promotion.version_message(
        validated["source_commit"], validated["archive_sha256"], validated["manifest_sha256"])}
    result = provider.upload_static_version(files, annotations)
    version_id = result.get("id") if isinstance(result, dict) else None
    try:
        canonical_id = str(UUID(version_id)) if isinstance(version_id, str) else None
    except ValueError:
        canonical_id = None
    promotion.require(canonical_id is not None and version_id == canonical_id,
                      "authenticated upload returned no canonical Workers version UUID")
    candidate = promotion._preflight_candidate(provider, version_id, decision)
    promotion.require(candidate["version_id"] == version_id,
                      "read-back version ID differs from the authenticated upload result")
    return version_id
