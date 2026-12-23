# SPDX-License-Identifier: MPL-2.0
"""Disposable registry and Pages fixtures for the OSS-413 recovery phases."""

import json
import os
import subprocess
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import call, patch
import urllib.error

from scripts import nightly_recovery as recovery
from scripts import wait_pages_artifact as artifact

PRIOR = "a" * 40
DOCS = "b" * 40
TARGET = "c" * 40
PRIOR_IMAGE = "sha256:" + "1" * 64
DOCS_IMAGE = "sha256:" + "2" * 64
TARGET_IMAGE = "sha256:" + "3" * 64
CONFIG = {
    "hub": {"commit": PRIOR, "digest": PRIOR_IMAGE, "build_run": 1},
    "docs": {"commit": DOCS, "digest": DOCS_IMAGE},
    "candidate": {"commit": TARGET, "digest": TARGET_IMAGE, "build_run": 2},
}


class ArtifactWaitTests(unittest.TestCase):
    def test_query_timeout_retries_and_then_settles_the_exact_artifact(self):
        name = "github-pages-prior"
        timeout = subprocess.TimeoutExpired("gh", artifact.QUERY_TIMEOUT_SECONDS)
        listed = subprocess.CompletedProcess("gh", 0, stdout="2\n")
        with (
            patch.object(artifact.subprocess, "run", side_effect=[timeout, listed]) as query,
            patch.object(artifact.time, "sleep") as sleep,
        ):
            self.assertEqual(artifact.wait_for_artifact(name, repository="example/panel", run_id="73"), 0)
        endpoint = "repos/example/panel/actions/runs/73/artifacts?name=github-pages-prior"
        self.assertEqual(query.call_args_list, [
            call(["gh", "api", endpoint, "--jq", ".total_count"],
                 capture_output=True, text=True, timeout=30, check=False),
        ] * 2)
        self.assertEqual(sleep.call_args_list, [call(10), call(20)])

    def test_never_visible_stops_after_the_last_query_without_settling(self):
        results = [
            subprocess.CompletedProcess("gh", 1, stdout="3"),
            subprocess.CompletedProcess("gh", 0, stdout="invalid count"),
            subprocess.CompletedProcess("gh", 0, stdout="0"),
        ] * 2
        with (
            patch.object(artifact.subprocess, "run", side_effect=results) as query,
            patch.object(artifact.time, "sleep") as sleep,
        ):
            self.assertEqual(artifact.wait_for_artifact("github-pages", repository="example/panel", run_id="73"), 1)
        self.assertEqual(query.call_count, 6)
        self.assertEqual(sleep.call_args_list, [call(10)] * 5)

    def test_main_advance_during_artifact_settlement_refuses_forward_deployment(self):
        plan = {"config": CONFIG, "images": {}}
        for phase in ("stage", "docs"):
            initial, _, expected_action = recovery.TRANSITIONS[phase]
            args = SimpleNamespace(phase=phase, run="73")
            main = {"sha": TARGET}

            def settle(_seconds):
                main["sha"] = "d" * 40

            with (
                self.subTest(phase=phase),
                patch.object(recovery, "qualify_images", return_value={}),
                patch.object(recovery, "observe", return_value=(initial, {}, {})),
                patch.object(recovery, "check_stable"),
                patch.object(recovery, "require_pages_settled"),
                patch.object(recovery, "verify_ci"),
                patch.object(recovery, "api", side_effect=lambda _path: main.copy()) as git_api,
                patch.object(artifact, "visible_count", return_value=1),
                patch.object(artifact.time, "sleep", side_effect=settle) as sleep,
            ):
                self.assertEqual(recovery.phase_check(args, plan, None, None)[1], expected_action)
                self.assertEqual(artifact.wait_for_artifact("github-pages", repository="example/panel", run_id="73"), 0)
                with self.assertRaisesRegex(ValueError, "Candidate is no longer main HEAD"):
                    recovery.phase_check(args, plan, None, None)
            self.assertEqual(sleep.call_args_list, [call(20)])
            self.assertEqual(git_api.call_args_list, [call("commits/main")] * 2)

    def test_recovery_compensation_remains_available_after_main_advances(self):
        args = SimpleNamespace(phase="restore-docs", run="73")
        initial, expected, action = recovery.TRANSITIONS[args.phase]
        plan = {"config": CONFIG, "images": {}}
        with (
            patch.object(recovery, "qualify_images", return_value={}),
            patch.object(recovery, "observe", return_value=(initial, {}, {})),
            patch.object(recovery, "check_stable"),
            patch.object(recovery, "require_pages_settled"),
            patch.object(recovery, "api", return_value={"sha": "d" * 40}) as git_api,
        ):
            self.assertEqual(recovery.phase_check(args, plan, None, None), (initial, action, expected))
        git_api.assert_not_called()

    def test_workflow_gates_the_fresh_recheck_and_deploy_on_artifact_settlement(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/cd.yml"
        source = workflow.read_text(encoding="utf-8")
        job = source.split("\n  recover-nightly:\n", 1)[1]
        upload = job.index("id: recovery_upload")
        wait = job.index("id: recovery_artifact_wait")
        recheck = job.index("id: pages_recheck")
        deploy = job.index("name: Deploy the selected Pages artifact")
        self.assertEqual([upload, wait, recheck, deploy], sorted([upload, wait, recheck, deploy]))
        self.assertIn("steps.recovery_upload.outcome == 'success'", job[wait:recheck])
        self.assertIn(
            """contains(fromJSON('["stage","final"]'), steps.decision.outputs.action)""",
            job[wait:recheck],
        )
        self.assertIn("python3 scripts/wait_pages_artifact.py --name github-pages", job[wait:recheck])
        self.assertIn("steps.recovery_upload.outcome == 'success'", job[recheck:deploy])
        self.assertIn(
            "(steps.decision.outputs.action == 'prior' || steps.recovery_artifact_wait.outcome == 'success')",
            job[recheck:deploy],
        )
        self.assertIn("python3 -m scripts.nightly_recovery decide", job[recheck:deploy])
        self.assertIn("steps.pages_recheck.outcome == 'success'", job[deploy:])
        self.assertIn("steps.pages_recheck.outputs.action != ''", job[deploy:])
        self.assertIn("steps.pages_recheck.outputs.action == steps.decision.outputs.action", job[deploy:])

    def test_ordinary_nightly_uses_the_same_bounded_waits_and_compensates_final_timeout(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/cd.yml"
        source = workflow.read_text(encoding="utf-8")
        for step, name in (
            ("probe_artifact_wait", "github-pages-nightly-probe"),
            ("final_artifact_wait", "github-pages"),
            ("rollback_artifact_wait", "github-pages-prior"),
        ):
            with self.subTest(step=step):
                body = source.split(f"id: {step}", 1)[1].split("\n      - name:", 1)[0]
                self.assertIn(f"python3 .trusted-release/scripts/wait_pages_artifact.py --name {name}", body)
        rollback = source.split("id: rollback\n", 1)[1].split("\n        env:", 1)[0]
        self.assertIn("always() && steps.stage_decision.outputs.action == 'stage'", rollback)
        self.assertIn("steps.final_artifact_wait.outcome == 'failure'", rollback)


class RegistryFixture:
    def __init__(self, tags, images):
        self.tags = tags
        self.images = images

    def tag(self, name):
        return self.tags.get(name)

    def image(self, digest, commit, *, with_provenance=True):
        if self.images[digest] != commit:
            raise ValueError("source mismatch")
        return {arch: digest for arch in ("amd64", "arm64")}


class RecoveryRehearsal(unittest.TestCase):
    def setUp(self):
        self.hub = RegistryFixture({"nightly": PRIOR_IMAGE, f"sha-{PRIOR}": PRIOR_IMAGE,
                                    f"sha-{TARGET}": TARGET_IMAGE},
                                   {PRIOR_IMAGE: PRIOR, TARGET_IMAGE: TARGET})
        self.ghcr = RegistryFixture({f"sha-{TARGET}": TARGET_IMAGE}, {TARGET_IMAGE: TARGET})
        stage_marker = f"/docs/candidate/{TARGET}/marker.json"
        prior = {"/version-index.json": b"prior", "/docs/nightly/": b"prior HTML",
                 "/docs/nightly/schemav1.yaml": b"prior OpenAPI", stage_marker: None}
        stage = {**prior, stage_marker: b"verified candidate marker"}
        final = {**stage, "/version-index.json": b"final", "/docs/nightly/": b"final HTML",
                 "/docs/nightly/schemav1.yaml": b"final OpenAPI"}
        self.sites = {"prior": prior, "stage": stage, "final": final}
        self.live = prior.copy()
        self.plan = {"config": CONFIG, "probes": {
            name: {path: None if bytes_ is None else recovery.digest(bytes_)
                   for path, bytes_ in files.items()}
            for name, files in self.sites.items()
        }}
        self.writes = []

    def observe(self):
        state, _, _ = recovery.observe(self.plan, self.hub, self.ghcr, self.live.__getitem__)
        return state

    def mutate(self, action):
        self.writes.append(action)
        if action in self.sites:
            self.live = self.sites[action].copy()
        elif action == "ghcr":
            self.ghcr.tags["nightly"] = TARGET_IMAGE
        else:
            self.hub.tags["nightly"] = {"hub": TARGET_IMAGE, "hub-prior": PRIOR_IMAGE}[action]

    def rehearse(self, phase):
        action, expected = recovery.decide(phase, self.observe())
        self.assertIsNotNone(action)
        # Crash before the write. Rechecking observations authorizes the same operation.
        self.assertEqual(recovery.decide(phase, self.observe()), (action, expected))
        self.mutate(action)
        # Crash after the write and before the success receipt. Remote state is
        # the only completion evidence available to a fresh runner.
        self.assertEqual(self.observe(), expected)
        self.assertEqual(recovery.decide(phase, self.observe()), (None, expected))
        self.assertEqual(recovery.qualify_images(CONFIG, self.hub, self.ghcr), {
            "hub_prior": {arch: PRIOR_IMAGE for arch in ("amd64", "arm64")},
            "hub_candidate": {arch: TARGET_IMAGE for arch in ("amd64", "arm64")},
            "ghcr_candidate": {arch: TARGET_IMAGE for arch in ("amd64", "arm64")},
        })
        self.assertNotIn(f"sha-{PRIOR}", self.ghcr.tags)

    def test_forward_crash_resume_every_mutation(self):
        for phase in ("stage", "hub", "docs", "commit"):
            with self.subTest(phase=phase):
                self.rehearse(phase)
        self.assertEqual(self.writes, ["stage", "hub", "final", "ghcr"])
        self.assertEqual(self.observe(), ("candidate", "candidate", "final"))

    def test_compensation_after_staging(self):
        for phase in ("stage", "restore-docs"):
            self.rehearse(phase)
        self.assertEqual(self.observe(), ("prior", "absent", "prior"))

    def test_compensation_after_hub_move(self):
        for phase in ("stage", "hub", "restore-hub", "restore-docs"):
            self.rehearse(phase)
        self.assertEqual(self.observe(), ("prior", "absent", "prior"))

    def test_compensation_after_final_docs(self):
        for phase in ("stage", "hub", "docs", "restore-hub", "restore-docs"):
            self.rehearse(phase)
        self.assertEqual(self.observe(), ("prior", "absent", "prior"))
        self.assertEqual(self.writes, ["stage", "hub", "final", "hub-prior", "prior"])

    def test_ghcr_commit_point_is_forward_only(self):
        for phase in ("stage", "hub", "docs", "commit"):
            self.rehearse(phase)
        for phase in ("restore-hub", "restore-docs"):
            with self.assertRaisesRegex(ValueError, "no action is authorized"):
                recovery.decide(phase, self.observe())
        self.assertEqual(recovery.decide("inspect", self.observe()),
                         (None, ("candidate", "candidate", "final")))

    def test_refuses_wrong_phase_and_unowned_aliases(self):
        with self.assertRaises(ValueError):
            recovery.decide("hub", self.observe())
        self.hub.tags["nightly"] = DOCS_IMAGE
        with self.assertRaisesRegex(ValueError, "outside the plan"):
            self.observe()

    def test_mixed_known_pages_can_restore_but_cannot_advance(self):
        self.rehearse("stage")
        self.rehearse("hub")
        self.live["/docs/nightly/schemav1.yaml"] = self.sites["final"]["/docs/nightly/schemav1.yaml"]
        with self.assertRaisesRegex(ValueError, "no action is authorized"):
            recovery.decide("docs", self.observe())
        for phase in ("restore-hub", "restore-docs"):
            self.rehearse(phase)
        self.assertEqual(self.observe(), ("prior", "absent", "prior"))

    def test_unowned_openapi_bytes_fail_closed(self):
        self.rehearse("stage")
        self.live["/docs/nightly/schemav1.yaml"] = b"unowned OpenAPI bytes"
        with self.assertRaisesRegex(ValueError, "bytes outside the plan"):
            self.observe()

    def test_candidate_missing_or_different_and_prior_lost_fail(self):
        for registry, tag, value in (
            (self.hub, f"sha-{PRIOR}", None),
            (self.ghcr, f"sha-{TARGET}", None),
            (self.ghcr, f"sha-{TARGET}", DOCS_IMAGE),
        ):
            original = registry.tags[tag]
            registry.tags[tag] = value
            with self.subTest(tag=tag, value=value), self.assertRaises(ValueError):
                recovery.qualify_images(CONFIG, self.hub, self.ghcr)
            registry.tags[tag] = original


class StableAliasTests(unittest.TestCase):
    """`latest` and `stable` belong to Stable, so recovery moves only `nightly`."""

    def run_main(self, *arguments, plan, hub, ghcr, decision=None):
        env = {"GITHUB_RUN_ID": "73", "GITHUB_REPOSITORY": recovery.REPOSITORY,
               "GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": "workflow_dispatch"}
        with (
            patch.dict(recovery.os.environ, env),
            patch("sys.argv", ["nightly_recovery", *arguments]),
            patch.object(recovery, "registries", return_value=(hub, ghcr)),
            patch.object(recovery, "load_plan", return_value=plan),
            patch.object(recovery, "phase_check", return_value=decision),
            patch.object(recovery.subprocess, "run") as docker,
        ):
            recovery.main()
        return docker

    def test_alias_actions_write_only_nightly(self):
        for phase, action, repository, target in (
            ("hub", "hub", recovery.HUB, TARGET_IMAGE),
            ("restore-hub", "hub-prior", recovery.HUB, PRIOR_IMAGE),
            ("commit", "ghcr", recovery.GHCR, TARGET_IMAGE),
        ):
            with self.subTest(action=action):
                docker = self.run_main("alias", "--phase", phase, plan={"config": CONFIG},
                                       hub=None, ghcr=None, decision=(None, action, None))
                self.assertEqual(docker.call_args_list, [
                    call(["docker", "buildx", "imagetools", "create", "--tag",
                          f"{repository}:nightly", f"{repository}@{target}"], check=True),
                ])

    def verify_hub_phase(self, hub_latest):
        """Run the real verification after the Hub move, with only `nightly` moved."""
        stable = {"commit": DOCS, "tag": "carbonpanel-v2.0.1", "version": "2.0.1",
                  "image": {"revision": DOCS, "digest": DOCS_IMAGE}}
        index = {"channels": {"stable": stable}}
        aliases = {"latest": DOCS_IMAGE, "stable": DOCS_IMAGE}
        hub = RegistryFixture({**aliases, "nightly": TARGET_IMAGE, f"sha-{PRIOR}": PRIOR_IMAGE,
                               f"sha-{TARGET}": TARGET_IMAGE},
                              {DOCS_IMAGE: DOCS, PRIOR_IMAGE: PRIOR, TARGET_IMAGE: TARGET})
        ghcr = RegistryFixture({**aliases, f"sha-{TARGET}": TARGET_IMAGE},
                               {DOCS_IMAGE: DOCS, TARGET_IMAGE: TARGET})
        plan = {"config": CONFIG, "images": recovery.qualify_images(CONFIG, hub, ghcr),
                "stable": recovery.verify_stable(index, hub, ghcr), "ci": {},
                "prior_aliases": {}, "pages_baseline": {}}
        hub.tags["latest"] = hub_latest
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "prior").mkdir()
            (root / "prior/version-index.json").write_text(json.dumps(index), encoding="utf-8")
            receipt = root / "receipt.json"
            with (
                patch.object(recovery, "observe_pages", return_value=("stage", {})),
                patch.object(recovery, "Path", side_effect=lambda name: (
                    receipt if name == "nightly-recovery-receipt.json" else Path(name))),
                patch("builtins.print"),
            ):
                self.run_main("verify", "--phase", "hub", "--directory", directory,
                              "--expected", "candidate,absent,stage", plan=plan, hub=hub, ghcr=ghcr)
            return json.loads(receipt.read_bytes())

    def test_verification_accepts_nightly_moved_with_stable_aliases_unchanged(self):
        receipt = self.verify_hub_phase(DOCS_IMAGE)
        self.assertEqual(receipt["state"]["docker_hub"], "candidate")
        self.assertEqual(receipt["stable"]["aliases"]["latest"],
                         {"docker_hub": DOCS_IMAGE, "ghcr": DOCS_IMAGE})

    def test_verification_refuses_latest_on_nightly(self):
        with self.assertRaisesRegex(ValueError, "Stable/latest aliases disagree"):
            self.verify_hub_phase(TARGET_IMAGE)


class QualificationTests(unittest.TestCase):
    def test_digest_address_checks_actual_bytes(self):
        with patch.object(recovery, "fetch", side_effect=[b'{"token":"token"}', b"{}"]):
            registry = recovery.Registry("example.invalid", "fixture", "https://example.invalid/token")
            with self.assertRaisesRegex(ValueError, "content differs"):
                registry.document("blobs", TARGET_IMAGE)

    def test_only_manifest_unknown_is_absence(self):
        from io import BytesIO

        for status, code, absent in ((404, "MANIFEST_UNKNOWN", True),
                                     (404, "NAME_UNKNOWN", False),
                                     (401, "UNAUTHORIZED", False)):
            body = BytesIO(json.dumps({"errors": [{"code": code}]}).encode())
            error = urllib.error.HTTPError("https://example.invalid", status, "error", {}, body)
            with patch.object(recovery, "fetch", side_effect=[b'{"token":"token"}', error]):
                registry = recovery.Registry("example.invalid", "fixture", "https://example.invalid/token")
                if absent:
                    self.assertIsNone(registry.tag("nightly"))
                else:
                    with self.assertRaises(urllib.error.HTTPError):
                        registry.tag("nightly")

    def test_buildkit_provenance_needs_repository_revision_and_subject(self):
        args = {"vcs:revision": TARGET, "vcs:source": "https://github.com/athNdev/carbonpanel.git"}
        statement = {"subject": [{"digest": {"sha256": TARGET_IMAGE[7:]}}],
                     "predicateType": "https://slsa.dev/provenance/v1",
                     "predicate": {"buildDefinition": {
                         "buildType": "https://github.com/moby/buildkit/docs",
                         "externalParameters": {"request": {"root": {"request": {"args": args}}}},
                     }}}
        recovery.verify_provenance(statement, TARGET_IMAGE, TARGET)
        with self.assertRaisesRegex(ValueError, "subject mismatch"):
            recovery.verify_provenance(statement, PRIOR_IMAGE, TARGET)
        with self.assertRaisesRegex(ValueError, "repository revision"):
            recovery.verify_provenance(statement, TARGET_IMAGE, PRIOR)
        args["vcs:source"] = "https://github.com/example/fork.git"
        with self.assertRaisesRegex(ValueError, "repository revision"):
            recovery.verify_provenance(statement, TARGET_IMAGE, TARGET)

    def test_push_log_receipt_requires_the_exact_immutable_build(self):
        record = {"path": ".github/workflows/cd.yml", "head_branch": "main", "head_sha": TARGET,
                  "conclusion": "success", "event": "workflow_dispatch",
                  "head_repository": {"full_name": recovery.REPOSITORY}}
        log = f"Build & Push #12 pushing manifest for docker.io/***/carbonpanel:sha-{TARGET}@{TARGET_IMAGE} 3.1s done\n"
        with patch.object(recovery, "api", return_value=record), patch.object(recovery, "run", return_value=log):
            recovery.verify_build_run(2, TARGET, TARGET_IMAGE)
            with self.assertRaisesRegex(ValueError, "lack the exact immutable push"):
                recovery.verify_build_run(2, TARGET, PRIOR_IMAGE)
        with patch.object(recovery, "api", return_value={**record, "head_branch": "topic"}):
            with self.assertRaisesRegex(ValueError, "trusted-main"):
                recovery.verify_build_run(2, TARGET, TARGET_IMAGE)

    def test_docs_tree_binding_covers_hidden_and_off_path_bytes(self):
        with tempfile.TemporaryDirectory() as directory:
            site = Path(directory)
            (site / ".nojekyll").write_bytes(b"")
            (site / "docs").mkdir()
            route = site / "docs/marker.json"
            route.write_bytes(b"first")
            initial = recovery.tree_digest(site)
            route.write_bytes(b"second")
            self.assertNotEqual(recovery.tree_digest(site), initial)

    def test_build_preserves_newer_verified_stable_identity(self):
        stable = {"commit": PRIOR, "tag": "carbonpanel-v2.0.1", "version": "2.0.1",
                  "image": {"revision": PRIOR, "digest": PRIOR_IMAGE}}
        public = {"channels": {"stable": stable}}
        hub = RegistryFixture({"latest": PRIOR_IMAGE, "stable": PRIOR_IMAGE}, {PRIOR_IMAGE: PRIOR})
        ghcr = RegistryFixture({"latest": PRIOR_IMAGE, "stable": PRIOR_IMAGE}, {PRIOR_IMAGE: PRIOR})
        identity = recovery.verify_stable(public, hub, ghcr)
        with patch.object(recovery.subprocess, "run") as builder:
            recovery.build_site(SimpleNamespace(run="17"), CONFIG["candidate"], "final", identity)
        self.assertEqual(len(builder.call_args_list), 2)
        for call in builder.call_args_list:
            env = call.kwargs["env"]
            self.assertEqual(env["CARBONPANEL_STABLE_TAG"], "carbonpanel-v2.0.1")
            self.assertEqual(env["CARBONPANEL_STABLE_REVISION"], PRIOR)
            self.assertEqual(env["CARBONPANEL_STABLE_DIGEST"], PRIOR_IMAGE)
        final = {"channels": {**public["channels"], "nightly": {
            "commit": TARGET, "image": {"revision": TARGET, "digest": TARGET_IMAGE}}},
                 "promotion": {"state": "final"}}
        recovery.verify_final_index(final, identity, CONFIG["candidate"])
        final["channels"]["stable"] = json.loads(Path("docs/website-source.json").read_bytes())["channels"]["stable"]
        with self.assertRaisesRegex(ValueError, "changes the publicly verified Stable identity"):
            recovery.verify_final_index(final, identity, CONFIG["candidate"])
        # Both aliases belong to Stable on both registries.
        for registry in (hub, ghcr):
            for alias in ("stable", "latest"):
                for value in (None, DOCS_IMAGE):
                    with self.subTest(registry=registry, alias=alias, value=value), \
                            patch.dict(registry.tags, {alias: value}), \
                            self.assertRaisesRegex(ValueError, "Stable/latest aliases disagree"):
                        recovery.verify_stable(public, hub, ghcr)
        self.assertEqual(recovery.verify_stable(public, hub, ghcr), identity)

        without_stable = [RegistryFixture({"latest": PRIOR_IMAGE}, {PRIOR_IMAGE: PRIOR})] * 2
        with self.assertRaisesRegex(ValueError, "Stable/latest aliases disagree"):
            recovery.verify_stable(public, *without_stable)

    def test_legacy_stable_may_lack_only_both_stable_aliases(self):
        tag = recovery.release.LEGACY_STABLE_TAG
        public = {"channels": {"stable": {
            "commit": PRIOR, "tag": tag, "version": tag.removeprefix("v"),
            "image": {"revision": PRIOR, "digest": PRIOR_IMAGE}}}}

        def verify(hub_tags, ghcr_tags):
            return recovery.verify_stable(public, RegistryFixture(hub_tags, {PRIOR_IMAGE: PRIOR}),
                                          RegistryFixture(ghcr_tags, {PRIOR_IMAGE: PRIOR}))

        latest = {"latest": PRIOR_IMAGE}
        both = {**latest, "stable": PRIOR_IMAGE}
        self.assertEqual(verify(latest, latest)["aliases"]["stable"], {"docker_hub": None, "ghcr": None})
        for hub_tags, ghcr_tags in ((both, latest), (latest, both), ({}, latest),
                                    (latest, {"latest": DOCS_IMAGE})):
            with self.subTest(hub=hub_tags, ghcr=ghcr_tags), \
                    self.assertRaisesRegex(ValueError, "Stable/latest aliases disagree"):
                verify(hub_tags, ghcr_tags)

    def test_legacy_stable_build_requires_exact_tracked_identity(self):
        tracked = recovery.stable_identity(json.loads(Path("docs/website-source.json").read_bytes()))
        with patch.object(recovery.subprocess, "run") as builder, \
                patch.dict(recovery.os.environ, {"CARBONPANEL_STABLE_TAG": "carbonpanel-v9.0.0"}):
            recovery.build_site(SimpleNamespace(run="17"), CONFIG["candidate"], "final", tracked)
        self.assertNotIn("CARBONPANEL_STABLE_TAG", builder.call_args.kwargs["env"])
        with self.assertRaisesRegex(ValueError, "Tracked legacy Stable source differs"):
            recovery.build_site(SimpleNamespace(run="17"), CONFIG["candidate"], "final",
                                {**tracked, "commit": PRIOR})

    def test_uncertain_pages_submission_blocks_mutation_until_provider_is_terminal(self):
        log = "Created deployment for " + TARGET + ", ID: first-plan-deployment"
        for status, settled in (("deployment_attempt_error", False), ("succeed", True),
                                ("deployment_cancelled", True), ("deployment_lost", False)):
            with self.subTest(status=status), patch.object(
                    recovery, "api", side_effect=[{"jobs": []}, {"status": status}]), patch.object(
                        recovery, "run", return_value=log):
                if settled:
                    recovery.require_failed_pages_run_settled("10")
                else:
                    with self.assertRaisesRegex(ValueError, "unconfirmed status"):
                        recovery.require_failed_pages_run_settled("10")

    def test_final_receipt_uses_actual_deployed_artifact_after_noop_retry(self):
        job_name = "Recover split Nightly (docs)"
        def jobs(outcome):
            return {"jobs": [{"name": job_name, "steps": [
                {"name": "Deploy the selected Pages artifact", "conclusion": outcome}
            ]}]}
        responses = [
            [{"id": 91, "sha": TARGET}, {"id": 90, "sha": TARGET}],
            [{"target_url": "https://github.com/example/repo/actions/runs/11"}],
            jobs("skipped"),
            [{"target_url": "https://github.com/example/repo/actions/runs/10"}],
            jobs("failure"),
            {"status": "succeed"},
            {"artifacts": [{"name": "github-pages", "id": 7, "expired": False}]},
        ]
        for actual in ("verified-final-tree", "different-tree"):
            with self.subTest(actual=actual), patch.object(recovery, "api", side_effect=responses), \
                    patch.object(recovery, "pages_provider_id", return_value="provider-10"), \
                    patch.object(recovery, "preserve_pages", return_value={"run_id": "10"}) as preserve, \
                    patch.object(recovery, "tree_digest", return_value=actual):
                plan = {"trees": {"final": "verified-final-tree"}}
                if actual != plan["trees"]["final"]:
                    with self.assertRaisesRegex(ValueError, "differs from the reviewed final tree"):
                        recovery.verify_final_deployment(plan)
                else:
                    receipt = recovery.verify_final_deployment(plan)
                    self.assertEqual(receipt, {"run_id": "10", "provider_deployment_id": "provider-10"})
                    self.assertEqual(preserve.call_args.args[1]["artifact_candidates"], ["7"])


@unittest.skipUnless(os.environ.get("NIGHTLY_RECOVERY_RENDER_REHEARSAL") == "true",
                     "requires Bun, Node and Buf")
class RenderedPlanRehearsal(unittest.TestCase):
    def test_candidate_and_final_docs_keep_the_newer_stable(self):
        revision = recovery.run("git", "rev-parse", "HEAD").strip()
        candidate = {"commit": revision, "digest": TARGET_IMAGE}
        stable = {"commit": revision, "digest": PRIOR_IMAGE,
                  "tag": "carbonpanel-v2.0.1", "version": "2.0.1"}
        args = SimpleNamespace(run="fixture")
        schema = f"0.0.0-nightly.{revision[:12]}"
        staged = recovery.build_site(args, candidate, "candidate", stable)
        recovery.check_routes(staged, recovery.prefix_for(revision), schema, guide_source=True)
        final = recovery.build_site(args, candidate, "final", stable)
        index = json.loads((final / "version-index.json").read_bytes())
        recovery.verify_final_index(index, stable, candidate)
        recovery.check_routes(final, "/docs/", stable["version"])
        recovery.check_routes(final, "/docs/nightly/", schema, guide_source=True)


if __name__ == "__main__":
    unittest.main()
