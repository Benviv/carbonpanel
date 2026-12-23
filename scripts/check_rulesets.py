#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Record the repository's live rulesets as files and report drift from them.

`check` compares the live rulesets with `.github/rulesets/` and exits 1 on a
difference, or 2 when it cannot tell. `export` rewrites those files from the
live rulesets. Both only read from GitHub; nothing here applies a setting.

Only active rulesets are covered: a disabled one enforces nothing, and GitHub
promises readers sight of the active ones only.
"""
import argparse
import contextlib
import difflib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import uuid

ROOT = Path(__file__).resolve().parent.parent
RULESET_DIR = ROOT / ".github" / "rulesets"
REPOSITORY = "carbon-mine/carbonpanel"
PAGE_SIZE = 100
# Fields that change without a settings change, or that depend on who asks.
VOLATILE_FIELDS = ("_links", "created_at", "current_user_can_bypass", "node_id", "updated_at")
# Sort only the known schema paths that represent sets. Other lists keep their
# order, including required-reviewer file patterns and fields added by GitHub.
UNORDERED_LIST_PATHS = {
    ("conditions", "ref_name", "exclude"),
    ("conditions", "ref_name", "include"),
    ("rules",),
    ("rules", "parameters", "required_status_checks"),
}
# GitHub returns this one only to callers who can edit the ruleset, "to prevent
# leaking sensitive information", so it is neither recorded nor compared.
HIDDEN_FIELD = "bypass_actors"
HIDDEN_NOTICE = (f"Not covered: {HIDDEN_FIELD}. GitHub shows it only to accounts that can "
                 "edit the ruleset, so an administrator has to review it in the settings.")


class RulesetError(Exception):
    """The live or recorded rulesets could not be read reliably."""


def github(path):
    """Read one REST path through the gh CLI."""
    try:
        result = subprocess.run(["gh", "api", "--method", "GET", path], capture_output=True, encoding="utf-8",
                                timeout=60, check=True)
        return json.loads(result.stdout)
    except subprocess.CalledProcessError as error:
        raise RulesetError(f"gh api {path} failed: {error.stderr.strip()}") from error
    except (OSError, subprocess.TimeoutExpired, ValueError) as error:
        raise RulesetError(f"gh api {path} failed: {error}") from error


def ordered(value, path=()):
    if isinstance(value, dict):
        return {key: ordered(item, (*path, key)) for key, item in value.items()}
    if isinstance(value, list):
        items = [ordered(item, path) for item in value]
        if path in UNORDERED_LIST_PATHS:
            items.sort(key=lambda item: json.dumps(item, sort_keys=True))
        return items
    return value


def stable_text(record):
    return json.dumps(ordered(record), indent=2, sort_keys=True) + "\n"


def render(ruleset):
    """Return the stable file text for one ruleset from the API."""
    return stable_text({key: value for key, value in ruleset.items()
                        if key not in VOLATILE_FIELDS and key != HIDDEN_FIELD})


def live_files():
    """Return {file name: file text} for every active live ruleset."""
    listed = github(f"repos/{REPOSITORY}/rulesets?per_page={PAGE_SIZE}")
    if not isinstance(listed, list):
        raise RulesetError("the ruleset list is not a list")
    if len(listed) >= PAGE_SIZE:
        raise RulesetError(f"{PAGE_SIZE} or more rulesets: the list may be cut short")
    files = {}
    for entry in listed:
        if entry["enforcement"] != "active":
            continue
        ruleset = github(f"repos/{REPOSITORY}/rulesets/{entry['id']}")
        if "rules" not in ruleset:
            raise RulesetError(f"ruleset {entry['id']} came back without its rules")
        slug = re.sub(r"[^a-z0-9]+", "-", ruleset["name"].lower()).strip("-")
        name = f"{slug or ruleset['id']}.json"
        if name in files:
            raise RulesetError(f"two live rulesets would both be recorded as {name}")
        files[name] = render(ruleset)
    return files


def recorded_files(directory):
    """Return {file name: file text}, ignoring how each file is laid out."""
    return {path.name: stable_text(json.loads(path.read_text(encoding="utf-8")))
            for path in sorted(Path(directory).glob("*.json"))}


def differences(recorded, live):
    """Return one readable block per file that differs."""
    blocks = []
    for name in sorted(recorded.keys() | live.keys()):
        if name not in live:
            blocks.append(f"{name}: recorded, but no active live ruleset matches it")
        elif name not in recorded:
            blocks.append(f"{name}: live, but not recorded\n{live[name]}")
        elif recorded[name] != live[name]:
            diff = difflib.unified_diff(recorded[name].splitlines(), live[name].splitlines(),
                                        f"recorded/{name}", f"live/{name}", lineterm="")
            blocks.append(f"{name}: live settings differ from the file\n" + "\n".join(diff))
    return blocks


def check(directory):
    recorded = recorded_files(directory)
    if not recorded:
        raise RulesetError(f"no recorded rulesets in {directory}")
    blocks = differences(recorded, live_files())
    if blocks:
        print("\n\n".join(blocks))
        print("\nIf the live settings are right, run `python3 scripts/check_rulesets.py export` "
              "and commit the result. If not, correct them in the repository's settings.")
    else:
        print(f"{len(recorded)} recorded rulesets match the live ones: {', '.join(recorded)}")
    print(HIDDEN_NOTICE)
    return 1 if blocks else 0


def replace_file(path, text):
    """Write beside the file and swap it in, so a failed write leaves the old one whole."""
    # Unique, so overlapping exports do not share it. Not tempfile, whose files are
    # private to their owner: the swap would carry that mode over.
    temporary = path.with_name(f"{path.name}.{uuid.uuid4().hex}.tmp")
    try:
        temporary.write_text(text, encoding="utf-8", newline="\n")
        os.replace(temporary, path)
    finally:
        with contextlib.suppress(OSError):  # Must not hide a failed write.
            temporary.unlink()


def export():
    """Rewrite the recorded files. Takes no directory, because it removes stale files."""
    live = live_files()
    if not live:
        raise RulesetError("no active live rulesets, so nothing was recorded or removed")
    RULESET_DIR.mkdir(parents=True, exist_ok=True)
    for name, text in live.items():
        replace_file(RULESET_DIR / name, text)
    for path in sorted(RULESET_DIR.glob("*.json")):
        if path.name not in live:
            path.unlink()
            print(f"Removed {path.name}: no active live ruleset matches it")
    print(f"Recorded {len(live)} rulesets: {', '.join(sorted(live))}")
    print(HIDDEN_NOTICE)
    return 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("export", help="rewrite the recorded files from the live rulesets")
    checker = commands.add_parser("check", help="compare the live rulesets with the files")
    checker.add_argument("--dir", default=RULESET_DIR, help="directory of recorded rulesets")
    args = parser.parse_args(argv)
    try:
        return export() if args.command == "export" else check(args.dir)
    except Exception as error:  # An unexpected answer is "cannot tell", never drift.
        print(f"Ruleset {args.command} failed: {type(error).__name__}: {error}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
