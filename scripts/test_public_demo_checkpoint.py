# SPDX-License-Identifier: MPL-2.0
"""Read-only retained checkpoint discovery boundary."""

from argparse import Namespace
import unittest
from unittest.mock import patch
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_preflight as preflight


REPO = "org/repo"
FIRST = "a" * 40
NEXT = "b" * 40


def identity(source):
    return {"source_commit": source, "version": f"public-demo-{source}"}


def run(number, **override):
    return {"id": number, "run_attempt": 1, "workflow_id": 93,
            "path": "org/repo/.github/workflows/public-demo-worker-rollout.yml@main",
            "event": "workflow_run", "head_branch": "main", "status": "completed",
            "conclusion": "success", "repository": {"id": 2}, "head_repository": {"id": 2},
            **override}


def bundle(source, identity, number, **override):
    return {"id": identity, "name": f"public-demo-last-good-{source}", "expired": False,
            "workflow_run": {"id": number, "head_branch": "main",
                             "repository_id": 2, "head_repository_id": 2}, **override}


class CheckpointDiscoveryTest(unittest.TestCase):
    def setUp(self):
        self.artifacts = []
        self.runs = {}
        self.approved_runs = set()
        self.seed_result = {"id": "11", "run_id": 40, "source": FIRST}
        self.seed_calls = []
        self.api_calls = []

    def github(self, path, paginate=False):
        self.api_calls.append(path)
        if "/artifacts?" in path:
            self.assertTrue(paginate)
            name = path.split("name=", 1)[1].split("&", 1)[0]
            return [{"artifacts": [item]} for item in self.artifacts if item["name"] == name]
        if path == f"repos/{REPO}/actions/workflows/public-demo-worker-rollout.yml":
            return {"id": 93}
        number = int(path.split("/runs/", 1)[1].split("/", 1)[0])
        if path.endswith("/attempts/1"):
            return self.runs[number]
        if path.endswith("/approvals"):
            return [{"state": "approved", "environments": [{"name": "public-demo"}]}] if number in self.approved_runs else []
        self.fail(f"Unexpected GitHub request: {path}")

    def seed(self, identifier, repository, repository_id):
        self.seed_calls.append((identifier, repository, repository_id))
        return self.seed_result

    def resolve(self, source, after=None, pin="11"):
        observations = iter([identity(source), identity(after or source)])
        return preflight.discover_checkpoint(REPO, "2", pin, lambda: next(observations),
                                             self.github, self.seed)

    def test_bootstrap_requires_the_initial_seed_for_the_current_public_source(self):
        selected = self.resolve(FIRST)
        self.assertEqual(preflight.checkpoint_identity(selected), ("11", 40, FIRST, identity(FIRST)["version"]))
        self.assertEqual(selected["mode"], "bootstrap")
        self.assertIn("no retained approved checkpoint", self.resolve(NEXT)["hold"])

    def test_routine_promotion_advances_without_reading_or_updating_seed(self):
        self.artifacts.extend([bundle(FIRST, 21, 51), bundle(NEXT, 22, 52)])
        self.runs = {51: run(51), 52: run(52)}
        self.approved_runs = {51, 52}
        selected = self.resolve(NEXT)
        self.assertEqual(preflight.checkpoint_identity(selected), ("22", 52, NEXT, identity(NEXT)["version"]))
        self.assertEqual(selected["mode"], "rollout")
        self.assertEqual(self.seed_calls, [])
        self.assertIn(f"repos/{REPO}/actions/runs/52/attempts/1", self.api_calls)

    def test_rollback_uses_last_good_for_served_source_instead_of_newest_run(self):
        self.artifacts.extend([bundle(FIRST, 21, 51), bundle(NEXT, 22, 52)])
        self.runs = {51: run(51), 52: run(52, conclusion="failure")}
        self.approved_runs = {51, 52}
        self.assertEqual(self.resolve(FIRST)["id"], "21")
        self.assertEqual(self.seed_calls, [])
        self.assertIn("no retained approved checkpoint", self.resolve(NEXT)["hold"])

    def test_partial_producer_is_held_until_approved_attempt_finishes(self):
        self.artifacts = [bundle(NEXT, 22, 52)]
        self.runs = {52: run(52, status="in_progress", conclusion=None)}
        self.approved_runs = {52}
        self.assertIn("no retained approved checkpoint", self.resolve(NEXT)["hold"])
        self.runs[52] = run(52)
        self.assertEqual(self.resolve(NEXT)["id"], "22")

    def test_unapproved_wrong_workflow_and_expired_checkpoints_do_not_advance(self):
        self.artifacts = [bundle(NEXT, 21, 51), bundle(NEXT, 22, 52),
                          bundle(NEXT, 23, 53, expired=True), bundle(
                              NEXT, 24, 54, workflow_run={
                                  "id": 54, "head_branch": "main", "repository_id": 2, "head_repository_id": 9})]
        self.runs = {51: run(51), 52: run(52, workflow_id=94)}
        self.approved_runs = {52, 53, 54}
        self.assertIn("no retained approved checkpoint", self.resolve(NEXT)["hold"])
        self.assertNotIn(f"repos/{REPO}/actions/runs/53/attempts/1", self.api_calls)
        self.assertNotIn(f"repos/{REPO}/actions/runs/54/attempts/1", self.api_calls)

    def test_split_public_stamps_hold_without_selecting_a_checkpoint(self):
        outcome = preflight.discover_checkpoint(REPO, "2", "11", lambda: None, self.github, self.seed)
        self.assertIn("stamps disagree", outcome["hold"])
        self.assertEqual(self.api_calls, [])
        self.assertEqual(self.seed_calls, [])

    def test_conflicting_approved_checkpoints_and_public_transition_hold(self):
        self.artifacts = [bundle(NEXT, 21, 51), bundle(NEXT, 22, 52)]
        self.runs = {51: run(51), 52: run(52)}
        self.approved_runs = {51, 52}
        self.assertIn("Multiple approved checkpoints", self.resolve(NEXT)["hold"])
        self.assertEqual(self.seed_calls, [])
        self.artifacts.pop()
        self.assertIn("public demo changed", self.resolve(NEXT, after=FIRST)["hold"])

    def test_ambiguous_checkpoint_requires_a_pin_in_the_vetted_set(self):
        self.artifacts = [bundle(NEXT, 21, 51), bundle(NEXT, 22, 52), bundle(NEXT, 23, 53),
                          bundle(NEXT, 24, 54, expired=True)]
        self.runs = {51: run(51), 52: run(52), 53: run(53)}
        self.approved_runs = {51, 52, 54}
        selected = self.resolve(NEXT, pin="22")
        self.assertEqual(selected["mode"], "recovery")
        self.assertEqual(preflight.checkpoint_identity(selected), ("22", 52, NEXT, identity(NEXT)["version"]))
        for pin in ("", "11", "23", "24"):
            with self.subTest(pin=pin):
                self.assertIn("Multiple approved checkpoints", self.resolve(NEXT, pin=pin)["hold"])
        self.assertEqual(self.seed_calls, [])
        self.assertIn("public demo changed", self.resolve(NEXT, after=FIRST, pin="22")["hold"])


