# SPDX-License-Identifier: MPL-2.0
"""Exercise the upload seam with packaged fixtures and no network transport."""

from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import unittest
from unittest.mock import Mock
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import cloudflare_workers_upload_proof as upload
from scripts import public_demo_artifact as artifact
from scripts import test_public_demo_artifact as fixtures


VERSION_ID = "aedcbeaa-2576-41fe-aac3-a2d14481ded9"


class QualifiedUploadTest(unittest.TestCase):
    def setUp(self):
        fixture = fixtures.PublicDemoArtifactTest()
        fixture.setUp()
        self.addCleanup(fixture.tearDown)
        with redirect_stdout(io.StringIO()):
            fixture.write_promotion_archive()
            fixture.write_last_good()
            self.args = fixture.verify_args()
            self.qualification = artifact.verify_promotion(self.args)
        self.manifest = fixture.root / "artifact" / artifact.MANIFEST_NAME
        self.provider = Mock(spec=["upload_static_version", "version_identity"])
        self.provider.upload_static_version.return_value = {"id": VERSION_ID}
        self.provider.version_identity.return_value = {
            "metadata": "message", "version_id": VERSION_ID,
            **{key: self.qualification["candidate"][key]
               for key in ("source_commit", "archive_sha256", "manifest_sha256")},
        }

    def upload(self):
        return upload.upload_qualified_version(
            self.qualification, self.args.source_commit, self.args.archive,
            self.args.receipt, self.manifest, self.provider)

    def test_exact_packaged_files_and_annotation_bind_returned_version(self):
        with zipfile.ZipFile(self.args.archive) as bundle:
            expected = {name: bundle.read(name) for name in bundle.namelist()
                        if name != artifact.MANIFEST_NAME}
        message = promotion.version_message(self.args.source_commit,
                                            artifact.sha256_file(self.args.archive),
                                            artifact.sha256_file(self.manifest))

        def upload_and_replace_input(files, annotations):
            Path(self.args.archive).write_bytes(b"replaced input")
            self.manifest.write_bytes(b"replaced input")
            self.assertEqual(files, expected)
            self.assertEqual(annotations, {"workers/message": message})
            return {"id": VERSION_ID}

        self.provider.upload_static_version.side_effect = upload_and_replace_input
        self.assertEqual(self.upload(), VERSION_ID)
        self.provider.upload_static_version.assert_called_once()
        self.provider.version_identity.assert_called_once_with(VERSION_ID)

    def test_same_manifest_content_different_bytes_refused_before_upload(self):
        self.manifest.write_bytes(self.manifest.read_bytes() + b"\n")
        with self.assertRaisesRegex(promotion.PromotionError, "separate manifest"):
            self.upload()
        self.assertEqual(self.provider.mock_calls, [])

    def test_archive_change_refused_before_upload(self):
        path = Path(self.args.archive)
        path.write_bytes(path.read_bytes() + b"changed")
        with self.assertRaisesRegex(promotion.PromotionError, "archive bytes"):
            self.upload()
        self.assertEqual(self.provider.mock_calls, [])

    def test_archive_sidecar_disagreement_refused_before_upload(self):
        path = Path(self.args.receipt)
        receipt = json.loads(path.read_bytes())
        receipt["manifest"]["sha256"] = "sha256:" + "0" * 64
        path.write_text(json.dumps(receipt), encoding="utf-8")
        with self.assertRaisesRegex(artifact.ArtifactError, "manifest hash"):
            self.upload()
        self.assertEqual(self.provider.mock_calls, [])

    def test_other_nightly_receipt_refused_before_upload(self):
        self.qualification["candidate"]["nightly_receipt"]["digest"] = fixtures.OTHER_DIGEST
        with self.assertRaisesRegex(promotion.PromotionError, "Nightly digest"):
            self.upload()
        self.assertEqual(self.provider.mock_calls, [])

    def test_missing_upload_id_never_starts_readback(self):
        for invalid in ({}, {"id": "invalid"}, None):
            with self.subTest(result=invalid):
                self.provider.upload_static_version.return_value = invalid
                with self.assertRaisesRegex(promotion.PromotionError, "version UUID"):
                    self.upload()
                self.provider.version_identity.assert_not_called()

    def test_readback_with_other_digest_refused(self):
        self.provider.version_identity.return_value["archive_sha256"] = "sha256:" + "0" * 64
        with self.assertRaisesRegex(promotion.PromotionError, "archive digest"):
            self.upload()

    def test_readback_with_other_version_id_refused(self):
        self.provider.version_identity.return_value["version_id"] = "another-version"
        with self.assertRaisesRegex(promotion.PromotionError, "read-back version ID"):
            self.upload()


if __name__ == "__main__":
    unittest.main()
