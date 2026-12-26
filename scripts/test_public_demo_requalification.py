# SPDX-License-Identifier: MPL-2.0
"""Queue convergence with real package, preflight and checkpoint fixtures."""

from argparse import Namespace
from contextlib import redirect_stdout
from io import StringIO
import json
import unittest
from unittest.mock import Mock, patch
import zipfile

from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight
from scripts import public_demo_requalification as refresh
from scripts import test_public_demo_artifact as fixtures
from scripts import test_public_demo_preflight as preflight_tests
from scripts import test_public_demo_worker_rollout as rollout_tests


class DiscoveryTest(unittest.TestCase):
    def test_visibility_gap_is_bounded_and_does_not_retry_an_ambiguous_checkpoint(self):
        wait = Mock()
        pending = {"hold": refresh.PENDING}
        available = {"id": "42"}
        lookup = Mock(side_effect=[pending, available])
        self.assertEqual(refresh.discover("r", "2", "", lookup, wait), available)
        wait.assert_called_once_with(5)
        wait.reset_mock()
        lookup = Mock(return_value=pending)
        self.assertEqual(refresh.discover("r", "2", "", lookup, wait), pending)
        self.assertEqual((lookup.call_count, wait.call_count), (3, 2))
        ambiguous = {"hold": "Ambiguous receipt"}
        self.assertEqual(refresh.discover("r", "2", "", Mock(return_value=ambiguous), Mock()), ambiguous)


