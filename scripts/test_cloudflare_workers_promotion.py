# SPDX-License-Identifier: MPL-2.0
"""Focused, offline tests for the Cloudflare Workers promotion adapter."""

import contextlib
import io
import json
import unittest

from scripts import cloudflare_workers_promotion as promotion

COMMIT = "a" * 40
OTHER_COMMIT = "b" * 40
STRAY_COMMIT = "c" * 40
OLD_VERSION = "version-old"
NEW_VERSION = "version-new"
OTHER_VERSION = "version-other"
OLD_STAMP = "public-demo-bbbbbbbbbbbb"
NEW_STAMP = "public-demo-aaaaaaaaaaaa"
ACCOUNT = "1" * 32
ORIGIN = "https://demo.example"

CANDIDATE_ARCHIVE = "sha256:" + "d" * 64
CANDIDATE_MANIFEST = "sha256:" + "e" * 64
PREVIOUS_ARCHIVE = "sha256:" + "f" * 64
PREVIOUS_MANIFEST = "sha256:" + "e" * 64


def identity(commit=OTHER_COMMIT, version=OLD_STAMP):
    return {"profile": promotion.PROFILE, "source_commit": commit, "version": version}


def version_record(version_id, commit, archive=None, manifest=None, metadata="message"):
    return {
        "version_id": version_id,
        "source_commit": commit,
        "archive_sha256": archive,
        "manifest_sha256": manifest,
        "metadata": metadata,
    }


def qualification(source=COMMIT, previous=OTHER_COMMIT, **overrides):
    decision = {
        "schema": promotion.VERIFICATION_SCHEMA,
        "eligible": True,
        "action": "promote",
        "candidate": {
            "source_commit": source,
            "archive_sha256": CANDIDATE_ARCHIVE,
            "manifest_sha256": CANDIDATE_MANIFEST,
            "asset_sha256": "sha256:" + "1" * 64,
            "nightly_receipt": {
                "commit": source,
                "digest": "sha256:" + "1" * 64,
                "receipt": "final-" + source,
            },
        },
        "last_good": {"source_commit": previous},
        "rollback": {
            "strategy": "restore-retained-last-good",
            "last_good": {"source_commit": previous},
            "archive": {
                "path": "retained.zip",
                "sha256": PREVIOUS_ARCHIVE,
                "manifest_sha256": PREVIOUS_MANIFEST,
                "asset_sha256": "sha256:" + "1" * 64,
            },
            "receipt_checked": True,
        },
    }
    decision.update(overrides)
    return decision


class MockWorkers:
    """In-memory provider that models versions, deployments and public identity."""

    def __init__(self, current_commit=OTHER_COMMIT, candidate_commit=COMMIT,
                 candidate_identity=None, current_archive=PREVIOUS_ARCHIVE,
                 current_manifest=PREVIOUS_MANIFEST, current_metadata="message",
                 candidate_archive=CANDIDATE_ARCHIVE, candidate_manifest=CANDIDATE_MANIFEST,
                 candidate_metadata="message"):
        self.deployment = version_record(
            OLD_VERSION, current_commit, current_archive, current_manifest, current_metadata)
        self.candidate = version_record(
            NEW_VERSION, candidate_commit, candidate_archive, candidate_manifest, candidate_metadata)
        self.other = version_record(
            OTHER_VERSION, STRAY_COMMIT, "sha256:" + "9" * 64, "sha256:" + "8" * 64)
        self.activation_metadata = None
        self.public = identity(current_commit)
        self.candidate_identity = candidate_identity or identity(candidate_commit, NEW_STAMP)
        self.active_id = OLD_VERSION
        self.activations = []
        self.identity_reads = 0
        self.active_reads = 0
        self.fail_on = set()
        self.noop_on_activate = set()
        self.raise_on_activate = None
        self.intervene_on_activate = None
        self.intervene_on_second_identity = None
        self.fail_active_after = None

    def version_identity(self, version_id):
        records = {
            OLD_VERSION: self.deployment,
            NEW_VERSION: self.candidate,
            OTHER_VERSION: self.other,
        }
        if version_id not in records:
            raise RuntimeError(f"unknown version {version_id}")
        return dict(records[version_id])

    def active_deployment(self):
        self.active_reads += 1
        if self.fail_active_after is not None and self.active_reads > self.fail_active_after:
            raise RuntimeError("deployment read lost")
        if self.active_id == NEW_VERSION:
            return dict(self.activation_metadata or self.candidate)
        if self.active_id == OTHER_VERSION:
            return dict(self.other)
        return dict(self.deployment)

    def public_identity(self):
        self.identity_reads += 1
        if self.intervene_on_second_identity and self.identity_reads == 2:
            self.active_id = self.intervene_on_second_identity
        if self.active_id == NEW_VERSION:
            return dict(self.candidate_identity)
        if self.active_id == OTHER_VERSION:
            return identity(STRAY_COMMIT, NEW_STAMP)
        return dict(self.public)

    def activate(self, version_id):
        if version_id in self.fail_on:
            raise RuntimeError(f"cannot activate {version_id}")
        self.activations.append(version_id)
        if version_id in self.noop_on_activate:
            return
        self.active_id = version_id
        if version_id == self.intervene_on_activate:
            self.active_id = OTHER_VERSION
            return
        if version_id == self.raise_on_activate:
            raise RuntimeError("transport lost after the activation was sent")


