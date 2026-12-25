# SPDX-License-Identifier: MPL-2.0
"""Focused tests for the read-only public-demo artifact contract."""

import argparse
import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

from scripts import public_demo_artifact as artifact

ROOT = Path(__file__).resolve().parent.parent
COMMIT = "a" * 40
OTHER_COMMIT = "b" * 40
DIGEST = "sha256:" + "1" * 64
OTHER_DIGEST = "sha256:" + "2" * 64
VERSION = "public-demo-aaaaaaaaaaaa"


def version_index(commit=COMMIT, digest=DIGEST):
    return {
        "schema_version": 3,
        "channels": {
            "stable": {"commit": "c" * 40, "image": {"digest": "sha256:" + "3" * 64}},
            "nightly": {
                "display": "Nightly",
                "commit": commit,
                "image": {"digest": digest, "revision": commit},
                "promotion": {"state": "final", "promoted": True, "receipt": "final-" + commit},
            },
        },
    }


def write_gate_manifest(root, source=COMMIT, digest=None):
    gate = {
        "schema": artifact.GATE_SCHEMA,
        "sourceCommit": source,
        "buildProfile": artifact.PROFILE,
        "assetDigest": digest or artifact.gate_artifact_digest(root),
    }
    (Path(root) / artifact.GATE_MANIFEST_NAME).write_text(
        json.dumps(gate, indent=2) + "\n", encoding="utf-8")
    return gate


def write_demo_build(root, source=COMMIT, version=VERSION):
    root = Path(root)
    root.mkdir(parents=True, exist_ok=True)
    (root / "index.html").write_text("<html><body>demo</body></html>", encoding="utf-8")
    (root / "version.json").write_text(json.dumps({"version": version}) + "\n", encoding="utf-8")
    (root / "demo.json").write_text(json.dumps({
        "profile": artifact.PROFILE,
        "sourceRevision": source,
        "version": version,
        "fixtureVersion": 1,
    }) + "\n", encoding="utf-8")
    (root / "_app" / "immutable").mkdir(parents=True, exist_ok=True)
    (root / "_app" / "immutable" / "app.js").write_text(
        "export const demo = true;\n", encoding="utf-8")
    write_gate_manifest(root, source=source)


class PublicDemoArtifactTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.site = self.root / "site"
        write_demo_build(self.site)
        self.gate_digest = json.loads(
            (self.site / artifact.GATE_MANIFEST_NAME).read_text(encoding="utf-8"))["assetDigest"]
        self.receipt = self.root / "nightly.json"
        self.receipt.write_text(json.dumps(version_index()), encoding="utf-8")

    def tearDown(self):
        self.temporary.cleanup()

    def package_args(self, **overrides):
        values = {
            "site": str(self.site),
            "output": str(self.root / "artifact"),
            "source_commit": COMMIT,
            "source_ref": "refs/heads/main",
            "ci_workflow": "ci.yml",
            "ci_run_id": "1234567890",
            "ci_sha": COMMIT,
            "ci_event": "push",
            "ci_ref": "refs/heads/main",
            "ci_status": "completed",
            "ci_conclusion": "success",
            "nightly_receipt": str(self.receipt),
            "nightly_url": artifact.DEFAULT_NIGHTLY_URL,
            "captured_at": "2026-12-04T00:00:00Z",
            "run_id": "123",
            "run_attempt": "1",
            "workflow_ref": "refs/heads/main/.github/workflows/public-demo-artifact.yml",
            "replace": True,
        }
        values.update(overrides)
        return argparse.Namespace(**values)

    def validate_args(self, **overrides):
        values = {
            "artifact": str(self.root / "artifact"),
            "manifest": str(self.root / "artifact" / artifact.MANIFEST_NAME),
            "expect_source_commit": COMMIT,
            "expect_nightly_commit": COMMIT,
            "expect_nightly_digest": DIGEST,
            "require_nightly_match": False,
        }
        values.update(overrides)
        return argparse.Namespace(**values)

    def manifest(self):
        return json.loads((self.root / "artifact" / artifact.MANIFEST_NAME).read_text(encoding="utf-8"))

    def restamp_artifact_gate(self):
        # Re-sign the changed bytes while keeping the publication manifest's
        # file list stale, so validation reaches the packaging immutability check.
        artifact_root = self.root / "artifact"
        gate = write_gate_manifest(artifact_root, digest=artifact.gate_artifact_digest(
            artifact_root))
        manifest = self.manifest()
        manifest["gate_manifest"] = {
            "path": artifact.GATE_MANIFEST_NAME,
            "schema": artifact.GATE_SCHEMA,
            "source_commit": gate["sourceCommit"],
            "build_profile": gate["buildProfile"],
            "asset_sha256": gate["assetDigest"],
        }
        (artifact_root / artifact.MANIFEST_NAME).write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8")

    def test_package_writes_exact_immutable_manifest(self):
        result = artifact.package(self.package_args())
        manifest = self.manifest()
        self.assertEqual(manifest["schema"], "carbon-panel-public-demo-artifact/v2")
        self.assertEqual(result["source_commit"], COMMIT)
        self.assertEqual(manifest["build_profile"], artifact.PROFILE)
        self.assertEqual(manifest["build_selection"], artifact.BUILD_SELECTION)
        self.assertEqual(manifest["source"]["repository"], "https://github.com/carbon-mine/carbonpanel")
        self.assertEqual(manifest["source"]["commit"], COMMIT)
        self.assertEqual(manifest["source"]["ci"], {
            "workflow": "ci.yml",
            "run_id": "1234567890",
            "sha": COMMIT,
            "event": "push",
            "ref": "refs/heads/main",
            "status": "completed",
            "conclusion": "success",
        })
        self.assertEqual(manifest["nightly_receipt"]["commit"], COMMIT)
        self.assertTrue(manifest["nightly_receipt"]["matches_source"])
        self.assertEqual(manifest["gate_manifest"], {
            "path": artifact.GATE_MANIFEST_NAME,
            "schema": artifact.GATE_SCHEMA,
            "source_commit": COMMIT,
            "build_profile": artifact.PROFILE,
            "asset_sha256": self.gate_digest,
        })
        self.assertEqual(manifest["demo_stamp"], {
            "path": artifact.DEMO_STAMP_NAME,
            "profile": artifact.PROFILE,
            "source_revision": COMMIT,
            "version": VERSION,
        })
        self.assertEqual(manifest["artifact"]["base_path"], "")
        self.assertEqual(manifest["artifact"]["routing"], "spa-fallback")
        self.assertEqual(manifest["artifact"]["host_neutral"], True)
        self.assertEqual(manifest["distribution"]["artifact_name"], "public-demo-" + COMMIT)
        paths = [entry["path"] for entry in manifest["artifact"]["files"]]
        self.assertNotIn(artifact.MANIFEST_NAME, paths)
        self.assertIn(artifact.GATE_MANIFEST_NAME, paths)
        self.assertIn(artifact.DEMO_STAMP_NAME, paths)
        validated = artifact.validate_manifest(
            self.root / "artifact" / artifact.MANIFEST_NAME, self.root / "artifact",
            expected_source=COMMIT)
        self.assertTrue(validated["valid"])
        self.assertEqual(validated["asset_sha256"], manifest["artifact"]["asset_sha256"])
        self.assertEqual(validated["gate_manifest"], manifest["gate_manifest"])
        self.assertEqual(validated["demo_stamp"], manifest["demo_stamp"])
        self.assertEqual(result["manifest_sha256"], validated["manifest_sha256"])

    def test_validate_rejects_tampered_asset_and_extra_file(self):
        artifact.package(self.package_args())
        (self.root / "artifact" / "_app" / "immutable" / "app.js").write_text(
            "changed\n", encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "changed after demo-manifest"):
            artifact.validate_manifest(self.root / "artifact" / artifact.MANIFEST_NAME,
                                       self.root / "artifact")
        self.restamp_artifact_gate()
        with self.assertRaisesRegex(artifact.ArtifactError, "changed after packaging"):
            artifact.validate_manifest(self.root / "artifact" / artifact.MANIFEST_NAME,
                                       self.root / "artifact")

        artifact.package(self.package_args())
        (self.root / "artifact" / "extra.txt").write_text("extra\n", encoding="utf-8")
        self.restamp_artifact_gate()
        with self.assertRaisesRegex(artifact.ArtifactError, "changed after packaging"):
            artifact.validate_manifest(self.root / "artifact" / artifact.MANIFEST_NAME,
                                       self.root / "artifact")

    def test_validate_rejects_bad_profile_host_assumption_and_identity(self):
        artifact.package(self.package_args())
        manifest_path = self.root / "artifact" / artifact.MANIFEST_NAME
        manifest = self.manifest()
        manifest["artifact"]["base_path"] = "/demo"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "empty base path"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["artifact"]["base_path"] = ""
        manifest["build_profile"] = "production"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "build profile"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["build_profile"] = artifact.PROFILE
        manifest["build_selection"]["value"] = "public"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "build selection"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["build_selection"] = dict(artifact.BUILD_SELECTION)
        manifest["gate_manifest"]["source_commit"] = OTHER_COMMIT
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "gate identity"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

    def test_package_refuses_an_ordinary_build_or_missing_identity(self):
        ordinary = self.root / "ordinary-build"
        ordinary.mkdir()
        (ordinary / "index.html").write_text("<html>panel</html>", encoding="utf-8")
        (ordinary / "version.json").write_text('{"version":"panel"}\n', encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "demo.json"):
            artifact.package(self.package_args(site=str(ordinary)))

        (self.site / artifact.GATE_MANIFEST_NAME).unlink()
        with self.assertRaisesRegex(artifact.ArtifactError, "demo-manifest.json"):
            artifact.package(self.package_args())

    def test_package_rejects_mismatched_build_identity(self):
        gate_path = self.site / artifact.GATE_MANIFEST_NAME
        original = json.loads(gate_path.read_text(encoding="utf-8"))

        gate_path.write_text(json.dumps({**original, "sourceCommit": OTHER_COMMIT}),
                             encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "not expected"):
            artifact.package(self.package_args())

        gate_path.write_text(json.dumps({**original, "assetDigest": "0" * 64}),
                             encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "changed after demo-manifest"):
            artifact.package(self.package_args())

        gate_path.write_text(json.dumps(original), encoding="utf-8")
        stamp_path = self.site / artifact.DEMO_STAMP_NAME
        stamp = json.loads(stamp_path.read_text(encoding="utf-8"))
        stamp_path.write_text(json.dumps({**stamp, "sourceRevision": OTHER_COMMIT}),
                              encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "not expected"):
            artifact.package(self.package_args())

        stamp_path.write_text(json.dumps({**stamp, "version": "other"}), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "version disagrees"):
            artifact.package(self.package_args())

    def test_package_rejects_already_packaged_site_and_unreplaced_output(self):
        (self.site / artifact.MANIFEST_NAME).write_text("{}\n", encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "already contains"):
            artifact.package(self.package_args())
        (self.site / artifact.MANIFEST_NAME).unlink()

        artifact.package(self.package_args())
        with self.assertRaisesRegex(artifact.ArtifactError, "already exists"):
            artifact.package(self.package_args(replace=False))

    def test_package_accepts_candidate_ahead_of_nightly_but_not_as_promotable(self):
        receipt = self.root / "older-nightly.json"
        receipt.write_text(json.dumps(version_index(commit=OTHER_COMMIT, digest=OTHER_DIGEST)),
                           encoding="utf-8")
        artifact.package(self.package_args(nightly_receipt=str(receipt)))
        manifest = self.manifest()
        self.assertFalse(manifest["nightly_receipt"]["matches_source"])
        with self.assertRaisesRegex(artifact.ArtifactError, "not the published Nightly"):
            artifact.validate_manifest(self.root / "artifact" / artifact.MANIFEST_NAME,
                                       self.root / "artifact", require_nightly_match=True)

    def test_package_rejects_short_sha_and_non_main_ref(self):
        with self.assertRaisesRegex(artifact.ArtifactError, "full 40-hex"):
            artifact.package(self.package_args(source_commit="a" * 7))
        with self.assertRaisesRegex(artifact.ArtifactError, "trusted main ref"):
            artifact.package(self.package_args(source_ref="refs/tags/carbonpanel-v2.1.0"))

    def test_package_rejects_missing_or_malformed_ci_identity(self):
        for field, message in (
            ("ci_run_id", "run_id must be a positive workflow run id"),
            ("ci_sha", "sha must be a full 40-hex commit"),
            ("ci_event", "event must be push"),
            ("ci_ref", "ref must be refs/heads/main"),
            ("ci_status", "status must be completed"),
            ("ci_conclusion", "conclusion must be success"),
        ):
            with self.subTest(field=field):
                with self.assertRaisesRegex(artifact.ArtifactError, message):
                    artifact.package(self.package_args(**{field: ""}))

    def test_package_rejects_ci_sha_mismatch_and_failed_conclusion(self):
        with self.assertRaisesRegex(artifact.ArtifactError, "does not match source commit"):
            artifact.package(self.package_args(ci_sha=OTHER_COMMIT))
        with self.assertRaisesRegex(artifact.ArtifactError, "conclusion must be success"):
            artifact.package(self.package_args(ci_conclusion="failure"))
        with self.assertRaisesRegex(artifact.ArtifactError, "event must be push"):
            artifact.package(self.package_args(ci_event="pull_request"))

    def test_manifest_read_rejects_tampered_ci_identity(self):
        artifact.package(self.package_args())
        manifest_path = self.root / "artifact" / artifact.MANIFEST_NAME
        manifest = self.manifest()
        del manifest["source"]["ci"]
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "source.ci must be an object"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["source"]["ci"] = {
            "workflow": "ci.yml",
            "event": "push",
            "branch": "main",
            "status": "completed",
            "conclusion": "success",
        }
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "source.ci must contain exactly"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["source"]["ci"] = {
            "workflow": "ci.yml",
            "run_id": "1234567890",
            "sha": OTHER_COMMIT,
            "event": "push",
            "ref": "refs/heads/main",
            "status": "completed",
            "conclusion": "success",
        }
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "does not match source commit"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")

        manifest["source"]["ci"]["sha"] = COMMIT
        manifest["source"]["ci"]["conclusion"] = "failure"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "conclusion must be success"):
            artifact.validate_manifest(manifest_path, self.root / "artifact")
        with self.assertRaisesRegex(artifact.ArtifactError, "conclusion must be success"):
            artifact.recheck(self.recheck_args(artifact=None))
        with self.assertRaisesRegex(artifact.ArtifactError, "conclusion must be success"):
            artifact.archive(argparse.Namespace(
                artifact=str(self.root / "artifact"),
                output=str(self.root / "tampered.zip"),
                receipt=str(self.root / "tampered.json")))

    def test_nightly_receipt_parses_index_and_rejects_bad_digest(self):
        receipt = artifact.nightly_receipt(argparse.Namespace(
            receipt=str(self.receipt), url=None, expect_commit=COMMIT,
            expect_digest=DIGEST, output=None))
        self.assertEqual(receipt["commit"], COMMIT)
        bad = self.root / "bad.json"
        bad.write_text(json.dumps(version_index(digest="sha256:not-a-digest")), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "sha256 digest"):
            artifact.nightly_receipt(argparse.Namespace(
                receipt=str(bad), url=None, expect_commit=None,
                expect_digest=None, output=None))

    def test_archive_is_deterministic_and_pins_manifest(self):
        artifact.package(self.package_args())
        first = artifact.archive(argparse.Namespace(
            artifact=str(self.root / "artifact"), output=str(self.root / "first.zip"),
            receipt=str(self.root / "first.json")))
        second = artifact.archive(argparse.Namespace(
            artifact=str(self.root / "artifact"), output=str(self.root / "second.zip"),
            receipt=str(self.root / "second.json")))
        self.assertEqual(first["archive"]["sha256"], second["archive"]["sha256"])
        result = artifact.validate_archive(argparse.Namespace(
            archive=str(self.root / "first.zip"), receipt=str(self.root / "first.json")))
        self.assertTrue(result["valid"])
        self.assertEqual(result["source_commit"], COMMIT)
        self.assertEqual(result["gate_manifest"], self.manifest()["gate_manifest"])
        with __import__("zipfile").ZipFile(self.root / "first.zip") as bundle:
            self.assertIn(artifact.MANIFEST_NAME, bundle.namelist())
            self.assertIn(artifact.GATE_MANIFEST_NAME, bundle.namelist())

    def test_validate_archive_detects_archive_tampering(self):
        artifact.package(self.package_args())
        artifact.archive(argparse.Namespace(
            artifact=str(self.root / "artifact"), output=str(self.root / "bundle.zip"),
            receipt=str(self.root / "bundle.json")))
        with open(self.root / "bundle.zip", "ab") as stream:
            stream.write(b"tamper")
        with self.assertRaisesRegex(artifact.ArtifactError, "archive hash"):
            artifact.validate_archive(argparse.Namespace(
                archive=str(self.root / "bundle.zip"), receipt=str(self.root / "bundle.json")))

    def recheck_args(self, **overrides):
        values = {
            "manifest": str(self.root / "artifact" / artifact.MANIFEST_NAME),
            "artifact": str(self.root / "artifact"),
            "nightly_receipt": str(self.receipt),
            "nightly_url": artifact.DEFAULT_NIGHTLY_URL,
            "last_good_manifest": None,
            "checked_at": "2026-12-04T00:00:00Z",
            "require_eligible": False,
            "output": str(self.root / "recheck.json"),
        }
        values.update(overrides)
        return argparse.Namespace(**values)

    def test_recheck_marks_matching_live_nightly_eligible(self):
        artifact.package(self.package_args())
        result = artifact.recheck(self.recheck_args())
        self.assertTrue(result["eligible"])
        self.assertEqual(result["promotion"]["action"], "promote")
        self.assertEqual(result["live_nightly"]["commit"], COMMIT)
        self.assertTrue((self.root / "recheck.json").is_file())

    def test_recheck_holds_stale_candidate_and_requires_last_good(self):
        artifact.package(self.package_args())
        stale = self.root / "stale-nightly.json"
        stale.write_text(json.dumps(version_index(commit=OTHER_COMMIT, digest=OTHER_DIGEST)),
                         encoding="utf-8")
        with patch.object(artifact, "ancestor_relation", return_value="first_older"):
            result = artifact.recheck(self.recheck_args(nightly_receipt=str(stale)))
        self.assertFalse(result["eligible"])
        self.assertEqual(result["promotion"]["action"], "hold")
        self.assertIn("stale", result["reason"])
        self.assertTrue(result["promotion"]["requires_retained_last_good"])
        with self.assertRaisesRegex(artifact.ArtifactError, "not eligible"):
            with patch.object(artifact, "ancestor_relation", return_value="first_older"):
                artifact.recheck(self.recheck_args(nightly_receipt=str(stale),
                                                   require_eligible=True))

    def test_recheck_fails_closed_when_the_artifact_is_missing(self):
        artifact.package(self.package_args())
        shutil.rmtree(self.root / "artifact")
        with self.assertRaisesRegex(artifact.ArtifactError, "does not exist"):
            artifact.recheck(self.recheck_args())

    def test_recheck_holds_an_unpromoted_live_receipt(self):
        artifact.package(self.package_args())
        candidate = version_index()
        candidate["channels"]["nightly"]["promotion"] = {"state": "candidate", "promoted": False}
        receipt = self.root / "candidate-nightly.json"
        receipt.write_text(json.dumps(candidate), encoding="utf-8")
        result = artifact.recheck(self.recheck_args(nightly_receipt=str(receipt)))
        self.assertFalse(result["eligible"])
        self.assertIn("not a final promoted revision", result["reason"])

    def test_recheck_rejects_digest_drift_for_same_commit(self):
        artifact.package(self.package_args())
        manifest_path = self.root / "artifact" / artifact.MANIFEST_NAME
        manifest = self.manifest()
        manifest["nightly_receipt"]["digest"] = OTHER_DIGEST
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        result = artifact.recheck(self.recheck_args(artifact=None))
        self.assertFalse(result["eligible"])
        self.assertIn("digest differs", result["reason"])

    def test_recheck_requires_candidate_to_descend_from_retained_last_good(self):
        artifact.package(self.package_args())
        previous = self.root / "previous-manifest.json"
        previous.write_text(json.dumps({
            "schema": artifact.SCHEMA,
            "build_profile": artifact.PROFILE,
            "source": {
                "commit": OTHER_COMMIT,
                "ref": "refs/heads/main",
                "ci": {
                    "workflow": "ci.yml",
                    "run_id": "9876543210",
                    "sha": OTHER_COMMIT,
                    "event": "push",
                    "ref": "refs/heads/main",
                    "status": "completed",
                    "conclusion": "success",
                },
            },
            "nightly_receipt": {"commit": OTHER_COMMIT, "digest": OTHER_DIGEST},
            "artifact": {"asset_sha256": "sha256:" + "4" * 64},
        }), encoding="utf-8")
        with patch.object(artifact, "ancestor_relation", return_value="first_newer"):
            result = artifact.recheck(self.recheck_args(last_good_manifest=str(previous)))
        self.assertFalse(result["eligible"])
        self.assertIn("does not descend", result["reason"])
        self.assertEqual(result["last_good"]["source_commit"], OTHER_COMMIT)

    def test_recheck_refuses_a_v1_last_good_manifest(self):
        artifact.package(self.package_args())
        previous = self.root / "v1-manifest.json"
        manifest = self.manifest()
        manifest["schema"] = "carbon-panel-public-demo-artifact/v1"
        previous.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "manifest schema must be"):
            artifact.recheck(self.recheck_args(last_good_manifest=str(previous)))

    def verify_args(self, **overrides):
        values = {
            "archive": str(self.root / "bundle.zip"),
            "receipt": str(self.root / "bundle.json"),
            "source_commit": COMMIT,
            "nightly_receipt": str(self.receipt),
            "last_good_manifest": str(self.root / "previous-artifact" / artifact.MANIFEST_NAME),
            "last_good_archive": str(self.root / "previous.zip"),
            "last_good_archive_receipt": str(self.root / "previous-archive.json"),
            "last_good_receipt": None,
            "verified_at": "2026-12-10T00:00:00Z",
            "output": str(self.root / "verification.json"),
        }
        values.update(overrides)
        return argparse.Namespace(**values)

    def write_last_good(self):
        # A real retained v2 artifact: package and archive a different commit so
        # the rollback bytes can be re-hashed rather than assumed.
        site = self.root / "previous-site"
        write_demo_build(site, source=OTHER_COMMIT)
        nightly = self.root / "previous-nightly.json"
        nightly.write_text(json.dumps(version_index(commit=OTHER_COMMIT, digest=OTHER_DIGEST)),
                           encoding="utf-8")
        output = self.root / "previous-artifact"
        artifact.package(self.package_args(
            site=str(site), output=str(output), source_commit=OTHER_COMMIT,
            ci_sha=OTHER_COMMIT, ci_run_id="9876543210",
            nightly_receipt=str(nightly)))
        packed = artifact.archive(argparse.Namespace(
            artifact=str(output), output=str(self.root / "previous.zip"),
            receipt=str(self.root / "previous-archive.json")))
        path = output / artifact.MANIFEST_NAME
        receipt = {
            "schema": "carbon-panel-public-demo-promotion/v1",
            "action": "promote",
            "source_commit": OTHER_COMMIT,
            "asset_sha256": packed["artifact"]["asset_sha256"],
            "manifest_sha256": packed["manifest"]["sha256"],
        }
        receipt_path = self.root / "previous-receipt.json"
        receipt_path.write_text(json.dumps(receipt), encoding="utf-8")
        return path, receipt_path, receipt

    def write_promotion_archive(self):
        artifact.package(self.package_args())
        return artifact.archive(argparse.Namespace(
            artifact=str(self.root / "artifact"),
            output=str(self.root / "bundle.zip"),
            receipt=str(self.root / "bundle.json")))

    def write_nightly_variant(self, name, **changes):
        index = version_index()
        index["channels"]["nightly"].update(changes)
        path = self.root / name
        path.write_text(json.dumps(index), encoding="utf-8")
        return path

    def channel_receipt(self, name="channel-receipt.json", **changes):
        receipt = {
            "channel": "nightly",
            "revision": COMMIT,
            "digest": DIGEST,
            "docs_artifact_hash": "docs-hash",
            "docs_commit": COMMIT,
            "docs_digest": DIGEST,
            "registries": {
                "docker.io/athndev/carbonpanel": DIGEST,
                "ghcr.io/athndev/carbonpanel": DIGEST,
            },
            "before": {"commit": OTHER_COMMIT, "digest": OTHER_DIGEST},
            "marker_urls": {"index": "https://carbonpanel.dev/version-index.json"},
            "run_ids": {"publication": "48452941845", "ci": "16358367900"},
            "seq": 12,
            "timestamp": "2026-12-10T00:00:00Z",
            "verified": True,
        }
        receipt.update(changes)
        path = self.root / name
        path.write_text(json.dumps(receipt), encoding="utf-8")
        return path

    def pin_args(self, **overrides):
        values = {
            "receipt": str(self.root / "channel-receipt.json"),
            "artifact_id": "16358367907",
            "expect_commit": COMMIT,
            "expect_digest": DIGEST,
            "expect_publication_run": "48452941845",
            "output": str(self.root / "pinned-nightly.json"),
        }
        values.update(overrides)
        return argparse.Namespace(**values)

    def test_pin_channel_receipt_separates_artifact_id_from_receipt_id(self):
        self.channel_receipt()
        result = artifact.pin_channel_receipt(self.pin_args())
        self.assertEqual(result["channel"], "nightly")
        self.assertEqual(result["commit"], COMMIT)
        self.assertEqual(result["digest"], DIGEST)
        self.assertEqual(result["state"], "final")
        self.assertTrue(result["promoted"])
        self.assertEqual(result["receipt"], "final-" + COMMIT)
        self.assertEqual(result["artifact_id"], "16358367907")
        self.assertEqual(result["publication"]["run_id"], "48452941845")
        self.assertEqual(result["publication"]["artifact_id"], "16358367907")
        self.assertEqual(result["publication"]["receipt"], "final-" + COMMIT)
        written = json.loads((self.root / "pinned-nightly.json").read_text(encoding="utf-8"))
        self.assertEqual(written, result)

    def test_pin_channel_receipt_refuses_conflicting_semantic_receipt(self):
        self.channel_receipt(receipt="final-" + OTHER_COMMIT)
        with self.assertRaisesRegex(artifact.ArtifactError,
                                    "channel receipt names"):
            artifact.pin_channel_receipt(self.pin_args())

    def test_nightly_receipt_keeps_numeric_provenance_out_of_receipt_id(self):
        document = version_index()
        document["channels"]["nightly"]["artifact_id"] = "16358367907"
        path = self.root / "with-provenance.json"
        path.write_text(json.dumps(document), encoding="utf-8")
        receipt = artifact.nightly_receipt(argparse.Namespace(
            receipt=str(path), url=None, expect_commit=COMMIT,
            expect_digest=DIGEST, output=None))
        self.assertEqual(receipt["receipt"], "final-" + COMMIT)
        self.assertEqual(receipt["artifact_id"], "16358367907")
        document["channels"]["nightly"]["artifact_id"] = "16358367907x"
        path.write_text(json.dumps(document), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "positive numeric id"):
            artifact.nightly_receipt(argparse.Namespace(
                receipt=str(path), url=None, expect_commit=None,
                expect_digest=None, output=None))

    def test_pin_channel_receipt_refuses_unqualified_or_mismatched_evidence(self):
        cases = (
            ({"channel": "stable"}, "nightly channel"),
            ({"verified": False}, "must be verified"),
            ({"revision": OTHER_COMMIT}, "channel receipt is for"),
            ({"digest": OTHER_DIGEST}, "channel receipt digest is"),
            ({"seq": 0}, "positive integer"),
            ({"registries": {}}, "no registry digests"),
            ({"registries": {"docker.io/athndev/carbonpanel": OTHER_DIGEST}},
             "disagrees with the Nightly digest"),
            ({"run_ids": {"publication": "1"}}, "publication run"),
        )
        for change, message in cases:
            with self.subTest(change=change):
                path = self.channel_receipt("variant.json", **change)
                with self.assertRaises(artifact.ArtifactError) as caught:
                    artifact.pin_channel_receipt(self.pin_args(receipt=str(path)))
                self.assertIn(message, str(caught.exception))

        self.channel_receipt()
        with self.assertRaisesRegex(artifact.ArtifactError,
                                    "needs the numeric GitHub artifact id"):
            artifact.pin_channel_receipt(self.pin_args(artifact_id="  "))
        with self.assertRaisesRegex(artifact.ArtifactError,
                                    "positive numeric id"):
            artifact.pin_channel_receipt(self.pin_args(artifact_id="16358367907x"))

    def test_pinned_channel_receipt_packages_and_verifies_for_promotion(self):
        self.channel_receipt()
        pinned = self.root / "pinned-nightly.json"
        artifact.pin_channel_receipt(self.pin_args(output=str(pinned)))
        artifact.package(self.package_args(nightly_receipt=str(pinned)))
        artifact.archive(argparse.Namespace(
            artifact=str(self.root / "artifact"),
            output=str(self.root / "bundle.zip"),
            receipt=str(self.root / "bundle.json")))
        _, retained_path, _ = self.write_last_good()
        result = artifact.verify_promotion(self.verify_args(
            nightly_receipt=str(pinned), last_good_receipt=str(retained_path)))
        self.assertTrue(result["eligible"])
        self.assertEqual(result["candidate"]["nightly_receipt"]["receipt"],
                         "final-" + COMMIT)
        self.assertEqual(result["candidate"]["nightly_receipt"]["commit"], COMMIT)
        self.assertEqual(result["candidate"]["nightly_receipt"]["digest"], DIGEST)
        manifest = json.loads(
            (self.root / "artifact" / artifact.MANIFEST_NAME).read_text(encoding="utf-8"))
        self.assertEqual(manifest["nightly_receipt"]["receipt"], "final-" + COMMIT)
        self.assertEqual(manifest["nightly_receipt"]["artifact_id"], "16358367907")

    def test_verify_promotion_accepts_v2_archive_and_qualified_receipt(self):
        packed = self.write_promotion_archive()
        _, receipt_path, retained = self.write_last_good()
        result = artifact.verify_promotion(self.verify_args(last_good_receipt=str(receipt_path)))
        self.assertTrue(result["eligible"])
        self.assertEqual(result["action"], "promote")
        self.assertEqual(result["candidate"]["source_commit"], COMMIT)
        self.assertEqual(result["candidate"]["archive_sha256"], packed["archive"]["sha256"])
        self.assertEqual(result["candidate"]["nightly_receipt"]["receipt"], "final-" + COMMIT)
        self.assertEqual(result["last_good"]["source_commit"], OTHER_COMMIT)
        self.assertEqual(result["last_good"]["manifest_sha256"], retained["manifest_sha256"])
        self.assertEqual(result["rollback"]["archive"]["sha256"],
                         artifact.sha256_file(self.root / "previous.zip"))
        self.assertEqual(result["rollback"]["archive"]["manifest_sha256"],
                         retained["manifest_sha256"])
        self.assertTrue(result["rollback"]["receipt_checked"])
        self.assertTrue((self.root / "verification.json").is_file())

    def test_verify_promotion_refuses_unqualified_nightly_receipts(self):
        self.write_promotion_archive()
        self.write_last_good()
        for promotion, message in (
            ({"state": "candidate", "promoted": False}, "state must be final"),
            ({"state": "final", "promoted": False}, "recorded as promoted"),
            ({"state": "final", "promoted": True}, "qualified receipt id"),
            ({"state": "final", "promoted": True, "receipt": "  "}, "qualified receipt id"),
        ):
            with self.subTest(promotion=promotion):
                path = self.write_nightly_variant(
                    "variant.json", promotion=promotion)
                with self.assertRaisesRegex(artifact.ArtifactError, message):
                    artifact.verify_promotion(self.verify_args(nightly_receipt=str(path)))

    def test_verify_promotion_refuses_a_nightly_that_names_another_commit(self):
        self.write_promotion_archive()
        self.write_last_good()
        other = self.write_nightly_variant(
            "other-nightly.json", commit=OTHER_COMMIT,
            image={"digest": OTHER_DIGEST, "revision": OTHER_COMMIT})
        with self.assertRaisesRegex(artifact.ArtifactError, "is not the Nightly revision"):
            artifact.verify_promotion(self.verify_args(nightly_receipt=str(other)))

    def test_verify_promotion_refuses_packaged_receipt_drift(self):
        self.write_promotion_archive()
        self.write_last_good()
        drifted = self.write_nightly_variant(
            "drifted.json", image={"digest": OTHER_DIGEST, "revision": COMMIT})
        with self.assertRaisesRegex(artifact.ArtifactError, "packaged Nightly digest"):
            artifact.verify_promotion(self.verify_args(nightly_receipt=str(drifted)))

        rebound = self.write_nightly_variant(
            "rebound.json", promotion={"state": "final", "promoted": True,
                                       "receipt": "final-elsewhere"})
        with self.assertRaisesRegex(artifact.ArtifactError, "receipt id disagrees"):
            artifact.verify_promotion(self.verify_args(nightly_receipt=str(rebound)))

    def test_verify_promotion_refuses_retained_receipt_identity_drift(self):
        self.write_promotion_archive()
        _, receipt_path, retained = self.write_last_good()
        for field in ("source_commit", "asset_sha256", "manifest_sha256"):
            with self.subTest(field=field):
                drifted = dict(retained)
                drifted[field] = "c" * 40 if field == "source_commit" else "sha256:" + "5" * 64
                receipt_path.write_text(json.dumps(drifted), encoding="utf-8")
                with self.assertRaisesRegex(artifact.ArtifactError,
                                            "retained last-good receipt"):
                    artifact.verify_promotion(
                        self.verify_args(last_good_receipt=str(receipt_path)))

    def test_verify_promotion_requires_retained_archive_bytes(self):
        self.write_promotion_archive()
        self.write_last_good()
        archive_path = self.root / "previous.zip"
        archive_path.unlink()
        with self.assertRaisesRegex(artifact.ArtifactError,
                                    "retained last-good archive does not exist"):
            artifact.verify_promotion(self.verify_args())
        self.assertFalse(archive_path.exists(),
                         "verification must not synthesize a rollback archive")

    def test_verify_promotion_requires_retained_archive_flags(self):
        self.write_promotion_archive()
        self.write_last_good()
        for field, message in (
            ("last_good_archive", "--last-good-archive is required"),
            ("last_good_archive_receipt", "--last-good-archive-receipt is required"),
        ):
            with self.subTest(field=field):
                with self.assertRaisesRegex(artifact.ArtifactError, message):
                    artifact.verify_promotion(self.verify_args(**{field: None}))

    def test_verify_promotion_refuses_retained_archive_tampering(self):
        self.write_promotion_archive()
        self.write_last_good()
        with open(self.root / "previous.zip", "ab") as stream:
            stream.write(b"tamper")
        with self.assertRaisesRegex(artifact.ArtifactError, "archive hash disagrees"):
            artifact.verify_promotion(self.verify_args())

    def test_verify_promotion_refuses_retained_manifest_drift(self):
        self.write_promotion_archive()
        manifest_path, _, _ = self.write_last_good()
        manifest = json.loads(Path(manifest_path).read_text(encoding="utf-8"))
        # Same identity, different bytes: the retained archive pins the original
        # manifest hash, so the separately retained manifest must stay identical.
        Path(manifest_path).write_text(json.dumps(manifest, indent=4) + "\n", encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "archive manifest disagrees"):
            artifact.verify_promotion(self.verify_args())

    def test_verify_promotion_refuses_archive_for_another_commit(self):
        self.write_promotion_archive()
        self.write_last_good()
        # The candidate archive cannot double as the retained rollback pair.
        with self.assertRaisesRegex(artifact.ArtifactError, "archive source disagrees"):
            artifact.verify_promotion(self.verify_args(
                last_good_archive=str(self.root / "bundle.zip"),
                last_good_archive_receipt=str(self.root / "bundle.json")))

    def test_verify_promotion_refuses_tampered_archive_and_reused_last_good(self):
        self.write_promotion_archive()
        self.write_last_good()
        with open(self.root / "bundle.zip", "ab") as stream:
            stream.write(b"tamper")
        with self.assertRaisesRegex(artifact.ArtifactError, "archive hash"):
            artifact.verify_promotion(self.verify_args())

        self.write_promotion_archive()
        with self.assertRaisesRegex(artifact.ArtifactError, "different source commit"):
            artifact.verify_promotion(self.verify_args(
                last_good_manifest=str(self.root / "artifact" / artifact.MANIFEST_NAME),
                last_good_archive=str(self.root / "bundle.zip"),
                last_good_archive_receipt=str(self.root / "bundle.json")))

    def test_promotion_preflight_holds_a_stale_or_invalid_live_nightly(self):
        self.write_promotion_archive()
        live = self.root / "live-nightly.json"
        live.write_text(json.dumps(version_index(commit=OTHER_COMMIT, digest=OTHER_DIGEST)),
                        encoding="utf-8")
        with patch.object(artifact, "ancestor_relation", return_value="first_older"):
            stale = artifact.recheck(self.recheck_args(nightly_receipt=str(live)))
        self.assertFalse(stale["eligible"])
        self.assertEqual(stale["promotion"]["action"], "hold")
        self.assertIn("stale", stale["reason"])
        with self.assertRaisesRegex(artifact.ArtifactError, "not eligible"):
            with patch.object(artifact, "ancestor_relation", return_value="first_older"):
                artifact.recheck(self.recheck_args(
                    nightly_receipt=str(live), require_eligible=True))

        invalid = version_index()
        invalid["channels"]["nightly"]["promotion"] = {
            "state": "final", "promoted": True, "receipt": "final-elsewhere"}
        live.write_text(json.dumps(invalid), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "receipt id disagrees"):
            artifact.verify_promotion(self.verify_args(nightly_receipt=str(live)))

    def test_workflow_uses_the_demo_profile_and_stays_read_only(self):
        workflow = (ROOT / ".github" / "workflows" / "public-demo-artifact.yml").read_text(
            encoding="utf-8")
        for expected in ("Docker Hub CD", "workflow_dispatch",
                         "workflow_run.event == 'workflow_run'",
                         "select-publication", "pin-channel-receipt",
                         "workflow_run.event == 'schedule'", "workflow_run.event == 'workflow_dispatch'",
                         "--artifact-id",
                         "actions/download-artifact@", "--expect-publication-run",
                         "needs.qualify.outputs.published == 'true'",
                         "CARBONPANEL_BUILD_PROFILE", "scripts/web-demo-build.sh",
                         "web/carbon-panel/demo-build", "web/carbon-panel/build",
                         "demo-manifest.json", "public-demo-manifest.json",
                         "scripts/public_demo_artifact.py", "--ci-run-id",
                         "--ci-sha", "--ci-event", "--ci-ref", "--ci-status",
                         "--ci-conclusion", "gh run list",
                         "recheck", "actions/upload-artifact@",
                         "name: Verify the promotion preflight",
                         "needs: [qualify, package]",
                         "id: upload", "steps.upload.outputs.artifact-id",
                         "artifact-ids: ${{ needs.package.outputs.artifact_id }}",
                         "github.workflow_sha",
                         "persist-credentials: false",
                         "public-demo-${SOURCE_SHA}.zip",
                         "scripts.public_demo_pending_checkpoint resolve",
                         "--checkpoint-selection .public-demo/decision/checkpoint.json",
                         "Package and validate the demo candidate",
                         "--nightly-receipt", "PUBLIC_DEMO_LAST_GOOD_ARTIFACT_ID",
                         "scripts.public_demo_preflight decide", "Upload preflight decision"):
            self.assertIn(expected, workflow)
        self.assertNotIn("CARBONPANEL_PUBLIC_DEMO", workflow)
        self.assertNotIn("--ci-verified", workflow)
        for forbidden in ("pages-deploy", "deploy-pages", "upload-pages-artifact",
                          "contents: write", "secrets.", "environment:"):
            self.assertNotIn(forbidden, workflow)

        verify = workflow.split("\n  verify:\n", 1)[1]
        self.assertIn("github.workflow_sha", verify)
        self.assertNotIn("github.event.workflow_run.head_sha", verify)
        self.assertNotIn("inputs.source_sha", verify)
        self.assertNotIn("persist-credentials: true", verify)


if __name__ == "__main__":
    unittest.main()
