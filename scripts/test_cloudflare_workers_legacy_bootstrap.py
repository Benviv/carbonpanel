#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Offline tests for the one-time legacy demo bootstrap seam."""

import json
import contextlib
import io
import tempfile
import unittest
from pathlib import Path

try:
    from scripts import cloudflare_workers_promotion as promotion
    from scripts import cloudflare_workers_legacy_bootstrap as bootstrap
    from scripts.public_demo_artifact import canonical_json, sha256_bytes
except ImportError:  # pragma: no cover - direct ``python3 scripts/...`` execution.
    import cloudflare_workers_promotion as promotion  # type: ignore[no-redef]
    import cloudflare_workers_legacy_bootstrap as bootstrap  # type: ignore[no-redef]
    from public_demo_artifact import canonical_json, sha256_bytes  # type: ignore[no-redef]

SCRIPT = "carbonpanel-demo"
LEGACY_VERSION = "bdbe23bc-a374-421f-b613-9b9acbffe4b7"
LEGACY_COMMIT = "56f7db26721eecaafe928ed4fa0ef4b5a7392826"
COMMIT = "a" * 40
NEW_VERSION = "version-new"
NOW = "2026-12-10T10:00:00Z"
ISSUED = "2026-12-10T09:00:00Z"
EXPIRES = "2026-12-10T11:00:00Z"
NONCE = "0123456789abcdef0123456789abcdef"
ARCHIVE = "sha256:" + "d" * 64
MANIFEST = "sha256:" + "e" * 64


def body(source_revision, stamp, marker="body"):
    return json.dumps({
        "profile": "public-demo",
        "sourceRevision": source_revision,
        "version": stamp,
        "marker": marker,
    }, sort_keys=True)


LEGACY_BODY = body(LEGACY_COMMIT, "legacy-stamp", "legacy-body")
CANDIDATE_BODY = body(COMMIT, "candidate-stamp", "candidate-body")


def capture(**overrides):
    value = {
        "schema": bootstrap.CAPTURE_SCHEMA,
        "provenance": {
            "source": f"workers-deployment:{LEGACY_VERSION}",
            "mode": "read-only",
            "observed_at": "2026-12-10T09:30:00Z",
            "mutations": 0,
        },
        "version_id": LEGACY_VERSION,
        "deployment_id": "deploy-legacy",
        "source_commit": LEGACY_COMMIT,
        "package": "review-fix-3",
        "profile": "public-demo",
        "deployment_created_at": "2026-12-04T10:17:35.550Z",
        "traffic_percentage": 100,
        "served_body": LEGACY_BODY,
        "served_sha256": sha256_bytes(LEGACY_BODY.encode("utf-8")),
        "bytes_provenance": "live-read-only",
    }
    value.update(overrides)
    return value


def candidate(**overrides):
    value = {
        "source_commit": COMMIT,
        "version_id": NEW_VERSION,
        "archive_sha256": ARCHIVE,
        "manifest_sha256": MANIFEST,
        "served_sha256": sha256_bytes(CANDIDATE_BODY.encode("utf-8")),
        "evidence": {
            "verification": "gates/nightly/verify.json",
            "served_capture": "gates/nightly/served.json",
        },
    }
    value.update(overrides)
    return value


def authorization(target="disposable", **overrides):
    value = {
        "schema": bootstrap.AUTHORIZATION_SCHEMA,
        "mode": "explicit-one-time",
        "approved_by": "Atharv N",
        "ticket": "CARBON-123",
        "reason": "One-time bootstrap from the pre-annotation demo Worker.",
        "nonce": NONCE,
        "issued_at": ISSUED,
        "expires_at": EXPIRES,
        "scope": {
            "target": target,
            "script": SCRIPT,
            "from_version_id": LEGACY_VERSION,
            "to_source_commit": COMMIT,
        },
    }
    value.update(overrides)
    return value


def ledger(script=SCRIPT, nonces=None):
    return {"schema": bootstrap.LEDGER_SCHEMA, "script": script,
            "nonces": list(nonces or [])}


