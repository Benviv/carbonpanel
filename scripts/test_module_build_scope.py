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
    def test_only_module_local_inputs_can_skip_the_launcher(self):
        for path, modules, skip_launcher in (
            ("cmd/geyser/main.go", ("geyser",), True),
            ("cmd/status/templates/index.tmpl", ("status",), True),
            ("pkg/proto/carbonpanel/v1/proxy.pb.go", ("status",), False),
            ("proto/carbonpanel/v1/proxy.proto", ("status",), False),
            ("docker/Dockerfile.geyser.dockerignore", ("geyser",), True),
            ("docker/Dockerfile.status", ("status",), True),
            ("web/carbon-panel/vite.config.ts", (), False),
            ("future/unknown.txt", (), False),
            ("docker/Dockerfile.carbon-panel", (), False),
        ):
            with self.subTest(path=path):
                self.assertEqual(scope.scope_for_paths([path]), (modules, skip_launcher))
        self.assertEqual(scope.scope_for_paths([
            "cmd/geyser/main.go", "cmd/status/main.go",
        ]), (scope.MODULES, True))

    def test_shared_controls_require_both(self):
        for path in ("go.mod", "go.sum", ".dockerignore", ".gitattributes",
                     "cmd/status/.gitattributes", "toolchain-versions.json",
                     ".github/workflows/build-inputs.yml", "scripts/module_build_scope.py"):
            with self.subTest(path=path):
                self.assertEqual(scope.scope_for_paths([path]), (scope.MODULES, False))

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
        for other in ("scripts/dev.ts", "future/unknown.txt"):
            with self.subTest(other=other), patch.object(
                scope, "verified_pr_paths", return_value=["cmd/status/preflight.go", other],
            ) as lookup:
                self.assertEqual(
                    scope.select_scope("pull_request", MERGE, BASE, HEAD), (("status",), False),
                )
                lookup.assert_called_once_with(MERGE, BASE, HEAD)

    def test_ambiguous_or_empty_comparison_requires_both(self):
        for result in (None, [], [".."], ["cmd/status\\main.go"]):
            with self.subTest(result=result), patch.object(scope, "verified_pr_paths", return_value=result):
                self.assertEqual(
                    scope.select_scope("pull_request", MERGE, BASE, HEAD), (scope.MODULES, False),
                )

    def test_non_pr_does_not_inspect_paths(self):
        with patch.object(scope, "verified_pr_paths") as lookup:
            self.assertEqual(scope.select_scope("push", MERGE, BASE, HEAD), (scope.MODULES, False))
            lookup.assert_not_called()


if __name__ == "__main__":
    unittest.main()
