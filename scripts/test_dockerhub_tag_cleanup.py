#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Regression tests for the manual Docker Hub tag-ref cleanup."""
import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock
import urllib.error

from scripts import dockerhub_tag_cleanup as cleanup
from scripts import dockerhub_description as hub_desc


def tags_fixture(*names, digest="sha256:" + "1" * 64):
    return [{"name": name, "digest": digest} for name in names]


STABLE_DIGEST = "sha256:" + "a" * 64
NIGHTLY_DIGEST = "sha256:" + "b" * 64
OTHER_DIGEST = "sha256:" + "c" * 64

BASE_TAGS = [
    {"name": "stable", "digest": STABLE_DIGEST},
    {"name": "nightly", "digest": NIGHTLY_DIGEST},
    {"name": "latest", "digest": NIGHTLY_DIGEST},
    {"name": "v1.0.40", "digest": STABLE_DIGEST},
    {"name": "sha-deadbeef", "digest": OTHER_DIGEST},
]


def pages_index():
    return {
        "channels": {
            "stable": {
                "version": "1.0.40",
                "tag": "v1.0.40",
                "commit": "f" * 40,
                "digest": STABLE_DIGEST,
                "image": {"digest": STABLE_DIGEST, "revision": "f" * 40, "tag": "stable"},
                "promotion": {"state": "published", "promoted": True},
            },
            "nightly": {
                "commit": "d" * 40,
                "image": {"digest": NIGHTLY_DIGEST, "revision": "d" * 40, "tag": "nightly"},
            },
        },
        "stable": {
            "version": "1.0.40", "tag": "v1.0.40", "commit": "f" * 40,
            "image_tag": "stable", "digest": STABLE_DIGEST,
        },
    }


def observation(digest, revision):
    return {
        "docker.io/atharvnaphade/carbonpanel": {"manifest_digest": digest, "revision": revision},
        "ghcr.io/athndev/carbonpanel": {"manifest_digest": digest, "revision": revision},
    }