class DisposableTargetTest(unittest.TestCase):
    def test_public_identity_follows_the_activated_version(self):
        target = bootstrap.DisposableWorkersTarget()
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                      archive_sha256=ARCHIVE, manifest_sha256=MANIFEST)
        target.activate(LEGACY_VERSION)
        self.assertEqual(target.public_body(), LEGACY_BODY)
        target.activate(NEW_VERSION)
        self.assertEqual(target.public_body(), CANDIDATE_BODY)
        self.assertEqual(target.history, [LEGACY_VERSION, NEW_VERSION])

    def test_versions_are_immutable(self):
        target = bootstrap.DisposableWorkersTarget()
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        with self.assertRaises(bootstrap.BootstrapError):
            target.upload(LEGACY_VERSION, CANDIDATE_BODY, metadata="legacy")

    def test_message_versions_need_both_digests(self):
        target = bootstrap.DisposableWorkersTarget()
        with self.assertRaises(bootstrap.BootstrapError):
            target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                          archive_sha256=ARCHIVE, metadata="message")

    def test_stale_reads_expose_the_previous_version_once(self):
        target = bootstrap.DisposableWorkersTarget(stale_public_reads=1)
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                      archive_sha256=ARCHIVE, manifest_sha256=MANIFEST)
        target.activate(LEGACY_VERSION)
        target.activate(NEW_VERSION)
        self.assertEqual(target.public_body(), LEGACY_BODY)
        self.assertEqual(target.public_body(), CANDIDATE_BODY)


class CaptureBindingTest(unittest.TestCase):
    def test_binds_a_read_only_capture_to_the_public_identity(self):
        bound = bootstrap.bind_capture(capture(), LEGACY_BODY)
        self.assertEqual(bound["version_id"], LEGACY_VERSION)
        self.assertEqual(bound["binding"]["served_sha256"],
                         sha256_bytes(LEGACY_BODY.encode("utf-8")))
        self.assertEqual(bound["binding"]["stamp"], "legacy-stamp")
        self.assertTrue(bound["binding"]["bytes_identical"])
        self.assertTrue(bound["binding"]["hosted_verified"])

    def test_recorded_handoff_is_not_hosted_verified(self):
        bound = bootstrap.bind_capture(
            capture(bytes_provenance="recorded-handoff"), LEGACY_BODY)
        self.assertFalse(bound["binding"]["hosted_verified"])

    def test_refuses_public_bytes_that_differ_from_the_capture(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "do not match"):
            bootstrap.bind_capture(capture(), CANDIDATE_BODY)

    def test_refuses_public_identity_for_another_source_revision(self):
        other = body(COMMIT, "legacy-stamp", "legacy-body")
        with self.assertRaisesRegex(bootstrap.BootstrapError, "source revision"):
            bootstrap.bind_capture(
                capture(served_body=other,
                        served_sha256=sha256_bytes(other.encode("utf-8"))), other)

    def test_refuses_public_identity_for_another_profile(self):
        other = json.dumps({"profile": "other", "sourceRevision": LEGACY_COMMIT,
                            "version": "legacy-stamp", "marker": "legacy-body"},
                           sort_keys=True)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "profile"):
            bootstrap.bind_capture(
                capture(served_body=other,
                        served_sha256=sha256_bytes(other.encode("utf-8"))), other)

    def test_refuses_public_identity_without_a_stamp(self):
        other = json.dumps({"profile": "public-demo", "sourceRevision": LEGACY_COMMIT},
                           sort_keys=True)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "version stamp"):
            bootstrap.bind_capture(
                capture(served_body=other,
                        served_sha256=sha256_bytes(other.encode("utf-8"))), other)

    def test_refuses_a_capture_without_a_provenance_object(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "provenance"):
            bootstrap.normalize_capture(capture(provenance=None))

    def test_refuses_a_non_read_only_capture(self):
        value = capture(provenance={**capture()["provenance"], "mode": "api"})
        with self.assertRaisesRegex(bootstrap.BootstrapError, "read-only"):
            bootstrap.normalize_capture(value)

    def test_refuses_a_capture_with_a_mutation_attempt(self):
        value = capture(provenance={**capture()["provenance"], "mutations": 1})
        with self.assertRaisesRegex(bootstrap.BootstrapError, "mutation"):
            bootstrap.normalize_capture(value)

    def test_refuses_a_capture_digest_that_does_not_hash_its_body(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "does not hash"):
            bootstrap.normalize_capture(
                capture(served_sha256="sha256:" + "0" * 64))

    def test_refuses_a_capture_that_is_not_at_full_traffic(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "100"):
            bootstrap.normalize_capture(capture(traffic_percentage=90))

    def test_refuses_an_unknown_bytes_provenance(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "provenance"):
            bootstrap.normalize_capture(capture(bytes_provenance="imagined"))


