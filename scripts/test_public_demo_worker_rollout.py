# SPDX-License-Identifier: MPL-2.0
"""Offline checks of the package-to-activation boundary."""

from argparse import Namespace
from contextlib import redirect_stdout
from io import BytesIO, StringIO
from pathlib import Path
import unittest
import shutil
from unittest.mock import patch
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_artifact as artifact
from scripts import public_demo_activation_intent as intents
from scripts import public_demo_preflight as preflight
from scripts import public_demo_worker_rollout as rollout
from scripts import test_public_demo_artifact as fixtures
from scripts import test_public_demo_checkpoint as discovery_fixtures
from scripts import test_public_demo_preflight as preflight_fixtures

VERSION = "12345678-1234-4234-8234-123456789abc"


class Worker:
    def __init__(self, qualification, previous_record, demo_version, public_files):
        self.previous = previous_record["deployment"]
        self.previous_public = previous_record["public"]
        self.candidate = qualification["candidate"]
        self.version = demo_version
        self.active = self.previous["version_id"]
        self.transaction = "prior-transaction"
        self.history = [self.transaction]
        self.message = None
        self.uploads = 0
        self.activations = []
        self.public_files = dict(public_files)
        self.public_probes = []

    def upload_static_version(self, files, annotations):
        assert "demo.json" in files and "index.html" in files and annotations.get("workers/message")
        self.uploads += 1
        return {"id": VERSION}

    def version_identity(self, version_id):
        assert version_id == VERSION
        return self.active_deployment() if self.active == VERSION else self.candidate_identity()

    def candidate_identity(self):
        return {"version_id": VERSION, "metadata": "message",
                **{key: self.candidate[key] for key in
                   ("source_commit", "archive_sha256", "manifest_sha256")}}

    def active_deployment(self):
        identity = self.candidate_identity() if self.active == VERSION else {**self.previous, "metadata": "message"}
        return {**identity, "deployment_id": self.transaction, "message": self.message}

    def public_identity(self):
        current = ({"source_commit": self.candidate["source_commit"], "version": self.version}
                   if self.active == VERSION else self.previous_public)
        return {"profile": promotion.PROFILE, **current}

    def activate(self, version_id, *, message=None):
        self.activations.append(version_id)
        self.active = version_id
        self.message = message
        self.transaction = "transaction-" + str(len(self.activations))
        self.history.insert(0, self.transaction)
        return self.transaction

    def recent_deployment_ids(self):
        return self.history[:2]

    def public_file_digest(self, path):
        self.public_probes.append(path)
        return self.public_files[path]


