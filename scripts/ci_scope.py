# SPDX-License-Identifier: MPL-2.0
"""Identify pull requests that only change known presentation source."""

import os
import re
import subprocess


PRESENTATION_FILES = {"landing/index.html", "landing/assets/styles.css"}
GUIDES = "docs/carbon-panel/src/content/docs/"


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL, timeout=30)


def verified_pr_paths(merge_sha, base_sha, head_sha):
    """Return paths from the exact merge tree or None when evidence is incomplete."""
    if not all(re.fullmatch(r"[0-9a-f]{40}", sha) for sha in (merge_sha, base_sha, head_sha)):
        return None
    try:
        if git("rev-parse", "HEAD").decode("ascii").strip() != merge_sha:
            return None
        # Read raw parents from the commit so a shallow checkout cannot hide one.
        commit = git("cat-file", "-p", merge_sha)
        parents = [line[7:].decode("ascii") for line in commit.split(b"\n\n", 1)[0].splitlines()
                   if line.startswith(b"parent ")]
        if parents != [base_sha, head_sha]:
            return None
        diff = git("diff", "--no-ext-diff", "--no-renames", "--name-only", "-z",
                    base_sha, merge_sha, "--").decode("utf-8")
        if diff and not diff.endswith("\0"):
            return None
        return diff.split("\0")[:-1]
    except (OSError, UnicodeError, subprocess.SubprocessError):
        return None


def presentation_only(event, merge_sha, base_sha, head_sha):
    if event != "pull_request":
        return False
    paths = verified_pr_paths(merge_sha, base_sha, head_sha)
    return bool(paths) and all(
        path in PRESENTATION_FILES or path.startswith(GUIDES) and path.endswith((".md", ".mdx"))
        for path in paths
    )


if __name__ == "__main__":
    decision = presentation_only(*(os.environ.get(name, "") for name in
                                   ("GITHUB_EVENT_NAME", "GITHUB_SHA", "BASE_SHA", "HEAD_SHA")))
    print("CI scope: presentation-only PR" if decision else "CI scope: standard event policy")
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"presentation_only={str(decision).lower()}", file=output)