class PlanTest(unittest.TestCase):
    def plan(self, target="disposable", capture_value=None, candidate_value=None,
             authorization_value=None, created_at=NOW):
        return bootstrap.plan_bootstrap(
            capture_value or capture(), LEGACY_BODY,
            candidate_value or candidate(),
            authorization_value or authorization(target), SCRIPT,
            target=target, created_at=created_at)

    def test_plan_keeps_the_legacy_identity_and_candidate_byte_proofs(self):
        plan = self.plan()
        self.assertEqual(plan["capture"]["version_id"], LEGACY_VERSION)
        self.assertEqual(plan["capture"]["source_commit"], LEGACY_COMMIT)
        self.assertEqual(plan["candidate"]["archive_sha256"], ARCHIVE)
        self.assertEqual(plan["candidate"]["manifest_sha256"], MANIFEST)
        self.assertEqual(plan["candidate"]["served_sha256"],
                         sha256_bytes(CANDIDATE_BODY.encode("utf-8")))
        self.assertEqual(plan["restore"]["version_id"], LEGACY_VERSION)
        self.assertTrue(plan["restore"]["byte_identical_required"])
        self.assertEqual(plan["scope"], "offline-rehearsal")
        self.assertNotIn("served_body", plan["capture"])
        self.assertNotIn("legacy-body", json.dumps(plan))

    def test_plan_records_risks_and_refusal_criteria(self):
        plan = self.plan()
        self.assertEqual({item["id"] for item in plan["risks"]},
                         {"retention", "transcription", "no-v2-last-good",
                          "propagation", "authorization", "serialization", "rebuild"})
        self.assertGreaterEqual(len(plan["refusal_criteria"]), 10)

    def test_plan_keeps_ordinary_promotion_unchanged(self):
        guard = self.plan()["guard"]
        self.assertIn("cloudflare_workers_promotion.py", guard["module"])
        self.assertIn("unchanged", guard["ordinary_promotion"])
        self.assertTrue(guard["bypass"].startswith("none"))

    def test_hosted_plan_requires_live_read_only_bytes(self):
        plan = bootstrap.plan_bootstrap(
            capture(bytes_provenance="recorded-handoff"), LEGACY_BODY,
            candidate(), authorization("hosted"), SCRIPT, target="hosted",
            created_at=NOW)
        self.assertEqual(plan["scope"], "offline-rehearsal")

    def test_refuses_a_candidate_at_the_legacy_revision(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "legacy revision"):
            self.plan(candidate_value=candidate(source_commit=LEGACY_COMMIT))

    def test_refuses_a_candidate_version_equal_to_the_legacy_version(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "legacy version"):
            self.plan(candidate_value=candidate(version_id=LEGACY_VERSION))

    def test_refuses_candidate_bytes_identical_to_the_capture(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "identical"):
            self.plan(candidate_value=candidate(
                served_sha256=sha256_bytes(LEGACY_BODY.encode("utf-8"))))

    def test_refuses_a_candidate_without_archive_proof(self):
        value = candidate()
        del value["archive_sha256"]
        with self.assertRaisesRegex(bootstrap.BootstrapError, "archive_sha256"):
            self.plan(candidate_value=value)

    def test_refuses_a_candidate_without_served_bytes_proof(self):
        value = candidate()
        del value["served_sha256"]
        with self.assertRaisesRegex(bootstrap.BootstrapError, "served_sha256"):
            self.plan(candidate_value=value)

    def test_refuses_a_candidate_without_evidence(self):
        value = candidate()
        value["evidence"] = {"verification": ""}
        with self.assertRaisesRegex(bootstrap.BootstrapError, "evidence"):
            self.plan(candidate_value=value)

    def test_refuses_an_unknown_target(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "target"):
            bootstrap.plan_bootstrap(capture(), LEGACY_BODY, candidate(),
                                     authorization(), SCRIPT, target="production",
                                     created_at=NOW)