class WorkerRolloutTest(unittest.TestCase):
    def setUp(self):
        case = preflight_fixtures.PreflightTest()
        case.setUp()
        self.addCleanup(case.doCleanups)
        self.assertEqual(case.decide(), (0, "promote"))
        self.approved = case.output.parent / "promotion-verification.json"
        self.args = Namespace(
            source_commit=fixtures.COMMIT, retained_source=fixtures.OTHER_COMMIT,
            candidate=case.candidate, retained=case.retained, evidence=self.approved.parent,
            scratch=case.fixture.root / "execution", checkpoint=case.fixture.root / "checkpoint-next",
            checkpoint_selection=case.fixture.root / "current-checkpoint.json",
        )
        observed = artifact.read_json(case.record)["public"]
        self.selection = {"schema": preflight.CHECKPOINT_SCHEMA, "id": "42", "run_id": 88,
                          "mode": "rollout", "source": observed["source_commit"], "public": observed}
        artifact.write_json(self.approved.parent / "checkpoint.json", self.selection)
        artifact.write_json(self.args.checkpoint_selection, self.selection)
        self.index = artifact.read_json(case.fixture.receipt)
        manifest = artifact.read_json(case.candidate / "artifact" / artifact.MANIFEST_NAME)
        with zipfile.ZipFile(self.args.candidate / f"public-demo-{fixtures.COMMIT}.zip") as archive:
            public_files = {f"/{name}": artifact.sha256_bytes(archive.read(name)) for name in intents.PROBES}
        self.provider = Worker(artifact.read_json(self.approved), artifact.read_json(case.record),
                               manifest["demo_stamp"]["version"], public_files)
        self.args.phase = "prepare"
        approval = {name: str(index) for index, name in enumerate(intents.APPROVAL_IDS, 1)}
        artifact.write_json(self.args.scratch / "approved-inputs.json",
                            {**approval, "run_attempt": "1", "workflow_sha": "f" * 40})

    def execute(self, indexes):
        remaining = iter([*indexes[:1], *indexes])
        with redirect_stdout(StringIO()), patch.object(artifact, "ancestor_relation", return_value="first_older"):
            prepared = rollout.rollout(self.args, lambda: next(remaining), self.provider, self.provider)
            if prepared["action"] != "prepared":
                return prepared
            self.args.phase = "activate"
            durable = self.args.checkpoint.parent / "immutable-intent-artifact"
            shutil.copytree(self.args.checkpoint, durable)
            self.args.intent = durable / "activation-intent.json"
            self.args.expected_marker = prepared["intent"]
            return rollout.rollout(self.args, lambda: next(remaining), self.provider, self.provider)

    def test_asserts_uploaded_version_and_records_next_rollback_checkpoint(self):
        self.assertEqual(self.execute([self.index, self.index])["action"], "promote")
        self.assertEqual(self.provider.uploads, 1)
        self.assertEqual(self.provider.activations, [VERSION])
        self.assertEqual(self.provider.public_probes, ["/demo.json", "/version.json", "/index.html"])
        record = artifact.read_json(self.args.checkpoint / "promotion-record.json")
        self.assertEqual(record["deployment"]["version_id"], VERSION)
        self.assertEqual(record["public"]["version"], self.provider.version)
        _, retained = artifact.verify_retained_rollback(
            self.args.checkpoint / artifact.MANIFEST_NAME,
            self.args.checkpoint / f"public-demo-{fixtures.COMMIT}.zip",
            self.args.checkpoint / artifact.ARCHIVE_RECEIPT_NAME)
        self.assertEqual(retained["demo_version"], record["public"]["version"])

        # The next routine package consumes the newly acknowledged checkpoint
        # using only anonymous public identity and immutable Actions metadata.
        resolver = discovery_fixtures.CheckpointDiscoveryTest()
        resolver.setUp()
        resolver.artifacts = [discovery_fixtures.bundle(fixtures.COMMIT, 63, 90)]
        resolver.runs = {90: discovery_fixtures.run(90)}
        resolver.approved_runs = {90}
        visible = self.provider.public_identity()
        selection = preflight.discover_checkpoint(
            discovery_fixtures.REPO, "2", "11",
            lambda: {"source_commit": visible["source_commit"], "version": visible["version"]},
            resolver.github, resolver.seed)
        self.assertEqual(preflight.checkpoint_identity(selection),
                         ("63", 90, fixtures.COMMIT, retained["demo_version"]))
        self.assertEqual(resolver.seed_calls, [])

    def test_nightly_change_after_upload_never_activates_version(self):
        advanced = fixtures.version_index("f" * 40, fixtures.OTHER_DIGEST)
        self.assertEqual(self.execute([self.index, advanced])["action"], "hold")
        self.assertEqual(self.provider.uploads, 1)
        self.assertEqual(self.provider.activations, [])
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_stale_checkpoint_never_uploads(self):
        self.provider.active = VERSION
        with self.assertRaisesRegex(promotion.PromotionError, "active Workers version differs"):
            self.execute([self.index])
        self.assertEqual(self.provider.uploads, 0)
        self.assertEqual(self.provider.activations, [])

    def test_concurrent_checkpoint_change_after_packaging_holds_before_upload(self):
        artifact.write_json(self.args.checkpoint_selection, {**self.selection, "id": "43", "run_id": 89})
        result = self.execute([])
        self.assertEqual(result["action"], "hold")
        self.assertIn("changed after packaging", result["reason"])
        self.assertEqual(self.provider.uploads, 0)
        self.assertEqual(self.provider.activations, [])

    def test_fresh_verification_requires_the_approved_archive_identity(self):
        approved = artifact.read_json(self.approved)
        approved["candidate"]["archive_sha256"] = "sha256:" + "f" * 64
        artifact.write_json(self.approved, approved)
        with self.assertRaisesRegex(promotion.PromotionError, "differs from approved preflight"):
            self.execute([self.index])
        self.assertEqual(self.provider.uploads, 0)

    def test_wrong_version_after_activation_restores_checkpoint(self):
        self.provider.version = "unexpected-public-version"
        with self.assertRaisesRegex(promotion.PromotionError, "rolled back"):
            self.execute([self.index, self.index])
        self.assertEqual(self.provider.activations, [VERSION, self.provider.previous["version_id"]])
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_wrong_index_with_correct_public_stamps_never_acknowledges(self):
        self.provider.public_files["/index.html"] = artifact.sha256_bytes(b"<html>unrelated</html>")
        with self.assertRaisesRegex(promotion.PromotionError, "public content disagrees.*rolled back"):
            self.execute([self.index, self.index])
        self.assertEqual(self.provider.public_probes, ["/demo.json", "/version.json", "/index.html"])
        self.assertEqual(self.provider.activations, [VERSION, self.provider.previous["version_id"]])
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_inconclusive_public_probe_retains_intent_without_acknowledging_or_reverting(self):
        with patch.object(self.provider, "public_file_digest", side_effect=promotion.PromotionError("timeout")):
            with self.assertRaisesRegex(promotion.PromotionError, "reconcile the retained intent"):
                self.execute([self.index, self.index])
        self.assertEqual(self.provider.activations, [VERSION])
        self.assertTrue(self.args.intent.is_file())
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_redeployment_of_same_version_during_probe_never_acknowledges(self):
        probe = self.provider.public_file_digest

        def redeploy(path):
            if path == "/index.html":
                self.provider.activate(VERSION, message=self.provider.message)
            return probe(path)

        with patch.object(self.provider, "public_file_digest", side_effect=redeploy):
            with self.assertRaisesRegex(promotion.PromotionError, "deployment changed during public verification"):
                self.execute([self.index, self.index])
        self.assertEqual(self.provider.activations, [VERSION, VERSION])
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_lineage_changed_during_probe_never_acknowledges(self):
        probe = self.provider.public_file_digest

        def replace_predecessor(path):
            if path == "/index.html":
                self.provider.history[1] = "intervening"
            return probe(path)

        with patch.object(self.provider, "public_file_digest", side_effect=replace_predecessor):
            with self.assertRaisesRegex(promotion.PromotionError, "deployment changed during public verification"):
                self.execute([self.index, self.index])
        self.assertEqual(self.provider.activations, [VERSION])
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())

    def test_host_transport_refuses_tokens_on_public_origins(self):
        with self.assertRaisesRegex(promotion.PromotionError, "cannot carry authorization"):
            rollout.request("GET", rollout.DEMO_ORIGIN + "/demo.json", None, {"Authorization": "fixture"})
        with self.assertRaisesRegex(promotion.PromotionError, "outside"):
            rollout.request("GET", "https://other.invalid/", None, {})

    def test_live_index_sends_explicit_user_agent(self):
        seen = {}
        response = BytesIO(b"{}")
        response.status = 200

        class FakeOpener:
            def open(self, req, timeout):
                seen["ua"] = req.get_header("User-agent")
                seen["cache"] = req.get_header("Cache-control")
                seen["auth"] = req.get_header("Authorization")
                seen["timeout"] = timeout
                return self

            def __enter__(self):
                return response

            def __exit__(self, *exc):
                return False

        def fake_build_opener(handler):
            seen["no_redirect"] = isinstance(handler, preflight.NoRedirect)
            return FakeOpener()

        with patch.object(rollout, "build_opener", side_effect=fake_build_opener):
            self.assertEqual(rollout.live_index(), {})
        self.assertEqual(seen, {
            "no_redirect": True,
            "ua": "carbonpanel-public-demo-rollout/1.0",
            "cache": "no-cache",
            "auth": None,
            "timeout": 30,
        })

    def test_workflow_keeps_approvals_and_credentials_separate_from_browser_gate(self):
        workflow = (Path(__file__).resolve().parents[1] /
                    ".github/workflows/public-demo-worker-rollout.yml").read_text(encoding="utf-8-sig")
        qualify, queue = workflow.split("\n  activate:", 1)
        serialized = (Path(__file__).resolve().parents[1] /
                      ".github/workflows/public-demo-serialized-activation.yml").read_text(encoding="utf-8-sig")
        refresh, activate = serialized.split("\n  activate:", 1)
        self.assertIn("vars.PUBLIC_DEMO_AUTOMATIC_ROLLOUT == 'true'", qualify)
        self.assertIn("${{ github.event.workflow_run.workflow_id }}", qualify)
        self.assertIn("github.event.workflow_run.event == 'workflow_run'", qualify)
        self.assertIn("actions/workflows/public-demo-artifact.yml", qualify)
        self.assertLess(qualify.index('test "$workflow" = "$PACKAGING_WORKFLOW"'),
                        qualify.index("actions/download-artifact"))
        self.assertIn("scripts/demo-gate/run.mjs", qualify)
        self.assertNotIn("PUBLIC_DEMO_WORKERS_TOKEN", qualify)
        self.assertNotIn("environment: public-demo", qualify)
        self.assertNotIn("concurrency:", qualify)
        self.assertIn("queue: max", queue)
        self.assertIn("uses: ./.github/workflows/public-demo-serialized-activation.yml", queue)
        self.assertNotIn("PUBLIC_DEMO_WORKERS_TOKEN", refresh)
        self.assertNotIn("concurrency:", activate)
        self.assertIn("needs.refresh.outputs.evidence", activate)
        self.assertIn("steps.publication.outputs.current == 'true'", qualify)
        self.assertIn("pin-channel-receipt", qualify)
        self.assertLess(activate.index("reconcile-publication"), activate.index("secrets.PUBLIC_DEMO_WORKERS_TOKEN"))
        self.assertIn("environment: public-demo", activate)
        self.assertLess(activate.index("/approvals"), activate.index("secrets.PUBLIC_DEMO_WORKERS_TOKEN"))
        self.assertIn("run-id: ${{ github.event.workflow_run.id }}", activate)
        self.assertIn("if: steps.rollout.outputs.action == 'promote'", activate)
        self.assertNotIn("actions: write", workflow + serialized)
        self.assertNotIn("workflow_dispatch:", workflow + serialized)
