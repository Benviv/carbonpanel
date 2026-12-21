#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Wait for a Nightly Pages artifact before the deploy action reads its listing."""

import argparse
import os
import subprocess
import sys
import time

ATTEMPTS = 6
POLL_SECONDS = 10
SETTLE_SECONDS = 20
QUERY_TIMEOUT_SECONDS = 30


def visible_count(repository, run_id, name):
    """Return the named artifact count, or zero when the query fails."""
    try:
        result = subprocess.run(
            ["gh", "api", f"repos/{repository}/actions/runs/{run_id}/artifacts?name={name}",
             "--jq", ".total_count"],
            capture_output=True, text=True, timeout=QUERY_TIMEOUT_SECONDS, check=False,
        )
    except (OSError, subprocess.TimeoutExpired):
        return 0
    if result.returncode != 0:
        return 0
    try:
        return int(result.stdout.strip())
    except ValueError:
        return 0


def wait_for_artifact(name, *, repository, run_id):
    for attempt in range(1, ATTEMPTS + 1):
        if visible_count(repository, run_id, name) >= 1:
            # deploy-pages reads a different listing. This delay mitigates lag
            # after REST visibility without assuming a guaranteed settle time.
            print(f"Artifact {name} listed on attempt {attempt}; waiting {SETTLE_SECONDS}s")
            time.sleep(SETTLE_SECONDS)
            return 0
        if attempt < ATTEMPTS:
            print(f"::warning::Artifact {name} not yet listed; retrying in {POLL_SECONDS}s")
            time.sleep(POLL_SECONDS)
    print(f"::error::Artifact {name} not visible after {ATTEMPTS} queries; skipping deploy")
    return 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True)
    args = parser.parse_args()
    repository = os.environ.get("GITHUB_REPOSITORY")
    run_id = os.environ.get("GITHUB_RUN_ID")
    if not repository or not run_id:
        print("::error::GITHUB_REPOSITORY and GITHUB_RUN_ID are required", file=sys.stderr)
        return 2
    return wait_for_artifact(args.name, repository=repository, run_id=run_id)


if __name__ == "__main__":
    sys.exit(main())