class AuthorizationTest(unittest.TestCase):
    def plan(self, authorization_value):
        return bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization_value, SCRIPT,
            target="disposable", created_at=NOW)

    def test_refuses_a_blanket_authorization(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "explicit-one-time"):
            self.plan(authorization(mode="automatic"))

    def test_refuses_an_automated_approver(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "human approval"):
            self.plan(authorization(approved_by="ci"))

    def test_refuses_a_missing_ticket(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "ticket"):
            self.plan(authorization(ticket="not a ticket"))

    def test_refuses_a_reason_too_short_to_review(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "reason"):
            self.plan(authorization(reason="bootstrap"))

    def test_refuses_a_weak_nonce(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "nonce"):
            self.plan(authorization(nonce="abc"))

    def test_refuses_an_expired_authorization(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "expired"):
            self.plan(authorization(expires_at="2026-12-10T09:30:00Z"))

    def test_refuses_an_authorization_that_is_not_valid_yet(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "not valid yet"):
            self.plan(authorization(issued_at="2026-12-10T10:30:00Z",
                                    expires_at=EXPIRES))

    def test_refuses_an_authorization_for_another_target(self):
        with self.assertRaisesRegex(bootstrap.BootstrapError, "target"):
            self.plan(authorization("hosted"))

    def test_refuses_an_authorization_for_another_candidate(self):
        value = authorization()
        value["scope"] = {**value["scope"], "to_source_commit": "b" * 40}
        with self.assertRaisesRegex(bootstrap.BootstrapError, "to_source_commit"):
            self.plan(value)

    def test_refuses_an_authorization_for_another_legacy_version(self):
        value = authorization()
        value["scope"] = {**value["scope"], "from_version_id": "other"}
        with self.assertRaisesRegex(bootstrap.BootstrapError, "from_version_id"):
            self.plan(value)

    def test_refuses_an_authorization_for_another_script(self):
        value = authorization()
        value["scope"] = {**value["scope"], "script": "another-script"}
        with self.assertRaisesRegex(bootstrap.BootstrapError, "script"):
            self.plan(value)


class RehearsalTest(unittest.TestCase):
    def build(self, stale_public_reads=0):
        target = bootstrap.DisposableWorkersTarget(
            stale_public_reads=stale_public_reads)
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                      archive_sha256=ARCHIVE, manifest_sha256=MANIFEST)
        target.activate(LEGACY_VERSION)
        plan = bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization(), SCRIPT,
            target="disposable", created_at=NOW)
        return target, plan, ledger()

    def test_rehearsal_activates_then_restores_byte_identical_legacy(self):
        target, plan, book = self.build()
        receipt = bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        self.assertEqual(receipt["disposition"], "rehearsed-restore")
        self.assertEqual(target.history,
                         [LEGACY_VERSION, NEW_VERSION, LEGACY_VERSION])
        self.assertEqual(target.active_deployment()["version_id"], LEGACY_VERSION)
        self.assertEqual(target.public_body(), LEGACY_BODY)
        self.assertTrue(receipt["restore"]["byte_identical"])
        self.assertEqual(receipt["restore"]["served_sha256"],
                         sha256_bytes(LEGACY_BODY.encode("utf-8")))
        self.assertNotEqual(receipt["restore"]["served_sha256"],
                            receipt["candidate"]["served_sha256"])
        self.assertEqual(receipt["deployment"]["version_id"], NEW_VERSION)
        self.assertEqual(receipt["deployment"]["manifest_sha256"], MANIFEST)
        self.assertEqual(book["nonces"], [NONCE])
        self.assertNotIn("legacy-body", json.dumps(receipt))
        self.assertNotIn("candidate-body", json.dumps(receipt))

    def test_receipt_pins_the_exact_plan(self):
        target, plan, book = self.build()
        receipt = bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        self.assertEqual(receipt["plan_sha256"],
                         sha256_bytes(canonical_json(plan).encode("utf-8")))

    def test_rehearsal_refuses_a_consumed_nonce(self):
        target, plan, book = self.build()
        bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        history = list(target.history)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "already consumed"):
            bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.history, history)

    def test_rehearsal_refuses_an_expired_plan_before_writing(self):
        target, plan, book = self.build()
        with self.assertRaisesRegex(bootstrap.BootstrapError, "expired"):
            bootstrap.rehearse_bootstrap(plan, target, book, "2026-12-10T12:00:00Z")
        self.assertEqual(target.history, [LEGACY_VERSION])
        self.assertEqual(book["nonces"], [])

    def test_rehearsal_refuses_when_the_active_deployment_moved(self):
        target, plan, book = self.build()
        other = body("b" * 40, "other-stamp", "other-body")
        target.upload("version-other", other, source_commit="b" * 40)
        target.activate("version-other")
        history = list(target.history)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "moved deployment"):
            bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.history, history)
        self.assertEqual(book["nonces"], [])

    def test_rehearsal_restores_when_the_public_identity_does_not_switch(self):
        target, plan, book = self.build(stale_public_reads=1)
        with self.assertRaisesRegex(bootstrap.BootstrapError,
                                    "restored the captured legacy"):
            bootstrap.rehearse_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.history,
                         [LEGACY_VERSION, NEW_VERSION, LEGACY_VERSION])
        self.assertEqual(target.public_body(), LEGACY_BODY)
        self.assertEqual(book["nonces"], [NONCE])

    def test_rehearsal_refuses_a_candidate_without_byte_metadata(self):
        target = bootstrap.DisposableWorkersTarget()
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                      metadata="tag")
        target.activate(LEGACY_VERSION)
        plan = bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization(), SCRIPT,
            target="disposable", created_at=NOW)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "workers/message"):
            bootstrap.rehearse_bootstrap(plan, target, ledger(), NOW)
        self.assertEqual(target.history, [LEGACY_VERSION])

    def test_rehearsal_refuses_staged_bytes_that_do_not_match_the_proof(self):
        target = bootstrap.DisposableWorkersTarget()
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, body(COMMIT, "candidate-stamp", "tampered"),
                      source_commit=COMMIT, archive_sha256=ARCHIVE,
                      manifest_sha256=MANIFEST)
        target.activate(LEGACY_VERSION)
        plan = bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization(), SCRIPT,
            target="disposable", created_at=NOW)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "served bytes"):
            bootstrap.rehearse_bootstrap(plan, target, ledger(), NOW)
        self.assertEqual(target.history, [LEGACY_VERSION])

    def test_rehearsal_refuses_a_hosted_authorization(self):
        target, _, book = self.build()
        plan = bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization("hosted"), SCRIPT,
            target="hosted", created_at=NOW)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "disposable"):
            bootstrap.rehearse_bootstrap(plan, target, book, NOW)

    def test_rehearsal_refuses_a_ledger_for_another_script(self):
        target, plan, _ = self.build()
        with self.assertRaisesRegex(bootstrap.BootstrapError, "another Workers script"):
            bootstrap.rehearse_bootstrap(plan, target, ledger("other-script"), NOW)


