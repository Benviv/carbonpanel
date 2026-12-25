# SPDX-License-Identifier: MPL-2.0
"""Crash-window tests with real archive bytes and an in-memory provider."""

from contextlib import redirect_stdout
from http.client import IncompleteRead
from io import StringIO
import json
import shutil
import unittest
from unittest.mock import Mock, patch
from urllib.parse import urlsplit
import zipfile

from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_worker_rollout as rollout
from scripts import test_public_demo_worker_rollout as fixtures


class ProviderIntentTest(unittest.TestCase):
    def test_annotation_sits_on_the_deployment_and_probe_reads_carry_no_token(self):
        http = Mock(side_effect=[
            {"status": 200, "body": json.dumps({"success": True, "result": {"id": "new-transaction"}})},
            {"status": 200, "body": json.dumps({"success": True, "result": [
                {"id": "new-transaction"}, {"id": "prior-transaction"}]})},
            {"status": 200, "body": "<html>fixture</html>"},
        ])
        provider = rollout.promotion.CloudflareWorkersProvider(
            "a" * 32, "fixture", "https://fixture.invalid", "fixture-token", http)
        self.assertEqual(provider.activate(fixtures.VERSION, message="intent-marker"), "new-transaction")
        self.assertEqual(provider.recent_deployment_ids(), ["new-transaction", "prior-transaction"])
        self.assertEqual(provider.public_file_digest("/index.html"), artifact.sha256_bytes(b"<html>fixture</html>"))
        write, history, public = [call.args for call in http.call_args_list]
        self.assertEqual(write[2]["annotations"], {"workers/message": "intent-marker"})
        self.assertEqual(history[:2], ("GET", provider.script_url + "/deployments?per_page=2"))
        self.assertNotIn("Authorization", public[3])


