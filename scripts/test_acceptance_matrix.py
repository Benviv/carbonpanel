#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Unit coverage for the OSS-406 acceptance-matrix freshness lint."""
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
# Allow both `python -m unittest scripts.test_acceptance_matrix` and direct
# `python scripts/test_acceptance_matrix.py` invocations.
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from scripts import check_acceptance_matrix as freshness

MATRIX = ROOT / "docs" / "plans" / "oss-406-acceptance-matrix.md"
SCRIPT = Path(__file__).with_name("check_acceptance_matrix.py")


def write_fixture(root, rows, backlog=""):
    """Create a minimal matrix document plus small fixture source files."""
    (root / "scripts").mkdir(parents=True)
    (root / "scripts" / "present.py").write_text("first\nsecond\n", encoding="utf-8")
    (root / "BUDGET.md").write_text("budget\n", encoding="utf-8")
    matrix = root / "docs" / "plans" / "oss-406-acceptance-matrix.md"
    matrix.parent.mkdir(parents=True)
    matrix.write_text(
        "# Fixture matrix\n\n"
        "## Matrix\n\n"
        "| # | Dimension | Recurring evidence | Gap | Status |\n"
        "| - | --- | --- | --- | --- |\n"
        f"{rows}\n"
        "## Prioritized recurring-test backlog\n\n"
        f"{backlog}\n"
        "## Refresh log\n\n"
        "| Date | Head | Change |\n"
        "| --- | --- | --- |\n"
        "| 2026-12-10 | `deadbeef` | fixture row that is not linted |\n",
        encoding="utf-8",
    )
    return matrix


class LiveMatrixTests(unittest.TestCase):
    def test_real_matrix_passes(self):
        checked, problems = freshness.lint(ROOT, MATRIX)
        self.assertEqual(problems, [])
        # Guard against a parser regression that silently lints nothing.
        self.assertGreaterEqual(checked, 20)

    def test_command_exits_zero_on_real_matrix(self):
        result = subprocess.run(
            [sys.executable, str(SCRIPT)], cwd=ROOT,
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("passed", result.stdout)


class FixtureTests(unittest.TestCase):
    def test_missing_path_fails_with_actionable_message(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            matrix = write_fixture(
                root,
                "| 1 | Fixture | `scripts/present.py:2` and `scripts/missing.py` | none | Partial |\n",
            )
            problems = freshness.check(root, matrix)
            self.assertEqual(len(problems), 1, problems)
            self.assertIn("`scripts/missing.py`", problems[0])
            self.assertIn("path does not exist", problems[0])
            self.assertIn("oss-406-acceptance-matrix.md:", problems[0])

            result = subprocess.run(
                [sys.executable, str(SCRIPT), "--root", str(root), "--matrix", str(matrix)],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(result.returncode, 1)
            self.assertIn("scripts/missing.py", result.stderr)
            self.assertIn("stale citation", result.stderr)

    def test_line_range_past_eof_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            matrix = write_fixture(
                root,
                "| 1 | Fixture | `scripts/present.py:2-9` | none | Partial |\n",
            )
            problems = freshness.check(root, matrix)
            self.assertEqual(len(problems), 1, problems)
            self.assertIn("line range 2-9 is outside 1-2", problems[0])

    def test_non_path_tokens_are_skipped_and_bare_names_resolve(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            matrix = write_fixture(
                root,
                "| 1 | Fixture | `OSS-406` `workflow_dispatch` `:557` "
                "`go test ./...` `windows-latest` | none | Partial |\n",
                backlog="1. **P3** cites `present.py` and `BUDGET.md:1`.\n",
            )
            checked, problems = freshness.lint(root, matrix)
            self.assertEqual(problems, [])
            self.assertEqual(checked, 2)

    def test_section_without_any_citation_fails_closed(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            matrix = write_fixture(
                root,
                "| 1 | Fixture | no backticked path at all | none | Partial |\n",
            )
            checked, problems = freshness.lint(root, matrix)
            self.assertEqual(checked, 0)
            self.assertEqual(len(problems), 1, problems)
            self.assertIn("no cited repo paths found", problems[0])

    def test_ambiguous_bare_filename_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            matrix = write_fixture(
                root,
                "| 1 | Fixture | `present.py` | none | Partial |\n",
            )
            (root / "other").mkdir()
            (root / "other" / "present.py").write_text("x\n", encoding="utf-8")
            problems = freshness.check(root, matrix)
            self.assertEqual(len(problems), 1, problems)
            self.assertIn("ambiguous bare filename", problems[0])


if __name__ == "__main__":
    unittest.main()