class HostedApplyTest(unittest.TestCase):
    def build(self, bytes_provenance="live-read-only"):
        target = bootstrap.DisposableWorkersTarget()
        target.upload(LEGACY_VERSION, LEGACY_BODY, metadata="legacy")
        target.upload(NEW_VERSION, CANDIDATE_BODY, source_commit=COMMIT,
                      archive_sha256=ARCHIVE, manifest_sha256=MANIFEST)
        target.activate(LEGACY_VERSION)
        plan = bootstrap.plan_bootstrap(
            capture(bytes_provenance=bytes_provenance), LEGACY_BODY, candidate(),
            authorization("hosted"), SCRIPT, target="hosted", created_at=NOW)
        return target, plan, ledger()

    def test_hosted_apply_activates_the_candidate_and_records_proofs(self):
        target, plan, book = self.build()
        self.assertEqual(plan["scope"], "hosted")
        receipt = bootstrap.apply_bootstrap(plan, target, book, NOW)
        self.assertEqual(receipt["disposition"], "activated")
        self.assertIsNone(receipt["restore"])
        self.assertEqual(target.active_deployment()["version_id"], NEW_VERSION)
        self.assertEqual(target.public_body(), CANDIDATE_BODY)
        self.assertEqual(receipt["candidate"]["served_sha256"],
                         sha256_bytes(CANDIDATE_BODY.encode("utf-8")))
        self.assertEqual(receipt["rollback"]["version_id"], LEGACY_VERSION)
        self.assertEqual(book["nonces"], [NONCE])

    def test_hosted_apply_refuses_a_rehearsal_authorization(self):
        target, _, book = self.build()
        plan = bootstrap.plan_bootstrap(
            capture(), LEGACY_BODY, candidate(), authorization(), SCRIPT,
            target="disposable", created_at=NOW)
        with self.assertRaisesRegex(bootstrap.BootstrapError, "hosted"):
            bootstrap.apply_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.active_deployment()["version_id"], LEGACY_VERSION)

    def test_hosted_apply_refuses_recorded_capture_bytes(self):
        target, plan, book = self.build(bytes_provenance="recorded-handoff")
        with self.assertRaisesRegex(bootstrap.BootstrapError, "live-read-only"):
            bootstrap.apply_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.active_deployment()["version_id"], LEGACY_VERSION)

    def test_hosted_apply_restores_on_a_failed_switch(self):
        target, plan, book = self.build()
        target._stale_reads = 1
        with self.assertRaisesRegex(bootstrap.BootstrapError,
                                    "restored the captured legacy"):
            bootstrap.apply_bootstrap(plan, target, book, NOW)
        self.assertEqual(target.history,
                         [LEGACY_VERSION, NEW_VERSION, LEGACY_VERSION])
        self.assertEqual(target.public_body(), LEGACY_BODY)


