# SPDX-License-Identifier: MPL-2.0
"""Initial package lookup across a qualified predecessor's receipt publication."""

from argparse import Namespace
from contextlib import redirect_stdout
from io import StringIO
import unittest
from unittest.mock import Mock, patch

from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_pending_checkpoint as pending
from scripts import public_demo_preflight as preflight
from scripts import test_public_demo_artifact as packages
from scripts import test_public_demo_checkpoint as checkpoints


class InitialCheckpointTest(unittest.TestCase):
    def setUp(self):
        fixture = packages.PublicDemoArtifactTest()
        fixture.setUp()
        self.addCleanup(fixture.tearDown)
        index = packages.version_index()
        index["channels"]["nightly"]["artifact_id"] = "23"
        artifact.write_json(fixture.receipt, index)
        artifact.package(fixture.package_args())
        self.args = Namespace(repository=checkpoints.REPO, repository_id="2", seed="", attempt="1",
                              cd_artifact="23", cd_run="45", package=fixture.root / "artifact")
        self.observed = checkpoints.identity(packages.OTHER_COMMIT)
        self.current_cd = {"current": "true", "artifact_id": "23", "run_id": 45}
        self.cd = Mock(return_value=self.current_cd)
        self.wait = Mock()
        self.repo = checkpoints.CheckpointDiscoveryTest()
        self.repo.setUp()
        self.repo.seed_result = {}
        self.owner = checkpoints.run(81, status="in_progress", conclusion=None)
        self.repo.runs = {81: self.owner}
        self.repo.approved_runs.add(81)
        self.name = pending.intent_name(self.observed["source_commit"], self.observed["version"])
        self.intent = checkpoints.bundle(packages.OTHER_COMMIT, 71, 81, name=self.name)
        self.repo.artifacts.append(self.intent)
        self.step = {"name": pending.ACTIVATE_STEP, "status": "in_progress", "conclusion": None}
        self.job = {"id": 90, "run_id": 81, "status": "in_progress", "conclusion": None, "steps": [self.step]}
        self.jobs = [self.job]
        self.relation = self.enterContext(patch.object(artifact, "ancestor_relation", return_value="first_older"))

    def github(self, path, paginate=False):
        if path.endswith("/runs/81"):
            return self.owner
        if path.endswith("/runs/81/attempts/1/jobs?per_page=100"):
            self.assertTrue(paginate)
            return [{"jobs": self.jobs}]
        return self.repo.github(path, paginate)

    def lookup(self, repo, repo_id, seed):
        return preflight.discover_checkpoint(repo, repo_id, seed, lambda: self.observed, self.github, self.repo.seed)

    def pending(self, repo, repo_id, stamp):
        return pending.pending_rollout(repo, repo_id, stamp, self.github)

    def resolve(self):
        return pending.initial_checkpoint(self.args, self.lookup, lambda: self.observed, self.pending,
                                          self.cd, self.wait)

    def publish(self):
        self.repo.artifacts.append(checkpoints.bundle(packages.OTHER_COMMIT, 82, 81))

    def finish(self):
        self.owner.update(status="completed", conclusion="success")

    def test_producer_finishes_before_first_pending_probe(self):
        def finish_before_probe(*args):
            self.finish()
            self.publish()
            return self.pending(*args)

        result = pending.initial_checkpoint(self.args, self.lookup, lambda: self.observed,
                                            finish_before_probe, self.cd, self.wait)
        self.assertEqual((result["mode"], result["run_id"], result["id"]), ("rollout", 81, "82"))
        self.wait.assert_not_called()

    def test_waits_for_receipt_and_approved_first_attempt_to_finish(self):
        def tick(seconds):
            self.assertEqual(seconds, pending.WAIT_SECONDS)
            if self.wait.call_count == 1:
                self.publish()
                self.step.update(status="completed", conclusion="success")
                self.job.update(status="completed", conclusion="success")
            else:
                self.finish()

        self.wait.side_effect = tick
        result = self.resolve()
        self.assertEqual(result["mode"], "rollout")
        self.assertEqual(preflight.checkpoint_identity(result),
                         ("82", 81, self.observed["source_commit"], self.observed["version"]))
        self.assertEqual(self.wait.call_count, 2)
        self.assertEqual(self.cd.call_count, 3)

    def test_stubborn_pending_run_exhausts_fixed_budget(self):
        self.assertIn("bounded wait", self.resolve()["hold"])
        self.assertEqual(self.wait.call_count, pending.MAX_WAITS)
        self.assertEqual(sum(call.args[0] for call in self.wait.call_args_list), 30)

    def test_success_between_receipt_and_status_lookup_gets_one_final_read(self):
        def detect(*args):
            if self.wait.call_count:
                self.publish()
                self.finish()
            return self.pending(*args)
        result = pending.initial_checkpoint(self.args, self.lookup, lambda: self.observed, detect, self.cd, self.wait)
        self.assertEqual((result["run_id"], result["id"]), (81, "82"))
        self.wait.assert_called_once_with(pending.WAIT_SECONDS)

    def test_producer_failure_or_replacement_during_wait(self):
        def fail(_):
            self.owner.update(status="completed", conclusion="failure")
        self.wait.side_effect = fail
        self.assertEqual(self.resolve()["hold"], pending.PENDING)
        self.assertEqual(self.wait.call_count, 1)
        self.owner.update(status="in_progress", conclusion=None)
        self.wait.reset_mock()
        self.wait.side_effect = lambda _: self.intent.update(id=78)
        self.assertEqual(self.resolve()["hold"], pending.PENDING)
        self.assertEqual(self.wait.call_count, 1)

    def test_completed_wrong_producer_during_wait_cannot_replace_expected_receipt(self):
        def tick(_):
            self.repo.artifacts.append(checkpoints.bundle(packages.OTHER_COMMIT, 83, 88))
            self.repo.approved_runs.add(88)
            self.repo.runs[88] = checkpoints.run(88)
        self.wait.side_effect = tick
        self.assertIn("differs from the expected", self.resolve()["hold"])
        self.assertEqual(self.wait.call_count, 1)

    def test_public_or_qualified_nightly_change_stops_wait(self):
        self.wait.side_effect = lambda _: setattr(self, "observed", checkpoints.identity(packages.COMMIT))
        self.assertIn("identity changed", self.resolve()["hold"])
        self.wait.assert_called_once()
        self.observed = checkpoints.identity(packages.OTHER_COMMIT)
        self.wait.reset_mock(side_effect=True)
        self.cd.side_effect = [self.current_cd, {"current": "false"}]
        self.assertIn("no longer current", self.resolve()["hold"])
        self.wait.assert_called_once()

    def test_stale_unrelated_or_missing_receipt_never_waits(self):
        for changed in ({"current": "false"}, {**self.current_cd, "run_id": 46},
                        {**self.current_cd, "artifact_id": "24"}):
            with self.subTest(cd=changed):
                self.cd.return_value = changed
                self.assertIn("no longer current", self.resolve()["hold"])
                self.wait.assert_not_called()
        self.cd.return_value = self.current_cd
        for relation in ("first_newer", "divergent", "unknown"):
            with self.subTest(relation=relation):
                self.relation.return_value = relation
                self.assertEqual(self.resolve()["hold"], pending.PENDING)
                self.wait.assert_not_called()
        self.relation.return_value = "first_older"
        self.repo.artifacts.clear()
        self.assertEqual(self.resolve()["hold"], pending.PENDING)
        self.wait.assert_not_called()

    def test_manual_rerun_and_existing_checkpoint_do_not_poll(self):
        for attempt, cd_artifact, cd_run in (("2", "23", "45"), ("1", "", ""), ("1", "23", "")):
            with self.subTest(attempt=attempt, cd_artifact=cd_artifact):
                self.args.attempt, self.args.cd_artifact, self.args.cd_run = attempt, cd_artifact, cd_run
                self.assertEqual(self.resolve()["hold"], pending.PENDING)
                self.cd.assert_not_called()
                self.wait.assert_not_called()
        self.args.attempt, self.args.cd_artifact, self.args.cd_run = "1", "23", "45"
        self.finish()
        self.publish()
        self.assertEqual(self.resolve()["id"], "82")
        self.repo.artifacts.append(checkpoints.bundle(packages.OTHER_COMMIT, 83, 81))
        self.assertIn("Multiple approved", self.resolve()["hold"])
        self.cd.assert_not_called()
        self.wait.assert_not_called()

    def test_only_exact_intent_and_unique_started_approved_job_can_trigger_wait(self):
        for obj, update in (
                (self.owner, {"run_attempt": 2}), (self.owner, {"workflow_id": 94}),
                (self.owner, {"event": "workflow_dispatch"}), (self.owner, {"head_branch": "other"}),
                (self.owner, {"head_repository": {"id": 9}}), (self.owner, {"status": "queued"}),
                (self.intent, {"expired": True}), (self.intent, {"name": self.name + "-wrong"}),
                (self.intent["workflow_run"], {"head_repository_id": 9}),
                (self.step, {"status": "queued"}), (self.step, {"name": "Prepare"}),
                (self.step, {"status": "completed", "conclusion": "skipped"}),
                (self.job, {"status": "completed", "conclusion": "failure"}),
                (self.job, {"run_id": 99})):
            with self.subTest(change=update), patch.dict(obj, update):
                self.assertEqual(self.resolve()["hold"], pending.PENDING)
                self.wait.assert_not_called()
        self.repo.approved_runs.clear()
        self.assertEqual(self.resolve()["hold"], pending.PENDING)
        self.repo.approved_runs.add(81)
        self.jobs.append({**self.job, "id": 91})
        self.assertIn("Multiple pending", self.resolve()["hold"])
        self.jobs.pop()
        self.repo.artifacts.append({**self.intent, "id": 72})
        self.assertIn("Multiple pending", self.resolve()["hold"])
        self.wait.assert_not_called()

    def test_intent_name_binds_both_served_stamps_and_the_retained_intent(self):
        self.assertNotEqual(self.name, pending.intent_name(packages.COMMIT, self.observed["version"]))
        self.assertNotEqual(self.name, pending.intent_name(packages.OTHER_COMMIT, "other"))
        intent = self.args.package / "activation-intent.json"
        artifact.write_json(intent, {"schema": intents.SCHEMA, "candidate": self.observed})
        with redirect_stdout(StringIO()) as result:
            self.assertEqual(pending.main(["intent-name", "--intent", str(intent)]), 0)
        self.assertEqual(result.getvalue().strip(), self.name)
        with self.assertRaises(artifact.ArtifactError):
            pending.intent_name("bad", self.observed["version"])

    def test_two_distinct_approved_producers_with_the_same_intent_hold(self):
        self.repo.artifacts.append(checkpoints.bundle(packages.OTHER_COMMIT, 72, 88, name=self.name))
        self.repo.approved_runs.add(88)

        def github(path, paginate=False):
            if path.endswith("/runs/88"):
                return {**self.owner, "id": 88}
            if path.endswith("/runs/88/attempts/1/jobs?per_page=100"):
                return [{"jobs": [{**self.job, "id": 91, "run_id": 88}]}]
            return self.github(path, paginate)

        def detect(repo, repo_id, stamp):
            return pending.pending_rollout(repo, repo_id, stamp, github)

        result = pending.initial_checkpoint(self.args, self.lookup, lambda: self.observed, detect, self.cd, self.wait)
        self.assertIn("Multiple pending", result["hold"])
        self.wait.assert_not_called()

    def test_mismatched_packaged_cd_artifact_never_starts_wait(self):
        self.args.cd_artifact = "24"
        with self.assertRaisesRegex(artifact.ArtifactError, "originating CD artifact"):
            self.resolve()
        self.cd.assert_not_called()
        self.wait.assert_not_called()


if __name__ == "__main__":
    unittest.main()
