# SPDX-License-Identifier: MPL-2.0
from contextlib import redirect_stdout
import io
import json
import shutil
import subprocess
import unittest
from unittest.mock import Mock, patch

from scripts import cloudflare_workers_promotion as workers
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight
from scripts import test_cloudflare_workers_promotion as fake
from scripts import test_public_demo_artifact as fixtures


class PublicationReconciliationTest(unittest.TestCase):
    def setUp(self):
        self.live = fixtures.version_index(fixtures.COMMIT, fixtures.DIGEST)
        self.expected = {**artifact.normalize_nightly(self.live), "artifact_id": "23"}
        self.owner = {"id": 41, "head_branch": "main", "repository_id": 2, "head_repository_id": 2}
        self.run = {"id": 41, "workflow_id": 17, "head_branch": "main", "event": "workflow_run",
                    "status": "completed", "conclusion": "success", "repository": {"id": 2},
                    "head_repository": {"id": 2}}
        self.bundle = {"id": 23, "expired": False, "name": f"channel-receipt-{fixtures.COMMIT}",
                       "workflow_run": self.owner}
        self.api = Mock(side_effect={
            "repos/org/repo/actions/artifacts/23": self.bundle,
            "repos/org/repo/actions/workflows/cd.yml": {"id": 17},
            "repos/org/repo/actions/runs/41": self.run,
        }.__getitem__)

    def resolve(self, live=None):
        public = iter(live if live is not None else (self.live, self.live))
        return preflight.reconcile_publication(self.expected, "org/repo", "2", lambda: next(public), self.api)

    def test_current_cd_receipt_survives_unrelated_or_skipped_run_completions(self):
        # No run list or latest completion can replace the live matching receipt.
        for event in preflight.CD_EVENTS:
            with self.subTest(event=event):
                self.run["event"] = event
                self.assertEqual(self.resolve(), {"current": "true", "artifact_id": "23", "run_id": 41})

    def test_manual_package_with_only_a_live_snapshot_cannot_promote(self):
        del self.expected["artifact_id"]
        with self.assertRaisesRegex(artifact.ArtifactError, "immutable CD receipt"):
            self.resolve()
        self.api.assert_not_called()

    def test_finished_unqualified_run_cannot_supply_a_candidate(self):
        for key, bad in (("workflow_id", 18), ("conclusion", "skipped"),
                         ("conclusion", "failure"), ("event", "pull_request")):
            original = self.run[key]
            with self.subTest(key=key, bad=bad), self.assertRaisesRegex(artifact.ArtifactError, "trusted main"):
                self.run[key] = bad
                self.resolve()
            self.run[key] = original

    def test_wrong_artifact_name_or_owner_and_expiration_hold_the_workflow(self):
        for key, bad in (("expired", True), ("name", f"channel-candidate-{fixtures.COMMIT}"),
                         ("workflow_run", {**self.owner, "head_repository_id": 3})):
            original = self.bundle[key]
            with self.subTest(key=key), self.assertRaisesRegex(artifact.ArtifactError, "retained main publication"):
                self.bundle[key] = bad
                self.resolve()
            self.bundle[key] = original

    def test_old_event_or_live_change_during_reconciliation_is_held(self):
        current = fixtures.version_index(fixtures.OTHER_COMMIT, fixtures.OTHER_DIGEST)
        self.assertEqual(self.resolve([current]), {"current": "false"})
        self.api.assert_not_called()
        self.assertEqual(self.resolve([self.live, current]), {"current": "false"})


