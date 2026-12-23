#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Offline tests for the ruleset export and drift check."""
import contextlib
import copy
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from scripts import check_rulesets

LIST_PATH = "repos/carbon-mine/carbonpanel/rulesets?per_page=100"
RULESETS = [
    {
        "id": 11, "name": "Main merge queue", "target": "branch", "enforcement": "active",
        "source": "carbon-mine/carbonpanel", "source_type": "Repository",
        "conditions": {"ref_name": {"include": ["refs/heads/main"], "exclude": []}},
        "rules": [
            {"type": "required_status_checks", "parameters": {
                "required_status_checks": [{"context": "Gate", "integration_id": 1},
                                           {"context": "Docs", "integration_id": 1}]}},
            {"type": "merge_queue", "parameters": {"merge_method": "MERGE"}},
        ],
        "node_id": "RRS_a", "_links": {"self": {"href": "https://example.invalid"}},
        "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
    },
    {
        "id": 22, "name": "main", "target": "branch", "enforcement": "active",
        "source": "carbon-mine/carbonpanel", "source_type": "Repository",
        "conditions": {"ref_name": {"include": ["~DEFAULT_BRANCH"], "exclude": []}},
        "rules": [{"type": "deletion"}, {"type": "non_fast_forward"}],
        "node_id": "RRS_b", "_links": {}, "created_at": "x", "updated_at": "y",
    },
]


def cut_short(path, text, **_):
    """Stand in for Path.write_text when the disk fills part-way."""
    path.write_bytes(text[:20].encode())
    raise OSError("disk full")


class RulesetCheckTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        recorded = patch.object(check_rulesets, "RULESET_DIR", self.directory)
        recorded.start()
        self.addCleanup(recorded.stop)
        self.live = copy.deepcopy(RULESETS)
        self.assertEqual(self.run_command("export")[0], 0)

    def github(self, path):
        if path == LIST_PATH:
            return [{key: item[key] for key in ("id", "enforcement")} for item in self.live]
        return next(item for item in self.live if path.endswith(f"/rulesets/{item['id']}"))

    def run_command(self, command):
        output = io.StringIO()
        with patch.object(check_rulesets, "github", side_effect=self.github), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
            code = check_rulesets.main([command])
        return code, output.getvalue()

    def assert_drift(self, *expected):
        code, output = self.run_command("check")
        self.assertEqual(code, 1, output)
        for text in expected:
            self.assertIn(text, output)

    def test_export_then_check_passes_and_names_the_uncompared_field(self):
        code, output = self.run_command("check")
        self.assertEqual(code, 0, output)
        self.assertIn("main-merge-queue.json, main.json", output)
        self.assertIn("Not covered: bypass_actors", output)

    def test_files_hold_sorted_keys_and_no_volatile_or_hidden_field(self):
        self.live[0]["bypass_actors"] = [{"actor_id": 5}]
        self.live[0]["current_user_can_bypass"] = "always"
        self.run_command("export")
        text = (self.directory / "main-merge-queue.json").read_text(encoding="utf-8")
        recorded = json.loads(text)
        self.assertEqual(sorted(recorded), ["conditions", "enforcement", "id", "name", "rules",
                                            "source", "source_type", "target"])
        self.assertEqual(text, json.dumps(recorded, indent=2, sort_keys=True) + "\n")
        self.assertNotIn(b"\r", (self.directory / "main.json").read_bytes())

    def test_caller_timestamps_and_order_are_not_drift(self):
        self.live[0].update(updated_at="later", node_id="other", current_user_can_bypass="always",
                            bypass_actors=[{"actor_id": 5}])
        self.live[0]["rules"].reverse()
        self.live[0]["rules"][1]["parameters"]["required_status_checks"].reverse()
        self.live.reverse()
        self.assertEqual(self.run_command("check")[0], 0)

    def test_order_that_matters_is_drift(self):
        reviewer = {"file_patterns": ["*.go", "!gen.go"]}
        self.live[1]["rules"].append({"type": "pull_request",
                                      "parameters": {"required_reviewers": [reviewer]}})
        self.run_command("export")
        self.assertEqual(self.run_command("check")[0], 0)
        reviewer["file_patterns"].reverse()
        self.assert_drift("main.json: live settings differ")

    def test_an_unrecognized_nested_list_keeps_its_order(self):
        selector = {"include": ["first", "second"]}
        self.live[1]["future_selector"] = selector
        self.assertEqual(self.run_command("export")[0], 0)
        selector["include"].reverse()
        self.assert_drift("main.json: live settings differ")

    def test_file_layout_is_not_drift_and_a_broken_file_is_an_error(self):
        path = self.directory / "main.json"
        path.write_text(json.dumps(json.loads(path.read_text(encoding="utf-8"))), encoding="utf-8")
        self.assertEqual(self.run_command("check")[0], 0)
        path.write_text("<<<<<<< HEAD", encoding="utf-8")
        self.assertEqual(self.run_command("check")[0], 2)

    def test_changed_setting_is_shown_as_a_diff(self):
        self.live[0]["rules"][1]["parameters"]["merge_method"] = "SQUASH"
        self.assert_drift("main-merge-queue.json: live settings differ", '-        "merge_method": "MERGE"',
                          '+        "merge_method": "SQUASH"')

    def test_removed_rule_and_unknown_new_field_are_drift(self):
        self.live[1]["rules"].pop()
        self.live[0]["new_github_field"] = True
        self.assert_drift("main.json: live settings differ", '-      "type": "non_fast_forward"',
                          '+  "new_github_field": true')

    def test_deleted_disabled_and_unrecorded_rulesets_are_drift(self):
        extra = {**copy.deepcopy(RULESETS[1]), "id": 33, "name": "Tags"}
        self.live = [{**self.live[0], "enforcement": "disabled"}, extra]
        self.assert_drift("main-merge-queue.json: recorded, but no active", "main.json: recorded, but no active",
                          "tags.json: live, but not recorded")

    def test_export_removes_the_file_of_a_ruleset_that_is_gone(self):
        self.live.pop()
        code, output = self.run_command("export")
        self.assertEqual(code, 0, output)
        self.assertIn("Removed main.json", output)
        self.assertEqual([path.name for path in self.directory.iterdir()], ["main-merge-queue.json"])

    def test_an_interrupted_write_leaves_every_file_as_it_was(self):
        before = {path.name: path.read_bytes() for path in self.directory.iterdir()}
        self.live.pop()
        self.live[0]["target"] = "tag"
        with patch.object(Path, "write_text", cut_short):
            self.assertEqual(self.run_command("export")[0], 2)
        self.assertEqual({path.name: path.read_bytes() for path in self.directory.iterdir()}, before)

    def test_a_failed_cleanup_does_not_hide_the_write_error(self):
        with patch.object(Path, "write_text", cut_short), \
                patch.object(Path, "unlink", side_effect=PermissionError("file in use")):
            code, output = self.run_command("export")
        self.assertEqual(code, 2)
        self.assertIn("disk full", output)
        self.assertEqual(len(list(self.directory.iterdir())), 3)
        self.assertEqual(self.run_command("check")[0], 0)

    def test_overlapping_exports_do_not_take_each_others_files(self):
        replace = os.replace

        def overlap(source, target):
            with patch.object(os, "replace", replace):
                self.assertEqual(self.run_command("export")[0], 0)
            replace(source, target)

        with patch.object(os, "replace", overlap):
            code, output = self.run_command("export")
        self.assertEqual(code, 0, output)
        self.assertEqual(sorted(path.name for path in self.directory.iterdir()),
                         ["main-merge-queue.json", "main.json"])

    def test_unreliable_reads_exit_2_and_leave_the_files_alone(self):
        before = check_rulesets.recorded_files(self.directory)
        clash = {**copy.deepcopy(RULESETS[1]), "id": 33, "name": "Main!"}
        partial = {key: value for key, value in RULESETS[1].items() if key != "rules"}
        nameless = {key: value for key, value in RULESETS[1].items() if key != "name"}
        full_page = [*RULESETS, *[{**clash, "enforcement": "disabled"}] * 98]
        for live in ([*RULESETS, clash], [RULESETS[0], partial], full_page, [nameless]):
            self.live = live
            for command in ("check", "export"):
                with self.subTest(command=command, live=len(live)):
                    self.assertEqual(self.run_command(command)[0], 2)
        self.assertEqual(check_rulesets.recorded_files(self.directory), before)

    def test_export_records_nothing_when_no_ruleset_is_live(self):
        self.live = []
        self.assertEqual(self.run_command("export")[0], 2)
        self.assertEqual(len(list(self.directory.iterdir())), 2)

    def test_name_without_latin_letters_is_recorded_by_id(self):
        self.live[1]["name"] = "\u4e3b"
        self.run_command("export")
        self.assertTrue((self.directory / "22.json").is_file())

    def test_no_recorded_files_is_an_error_and_not_a_pass(self):
        for path in self.directory.iterdir():
            path.unlink()
        self.live = []
        self.assertEqual(self.run_command("check")[0], 2)

    def test_github_only_sends_a_bounded_get(self):
        answer = subprocess.CompletedProcess(["gh"], 0, stdout="[]")
        with patch.object(check_rulesets.subprocess, "run", return_value=answer) as run:
            self.assertEqual(check_rulesets.github("repos/x/y/rulesets"), [])
        self.assertEqual(run.call_args.args, (["gh", "api", "--method", "GET", "repos/x/y/rulesets"],))
        self.assertTrue(run.call_args.kwargs["check"])
        self.assertEqual(run.call_args.kwargs["timeout"], 60)

    def test_gh_failures_become_ruleset_errors(self):
        failures = (subprocess.CalledProcessError(1, ["gh"], stderr="HTTP 403"),
                    subprocess.TimeoutExpired("gh", 60), FileNotFoundError("gh"))
        for failure in failures:
            with self.subTest(failure=failure), \
                    patch.object(check_rulesets.subprocess, "run", side_effect=failure), \
                    self.assertRaises(check_rulesets.RulesetError):
                check_rulesets.github("repos/x/y/rulesets")
        invalid = subprocess.CompletedProcess(["gh"], 0, stdout="not json")
        with patch.object(check_rulesets.subprocess, "run", return_value=invalid), \
                self.assertRaises(check_rulesets.RulesetError):
            check_rulesets.github("repos/x/y/rulesets")
        with patch.object(check_rulesets, "github", return_value={"message": "x"}), \
                self.assertRaises(check_rulesets.RulesetError):
            check_rulesets.live_files()


if __name__ == "__main__":
    unittest.main()
