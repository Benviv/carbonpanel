#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0

from pathlib import Path
import shlex
import unittest
from unittest.mock import patch

from scripts import module_build_scope as scope

ROOT = Path(__file__).resolve().parents[1]
BASE = "a" * 40
HEAD = "b" * 40
MERGE = "d" * 40


class ModuleBuildScopeTests(unittest.TestCase):
    def test_only_touched_module_is_selected(self):
        for path, expected in (
            ("cmd/geyser/main.go", ("geyser",)),
            ("cmd/status/templates/report.html", ("status",)),
            ("pkg/proto/carbonpanel/v1/proxy.pb.go", ("status",)),
            ("proto/carbonpanel/v1/proxy.proto", ("status",)),
            ("docker/Dockerfile.geyser.dockerignore", ("geyser",)),
            ("docker/Dockerfile.status", ("status",)),
            ("web/carbon-panel/vite.config.ts", ()),
            ("docs/getting-started.md", ()),
            ("docker/Dockerfile.carbon-panel", ()),
        ):
            with self.subTest(path=path):
                self.assertEqual(scope.modules_for_paths([path]), expected)
        self.assertEqual(scope.modules_for_paths([
            "cmd/geyser/main.go", "cmd/status/main.go",
        ]), scope.MODULES)

    def test_shared_controls_require_both(self):
        for path in ("go.mod", "go.sum", ".dockerignore", ".gitattributes",
                     "cmd/status/.gitattributes", "toolchain-versions.json",
                     ".github/workflows/build-inputs.yml", "scripts/module_build_scope.py"):
            with self.subTest(path=path):
                self.assertEqual(scope.modules_for_paths([path]), scope.MODULES)

    def test_docker_context_copy_inputs_match_the_guard(self):
        for module, expected in scope.DOCKER_INPUTS.items():
            sources = []
            recipe = ROOT / f"docker/Dockerfile.{module}"
            for line in recipe.read_text(encoding="utf-8").splitlines():
                fields = shlex.split(line, comments=True)
                if not fields:
                    continue
                self.assertNotEqual(fields[0], "ADD", f"review context inputs for {recipe}")
                if fields[0] == "COPY" and not fields[1].startswith("--from="):
                    sources.extend(fields[1:-1])
            self.assertEqual(tuple(sources), expected, recipe)

    def test_exact_comparison_checks_every_changed_path(self):
        with patch.object(scope, "verified_pr_paths", return_value=[
            "cmd/status/removed.go", "web/unrelated.go",
        ]) as lookup:
            self.assertEqual(scope.select_modules("pull_request", MERGE, BASE, HEAD), ("status",))
            lookup.assert_called_once_with(MERGE, BASE, HEAD)

    def test_ambiguous_or_empty_comparison_requires_both(self):
        for result in (None, [], [".."], ["cmd/status\\main.go"]):
            with self.subTest(result=result), patch.object(scope, "verified_pr_paths", return_value=result):
                self.assertEqual(scope.select_modules("pull_request", MERGE, BASE, HEAD), scope.MODULES)

    def test_non_pr_does_not_inspect_paths(self):
        with patch.object(scope, "verified_pr_paths") as lookup:
            self.assertEqual(scope.select_modules("push", MERGE, BASE, HEAD), scope.MODULES)
            lookup.assert_not_called()


if __name__ == "__main__":
    unittest.main()
