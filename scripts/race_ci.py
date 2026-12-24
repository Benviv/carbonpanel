# SPDX-License-Identifier: MPL-2.0
"""Run the existing race suite unsharded on main or as three PR lanes."""

import argparse
from pathlib import Path
import re
import subprocess
import tempfile


SERVICE = "./internal/rpc/services"
PACKAGE_PATTERNS = (
    "./internal/rpc/...", "./internal/auth/", "./internal/reconciler/",
    "./internal/scheduler/", "./internal/docker/", "./internal/activity/",
    "./internal/metrics/", "./internal/proxy/", "./internal/db/", "./internal/ws/",
    "./internal/s3/", "./internal/snapshot/", "./internal/module/",
)
TEST_FLAGS = ("-race", "-timeout", "35m", "-count=1")


def service_shards(inventory):
    """Partition top-level tests, fuzz seeds and examples."""
    names = inventory.splitlines()
    if len(names) != len(set(names)) or any(
        not re.fullmatch(r"(?:Test|Fuzz|Example|Benchmark)\w*", name) for name in names
    ):
        raise ValueError("Unexpected test binary inventory")
    runnable = sorted(name for name in names if not name.startswith("Benchmark"))
    if len(runnable) < 2:
        raise ValueError("Too few runnable tests for two service shards")
    return runnable[::2], runnable[1::2]


def run(lane):
    if lane == "full":
        subprocess.run(["go", "test", *TEST_FLAGS, *PACKAGE_PATTERNS], check=True)
    elif lane == "packages":
        all_packages = subprocess.check_output(["go", "list", "-race", *PACKAGE_PATTERNS],
                                               text=True).splitlines()
        service = subprocess.check_output(["go", "list", "-race", SERVICE], text=True).strip()
        if all_packages.count(service) != 1 or len(all_packages) < 2:
            raise ValueError("Race package list must include services and the remaining packages")
        packages = [package for package in all_packages if package != service]
        subprocess.run(["go", "test", *TEST_FLAGS, *packages], check=True)
    else:
        with tempfile.TemporaryDirectory(prefix="carbonpanel-race-") as tmp:
            binary = Path(tmp) / "services.test"
            subprocess.run(["go", "test", "-race", "-c", "-o", str(binary), SERVICE], check=True)
            # go test normally runs the binary with the package directory as cwd.
            inventory = subprocess.check_output([binary, "-test.list", "."], cwd=SERVICE, text=True)
            tests = service_shards(inventory)[int(lane[-1]) - 1]
            pattern = "^(" + "|".join(map(re.escape, tests)) + ")$"
            print(f"Race lane {lane}: {len(tests)} top-level tests", flush=True)
            subprocess.run([binary, "-test.run", pattern, "-test.timeout", "35m", "-test.count=1",
                            "-test.paniconexit0"],
                           cwd=SERVICE, check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("lane", choices=("full", "packages", "services-1", "services-2"))
    run(parser.parse_args().lane)
