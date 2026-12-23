# SPDX-License-Identifier: MPL-2.0
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from scripts.ci_scope import presentation_only


class CIScopeTests(unittest.TestCase):
    def git(self, *args):
        return subprocess.check_output(["git", "-C", self.root, *args],
                                       stderr=subprocess.PIPE, text=True).strip()

    def write(self, path, contents):
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(contents, encoding="utf-8")

    def setUp(self):
        fixture = tempfile.TemporaryDirectory()
        self.addCleanup(fixture.cleanup)
        self.root = Path(fixture.name)
        self.git("init", "-b", "main")
        self.git("config", "user.email", "ci-fixture@example.com")
        self.git("config", "user.name", "CI Fixture")
        self.write("internal/example.go", "package example")
        self.write("landing/index.html", "<p>old</p>")
        self.git("add", ".")
        self.git("commit", "-m", "base")
        self.base = self.git("rev-parse", "HEAD")
        self.git("switch", "-c", "candidate")

    def comparison(self):
        self.git("add", "-A")
        self.git("commit", "--allow-empty", "-m", "candidate")
        head = self.git("rev-parse", "HEAD")
        self.git("switch", "main")
        self.git("merge", "--no-ff", head, "-m", "test merge")
        return self.git("rev-parse", "HEAD"), self.base, head

    def classify(self, args, event="pull_request", directory=None):
        previous = Path.cwd()
        try:
            os.chdir(directory or self.root)
            return presentation_only(event, *args)
        finally:
            os.chdir(previous)

    def test_exact_presentation_merge_can_skip_only_on_pr(self):
        self.write("landing/index.html", "<p>new</p>")
        self.write("landing/assets/styles.css", "p {}")
        self.write("docs/carbon-panel/src/content/docs/guide.mdx", "# Guide")
        args = self.comparison()
        self.assertTrue(self.classify(args))
        for event in ("push", "merge_group", "schedule"):
            self.assertFalse(self.classify(args, event))
        self.assertFalse(self.classify((args[0], args[2], args[1])))
        self.assertFalse(self.classify((args[2], *args[1:])))

    def test_shallow_pr_checkout_preserves_reviewed_scope(self):
        self.write("landing/index.html", "<p>new</p>")
        args = self.comparison()
        with tempfile.TemporaryDirectory() as tmp:
            checkouts = Path(tmp)
            for depth, expected in ((1, False), (2, True)):
                checkout = checkouts / str(depth)
                self.git("clone", "--depth", str(depth), self.root.as_uri(), checkout)
                self.assertEqual(self.classify(args, directory=checkout), expected)

    def test_mixed_paths_keep_full_ci(self):
        self.write("landing/index.html", "<p>new</p>")
        self.write("internal/example.go", "package changed")
        self.assertFalse(self.classify(self.comparison()))

    def test_workflow_changes_keep_full_ci(self):
        self.write("landing/index.html", "<p>new</p>")
        self.write(".github/workflows/ci.yml", "jobs: {}")
        self.assertFalse(self.classify(self.comparison()))

    def test_rename_to_allowlisted_path_checks_the_deleted_source(self):
        (self.root / "landing/assets").mkdir()
        self.git("mv", "internal/example.go", "landing/assets/styles.css")
        self.assertFalse(self.classify(self.comparison()))

    def test_unverified_diff_cannot_skip(self):
        args = self.comparison()
        self.assertFalse(self.classify(args))
        with patch("scripts.ci_scope.git", side_effect=subprocess.TimeoutExpired("git", 30)):
            self.assertFalse(self.classify(args))