class PlanTests(unittest.TestCase):
    def test_plan_preserves_channels_and_is_noop_without_allowlist(self):
        plan = cleanup.plan_cleanup(BASE_TAGS, [])
        self.assertEqual(plan["repository"], cleanup.REPOSITORY)
        self.assertEqual(plan["preserved"], ["latest", "nightly", "stable"])
        self.assertEqual(plan["allowed"], [])
        self.assertEqual(plan["delete"], [])
        self.assertEqual(plan["ignored"], ["sha-deadbeef", "v1.0.40"])
        self.assertTrue(plan["noop"])

    def test_plan_only_deletes_exact_allowlisted_tags(self):
        plan = cleanup.plan_cleanup(BASE_TAGS, ["sha-deadbeef"])
        self.assertEqual(plan["delete"], ["sha-deadbeef"])
        self.assertEqual(plan["blocked"], [])
        self.assertEqual(plan["ignored"], ["v1.0.40"])
        self.assertFalse(plan["noop"])

    def test_synthetic_digest_shared_alias_is_blocked(self):
        shared = "sha256:" + "9" * 64
        tags = [
            {"name": "stable", "digest": shared},
            {"name": "nightly", "digest": NIGHTLY_DIGEST},
            {"name": "latest", "digest": shared},
            {"name": "2.2.1", "digest": shared},
            {"name": "2.2", "digest": shared},
        ]
        plan = cleanup.plan_cleanup(tags, ["2.2"])
        self.assertEqual(plan["delete"], [])
        self.assertEqual(len(plan["blocked"]), 1)
        blocked = plan["blocked"][0]
        self.assertEqual(blocked["tag"], "2.2")
        self.assertEqual(blocked["reason"], cleanup.BLOCKED_DIGEST_SHARE)
        self.assertEqual(blocked["preserved_tags"], ["2.2.1", "latest", "stable"])
        self.assertTrue(plan["noop"])

    def test_fixture_alias_sharing_stable_digest_is_blocked(self):
        # The repo's own fixture: v1.0.40 shares stable's digest, so deleting
        # the alias would remove the live channel manifest.
        plan = cleanup.plan_cleanup(BASE_TAGS, ["v1.0.40"])
        self.assertEqual(plan["delete"], [])
        self.assertEqual(plan["blocked"], [{
            "tag": "v1.0.40",
            "reason": cleanup.BLOCKED_DIGEST_SHARE,
            "preserved_tags": ["stable"],
        }])
        self.assertTrue(plan["noop"])

    def test_allowlisted_plan_refuses_incomplete_protected_history(self):
        shared = "sha256:" + "9" * 64
        aliases = [{"name": "2.2", "digest": shared},
                   {"name": "build-2026-01-01", "digest": OTHER_DIGEST}]
        for metadata in ({}, {"digest": None}, {"digest": ""}, {"digest": 123},
                         {"digest": "sha256:short"}):
            history = {"name": "2.2.0", **metadata}
            tags = BASE_TAGS + [history] + aliases
            with self.subTest(metadata=metadata):
                with self.assertRaisesRegex(cleanup.CleanupError, r"digest metadata.*2\.2\.0"):
                    cleanup.plan_cleanup(tags, ["build-2026-01-01", "2.2"])
                with self.assertRaisesRegex(cleanup.CleanupError, "preserved tag cannot be deleted"):
                    cleanup.plan_cleanup(tags, ["2.2.0"])
                inventory = cleanup.plan_cleanup(tags, [])
                self.assertIn("2.2.0", inventory["preserved"])
                self.assertTrue(inventory["noop"])

        plan = cleanup.plan_cleanup(BASE_TAGS + [{"name": "2.2.0", "digest": shared}] + aliases,
                                    ["2.2"])
        self.assertEqual(plan["delete"], [])
        self.assertEqual(plan["blocked"][0]["preserved_tags"], ["2.2.0"])

    def test_allowlisted_plan_refuses_incomplete_candidate_digest(self):
        for metadata in ({}, {"digest": None}, {"digest": "sha256:short"}):
            tags = BASE_TAGS + [{"name": "minor-legacy", **metadata}]
            with self.subTest(metadata=metadata):
                with self.assertRaisesRegex(cleanup.CleanupError, "digest metadata.*minor-legacy"):
                    cleanup.plan_cleanup(tags, ["sha-deadbeef", "minor-legacy"])

    def test_unique_digest_surplus_tag_remains_deletable(self):
        tags = BASE_TAGS + [{"name": "build-2026-01-01", "digest": "sha256:" + "7" * 64}]
        plan = cleanup.plan_cleanup(tags, ["build-2026-01-01"])
        self.assertEqual(plan["delete"], ["build-2026-01-01"])
        self.assertEqual(plan["blocked"], [])
        self.assertFalse(plan["noop"])

    def test_preserved_tags_cannot_be_allowlisted(self):
        for tag in cleanup.PRESERVED_TAGS:
            with self.assertRaises(cleanup.CleanupError) as ctx:
                cleanup.plan_cleanup(BASE_TAGS, [tag])
            self.assertIn("preserved tag cannot be deleted", str(ctx.exception))

    def test_allowlisted_tag_must_be_present(self):
        with self.assertRaises(cleanup.CleanupError) as ctx:
            cleanup.plan_cleanup(BASE_TAGS, ["does-not-exist"])
        self.assertIn("not present", str(ctx.exception))

    def test_exact_image_versions_are_preserved_and_cannot_be_allowlisted(self):
        versions = ["1.0.40", "2.2.1", "4.12.7-alpha.3", "4.12.7-beta.1", "4.12.7-rc.2"]
        tags = BASE_TAGS + tags_fixture(*versions)
        plan = cleanup.plan_cleanup(tags, ["sha-deadbeef"])
        self.assertEqual(set(plan["preserved"]), set(cleanup.PRESERVED_TAGS) | set(versions))
        self.assertEqual(plan["delete"], ["sha-deadbeef"])
        for tag in versions:
            with self.subTest(tag=tag), self.assertRaisesRegex(cleanup.CleanupError, "preserved"):
                cleanup.plan_cleanup(tags, [tag])

    def test_duplicate_allowlist_fails_closed(self):
        with self.assertRaises(cleanup.CleanupError):
            cleanup.plan_cleanup(BASE_TAGS, ["v1.0.40", "v1.0.40"])

    def test_missing_preserved_tag_fails_closed(self):
        tags = [t for t in BASE_TAGS if t["name"] != "stable"]
        with self.assertRaises(cleanup.CleanupError) as ctx:
            cleanup.plan_cleanup(tags, [])
        self.assertIn("preserved tags are missing", str(ctx.exception))

    def test_repository_scope_is_restricted(self):
        with self.assertRaises(cleanup.CleanupError):
            cleanup.validate_repository("ghcr.io/athndev/carbonpanel")
        with self.assertRaises(cleanup.CleanupError):
            cleanup.validate_repository("atharvnaphade/other")

    def test_tag_encoding_uses_hub_tag_path_only(self):
        url = cleanup.HUB_TAG_URL.format(namespace=cleanup.NAMESPACE, name=cleanup.REPO_NAME,
                                         tag=cleanup.encode_tag("build-2026-01-01-000000"))
        self.assertEqual(
            url,
            "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags/build-2026-01-01-000000")
        self.assertNotIn("/manifests/", url)

class ExecuteTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.tags_file = self.root / "tags.json"
        self.tags_file.write_text(json.dumps(BASE_TAGS), encoding="utf-8")
        self.pages_file = self.root / "pages.json"
        self.pages_file.write_text(json.dumps(pages_index()), encoding="utf-8")
        self.live_index_file = self.root / "live-index.json"
        self.live_index_file.write_text(json.dumps(pages_index()), encoding="utf-8")
        self.stable_obs = self.root / "stable-obs.json"
        self.stable_obs.write_text(json.dumps(observation(STABLE_DIGEST, "f" * 40)), encoding="utf-8")
        self.nightly_obs = self.root / "nightly-obs.json"
        self.nightly_obs.write_text(json.dumps(observation(NIGHTLY_DIGEST, "d" * 40)), encoding="utf-8")
        self.latest_obs = self.root / "latest-obs.json"
        self.latest_obs.write_text(json.dumps(observation(NIGHTLY_DIGEST, "d" * 40)), encoding="utf-8")
        self.releases = self.root / "releases.json"
        self.releases.write_text(json.dumps([[{
            "tag_name": "v1.0.40", "draft": False, "prerelease": False,
            "manifest": {"version": "1.0.40", "commit": "f" * 40, "image_digest": STABLE_DIGEST}
        }]]), encoding="utf-8")
        self.manifest = self.root / "manifest.json"
        self.manifest.write_text(json.dumps({
            "version": "1.0.40", "commit": "f" * 40, "image_digest": STABLE_DIGEST
        }), encoding="utf-8")

    def guard_args(self):
        return [
            "--live-index-fixture", str(self.live_index_file),
            "--pages-index-fixture", str(self.pages_file),
            "--releases-fixture", str(self.releases),
            "--stable-observations-fixture", str(self.stable_obs),
            "--nightly-observations-fixture", str(self.nightly_obs),
            "--latest-observations-fixture", str(self.latest_obs),
            "--manifest-fixture", str(self.manifest),
        ]

    def test_dry_run_default_does_not_delete(self):
        calls = []
        def fake_delete(*args, **kwargs):
            calls.append((args, kwargs))
            raise AssertionError("delete must not run in dry-run")
        with mock.patch.object(cleanup, "delete_tag_reference", side_effect=fake_delete):
            rc = cleanup.main(["execute", "--tags-fixture", str(self.tags_file), "--allow-tag", "sha-deadbeef"])
        self.assertEqual(rc, 0)
        self.assertEqual(calls, [])

    def test_execute_delete_requires_allowlist(self):
        with mock.patch.object(cleanup, "hub_login", side_effect=AssertionError("no login")):
            rc = cleanup.main(["execute", "--delete", "--i-understand-delete-tag-refs-only",
                               "--tags-fixture", str(self.tags_file), *self.guard_args()])
        self.assertEqual(rc, 2)

    def test_execute_delete_requires_explicit_ack(self):
        with mock.patch.object(cleanup, "hub_login", side_effect=AssertionError("no login")):
            rc = cleanup.main(["execute", "--delete", "--allow-tag", "v1.0.40",
                               "--tags-fixture", str(self.tags_file), *self.guard_args()])
        self.assertEqual(rc, 2)

    def guard_result(self):
        return {
            "stable": {"version": "1.0.40", "tag": "v1.0.40", "commit": "f" * 40, "digest": STABLE_DIGEST, "image_tag": "stable"},
            "pages": pages_index(),
            "stable_guard_reason": "ok",
            "stable_evidence": {},
        }

    def move_result(self):
        return {"nightly_digest": NIGHTLY_DIGEST, "nightly_revision": "d" * 40, "nightly_observations": {}, "latest_observations": {}}

    def test_delete_uses_hub_tag_delete_only_and_preserves_aliases(self):
        calls = []
        def fake_login(*, opener=None, timeout=30):
            return "jwt-token"
        def fake_delete(tag, *, repository, token, opener=None, timeout=30):
            calls.append({"tag": tag, "repository": repository, "token": token})
            return {"tag": tag, "url": "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags/" + tag, "method": "DELETE", "deleted": True}
        with mock.patch.object(cleanup, "hub_login", side_effect=fake_login), \
             mock.patch.object(cleanup, "delete_tag_reference", side_effect=fake_delete), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            args = cleanup.build_parser().parse_args([
                "execute", "--delete", "--i-understand-delete-tag-refs-only",
                "--tags-fixture", str(self.tags_file), "--tags-after-fixture", str(self.tags_file),
                "--allow-tag", "sha-deadbeef"])
            rc = cleanup.command_execute(args)
        self.assertEqual(rc, 0)
        self.assertEqual([c["tag"] for c in calls], ["sha-deadbeef"])

    def test_delete_refuses_digest_shared_alias_without_deleting_others(self):
        calls = []
        def fake_login(*, opener=None, timeout=30):
            return "jwt-token"
        def fake_delete(tag, *, repository, token, opener=None, timeout=30):
            calls.append(tag)
            return {"tag": tag, "url": "x", "method": "DELETE", "deleted": True}
        with mock.patch.object(cleanup, "hub_login", side_effect=fake_login), \
             mock.patch.object(cleanup, "delete_tag_reference", side_effect=fake_delete), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            args = cleanup.build_parser().parse_args([
                "execute", "--delete", "--i-understand-delete-tag-refs-only",
                "--tags-fixture", str(self.tags_file), "--tags-after-fixture", str(self.tags_file),
                "--allow-tag", "v1.0.40", "--allow-tag", "sha-deadbeef"])
            with self.assertRaisesRegex(cleanup.CleanupError, "blocked-by-digest-share"):
                cleanup.command_execute(args)
        self.assertEqual(calls, [])

    def test_cli_plan_exits_nonzero_for_digest_shared_alias(self):
        rc = cleanup.main(["plan", "--tags-fixture", str(self.tags_file),
                           "--allow-tag", "v1.0.40", "--allow-tag", "sha-deadbeef"])
        self.assertEqual(rc, 2)

    def test_delete_rejects_oci_manifest_endpoint_usage_by_contract(self):
        formatted = cleanup.HUB_TAG_URL.format(namespace=cleanup.NAMESPACE, name=cleanup.REPO_NAME, tag="x")
        self.assertIn("/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags/x", formatted)
        self.assertNotIn("/manifests/", formatted)
        self.assertNotIn("ghcr.io", formatted)

    def test_partial_failure_reports_and_still_checks_preserved_tags(self):
        deleted = []
        extra = {"name": "build-2026-01-01", "digest": "sha256:" + "f" * 64}
        tags = BASE_TAGS + [extra]
        tags_file = self.root / "partial-tags.json"
        tags_file.write_text(json.dumps(tags), encoding="utf-8")
        def fake_login(*, opener=None, timeout=30):
            return "jwt-token"
        def fake_delete(tag, *, repository, token, opener=None, timeout=30):
            deleted.append(tag)
            if tag == "sha-deadbeef":
                raise cleanup.CleanupError("boom")
            return {"tag": tag, "url": "x", "method": "DELETE", "deleted": True}
        after = [t for t in tags if t["name"] != "sha-deadbeef"]
        after_file = self.root / "after.json"
        after_file.write_text(json.dumps(after), encoding="utf-8")
        with mock.patch.object(cleanup, "hub_login", side_effect=fake_login), \
             mock.patch.object(cleanup, "delete_tag_reference", side_effect=fake_delete), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            args = cleanup.build_parser().parse_args([
                "execute", "--delete", "--i-understand-delete-tag-refs-only",
                "--tags-fixture", str(tags_file), "--tags-after-fixture", str(after_file),
                "--allow-tag", "build-2026-01-01", "--allow-tag", "sha-deadbeef"])
            with self.assertRaisesRegex(cleanup.CleanupError, "partial progress"):
                cleanup.command_execute(args)
        self.assertIn("build-2026-01-01", deleted)
        self.assertIn("sha-deadbeef", deleted)

    def test_partial_failure_fails_when_preserved_tags_missing_after(self):
        def fake_login(*, opener=None, timeout=30):
            return "jwt-token"
        def fake_delete(tag, *, repository, token, opener=None, timeout=30):
            raise cleanup.CleanupError("boom")
        after = [t for t in BASE_TAGS if t["name"] != "stable"]
        after_file = self.root / "after.json"
        after_file.write_text(json.dumps(after), encoding="utf-8")
        with mock.patch.object(cleanup, "hub_login", side_effect=fake_login), \
             mock.patch.object(cleanup, "delete_tag_reference", side_effect=fake_delete), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            rc = cleanup.main(["execute", "--delete", "--i-understand-delete-tag-refs-only",
                               "--tags-fixture", str(self.tags_file),
                               "--tags-after-fixture", str(after_file),
                               "--allow-tag", "sha-deadbeef"])
        self.assertEqual(rc, 2)

    def test_refuses_when_preserved_not_bound_before_delete(self):
        bad = json.loads(json.dumps(BASE_TAGS))
        for item in bad:
            if item["name"] == "latest":
                item["digest"] = "sha256:" + "e" * 64
        tags_file = self.root / "bad-tags.json"
        tags_file.write_text(json.dumps(bad), encoding="utf-8")
        with mock.patch.object(cleanup, "hub_login", side_effect=AssertionError("no login")), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            rc = cleanup.main(["execute", "--delete", "--i-understand-delete-tag-refs-only",
                               "--tags-fixture", str(tags_file),
                               "--allow-tag", "sha-deadbeef"])
        self.assertEqual(rc, 2)

    def test_delete_requires_credentials_via_auth_boundary(self):
        for k in ["DOCKER_HUB_USERNAME","DOCKERHUB_USERNAME","DOCKER_HUB_PASSWORD","DOCKERHUB_TOKEN","DOCKER_HUB_TOKEN"]:
            os.environ.pop(k, None)
        with mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(cleanup, "delete_tag_reference", side_effect=AssertionError("no delete")), \
             mock.patch.object(cleanup, "verify_stable_release_guard", return_value=self.guard_result()), \
             mock.patch.object(cleanup, "verify_nightly_latest_move_guard", return_value=self.move_result()):
            rc = cleanup.main(["execute", "--delete", "--i-understand-delete-tag-refs-only",
                               "--tags-fixture", str(self.tags_file),
                               "--tags-after-fixture", str(self.tags_file),
                               "--allow-tag", "sha-deadbeef"])
        self.assertEqual(rc, 2)