class RequalificationTest(unittest.TestCase):
    def setUp(self):
        make_index = fixtures.version_index

        def pinned_index(*args, **kwargs):
            obj = make_index(*args, **kwargs)
            obj["channels"]["nightly"]["artifact_id"] = "23"
            return obj

        self.enterContext(patch.object(fixtures, "version_index", pinned_index))
        self.enterContext(patch.object(artifact, "ancestor_relation", return_value="first_older"))
        self.original = rollout_tests.WorkerRolloutTest()
        self.original.setUp()
        self.addCleanup(self.original.doCleanups)
        self.new = preflight_tests.PreflightTest()
        with patch.object(fixtures, "OTHER_COMMIT", "c" * 40):
            self.new.setUp()
        self.addCleanup(self.new.doCleanups)
        self.args = Namespace(package=self.original.args.candidate, evidence=self.original.approved.parent,
                              selection=self.original.args.checkpoint_selection, retained=self.new.retained,
                              output=self.new.fixture.root / "requalified", source=fixtures.COMMIT,
                              cd_artifact="23", cd_run="37", package_id="42", evidence_id="43")
        self.select(artifact.read_json(self.new.record)["public"])

    def select(self, public):
        artifact.write_json(self.args.selection, {"schema": preflight.CHECKPOINT_SCHEMA, "mode": "rollout",
                            "id": "71", "run_id": 81, "source": public["source_commit"], "public": public})

    def decide(self, live=None):
        with redirect_stdout(StringIO()):
            return refresh.requalify(self.args, live or self.original.index)[0]

    def test_new_checkpoint_is_qualified_once_for_the_same_package_and_cd_receipt(self):
        self.assertEqual(self.decide(), "requalified")
        proof = artifact.read_json(self.args.output / "promotion-verification.json")
        self.assertEqual(proof["candidate"], artifact.read_json(self.original.approved)["candidate"])
        self.assertEqual(proof["last_good"]["source_commit"], "c" * 40)
        evidence = artifact.read_json(self.args.output / "requalification.json")
        self.assertEqual((evidence["cd_artifact_id"], evidence["cd_run_id"]), ("23", "37"))
        self.assertEqual(evidence["original_preflight_artifact_id"], "43")
        self.assertEqual(preflight.checkpoint_identity(artifact.read_json(self.args.output / "checkpoint.json")),
                         ("71", 81, "c" * 40, artifact.read_json(self.new.record)["public"]["version"]))
        # Follow the replacement receipt through the real prepare/activate boundary.
        job = self.original
        job.args.evidence = self.args.output
        job.args.retained = self.new.retained
        job.args.retained_source = "c" * 40
        job.provider = rollout_tests.Worker(proof, artifact.read_json(self.new.record), job.provider.version,
                                            job.provider.public_files)
        self.assertEqual(job.execute([job.index, job.index])["action"], "promote")
        self.assertEqual(job.provider.activations, [rollout_tests.VERSION])
        intent = artifact.read_json(job.args.checkpoint / "activation-intent.json")
        self.assertEqual(intent["previous"]["source_commit"], "c" * 40)
        self.assertEqual(intent["candidate"]["archive_sha256"],
                         artifact.read_json(self.original.approved)["candidate"]["archive_sha256"])

    def test_unchanged_input_reuses_original_evidence_without_requalification(self):
        artifact.write_json(self.args.selection, self.original.selection)
        self.assertEqual(self.decide(), "unchanged")
        self.assertFalse(self.args.output.exists())

    def test_obsolete_nightly_never_requests_approval_or_requalifies(self):
        self.assertEqual(self.decide(fixtures.version_index("f" * 40, fixtures.OTHER_DIGEST)), "obsolete")
        self.assertFalse(self.args.output.exists())

    def select_acknowledged_candidate(self):
        self.original.args.checkpoint_selection = self.args.selection.with_name("original-selection.json")
        artifact.write_json(self.original.args.checkpoint_selection, self.original.selection)
        self.original.execute([self.original.index, self.original.index])
        self.args.retained = self.original.args.checkpoint
        self.select(artifact.read_json(self.args.retained / "promotion-record.json")["public"])
        with zipfile.ZipFile(self.args.retained / f"public-demo-{fixtures.COMMIT}.zip") as archive:
            return {preflight.DEMO_ORIGIN + "/" + name: archive.read(name) for name in intents.PROBES}

    def packaging_decision(self, live=None):
        output = self.args.output.parent / "packaging-decision" / "decision.json"
        index = output.parent / "nightly.json"
        artifact.write_json(index, live or self.original.index)
        with redirect_stdout(StringIO()):
            code = preflight.main([
                "decide", "--source-commit", self.args.source, "--candidate", str(self.args.package),
                "--live-index", str(index), "--retained", str(self.args.retained),
                "--retained-source", self.args.source, "--checkpoint-selection", str(self.args.selection),
                "--output", str(output)])
        self.assertEqual(code, 0)
        return artifact.read_json(output)

    def assert_packaging_and_queue(self, action, fetch_factory):
        for entry in (self.packaging_decision, self.decide):
            with self.subTest(entry=entry.__name__), patch.object(
                    preflight, "read_public_bytes", side_effect=fetch_factory()) as fetch:
                result = entry()
                self.assertEqual(result["action"] if isinstance(result, dict) else result, action)
                self.assertFalse((self.args.output / "promotion-verification.json").exists())
                if action == "already-served":
                    observed = [call.args[0] for call in fetch.call_args_list]
                    self.assertIn(preflight.DEMO_ORIGIN + "/index.html", observed)
                    self.assertGreaterEqual(observed.count(preflight.DEMO_ORIGIN + "/demo.json"), 2)

    def test_same_source_from_both_paths_requires_all_exact_live_bytes(self):
        public = self.select_acknowledged_candidate()
        self.assert_packaging_and_queue("already-served", lambda: public.__getitem__)

    def test_same_source_and_stamps_with_wrong_index_hold_in_both_paths(self):
        public = self.select_acknowledged_candidate()
        public[preflight.DEMO_ORIGIN + "/index.html"] = b"<html>wrong build</html>"
        self.assert_packaging_and_queue("hold", lambda: public.__getitem__)

    def test_semantically_equivalent_stamps_with_different_bytes_hold_in_both_paths(self):
        public = self.select_acknowledged_candidate()
        stamp = preflight.DEMO_ORIGIN + "/demo.json"
        public[stamp] = json.dumps(json.loads(public[stamp]), indent=2).encode("utf-8")
        self.assert_packaging_and_queue("hold", lambda: public.__getitem__)

    def test_unavailable_probe_holds_in_both_paths(self):
        public = self.select_acknowledged_candidate()

        def fetch(url):
            if url.endswith("/index.html"):
                raise TimeoutError("fixture timeout")
            return public[url]

        self.assert_packaging_and_queue("hold", lambda: fetch)

    def test_identity_change_during_readback_holds_in_both_paths(self):
        public = self.select_acknowledged_candidate()

        def observation():
            stamp_count = 0

            def fetch(url):
                nonlocal stamp_count
                if url.endswith("/demo.json"):
                    stamp_count += 1
                    if stamp_count == 3:
                        other = {**json.loads(public[url]), "sourceRevision": "f" * 40}
                        return json.dumps(other).encode("utf-8")
                return public[url]

            return fetch

        self.assert_packaging_and_queue("hold", observation)

    def test_same_source_queue_refuses_a_package_different_from_the_approved_candidate(self):
        self.select_acknowledged_candidate()
        alternate = fixtures.PublicDemoArtifactTest()
        alternate.setUp()
        self.addCleanup(alternate.tearDown)
        self.args.package = alternate.root
        artifact.write_json(alternate.root / "nightly-receipt.json", self.original.index)
        with redirect_stdout(StringIO()):
            artifact.package(alternate.package_args(run_id="321"))
            artifact.archive(Namespace(
                artifact=alternate.root / "artifact",
                output=alternate.root / f"public-demo-{fixtures.COMMIT}.zip",
                receipt=alternate.root / artifact.ARCHIVE_RECEIPT_NAME))
        with patch.object(preflight, "read_public_bytes") as probe:
            packaged = self.packaging_decision()
            self.assertEqual(packaged["action"], "hold")
            self.assertIn("different verified retained archive", packaged["reason"])
            with self.assertRaisesRegex(artifact.ArtifactError, "different immutable candidate"):
                self.decide()
            probe.assert_not_called()

    def test_replaced_original_preflight_or_cd_artifact_fails_closed(self):
        self.args.cd_artifact = "999"
        with self.assertRaisesRegex(artifact.ArtifactError, "pinned CD"):
            self.decide()
        self.args.cd_artifact = "23"
        original = artifact.read_json(self.original.approved)
        original["candidate"]["archive_sha256"] = "sha256:" + "0" * 64
        artifact.write_json(self.original.approved, original)
        with self.assertRaisesRegex(artifact.ArtifactError, "immutable candidate"):
            self.decide()

    def test_operator_selected_ambiguous_checkpoint_requires_separate_disposition(self):
        selection = artifact.read_json(self.args.selection)
        artifact.write_json(self.args.selection, {**selection, "mode": "recovery"})
        self.assertEqual(self.decide(), "hold")
        self.assertFalse(self.args.output.exists())