class PromotionTest(unittest.TestCase):
    def test_promotes_and_positively_verifies_every_identity(self):
        provider = MockWorkers()
        receipt = promotion.promote(
            qualification(), NEW_VERSION, provider, COMMIT, recorded_at="2026-12-10T00:00:00Z")

        self.assertEqual(provider.activations, [NEW_VERSION])
        self.assertEqual(receipt["schema"], promotion.SCHEMA)
        self.assertEqual(receipt["recorded_at"], "2026-12-10T00:00:00Z")
        self.assertEqual(receipt["source_commit"], COMMIT)
        self.assertEqual(receipt["activation"], "acknowledged")
        self.assertEqual(receipt["serialization"], "caller")
        self.assertEqual(receipt["candidate"], {
            "version_id": NEW_VERSION,
            "archive_sha256": CANDIDATE_ARCHIVE,
            "manifest_sha256": CANDIDATE_MANIFEST,
            "metadata": "workers/message",
            "nightly_receipt": "final-" + COMMIT,
        })
        self.assertEqual(receipt["previous"], {
            "version_id": OLD_VERSION,
            "source_commit": OTHER_COMMIT,
            "archive_sha256": PREVIOUS_ARCHIVE,
            "manifest_sha256": PREVIOUS_MANIFEST,
            "version": OLD_STAMP,
        })
        self.assertEqual(receipt["deployment"], {
            "version_id": NEW_VERSION,
            "source_commit": COMMIT,
            "archive_sha256": CANDIDATE_ARCHIVE,
            "manifest_sha256": CANDIDATE_MANIFEST,
            "write": "acknowledged",
        })
        self.assertEqual(receipt["public"], {
            "source_commit": COMMIT, "version": NEW_STAMP})
        self.assertEqual(receipt["rollback"], {
            "strategy": "pinned-workers-version",
            "version_id": OLD_VERSION,
            "archive_sha256": PREVIOUS_ARCHIVE,
            "manifest_sha256": PREVIOUS_MANIFEST,
            "identity_verified": True,
        })
        # One read before the pin and one after activation.
        self.assertEqual(provider.identity_reads, 2)

    def test_refuses_an_unexpected_qualification_schema(self):
        broken = qualification()
        broken["schema"] = "carbon-panel-public-demo-promotion-verification/v0"
        with self.assertRaisesRegex(promotion.PromotionError, "qualification schema"):
            promotion.promote(broken, NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_stale_qualification_before_any_activation(self):
        provider = MockWorkers(current_commit=STRAY_COMMIT)
        with self.assertRaisesRegex(promotion.PromotionError, "stale qualification"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])
        self.assertEqual(provider.identity_reads, 0)

    def test_refuses_mismatched_candidate_commit(self):
        provider = MockWorkers()
        with self.assertRaisesRegex(promotion.PromotionError, "qualification candidate is"):
            promotion.promote(qualification(), NEW_VERSION, provider, OTHER_COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_ineligible_qualification(self):
        provider = MockWorkers()
        with self.assertRaisesRegex(promotion.PromotionError, "not eligible"):
            promotion.promote(qualification(eligible=False), NEW_VERSION, provider, COMMIT)

    def test_refuses_qualification_whose_nightly_receipt_is_stale(self):
        stale = qualification()
        stale["candidate"]["nightly_receipt"]["commit"] = OTHER_COMMIT
        with self.assertRaisesRegex(promotion.PromotionError, "qualification is stale"):
            promotion.promote(stale, NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_last_good_equal_to_candidate(self):
        with self.assertRaisesRegex(promotion.PromotionError, "must differ"):
            promotion.promote(qualification(previous=COMMIT), NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_a_qualification_whose_last_good_identities_disagree(self):
        split = qualification()
        split["last_good"]["source_commit"] = STRAY_COMMIT
        with self.assertRaisesRegex(promotion.PromotionError, "top-level last-good disagrees"):
            promotion.promote(split, NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_a_qualification_without_full_digests(self):
        broken = qualification()
        broken["candidate"]["archive_sha256"] = "d" * 64
        with self.assertRaisesRegex(promotion.PromotionError, "archive digest must be a sha256 digest"):
            promotion.promote(broken, NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_a_qualification_without_a_rollback_manifest_digest(self):
        broken = qualification()
        del broken["rollback"]["archive"]["manifest_sha256"]
        with self.assertRaisesRegex(promotion.PromotionError, "last-good manifest digest"):
            promotion.promote(broken, NEW_VERSION, MockWorkers(), COMMIT)

    def test_refuses_public_identity_that_disagrees_with_the_pinned_deployment(self):
        provider = MockWorkers()
        provider.public = identity(COMMIT, OLD_STAMP)
        with self.assertRaisesRegex(promotion.PromotionError, "refusing to pin"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_candidate_version_with_a_different_archive_digest(self):
        provider = MockWorkers(candidate_archive="sha256:" + "0" * 64)
        with self.assertRaisesRegex(promotion.PromotionError, "archive digest does not match"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_candidate_version_with_a_different_manifest_digest(self):
        provider = MockWorkers(candidate_manifest="sha256:" + "0" * 64)
        with self.assertRaisesRegex(promotion.PromotionError, "manifest digest does not match"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_a_tag_only_candidate_version(self):
        provider = MockWorkers(candidate_metadata="tag",
                               candidate_archive=None, candidate_manifest=None)
        with self.assertRaisesRegex(promotion.PromotionError, "no workers/message archive"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_a_legacy_candidate_version(self):
        provider = MockWorkers(candidate_metadata="legacy", candidate_commit=None,
                               candidate_archive=None, candidate_manifest=None)
        with self.assertRaisesRegex(promotion.PromotionError, "no workers/message archive"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_distinguishes_the_first_legacy_rollout(self):
        provider = MockWorkers(current_commit=None, current_metadata="legacy",
                               current_archive=None, current_manifest=None)
        with self.assertRaisesRegex(promotion.PromotionError, "first legacy rollout"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_a_tag_only_rollback_version(self):
        provider = MockWorkers(current_metadata="tag",
                               current_archive=None, current_manifest=None)
        with self.assertRaisesRegex(promotion.PromotionError, "annotated only with workers/tag"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_a_rollback_version_with_a_different_archive_digest(self):
        provider = MockWorkers(current_archive="sha256:" + "0" * 64)
        with self.assertRaisesRegex(promotion.PromotionError, "retained last-good archive"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_refuses_a_rollback_version_with_a_different_manifest_digest(self):
        provider = MockWorkers(current_manifest="sha256:" + "0" * 64)
        with self.assertRaisesRegex(promotion.PromotionError, "retained last-good archive"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])

    def test_rolls_back_when_activated_version_metadata_disagrees(self):
        provider = MockWorkers()
        provider.activation_metadata = version_record(
            NEW_VERSION, STRAY_COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)
        with self.assertRaisesRegex(promotion.PromotionError, "rolled back to version-old"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [NEW_VERSION, OLD_VERSION])
        self.assertEqual(provider.active_id, OLD_VERSION)

    def test_rolls_back_when_public_identity_does_not_switch(self):
        provider = MockWorkers(candidate_identity=identity(OTHER_COMMIT, OLD_STAMP))
        with self.assertRaisesRegex(promotion.PromotionError, "rolled back to version-old"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [NEW_VERSION, OLD_VERSION])
        self.assertEqual(provider.active_id, OLD_VERSION)

    def test_rolls_back_an_ambiguous_write_that_landed(self):
        workers = MockWorkers()
        workers.raise_on_activate = NEW_VERSION
        with self.assertRaisesRegex(promotion.PromotionError, "write was ambiguous.*rolled back"):
            promotion.promote(qualification(), NEW_VERSION, workers, COMMIT)
        self.assertEqual(workers.activations, [NEW_VERSION, OLD_VERSION])

    def test_does_not_roll_back_an_ambiguous_write_that_did_not_land(self):
        workers = MockWorkers()
        workers.fail_on.add(NEW_VERSION)
        with self.assertRaisesRegex(promotion.PromotionError, "still active; refusing to retry"):
            promotion.promote(qualification(), NEW_VERSION, workers, COMMIT)
        self.assertEqual(workers.activations, [])

    def test_does_not_roll_back_when_an_ambiguous_write_cannot_be_observed(self):
        workers = MockWorkers()
        workers.raise_on_activate = NEW_VERSION
        workers.fail_active_after = 1
        with self.assertRaisesRegex(promotion.PromotionError, "cannot observe the active deployment"):
            promotion.promote(qualification(), NEW_VERSION, workers, COMMIT)
        self.assertEqual(workers.activations, [NEW_VERSION])

    def test_refuses_to_roll_back_a_write_that_did_not_switch(self):
        workers = MockWorkers()
        workers.noop_on_activate.add(NEW_VERSION)
        with self.assertRaisesRegex(promotion.PromotionError, "acknowledged but version-old is still active"):
            promotion.promote(qualification(), NEW_VERSION, workers, COMMIT)
        self.assertEqual(workers.activations, [NEW_VERSION])

    def test_refuses_to_clobber_an_intervening_deployment_after_activation(self):
        workers = MockWorkers()
        workers.intervene_on_activate = NEW_VERSION
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "refusing to overwrite an intervening deployment"):
            promotion.promote(qualification(), NEW_VERSION, workers, COMMIT)
        self.assertEqual(workers.activations, [NEW_VERSION])

    def test_refuses_to_clobber_an_intervening_deployment_during_rollback(self):
        provider = MockWorkers(candidate_identity=identity(OTHER_COMMIT, OLD_STAMP))
        provider.intervene_on_second_identity = OTHER_VERSION
        with self.assertRaisesRegex(promotion.PromotionError, "refusing to roll back over intervening"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [NEW_VERSION])

    def test_reports_a_rollback_that_also_fails(self):
        provider = MockWorkers(candidate_identity=identity(OTHER_COMMIT, OLD_STAMP))
        provider.fail_on.add(OLD_VERSION)
        with self.assertRaisesRegex(promotion.PromotionError, "rollback to version-old also failed"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)

    def test_refuses_an_empty_version_id(self):
        with self.assertRaisesRegex(promotion.PromotionError, "candidate Workers version id is required"):
            promotion.promote(qualification(), "", MockWorkers(), COMMIT)

    def test_refuses_promoting_the_already_active_version(self):
        provider = MockWorkers()
        with self.assertRaisesRegex(promotion.PromotionError, "already active"):
            promotion.promote(qualification(), OLD_VERSION, provider, COMMIT)
        self.assertEqual(provider.activations, [])


class FakeTransport:
    def __init__(self, responses):
        self.responses = list(responses)
        self.calls = []

    def __call__(self, method, url, body, headers):
        self.calls.append({"method": method, "url": url, "body": body, "headers": headers})
        response = self.responses.pop(0)
        if isinstance(response, Exception):
            raise response
        return response


def api(result, status=200):
    return {"status": status, "body": json.dumps({"success": status in (200, 201), "result": result})}


def public(body, status=200):
    return {"status": status, "body": json.dumps(body)}


def deployment(version_id=OLD_VERSION, percentage=100, deployment_id=None,
               omit_percentage=False):
    entry = {"version_id": version_id}
    if not omit_percentage:
        entry["percentage"] = percentage
    record = {"versions": [entry]}
    if deployment_id is not None:
        record["id"] = deployment_id
    return api([record])


def public_identity(commit=OTHER_COMMIT, version=OLD_STAMP):
    return [
        public({"profile": promotion.PROFILE, "sourceRevision": commit, "version": version}),
        public({"version": version}),
    ]


def annotations(commit=OTHER_COMMIT, archive=PREVIOUS_ARCHIVE, manifest=PREVIOUS_MANIFEST):
    return {"workers/message": promotion.version_message(commit, archive, manifest)}


class CloudflareWorkersProviderTest(unittest.TestCase):
    def provider(self, responses):
        transport = FakeTransport(responses)
        return promotion.CloudflareWorkersProvider(
            ACCOUNT, "carbonpanel-demo", ORIGIN, "token", transport=transport), transport

    def test_reads_the_active_deployment_and_its_message_metadata(self):
        provider, transport = self.provider([
            deployment(deployment_id="dep"),
            api({"annotations": annotations()}),
        ])
        active = provider.active_deployment()
        self.assertEqual(active, {
            "version_id": OLD_VERSION,
            "deployment_id": "dep",
            "source_commit": OTHER_COMMIT,
            "archive_sha256": PREVIOUS_ARCHIVE,
            "manifest_sha256": PREVIOUS_MANIFEST,
            "metadata": "message",
        })
        self.assertEqual(transport.calls[0]["method"], "GET")
        self.assertEqual(
            transport.calls[0]["url"],
            f"{promotion.API}/accounts/{ACCOUNT}/workers/scripts/carbonpanel-demo/deployments?per_page=1")
        self.assertEqual(transport.calls[0]["headers"]["Authorization"], "Bearer token")
        self.assertEqual(
            transport.calls[1]["url"],
            f"{promotion.API}/accounts/{ACCOUNT}/workers/scripts/carbonpanel-demo/versions/{OLD_VERSION}")

    def test_refuses_an_omitted_active_percentage(self):
        provider, _ = self.provider([deployment(omit_percentage=True)])
        with self.assertRaisesRegex(promotion.PromotionError, "explicitly 100"):
            provider.active_deployment()

    def test_refuses_a_null_active_percentage(self):
        provider, _ = self.provider([deployment(percentage=None)])
        with self.assertRaisesRegex(promotion.PromotionError, "explicitly 100"):
            provider.active_deployment()

    def test_refuses_a_non_numeric_active_percentage(self):
        provider, _ = self.provider([deployment(percentage="100")])
        with self.assertRaisesRegex(promotion.PromotionError, "explicitly 100"):
            provider.active_deployment()

    def test_refuses_partial_active_traffic(self):
        provider, _ = self.provider([deployment(percentage=99)])
        with self.assertRaisesRegex(promotion.PromotionError, "explicitly 100"):
            provider.active_deployment()

    def test_reads_a_commit_only_workers_tag(self):
        provider, _ = self.provider([
            api({"annotations": {"workers/tag": "public-demo-" + OTHER_COMMIT}}),
        ])
        self.assertEqual(provider.version_identity(OLD_VERSION), {
            "version_id": OLD_VERSION,
            "source_commit": OTHER_COMMIT,
            "archive_sha256": None,
            "manifest_sha256": None,
            "metadata": "tag",
        })

    def test_distinguishes_an_empty_annotation_set_as_legacy(self):
        provider, _ = self.provider([api({"annotations": {}})])
        self.assertEqual(provider.version_identity(OLD_VERSION), {
            "version_id": OLD_VERSION,
            "source_commit": None,
            "archive_sha256": None,
            "manifest_sha256": None,
            "metadata": "legacy",
        })

    def test_refuses_an_unsupported_annotation_key(self):
        provider, _ = self.provider([
            api({"annotations": {"carbonpanel/source-commit": OTHER_COMMIT}}),
        ])
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "no supported workers/tag or workers/message"):
            provider.version_identity(OLD_VERSION)

    def test_refuses_malformed_message_metadata(self):
        provider, _ = self.provider([
            api({"annotations": {"workers/message": promotion.VERSION_METADATA_PREFIX + "{"}}),
        ])
        with self.assertRaisesRegex(promotion.PromotionError, "malformed workers/message"):
            provider.version_identity(OLD_VERSION)

    def test_refuses_message_metadata_without_both_digests(self):
        provider, _ = self.provider([
            api({"annotations": {"workers/message": promotion.VERSION_METADATA_PREFIX +
                                 json.dumps({"source_commit": OTHER_COMMIT})}}),
        ])
        with self.assertRaisesRegex(promotion.PromotionError, "no archive sha256 digest"):
            provider.version_identity(OLD_VERSION)

    def test_activates_a_single_version_at_full_traffic_with_percentage_strategy(self):
        provider, transport = self.provider([api({})])
        self.assertIsNone(provider.activate(NEW_VERSION))
        self.assertEqual(transport.calls[0]["method"], "POST")
        self.assertTrue(transport.calls[0]["url"].endswith("/deployments"))
        self.assertEqual(transport.calls[0]["body"], {
            "strategy": "percentage",
            "versions": [{"version_id": NEW_VERSION, "percentage": 100}],
        })

    def test_returns_the_acknowledged_deployment_id(self):
        provider, _ = self.provider([api({"id": "deployment-new"})])
        self.assertEqual(provider.activate(NEW_VERSION), "deployment-new")

    def test_rollback_post_uses_percentage_strategy(self):
        provider, transport = self.provider([
            deployment(NEW_VERSION),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            api({}),
            deployment(OLD_VERSION),
            api({"annotations": annotations()}),
            *public_identity(),
        ])
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        result = promotion.restore(provider, pinned, NEW_VERSION)
        self.assertEqual(transport.calls[2]["body"], {
            "strategy": "percentage",
            "versions": [{"version_id": OLD_VERSION, "percentage": 100}],
        })
        self.assertTrue(result["verified"])

    def test_refuses_to_roll_back_a_foreign_deployment_id(self):
        provider, transport = self.provider([
            deployment(NEW_VERSION, deployment_id="deployment-foreign"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
        ])
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "refusing to roll back over intervening"):
            promotion.restore(provider, pinned, NEW_VERSION, "deployment-ours")
        self.assertEqual([call for call in transport.calls if call["method"] == "POST"], [])

    def test_restore_requires_both_known_transaction_id_and_expected_version(self):
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        for version_id, deployment_id in [(NEW_VERSION, None), ("other-version", "ours")]:
            with self.subTest(version_id=version_id, deployment_id=deployment_id):
                provider, transport = self.provider([
                    deployment(version_id, deployment_id=deployment_id),
                    api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
                ])
                with self.assertRaisesRegex(promotion.PromotionError, "intervening deployment"):
                    promotion.restore(provider, pinned, NEW_VERSION, "ours")
                self.assertTrue(all(call["method"] == "GET" for call in transport.calls))

    def test_ambiguous_activation_keeps_first_observed_transaction_id_for_rollback(self):
        candidate = api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)})
        provider, transport = self.provider([
            deployment(OLD_VERSION, deployment_id="old"),
            api({"annotations": annotations()}),
            candidate,
            *public_identity(),
            OSError("connection reset after the activation POST"),
            deployment(NEW_VERSION, deployment_id="first-observed"),
            candidate,
            deployment(NEW_VERSION, deployment_id="another-deployment"),
            candidate,
        ])
        with self.assertRaisesRegex(promotion.PromotionError, "intervening deployment"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(len([call for call in transport.calls if call["method"] == "POST"]), 1)

    def test_reconciles_an_ambiguous_rollback_write_that_landed(self):
        provider, transport = self.provider([
            deployment(NEW_VERSION, deployment_id="deployment-candidate"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            OSError("connection reset after the rollback POST"),
            deployment(OLD_VERSION, deployment_id="deployment-restored"),
            api({"annotations": annotations()}),
            *public_identity(),
        ])
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        result = promotion.restore(provider, pinned, NEW_VERSION, "deployment-candidate")
        posts = [call for call in transport.calls if call["method"] == "POST"]
        self.assertEqual(len(posts), 1)
        self.assertEqual(posts[0]["body"]["versions"][0]["version_id"], OLD_VERSION)
        self.assertTrue(result["verified"])
        self.assertEqual(result["version"], OLD_STAMP)

    def test_does_not_retry_an_ambiguous_rollback_that_did_not_land(self):
        provider, transport = self.provider([
            deployment(NEW_VERSION, deployment_id="deployment-candidate"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            OSError("connection reset after the rollback POST"),
            deployment(NEW_VERSION, deployment_id="deployment-candidate"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            *public_identity(COMMIT, NEW_STAMP),
            deployment(NEW_VERSION, deployment_id="deployment-candidate"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            *public_identity(COMMIT, NEW_STAMP),
        ])
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "read-only reconciliation could not confirm"):
            promotion.restore(provider, pinned, NEW_VERSION, "deployment-candidate")
        self.assertEqual(len([call for call in transport.calls if call["method"] == "POST"]), 1)

    def test_reconciliation_requires_the_public_identity_to_match(self):
        provider, transport = self.provider([
            deployment(NEW_VERSION, deployment_id="deployment-candidate"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            OSError("connection reset after the rollback POST"),
            deployment(OLD_VERSION, deployment_id="deployment-restored"),
            api({"annotations": annotations()}),
            *public_identity(STRAY_COMMIT, OLD_STAMP),
            deployment(OLD_VERSION, deployment_id="deployment-restored"),
            api({"annotations": annotations()}),
            *public_identity(STRAY_COMMIT, OLD_STAMP),
        ])
        pinned = version_record(OLD_VERSION, OTHER_COMMIT, PREVIOUS_ARCHIVE, PREVIOUS_MANIFEST)
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "read-only reconciliation could not confirm"):
            promotion.restore(provider, pinned, NEW_VERSION, "deployment-candidate")
        self.assertEqual(len([call for call in transport.calls if call["method"] == "POST"]), 1)

    def test_promotion_refuses_an_activation_owned_by_a_foreign_deployment_id(self):
        provider, transport = self.provider([
            deployment(OLD_VERSION, deployment_id="deployment-old"),
            api({"annotations": annotations()}),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
            *public_identity(),
            api({"id": "deployment-ours"}),
            deployment(NEW_VERSION, deployment_id="deployment-foreign"),
            api({"annotations": annotations(COMMIT, CANDIDATE_ARCHIVE, CANDIDATE_MANIFEST)}),
        ])
        with self.assertRaisesRegex(promotion.PromotionError,
                                    "not the deployment this adapter activated"):
            promotion.promote(qualification(), NEW_VERSION, provider, COMMIT)
        self.assertEqual(len([call for call in transport.calls if call["method"] == "POST"]), 1)

    def test_reads_the_public_demo_identity(self):
        provider, transport = self.provider([
            public({"profile": promotion.PROFILE, "sourceRevision": COMMIT, "version": NEW_STAMP}),
            public({"version": NEW_STAMP}),
        ])
        self.assertEqual(provider.public_identity(), {
            "profile": promotion.PROFILE, "source_commit": COMMIT, "version": NEW_STAMP})
        self.assertEqual(transport.calls[0]["url"], ORIGIN + "/demo.json")
        self.assertEqual(transport.calls[1]["url"], ORIGIN + "/version.json")

    def test_refuses_a_failed_api_envelope(self):
        provider, _ = self.provider([
            {"status": 200, "body": json.dumps({"success": False, "errors": [{"code": 1}]})},
        ])
        with self.assertRaisesRegex(promotion.PromotionError, "Workers API GET .* failed"):
            provider.active_deployment()

    def test_refuses_a_non_https_origin(self):
        with self.assertRaisesRegex(promotion.PromotionError, "must be an https URL"):
            promotion.CloudflareWorkersProvider(
                ACCOUNT, "carbonpanel-demo", "http://demo.example", "token",
                transport=FakeTransport([]))


class CliTest(unittest.TestCase):
    def test_fails_closed_without_a_host_token(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            code = promotion.main([
                "promote",
                "--qualification", "unused.json",
                "--source-commit", COMMIT,
                "--version-id", NEW_VERSION,
                "--account-id", ACCOUNT,
                "--script-name", "carbonpanel-demo",
                "--origin", ORIGIN,
                "--token-env", "CARBONPANEL_TEST_MISSING_TOKEN",
            ])
        self.assertEqual(code, 1)
        self.assertIn("CARBONPANEL_TEST_MISSING_TOKEN is not set", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