class ActivationRecoveryTest(unittest.TestCase):
    def setUp(self):
        fixture = fixtures.WorkerRolloutTest()
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        self.job = fixture
        self.provider = fixture.provider
        self.args = fixture.args
        self.enterContext(patch.object(artifact, "ancestor_relation", return_value="first_older"))
        with redirect_stdout(StringIO()):
            result = rollout.rollout(self.args, lambda: fixture.index, self.provider, self.provider)
        self.marker = result["intent"]
        self.durable = self.args.checkpoint.parent / "immutable-artifact"
        shutil.copytree(self.args.checkpoint, self.durable)
        self.intent = artifact.read_json(self.durable / "activation-intent.json")
        self.previous = self.intent["previous"]["deployment_id"]
        self.provider.recent_deployment_ids = Mock(side_effect=lambda: [self.provider.transaction, self.previous])
        self.provider.public_file_digest = Mock(side_effect=self.public_digest)

    def public_digest(self, path):
        root = self.durable if self.provider.active == fixtures.VERSION else self.args.retained
        archive, = root.glob("*.zip")
        with zipfile.ZipFile(archive) as bundle:
            return artifact.sha256_bytes(bundle.read(path.lstrip("/")))

    def observe(self, **kwargs):
        return intents.recover(self.intent, self.marker, self.durable, self.args.retained,
                               self.provider, **kwargs)

    def activate(self):
        self.args.phase = "activate"
        self.args.intent = self.durable / "activation-intent.json"
        self.args.expected_marker = self.marker
        with redirect_stdout(StringIO()):
            return rollout.rollout(self.args, lambda: self.job.index, self.provider, self.provider)

    def observe_with_response(self, path, response):
        """Use the actual provider's public readers and serve the archived prior bytes after restore."""
        def transport(method, url, body, headers):
            self.assertEqual(method, "GET")
            self.assertIsNone(body)
            self.assertNotIn("Authorization", headers)
            name = urlsplit(url).path.lstrip("/")
            if self.provider.active == fixtures.VERSION and name == path:
                return response()
            root = self.durable if self.provider.active == fixtures.VERSION else self.args.retained
            archive, = root.glob("*.zip")
            with zipfile.ZipFile(archive) as files:
                return {"status": 200, "body": files.read(name)}
        reader = rollout.promotion.CloudflareWorkersProvider(
            "a" * 32, "fixture", "https://fixture.invalid", "fixture-token", transport)
        self.provider.public_identity = reader.public_identity
        self.provider.public_file_digest = reader.public_file_digest

    def test_failed_index_http_response_permits_only_explicit_owned_recovery(self):
        self.activate()
        self.observe_with_response("index.html", lambda: {"status": 503, "body": b""})
        outcome = self.observe()
        self.assertEqual(outcome["action"], "hold")
        self.assertIn("/index.html returned HTTP 503", outcome["reason"])
        self.assertEqual(self.provider.activations, [fixtures.VERSION])
        self.assertEqual(self.observe(restore_owned=True)["action"], "restored")
        self.assertEqual(self.provider.activations, [fixtures.VERSION, self.intent["previous"]["version_id"]])

    def test_completed_malformed_stamps_are_confirmed_public_failures(self):
        self.activate()
        for path, response, error in (
                ("demo.json", {"status": 404}, "HTTP 404"),
                ("demo.json", {"status": 302}, "HTTP 302"),
                ("demo.json", {"status": 200, "body": b"<html/>"}, "invalid JSON"),
                ("demo.json", {"status": 200, "body": b'"\xff"'}, "invalid JSON"),
                ("demo.json", {"status": 200, "body": b"[]"}, "JSON object"),
                ("demo.json", {"status": 200, "body": b'{"profile":"public-demo"}'}, "source commit"),
                ("version.json", {"status": 200, "body": b'{"version":"other"}'}, "disagree")):
            with self.subTest(path=path, expected=error):
                self.observe_with_response(path, lambda: response)
                outcome = self.observe()
                self.assertEqual(outcome["action"], "hold")
                self.assertIn(error, outcome["reason"])
                self.assertFalse(intents.matches_public(self.provider, self.intent["candidate"],
                                                       next(self.durable.glob("*.zip"))))
        self.assertEqual(self.provider.activations, [fixtures.VERSION])
        self.assertEqual(self.observe(restore_owned=True)["action"], "restored")

    def test_inconclusive_reads_hold_even_when_owner_requested_restore(self):
        self.activate()
        for path, response in (
                ("demo.json", Mock(side_effect=TimeoutError("fixture"))),
                ("version.json", Mock(side_effect=ConnectionResetError("fixture"))),
                ("index.html", Mock(side_effect=IncompleteRead(b"partial"))),
                ("index.html", lambda: {"status": None, "body": b"proxy"}),
                ("demo.json", lambda: {"status": 200})):
            with self.subTest(path=path):
                self.observe_with_response(path, response)
                for restore in (False, True):
                    outcome = self.observe(restore_owned=restore)
                    self.assertEqual(outcome["action"], "hold")
                    self.assertIn("/" + path, outcome["reason"])
                with self.assertRaises(rollout.promotion.PublicObservationUnavailable):
                    intents.matches_public(self.provider, self.intent["candidate"], next(self.durable.glob("*.zip")))
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_gateway_or_limiter_status_cannot_authorize_revert_or_acknowledgement(self):
        self.observe_with_response("index.html", lambda: {"status": 504, "body": b"gateway timeout"})
        with self.assertRaisesRegex(rollout.promotion.PromotionError, "reconcile the retained intent"):
            self.activate()
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())
        for status in (407, 408, 425, 429, 502, 504, 520, 521, 522, 523, 524, 525, 526, 527, 530):
            with self.subTest(status=status):
                self.observe_with_response("index.html", lambda: {"status": status})
                outcome = self.observe(restore_owned=True)
                self.assertEqual(outcome["action"], "hold")
                self.assertIn(f"HTTP {status}", outcome["reason"])
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_ownership_change_during_confirmed_http_failure_refuses_restore(self):
        self.activate()

        def intervening_deployment():
            self.provider.transaction = "someone-else-redeployed-the-same-version"
            return {"status": 404}

        self.observe_with_response("index.html", intervening_deployment)
        self.assertEqual(self.observe(restore_owned=True)["action"], "hold")
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_crash_before_activation_preserves_prior_checkpoint(self):
        self.assertEqual(self.observe()["action"], "previous")
        self.assertEqual(self.provider.activations, [])

    def test_crash_after_provider_acceptance_before_http_ack_proves_switch_without_another_write(self):
        switch = self.provider.activate

        def lose_response(version, *, message):
            switch(version, message=message)
            raise OSError("fixture lost the response after the switch")

        self.provider.activate = lose_response
        with self.assertRaisesRegex(artifact.ArtifactError, "reconcile"):
            self.activate()
        self.assertFalse((self.args.checkpoint / "promotion-record.json").exists())
        record = self.observe()
        self.assertEqual(record["action"], "recover")
        self.assertEqual(record["proof"], "provider-and-public-readback")
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_crash_after_public_verification_before_checkpoint_retention(self):
        self.assertEqual(self.activate()["action"], "promote")
        # Model losing the runner and all its temporary files after successful verification.
        self.args.checkpoint.rename(self.args.checkpoint.with_name("lost-runner-files"))
        record = self.observe()
        out = self.durable.parent / "recovered"
        intents.retain_recovered(out, self.durable, record, self.intent)
        self.assertEqual(intents.bundle(out, self.intent["candidate"])[0].read_bytes(),
                         intents.bundle(self.durable, self.intent["candidate"])[0].read_bytes())
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_crash_after_checkpoint_upload_before_job_completion_is_idempotent(self):
        self.activate()
        receipt = self.args.checkpoint / "promotion-record.json"
        ack = artifact.read_json(receipt)["deployment"]
        self.assertEqual(ack["intent"], self.marker)
        out = self.durable.parent / "recovered"
        for _ in range(2):
            record = self.observe(acknowledged=ack["deployment_id"])
            intents.retain_recovered(out, self.durable, record, self.intent)
        self.assertEqual(artifact.read_json(out / "recovery-record.json"), record)
        self.assertEqual(self.provider.activations, [fixtures.VERSION])
        args = ["--phase", "recover", "--source-commit", self.intent["candidate"]["source_commit"],
                "--retained-source", self.intent["previous"]["source_commit"], "--retained", str(self.args.retained),
                "--scratch", str(self.args.scratch), "--checkpoint", str(out), "--expected-marker", self.marker,
                "--intent", str(self.durable / "activation-intent.json"), "--acknowledged-record", str(receipt)]
        with patch.object(rollout, "os", Mock(environ={"PUBLIC_DEMO_WORKERS_TOKEN": "fixture"})), \
                patch.object(rollout.promotion, "CloudflareWorkersProvider", return_value=self.provider), \
                redirect_stdout(StringIO()):
            self.assertEqual(rollout.main(args), 0)
        self.assertEqual(self.provider.activations, [fixtures.VERSION])

    def test_unrelated_redeployment_of_same_version_holds_even_with_copied_annotation(self):
        self.activate()
        original = self.provider.transaction
        self.provider.activate(fixtures.VERSION, message=self.marker)
        self.provider.recent_deployment_ids = Mock(return_value=[self.provider.transaction, original])
        self.assertEqual(self.observe(restore_owned=True)["action"], "hold")
        self.assertEqual(self.observe(acknowledged=original)["action"], "hold")
        self.assertEqual(self.provider.activations, [fixtures.VERSION, fixtures.VERSION])

    def test_wrong_served_bytes_require_explicit_rollback_and_verify_prior_bytes(self):
        self.activate()
        self.provider.public_file_digest.side_effect = lambda path: (
            artifact.sha256_bytes(b"unrelated bytes") if self.provider.active == fixtures.VERSION
            else self.public_digest(path))
        self.assertEqual(self.observe()["action"], "hold")
        self.assertEqual(len(self.provider.activations), 1)
        self.assertEqual(self.observe(restore_owned=True)["action"], "restored")
        self.observe(restore_owned=True)
        self.assertEqual(self.provider.activations, [fixtures.VERSION, self.intent["previous"]["version_id"]])

    def test_refuses_changed_durable_checkpoint_even_when_candidate_copy_is_valid(self):
        archive, = self.durable.glob("*.zip")
        archive.write_bytes(b"wrong")
        with self.assertRaises(artifact.ArtifactError):
            self.activate()
        self.assertEqual(self.provider.activations, [])

    def test_changed_marker_or_deployment_during_observation_holds(self):
        self.activate()
        self.intent["approval"]["packaging_run_id"] = "999"
        with self.assertRaisesRegex(artifact.ArtifactError, "digest mismatch"):
            self.observe()
        self.intent = artifact.read_json(self.durable / "activation-intent.json")
        self.provider.recent_deployment_ids = Mock(side_effect=[
            [self.provider.transaction, self.previous], ["intervening", self.provider.transaction]])
        self.assertEqual(self.observe()["action"], "hold")
        self.assertEqual(self.provider.activations, [fixtures.VERSION])
