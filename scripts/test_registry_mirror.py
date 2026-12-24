# SPDX-License-Identifier: MPL-2.0
import unittest
from contextlib import redirect_stderr
from io import StringIO
from unittest.mock import Mock, patch

from scripts.registry_mirror import (
    CHANNELS, DOCKER_SOURCE, DOCKER_TARGET, GHCR_SOURCE, GHCR_TARGET,
    RegistryError, has_public_release, main, mirror, plan_copies, source_tags,
)

STABLE = "sha256:" + "a" * 64
NIGHTLY = "sha256:" + "b" * 64
HISTORY = "sha256:" + "c" * 64
INDEX = {"channels": {
    "stable": {"image": {"digest": STABLE}},
    "nightly": {"image": {"digest": NIGHTLY}},
}}


class RegistryMirrorTest(unittest.TestCase):
    @patch("scripts.registry_mirror.fetch_json")
    def test_docker_inventory_reads_all_pages(self, fetch_json):
        fetch_json.side_effect = (
            {"results": [{"name": "2.2.1"}], "next": "page-2", "count": 2},
            {"results": [{"name": "stable"}], "next": None, "count": 2},
        )
        self.assertEqual(source_tags(DOCKER_SOURCE), ["2.2.1", "stable"])
        self.assertTrue(fetch_json.call_args.args[0].endswith("&page=2"))

    @patch("scripts.registry_mirror.fetch_page")
    def test_ghcr_inventory_rejects_foreign_link_before_sending_token(self, fetch_page):
        fetch_page.side_effect = (
            ({"token": "test-token"}, None),
            ({"tags": ["2.2.1"]}, '<https://example.org/tags>; rel="next"'),
        )
        with self.assertRaisesRegex(RegistryError, "pagination endpoint"):
            source_tags(GHCR_SOURCE)
        self.assertEqual(fetch_page.call_count, 2)

    def test_cannot_skip_a_release_or_channel_tag(self):
        with patch("sys.argv", ["registry_mirror", "--registry", "ghcr", "--backfill",
                                "--skip-ghcr-build-tag", "stable"]), redirect_stderr(StringIO()):
            with self.assertRaises(SystemExit) as error:
                main()
        self.assertEqual(error.exception.code, 2)

    def test_ordinary_sync_selects_qualified_names_and_leaves_aliases_last(self):
        tags = (*CHANNELS, "2.2.1", "2.2.2-rc.1", "2.2.3", "sha-staged")
        source = {f"{DOCKER_SOURCE}:{tag}": NIGHTLY if tag == "nightly" else STABLE for tag in tags}
        plan = plan_copies(DOCKER_SOURCE, DOCKER_TARGET, tags, INDEX, False, source.get,
                           published=lambda tag, digest: tag != "2.2.3")
        self.assertEqual([tag for tag, _, _ in plan], ["2.2.1", "2.2.2-rc.1", "latest", "nightly", "stable"])

    @patch("scripts.registry_mirror.fetch_json")
    def test_unverified_release_digest_is_rejected(self, fetch_json):
        fetch_json.return_value = {
            "git_tag": "carbonpanel-v2.2.1", "semver": "2.2.1", "image_digest": HISTORY
        }
        with self.assertRaisesRegex(RegistryError, "does not match the public release manifest"):
            has_public_release("2.2.1", STABLE)

    def test_backfill_keeps_existing_digest_and_preserves_attestation_tag(self):
        attestation = "sha256-" + "a" * 64 + ".att"
        tags = (*CHANNELS, "1.0", attestation)
        observations = {
            f"{GHCR_SOURCE}:{tag}": NIGHTLY if tag == "nightly" else STABLE
            for tag in tags
        }
        observations[f"{GHCR_TARGET}:1.0"] = STABLE
        plan = plan_copies(GHCR_SOURCE, GHCR_TARGET, tags, INDEX, True, observations.get)
        self.assertIn(("1.0", STABLE, False), plan)
        self.assertIn((attestation, STABLE, True), plan)

    def test_refuses_foreign_immutable_digest_or_unqualified_alias(self):
        tags = (*CHANNELS, "2.2.1")
        observations = {
            f"{DOCKER_SOURCE}:{tag}": NIGHTLY if tag == "nightly" else STABLE
            for tag in tags
        }
        observations[f"{DOCKER_TARGET}:2.2.1"] = HISTORY
        with self.assertRaisesRegex(RegistryError, "Refusing to replace"):
            plan_copies(DOCKER_SOURCE, DOCKER_TARGET, tags, INDEX, True, observations.get)
        observations[f"{DOCKER_TARGET}:2.2.1"] = STABLE
        observations[f"{DOCKER_SOURCE}:stable"] = HISTORY
        with self.assertRaisesRegex(RegistryError, "disagrees with the live channel receipt"):
            plan_copies(DOCKER_SOURCE, DOCKER_TARGET, tags, INDEX, True, observations.get)

    def test_copy_is_pinned_and_verified(self):
        run = Mock()
        observe = Mock(return_value=STABLE)
        mirror(DOCKER_SOURCE, DOCKER_TARGET, [("2.2.1", STABLE, True)], observe, run)
        run.assert_called_once_with(
            ["docker", "buildx", "imagetools", "create", "--prefer-index=false",
             "--tag", f"{DOCKER_TARGET}:2.2.1", f"{DOCKER_SOURCE}@{STABLE}"],
            check=True,
        )
        observe.assert_called_once_with(f"{DOCKER_TARGET}:2.2.1")

    def test_refuses_alias_changed_after_snapshot(self):
        run = Mock()
        with self.assertRaisesRegex(RegistryError, "changed during the mirror"):
            mirror(DOCKER_SOURCE, DOCKER_TARGET, [("nightly", NIGHTLY, True)],
                   Mock(return_value=STABLE), run)
        run.assert_not_called()


if __name__ == "__main__":
    unittest.main()
