#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Settle the artifact service before a caller invokes deploy-pages.

``actions/deploy-pages`` resolves the uploaded site through one un-retried
twirp ``ArtifactService/ListArtifacts`` call, not through the REST artifacts
list. Right after ``actions/upload-pages-artifact`` finishes, the REST list can
already show the new artifact while that twirp list is still stale, and the
deploy fails with ``Found 1 artifact(s)`` (only the dockerbuild artifact).

Every deploy step therefore waits here first: poll the REST list until the
named artifact is visible, then let the twirp resolver settle for a bounded
moment before the deploy runs.

Why not poll the twirp service directly? deploy-pages reaches it through
``@actions/artifact``, which needs the internal backend ids and the
undocumented scope encoded in ``ACTIONS_RUNTIME_TOKEN``. That contract cannot
be exercised outside a live runner, and a wrong guess fails closed on Stable
(the deploy is blocked for the full poll window and then fails). The bounded
REST poll plus settle keeps the shipped, proven semantics instead.

Exit status is 0 only when the artifact was seen and the settle elapsed.
Otherwise the error names the artifact and the last observed count and exits
non-zero, so the calling step and the deploy gate fail loudly rather than
deploying against a stale artifact list.
"""
from __future__ import annotations

import argparse
import os
import subprocess
import sys
import time

ATTEMPTS = 6
POLL_SECONDS = 10
SETTLE_SECONDS = 20
# Bound each REST query so a stalled API call cannot hold the job (and the
# shared pages-deploy queue) past the retry budget. Worst case the wait is
# 6 * (30 + 10) + 20 = 260s, still far below any job timeout.
QUERY_TIMEOUT_SECONDS = 30


def visible_count(repository: str, run_id: str, name: str) -> int:
    """REST total_count for ``name``, or 0 when the query itself failed."""
    try:
        completed = subprocess.run(
            [
                "gh",
                "api",
                f"repos/{repository}/actions/runs/{run_id}/artifacts?name={name}",
                "--jq",
                ".total_count",
            ],
            capture_output=True,
            text=True,
            check=False,
            timeout=QUERY_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        print(f"::warning::artifact query for {name} could not run: {error}", file=sys.stderr)
        return 0
    if completed.returncode != 0:
        print(
            f"::warning::artifact query for {name} failed: {(completed.stderr or '').strip()}",
            file=sys.stderr,
        )
        return 0
    try:
        return int(completed.stdout.strip())
    except ValueError:
        return 0


def wait_for_artifact(
    name: str,
    *,
    repository: str,
    run_id: str,
    count=None,
    attempts: int = ATTEMPTS,
    poll_seconds: int = POLL_SECONDS,
    settle_seconds: int = SETTLE_SECONDS,
    sleep=None,
    stream=None,
) -> int:
    """Return 0 once ``name`` is listed and settled, otherwise 1."""
    count = visible_count if count is None else count
    sleep = time.sleep if sleep is None else sleep
    stream = sys.stdout if stream is None else stream
    if attempts < 1:
        print(f"::error::attempts must be >= 1, got {attempts}", file=stream)
        return 1
    for attempt in range(1, attempts + 1):
        listed = count(repository, run_id, name)
        if listed >= 1:
            print(
                f"artifact {name} is listed ({listed}); settling {settle_seconds}s before deploy-pages",
                file=stream,
            )
            break
        if attempt == attempts:
            print(
                f"::error::artifact {name} was not visible to the artifacts API after "
                f"{attempts} attempts (~{attempts * poll_seconds}s) with count {listed}, and "
                "the query itself may have failed; refusing to call deploy-pages against a "
                "stale artifact list",
                file=stream,
            )
            return 1
        print(f"::warning::artifact {name} not listed yet (count {listed}); retrying in {poll_seconds}s", file=stream)
        sleep(poll_seconds)
    sleep(settle_seconds)
    return 0


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--name", required=True, help="uploaded Pages artifact name, e.g. github-pages")
    parser.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", ""))
    parser.add_argument("--run-id", default=os.environ.get("GITHUB_RUN_ID", ""))
    args = parser.parse_args(argv)
    if not args.repository or not args.run_id:
        print(
            "::error::GITHUB_REPOSITORY and GITHUB_RUN_ID are required to locate the artifact",
            file=sys.stderr,
        )
        return 2
    return wait_for_artifact(args.name, repository=args.repository, run_id=args.run_id)


if __name__ == "__main__":
    sys.exit(main())
