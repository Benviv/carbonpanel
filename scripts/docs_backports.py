# SPDX-License-Identifier: MPL-2.0
"""Website-only prose and examples reviewed for a pinned product source."""
import hashlib
from pathlib import Path
import re


DIRECTORY = Path("docs/stable-backports")
NIGHTLY_DIRECTORY = Path("docs/nightly-backports")
TAG = re.compile(r"carbonpanel-v[0-9]+\.[0-9]+\.[0-9]+")
COMMIT = re.compile(r"[0-9a-f]{40}")
CONTENT = Path("docs/carbon-panel/src/content/docs")
GENERATED_PAGES = {"api.mdx", "changelog.md", "changelog.mdx", "versions.mdx"}


def _contents(directory):
    for path in sorted(directory.rglob("*")):
        relative = path.relative_to(directory)
        if path.is_symlink():
            raise ValueError(f"Docs backport cannot contain symlinks: {path}")
        if not path.is_file():
            continue
        authored_page = (relative.is_relative_to(CONTENT)
                         and relative.suffix in {".md", ".mdx"}
                         and relative.name not in GENERATED_PAGES)
        compose_example = (relative == Path("docker-compose.yml")
                           or re.fullmatch(r"oidc/[a-z0-9-]+/docker-compose\.yaml",
                                           relative.as_posix()))
        if not (authored_page or compose_example):
            raise ValueError(f"Docs backport file is outside the docs and examples: {path}")
        yield relative, path.read_bytes().replace(b"\r\n", b"\n")


def fingerprint(root, channel="stable"):
    """Include backport changes in the existing docs-only publication decision."""
    folder = Path(root) / (DIRECTORY if channel == "stable" else NIGHTLY_DIRECTORY)
    pattern = TAG if channel == "stable" else COMMIT
    releases = {}
    for directory in sorted(folder.iterdir()) if folder.is_dir() else ():
        if not directory.is_dir() or directory.is_symlink() or not pattern.fullmatch(directory.name):
            raise ValueError(f"Invalid {channel} docs backport pin: {directory}")
        releases[directory.name] = {
            path.as_posix(): hashlib.sha256(data).hexdigest()
            for path, data in _contents(directory)
        }
    return releases


def apply(root, snapshot, current):
    """Update only existing files in the exported snapshot for the matching pin."""
    if current["channel"] == "stable":
        pin = current.get("tag") or ""
        if not TAG.fullmatch(pin):
            return
        directory = Path(root) / DIRECTORY / pin
    elif current["channel"] == "nightly":
        pin = current.get("commit") or ""
        if not COMMIT.fullmatch(pin):
            return
        directory = Path(root) / NIGHTLY_DIRECTORY / pin
    else:
        return
    if not directory.is_dir():
        return
    files = list(_contents(directory))
    for relative, _ in files:
        if not (snapshot / relative).is_file():
            raise ValueError(f"Docs backport target is missing at {pin}: {relative}")
    for relative, data in files:
        (snapshot / relative).write_bytes(data)