class OrdinaryPromotionGuardTest(unittest.TestCase):
    def test_promotion_still_rejects_the_legacy_active_deployment(self):
        class LegacyActiveProvider:
            activations = []

            def active_deployment(self):
                return {
                    "version_id": LEGACY_VERSION,
                    "source_commit": None,
                    "archive_sha256": None,
                    "manifest_sha256": None,
                    "metadata": "legacy",
                }

            def activate(self, version_id):
                self.activations.append(version_id)
                return "deployment"

        decision = {
            "schema": promotion.VERIFICATION_SCHEMA,
            "eligible": True,
            "action": "promote",
            "candidate": {
                "source_commit": COMMIT,
                "archive_sha256": ARCHIVE,
                "manifest_sha256": MANIFEST,
                "asset_sha256": "sha256:" + "1" * 64,
                "nightly_receipt": {
                    "commit": COMMIT,
                    "digest": "sha256:" + "1" * 64,
                    "receipt": "final-" + COMMIT,
                },
            },
            "last_good": {"source_commit": "b" * 40},
            "rollback": {
                "strategy": "restore-retained-last-good",
                "last_good": {"source_commit": "b" * 40},
                "archive": {
                    "path": "retained.zip",
                    "sha256": "sha256:" + "f" * 64,
                    "manifest_sha256": "sha256:" + "e" * 64,
                    "asset_sha256": "sha256:" + "1" * 64,
                },
                "receipt_checked": True,
            },
        }
        provider = LegacyActiveProvider()
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "first legacy rollout"):
            promotion.promote(decision, NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])


class CliTest(unittest.TestCase):
    def fixtures(self, root):
        capture_path = root / "capture.json"
        public_path = root / "demo.json"
        candidate_path = root / "candidate.json"
        candidate_body_path = root / "candidate-demo.json"
        authorization_path = root / "authorization.json"
        bootstrap.write_json(capture_path, capture())
        public_path.write_text(LEGACY_BODY, encoding="utf-8")
        bootstrap.write_json(candidate_path, candidate())
        candidate_body_path.write_text(CANDIDATE_BODY, encoding="utf-8")
        bootstrap.write_json(authorization_path, authorization())
        return (capture_path, public_path, candidate_path, candidate_body_path,
                authorization_path)

    def test_plan_cli_writes_a_plan_without_served_bodies(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            paths = self.fixtures(root)
            output = root / "plan.json"
            args = ["plan", "--capture", str(paths[0]), "--public-body", str(paths[1]),
                    "--candidate", str(paths[2]), "--authorization", str(paths[4]),
                    "--script-name", SCRIPT, "--created-at", NOW,
                    "--output", str(output)]
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(bootstrap.main(args), 0)
            plan = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(plan["scope"], "offline-rehearsal")
            self.assertNotIn("legacy-body", output.read_text(encoding="utf-8"))

    def test_rehearse_cli_writes_a_receipt_and_consumes_the_nonce(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            paths = self.fixtures(root)
            ledger_path = root / "ledger.json"
            output = root / "receipt.json"
            args = ["rehearse", "--capture", str(paths[0]),
                    "--public-body", str(paths[1]), "--candidate", str(paths[2]),
                    "--candidate-body", str(paths[3]),
                    "--authorization", str(paths[4]), "--script-name", SCRIPT,
                    "--ledger", str(ledger_path), "--now", NOW, "--output", str(output)]
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(bootstrap.main(args), 0)
            receipt = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(receipt["disposition"], "rehearsed-restore")
            self.assertEqual(json.loads(ledger_path.read_text(encoding="utf-8"))["nonces"],
                             [NONCE])
            with contextlib.redirect_stdout(io.StringIO()), \
                    contextlib.redirect_stderr(io.StringIO()) as errors:
                self.assertEqual(bootstrap.main(args), 1)
            self.assertIn("already consumed", errors.getvalue())


if __name__ == "__main__":
    unittest.main()
