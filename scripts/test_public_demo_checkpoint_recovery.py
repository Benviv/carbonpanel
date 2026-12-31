# SPDX-License-Identifier: MPL-2.0
"""Offline recovery checks with the production GET-only Cloudflare provider."""

from argparse import Namespace
from contextlib import redirect_stdout
import io
import json
import unittest
from unittest.mock import patch
import zipfile

from scripts import cloudflare_workers_promotion as workers
from scripts import public_demo_activation_intent as intents
from scripts import public_demo_artifact as artifact
from scripts import public_demo_checkpoint_recovery as recovery
from scripts import test_cloudflare_workers_promotion as workers_fixture
from scripts import test_public_demo_artifact as fixtures


class CheckpointRecoveryTest(unittest.TestCase):
    def setUp(self):
        self.fixture = fixtures.PublicDemoArtifactTest()
        self.fixture.setUp()
        self.addCleanup(self.fixture.tearDown)
        root = self.fixture.root
        source = fixtures.COMMIT
        self.args = Namespace(
            source=source, package=root / "package", package_run="11", package_artifact="12",
            channel_run="21", channel_artifact="22", output=root / "output",
        )
        self.args.channel_receipt = self.fixture.channel_receipt(run_ids={"publication": "21", "ci": "31"})
        with redirect_stdout(io.StringIO()):
            artifact.pin_channel_receipt(self.fixture.pin_args(
                expect_publication_run="21", artifact_id="22", output=self.fixture.receipt))
            artifact.package(self.fixture.package_args(
                output=self.args.package, run_id="11", ci_run_id="31",
                workflow_ref=f"{recovery.REPOSITORY}/.github/workflows/public-demo-artifact.yml@refs/heads/main",
            ))
            self.archive = root / f"public-demo-{source}.zip"
            artifact.archive(Namespace(artifact=self.args.package, output=self.archive,
                                       receipt=root / artifact.ARCHIVE_RECEIPT_NAME))
        self.archive.rename(self.args.package / self.archive.name)
        self.archive = self.args.package / self.archive.name
        (root / artifact.ARCHIVE_RECEIPT_NAME).rename(self.args.package / artifact.ARCHIVE_RECEIPT_NAME)
        archive_sha = artifact.sha256_file(self.archive)
        manifest_sha = artifact.sha256_file(self.args.package / artifact.MANIFEST_NAME)
        version = artifact.read_json(self.args.package / artifact.MANIFEST_NAME)["demo_stamp"]["version"]
        decision = workers_fixture.qualification()
        decision["candidate"].update(archive_sha256=archive_sha, manifest_sha256=manifest_sha)
        model = workers_fixture.MockWorkers(
            candidate_archive=archive_sha, candidate_manifest=manifest_sha,
            candidate_identity=workers_fixture.identity(source, version),
        )
        version_id = workers_fixture.NEW_VERSION
        self.record = workers.promote(decision, version_id, model, source)
        self.record.update(account_id=workers_fixture.ACCOUNT, script_name=recovery.rollout.DEMO_WORKER,
                           origin=recovery.rollout.DEMO_ORIGIN)
        self.record["candidate"].update(packaging_run_id=11, package_artifact_id=12,
                                        cd_run_id=21, cd_receipt_artifact_id=22)
        self.record["deployment"]["deployment_id"] = "deployment-1"
        self.api = {}
        repository = {"id": recovery.REPOSITORY_ID}
        for run_id, workflow, event, conclusion in (
            (11, "public-demo-artifact.yml", "workflow_run", "failure"),
            (21, "cd.yml", "workflow_run", "success"),
            (31, "ci.yml", "push", "success"),
        ):
            self.api[f"workflows/{workflow}"] = {"id": run_id + 100}
            self.api[f"runs/{run_id}"] = {
                "id": run_id, "workflow_id": run_id + 100, "head_branch": "main", "head_sha": source, "event": event,
                "status": "completed", "run_attempt": 1, "repository": repository, "head_repository": repository,
                "conclusion": conclusion,
            }
        for identifier, run_id, name in ((12, 11, "public-demo"), (22, 21, "channel-receipt")):
            self.api[f"artifacts/{identifier}"] = {
                "id": identifier, "name": f"{name}-{source}", "expired": False,
                "workflow_run": {"id": run_id, "head_branch": "main", "head_sha": source,
                                 "repository_id": recovery.REPOSITORY_ID, "head_repository_id": recovery.REPOSITORY_ID},
            }
        self.jobs = [{"name": "Package and validate the demo candidate", "conclusion": "success"}]
        self.api["runs/11/attempts/1/jobs?per_page=100"] = [{"jobs": self.jobs}]
        self.deployment = {"id": "deployment-1", "versions": [{"version_id": version_id, "percentage": 100}]}
        self.annotation = workers.version_message(source, archive_sha, manifest_sha)
        with zipfile.ZipFile(self.archive) as files:
            self.public = {f"/{name}": files.read(name).decode() for name in intents.PROBES}
        self.calls = []
        self.provider = workers.CloudflareWorkersProvider(
            workers_fixture.ACCOUNT, recovery.rollout.DEMO_WORKER, recovery.rollout.DEMO_ORIGIN,
            "fixture-read-token", recovery.read_only_transport,
        )

    def github(self, path, paginate=False):
        payload = self.api[path.removeprefix(recovery.ACTIONS + "/")]
        self.assertEqual(isinstance(payload, list), paginate)
        return payload

    def transport(self, method, url, body, headers):
        self.calls.append((method, url, body, headers))
        route = url.removeprefix(self.provider.script_url)
        if route == "/deployments?per_page=1":
            result = {"deployments": [self.deployment]}
        elif route == f"/versions/{workers_fixture.NEW_VERSION}":
            result = {"annotations": {"workers/message": self.annotation}}
        else:
            return {"status": 200, "body": self.public[url.removeprefix(self.provider.origin)]}
        return {"status": 200, "body": json.dumps({"success": True, "result": result})}

    def recover(self, *, approved_sha=None):
        acknowledgement = json.dumps(self.record).encode()
        self.args.record_sha256 = approved_sha or artifact.sha256_bytes(acknowledgement)
        with patch.object(recovery.rollout, "request", side_effect=self.transport), redirect_stdout(io.StringIO()):
            evidence = recovery.recover(self.args, acknowledgement, self.provider, workers_fixture.ACCOUNT, self.github)
        return evidence, acknowledgement

    def test_retains_original_four_files_and_only_reads(self):
        evidence, acknowledgement = self.recover()
        self.assertFalse(evidence["deployment_performed"])
        self.assertEqual(evidence["deployment_id"], "deployment-1")
        self.assertEqual(evidence["cd_receipt_artifact_id"], "22")
        self.assertEqual({path.name for path in self.args.output.iterdir()},
                         {self.archive.name, artifact.MANIFEST_NAME, artifact.ARCHIVE_RECEIPT_NAME,
                          "promotion-record.json"})
        for name in (self.archive.name, artifact.MANIFEST_NAME, artifact.ARCHIVE_RECEIPT_NAME):
            self.assertEqual((self.args.output / name).read_bytes(), (self.args.package / name).read_bytes())
        self.assertEqual((self.args.output / "promotion-record.json").read_bytes(), acknowledgement)
        self.assertTrue(all(method == "GET" and body is None for method, _, body, _ in self.calls))
        self.assertTrue(all("Authorization" not in headers for _, url, _, headers in self.calls
                            if url.startswith(self.provider.origin)))

    def test_wrong_producer_is_refused_before_contacting_workers(self):
        for key, field, bad in (
            ("runs/11", "workflow_id", 101), ("runs/21", "head_sha", fixtures.OTHER_COMMIT),
            ("runs/31", "conclusion", "failure"), ("runs/11", "run_attempt", 2),
            ("artifacts/22", "expired", True),
            ("artifacts/22", "workflow_run",
             {**self.api["artifacts/22"]["workflow_run"], "id": 99}),
        ):
            with self.subTest(key=key, field=field):
                original = self.api[key][field]
                self.api[key][field] = bad
                with self.assertRaisesRegex(artifact.ArtifactError, "trusted main|must both pass"):
                    self.recover()
                self.api[key][field] = original
        self.jobs[0]["conclusion"] = "failure"
        with self.assertRaisesRegex(artifact.ArtifactError, "packaging job did not successfully"):
            self.recover()
        self.assertEqual(self.calls, [])
        self.assertFalse(self.args.output.exists())

    def test_changed_acknowledgement_or_archived_nightly_digest_is_refused(self):
        with self.assertRaisesRegex(artifact.ArtifactError, "approved digest"):
            self.recover(approved_sha=fixtures.OTHER_DIGEST)
        self.fixture.channel_receipt(digest=fixtures.OTHER_DIGEST)
        with self.assertRaisesRegex(artifact.ArtifactError, "channel receipt digest"):
            self.recover()
        self.assertEqual(self.calls, [])
        self.assertFalse(self.args.output.exists())

    def test_staging_cannot_be_retained_as_an_acknowledgement(self):
        self.record["deployment"]["write"] = "staged"
        with self.assertRaisesRegex(artifact.ArtifactError, "acknowledged activation"):
            self.recover()
        self.assertEqual(self.calls, [])
        self.assertFalse(self.args.output.exists())

    def test_same_version_under_a_different_deployment_is_refused(self):
        self.deployment["id"] = "deployment-2"
        with self.assertRaisesRegex(artifact.ArtifactError, "differs from the acknowledged checkpoint"):
            self.recover()
        self.assertFalse(self.args.output.exists())

    def test_public_stamp_without_matching_index_bytes_is_refused(self):
        self.public["/index.html"] += "changed"
        with self.assertRaisesRegex(artifact.ArtifactError, "public /index.html bytes differ"):
            self.recover()
        self.assertFalse(self.args.output.exists())

    def test_deployment_changed_after_the_public_read_is_refused(self):
        read = self.provider.active_deployment

        def observe():
            result = read()
            self.deployment["id"] = "deployment-2"
            return result

        with patch.object(self.provider, "active_deployment", side_effect=observe):
            with self.assertRaisesRegex(artifact.ArtifactError, "changed during recovery"):
                self.recover()
        self.assertFalse(self.args.output.exists())


class ReadOnlyTransportTest(unittest.TestCase):
    def test_refuses_every_example_write_before_using_the_network(self):
        with patch.object(recovery.rollout, "request") as network:
            for method, body in (("POST", {}), ("PUT", None), ("PATCH", {}), ("DELETE", None), ("GET", {})):
                with self.subTest(method=method), self.assertRaisesRegex(artifact.ArtifactError, "only permits GET"):
                    recovery.read_only_transport(method, "https://api.cloudflare.com", body, {})
            network.assert_not_called()


if __name__ == "__main__":
    unittest.main()