class PreflightTest(unittest.TestCase):
    def setUp(self):
        self.fixture = fixtures.PublicDemoArtifactTest()
        self.fixture.setUp()
        self.addCleanup(self.fixture.tearDown)
        root = self.fixture.root
        sha, previous = fixtures.COMMIT, fixtures.OTHER_COMMIT
        with redirect_stdout(io.StringIO()):
            self.fixture.write_promotion_archive()
            manifest, _, _ = self.fixture.write_last_good()
        self.candidate, self.retained = root / "downloaded-candidate", root / "checkpoint"
        self.candidate.mkdir()
        self.retained.mkdir()
        shutil.copytree(root / "artifact", self.candidate / "artifact")
        shutil.copy(root / "bundle.zip", self.candidate / f"public-demo-{sha}.zip")
        shutil.copy(root / "bundle.json", self.candidate / artifact.ARCHIVE_RECEIPT_NAME)
        shutil.copy(self.fixture.receipt, self.candidate / "nightly-receipt.json")
        shutil.copy(root / "previous.zip", self.retained / f"public-demo-{previous}.zip")
        shutil.copy(root / "previous-archive.json", self.retained / artifact.ARCHIVE_RECEIPT_NAME)
        shutil.copy(manifest, self.retained / artifact.MANIFEST_NAME)
        archive_digest = artifact.sha256_file(root / "previous.zip")
        manifest_digest = artifact.sha256_file(manifest)
        prior = "d" * 40
        decision = fake.qualification(previous, prior)
        decision["candidate"].update(archive_sha256=archive_digest, manifest_sha256=manifest_digest)
        demo_version = artifact.read_json(manifest)["demo_stamp"]["version"]
        provider = fake.MockWorkers(current_commit=prior, candidate_commit=previous,
                                    candidate_archive=archive_digest, candidate_manifest=manifest_digest,
                                    candidate_identity=fake.identity(previous, demo_version))
        self.record = self.retained / "promotion-record.json"
        artifact.write_json(self.record, workers.promote(decision, fake.NEW_VERSION, provider, previous))
        self.output = root / "decision" / "decision.json"

    def decide(self, retained=True, checkpoint_selection=None):
        args = ["decide", "--source-commit", fixtures.COMMIT, "--candidate", str(self.candidate),
                "--live-index", str(self.fixture.receipt), "--output", str(self.output)]
        if retained:
            args += ["--retained", str(self.retained), "--retained-source", fixtures.OTHER_COMMIT]
        if checkpoint_selection:
            args += ["--checkpoint-selection", str(checkpoint_selection)]
        with patch.object(artifact, "ancestor_relation", return_value="first_older"), redirect_stdout(io.StringIO()):
            code = preflight.main(args)
        return code, artifact.read_json(self.output)["action"]

    def test_workflow_download_layout_and_real_promotion_record(self):
        self.assertEqual(self.decide(), (0, "promote"))
        checked = artifact.read_json(self.output.parent / "promotion-verification.json")
        self.assertTrue(checked["rollback"]["receipt_checked"])
        self.assertEqual(checked["last_good"]["source_commit"], fixtures.OTHER_COMMIT)
        self.assertEqual(checked["rollback"]["archive"]["demo_version"],
                         artifact.read_json(self.record)["public"]["version"])

    def test_checkpoint_refuses_a_public_version_that_disagrees_with_archived_demo(self):
        original = artifact.read_json(self.record)
        for version in ("different-public-demo-version", {"version": original["public"]["version"]}):
            with self.subTest(version=version):
                record = {**original, "public": {**original["public"], "version": version}}
                artifact.write_json(self.record, record)
                self.assertEqual(self.decide(), (1, "error"))
                decision = artifact.read_json(self.output)
                self.assertIn("public version disagrees with the retained demo stamp", decision["reason"])
                self.assertFalse((self.output.parent / "promotion-verification.json").exists())

    def test_selected_checkpoint_must_match_anonymously_observed_version(self):
        selection = self.fixture.root / "checkpoint.json"
        selected = {"schema": preflight.CHECKPOINT_SCHEMA, "mode": "rollout",
                    "id": "42", "run_id": 88, "source": fixtures.OTHER_COMMIT,
                    "public": {"source_commit": fixtures.OTHER_COMMIT, "version": "stale-version"}}
        artifact.write_json(selection, selected)
        self.assertEqual(self.decide(checkpoint_selection=selection), (1, "error"))
        self.assertIn("observed public demo version", artifact.read_json(self.output)["reason"])
        selected["public"] = artifact.read_json(self.record)["public"]
        artifact.write_json(selection, selected)
        self.assertEqual(self.decide(checkpoint_selection=selection), (0, "promote"))

    def test_missing_checkpoint_and_stale_nightly_hold_with_receipt(self):
        self.assertEqual(self.decide(retained=False), (0, "hold"))
        artifact.write_json(self.fixture.receipt, fixtures.version_index(fixtures.OTHER_COMMIT, fixtures.OTHER_DIGEST))
        self.assertEqual(self.decide(), (0, "hold"))

    def test_staging_or_unacknowledged_receipt_and_changed_archive_are_errors(self):
        original = artifact.read_json(self.record)
        for record in ({"deployment_performed": False, "last_good": original["previous"]},
                       {**original, "activation": "pending"},
                       {**original, "candidate": {**original["candidate"], "archive_sha256": "sha256:" + "0"*64}}):
            with self.subTest(record=record):
                artifact.write_json(self.record, record)
                self.assertEqual(self.decide(), (1, "error"))
        artifact.write_json(self.record, original)
        next(self.retained.glob("*.zip")).write_bytes(b"mismatched")
        self.assertEqual(self.decide(), (1, "error"))

    def test_run_scoped_receipt_selection_uses_published_sha(self):
        item = {"name": "channel-receipt-" + fixtures.COMMIT, "id": 72, "expired": False}
        self.assertEqual(preflight.publication([{"artifacts": []}]), {"published": "false"})
        self.assertEqual(preflight.publication([{"artifacts": [{**item, "expired": True}]}]), {"published": "false"})
        pages = [{"artifacts": [{**item, "name": "unrelated"}]}, {"artifacts": [item]}]
        listing = self.fixture.root / "listing.json"
        artifact.write_json(listing, pages)
        output = io.StringIO()
        with redirect_stdout(output):
            self.assertEqual(preflight.main(["select-publication", "--listing", str(listing)]), 0)
        self.assertEqual(dict(line.split("=") for line in output.getvalue().splitlines()),
                         {"published": "true", "source_commit": fixtures.COMMIT, "artifact_id": "72"})
        # CI-triggered CD records its triggering CI run. Scheduled and manually
        # published Nightlies can omit that field. Each must bind to the CD run.
        for ids in ({"publication": "48452941845", "ci": "48450078728"},
                    {"publication": "48452941845"}):
            with self.subTest(ids=ids), redirect_stdout(io.StringIO()):
                self.fixture.channel_receipt(run_ids=ids)
                pinned = artifact.pin_channel_receipt(self.fixture.pin_args(artifact_id="72"))
                self.assertEqual(pinned["commit"], fixtures.COMMIT)
                self.assertEqual(pinned["artifact_id"], "72")
                with self.assertRaisesRegex(artifact.ArtifactError, "publication run"):
                    artifact.pin_channel_receipt(self.fixture.pin_args(expect_publication_run="91"))
        pages[0]["artifacts"].append({**item, "name": "channel-receipt-" + fixtures.OTHER_COMMIT})
        with self.assertRaisesRegex(artifact.ArtifactError, "different source"):
            preflight.publication(pages)

    def test_checkpoint_lookup_distinguishes_absent_expired_and_error(self):
        data = {"id": 71, "workflow_run": {"head_repository_id": 2, "head_branch": "main", "id": 45},
                "expired": False, "name": "public-demo-last-good-" + fixtures.OTHER_COMMIT}
        for http, body, expected in [
                (200, data, {"id": "71", "run_id": 45, "source": fixtures.OTHER_COMMIT}),
                (200, {**data, "expired": True}, {"hold": "Designated deployed rollback checkpoint has expired."}),
                (404, {}, {"hold": "Designated deployed rollback checkpoint is unavailable."}),
                (403, {}, None), (200, {**data, "name": "public-demo-" + fixtures.OTHER_COMMIT}, None)]:
            response = subprocess.CompletedProcess([], int(http != 200),
                stdout=f"HTTP/2.0 {http}\ncontent-type: application/json\n\n" + json.dumps(body))
            with self.subTest(http=http, body=body), patch.object(preflight.subprocess, "run", return_value=response):
                if expected is None:
                    with self.assertRaises(artifact.ArtifactError):
                        preflight.checkpoint("71", "org/repo", "2")
                else:
                    self.assertEqual(preflight.checkpoint("71", "org/repo", "2"), expected)

    def test_public_reads_send_explicit_user_agent(self):
        seen = {}
        response = io.BytesIO(b"{}")
        response.status = 200

        class FakeOpener:
            def open(self, req, timeout):
                seen["ua"] = req.get_header("User-agent")
                seen["cache"] = req.get_header("Cache-control")
                seen["timeout"] = timeout
                return self

            def __enter__(self):
                return response

            def __exit__(self, *exc):
                return False

        def fake_build_opener(handler):
            seen["no_redirect"] = isinstance(handler, preflight.NoRedirect)
            return FakeOpener()

        with patch.object(preflight, "build_opener", side_effect=fake_build_opener):
            self.assertEqual(preflight.read_public_bytes(preflight.DEMO_ORIGIN + "/demo.json"), b"{}")
        self.assertEqual(seen, {
            "no_redirect": True,
            "ua": "carbonpanel-public-demo-preflight/1.0",
            "cache": "no-cache",
            "timeout": 20,
        })