class HubApiTests(unittest.TestCase):
    def test_version_refusal_precedes_credentials_and_http(self):
        for tag in ("1.0.40", "3.4.5", "3.4.5-rc.9"):
            with self.subTest(tag=tag), mock.patch.object(cleanup, "hub_login") as login, \
                 mock.patch.object(cleanup, "verify_stable_release_guard", side_effect=AssertionError) as guard, \
                 mock.patch.object(cleanup, "_json_request") as request:
                rc = cleanup.main(["execute", "--delete", "--i-understand-delete-tag-refs-only",
                                   "--allow-tag", "sha-deadbeef", "--allow-tag", tag])
                self.assertEqual(rc, 2)
                with self.assertRaisesRegex(cleanup.CleanupError, "preserved"):
                    cleanup.delete_tag_reference(tag, token="unused")
                guard.assert_not_called()
                login.assert_not_called()
                request.assert_not_called()

    def test_delete_tag_reference_uses_delete_method_and_encoded_path(self):
        seen = {}
        class FakeResp:
            def read(self):
                return b""
            def __enter__(self):
                return self
            def __exit__(self, *a):
                return False
        def opener(req, timeout=30):
            seen["method"] = req.method
            seen["url"] = req.full_url
            seen["auth"] = req.get_header("Authorization")
            return FakeResp()
        result = cleanup.delete_tag_reference("v1.0.40", repository=cleanup.REPOSITORY,
                                              token="tok", opener=opener)
        self.assertEqual(seen["method"], "DELETE")
        self.assertEqual(seen["url"], "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags/v1.0.40")
        self.assertEqual(seen["auth"], "Bearer tok")
        self.assertTrue(result["deleted"])

    def test_normalize_tag_rejects_slashes_and_whitespace(self):
        with self.assertRaises(cleanup.CleanupError):
            cleanup.normalize_tag("build/odd")
        with self.assertRaises(cleanup.CleanupError):
            cleanup.normalize_tag(" bad")

    def test_enumerate_tags_paginates(self):
        pages = {
            "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags?page_size=100": {
                "results": [{"name": "stable", "digest": STABLE_DIGEST}], "next": "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags?page=2"
            },
            "https://hub.docker.com/v2/namespaces/atharvnaphade/repositories/carbonpanel/tags?page=2": {"results": [{"name": "nightly", "digest": NIGHTLY_DIGEST}], "next": None},
        }
        class FakeResp:
            def __init__(self, payload):
                self.payload = payload
            def read(self):
                return json.dumps(self.payload).encode("utf-8")
            def __enter__(self):
                return self
            def __exit__(self, *a):
                return False
        def opener(req, timeout=30):
            return FakeResp(pages[req.full_url])
        tags = cleanup.enumerate_tags(repository=cleanup.REPOSITORY, opener=opener)
        self.assertEqual([t["name"] for t in tags], ["stable", "nightly"])


if __name__ == "__main__":
    unittest.main()