class CheckpointRecoveryRolloutTest(unittest.TestCase):
    def setUp(self):
        # Reuse the protected rollout fixture, including real candidate and retained archive bytes.
        from scripts import test_public_demo_worker_rollout as worker
        self.case = worker.WorkerRolloutTest()
        self.case.setUp()
        self.addCleanup(self.case.doCleanups)
        self.discovery = CheckpointDiscoveryTest()
        self.discovery.setUp()
        source = self.case.args.retained_source
        self.discovery.artifacts = [bundle(source, 42, 88), bundle(source, 43, 89)]
        self.discovery.runs = {88: run(88), 89: run(89)}
        self.discovery.approved_runs = {88, 89}
        self.selection = self.select("42")
        self.assertEqual(self.selection["mode"], "recovery")
        artifact.write_json(self.case.approved.parent / "checkpoint.json", self.selection)
        artifact.write_json(self.case.args.checkpoint_selection, self.selection)

    def select(self, pin):
        return preflight.discover_checkpoint(REPO, "2", pin, lambda: self.case.selection["public"],
                                             self.discovery.github, self.discovery.seed)

    def assert_no_mutation(self):
        self.assertEqual(self.case.provider.uploads, 0)
        self.assertEqual(self.case.provider.activations, [])

    def test_vetted_pin_binds_activation_and_controlled_recovery(self):
        index = self.case.index
        self.assertEqual(self.case.execute([index, index])["action"], "promote")
        self.assertEqual(self.case.provider.uploads, 1)
        self.assertEqual(len(self.case.provider.activations), 1)
        args = self.case.args
        durable = artifact.read_json(args.intent)
        self.assertEqual(durable["checkpoint"], self.selection)
        self.assertEqual(self.case.provider.message, intents.marker(durable))
        self.assertEqual(durable["previous"]["version_id"], self.case.provider.previous["version_id"])

        # Model losing the acknowledgement while retaining the immutable intent.
        def public_digest(path):
            with zipfile.ZipFile(args.intent.parent / f"public-demo-{args.source_commit}.zip") as archive:
                return artifact.sha256_bytes(archive.read(path.lstrip("/")))

        with patch.object(self.case.provider, "public_file_digest", side_effect=public_digest, create=True):
            recovered = intents.recover(durable, args.expected_marker, args.intent.parent, args.retained,
                                        self.case.provider)
        self.assertEqual(recovered["deployment_id"], self.case.provider.transaction)
        bundle = args.checkpoint.parent / "verified-recovery"
        intents.retain_recovered(bundle, args.intent.parent, recovered, durable)
        self.assertEqual(artifact.read_json(bundle / "recovery-record.json")["schema"], intents.RECOVERY_SCHEMA)
        self.assertEqual(len(self.case.provider.activations), 1)

        # Relabeling the evidence cannot turn the readback into an ordinary acknowledgement.
        (bundle / "recovery-record.json").rename(bundle / "promotion-record.json")
        next_preflight = Namespace(
            candidate=args.candidate, source_commit=args.source_commit,
            live_index=args.scratch / "live-index.json", retained=bundle,
            retained_source=args.source_commit, hold_reason=None,
            output=args.scratch / "recovered-preflight" / "decision.json")
        with self.assertRaisesRegex(artifact.ArtifactError, "acknowledged Workers promotion record"):
            preflight.preflight(next_preflight)
        self.assertFalse(next_preflight.output.exists())

    def test_another_vetted_pin_while_waiting_requires_new_qualification(self):
        artifact.write_json(self.case.args.checkpoint_selection, self.select("43"))
        result = self.case.execute([])
        self.assertEqual(result["action"], "hold")
        self.assertIn("changed after packaging", result["reason"])
        self.assert_no_mutation()

    def test_stale_pin_with_same_public_source_and_version_cannot_upload(self):
        active = self.case.provider.active_deployment()
        active["version_id"] = "30aa385a-e24d-424d-8a8d-d547041ad6ba"
        with patch.object(self.case.provider, "active_deployment", return_value=active):
            with self.assertRaisesRegex(promotion.PromotionError, "active Workers version differs"):
                self.case.execute([self.case.index])
        self.assert_no_mutation()

    def test_active_source_and_digests_must_match_the_pinned_archive(self):
        for key, wrong, message in (
                ("source_commit", FIRST, "refusing a stale qualification"),
                ("archive_sha256", "sha256:" + FIRST + "a" * 24, "archive digest does not match"),
                ("manifest_sha256", "sha256:" + FIRST + "a" * 24, "manifest digest does not match")):
            active = {**self.case.provider.active_deployment(), key: wrong}
            with self.subTest(key=key), patch.object(self.case.provider, "active_deployment", return_value=active):
                with self.assertRaisesRegex(promotion.PromotionError, message):
                    self.case.execute([self.case.index])
                self.assert_no_mutation()

    def test_pin_never_bypasses_archive_integrity(self):
        retained = self.case.args.retained
        (retained / f"public-demo-{self.case.args.retained_source}.zip").write_bytes(b"invalid retained bytes")
        with self.assertRaisesRegex(artifact.ArtifactError, "archive hash disagrees"):
            self.case.execute([self.case.index])
        self.assert_no_mutation()
