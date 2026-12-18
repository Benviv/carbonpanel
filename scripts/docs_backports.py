# SPDX-License-Identifier: MPL-2.0
"""Website-only prose and examples reviewed for a published Stable tag."""
import hashlib
from pathlib import Path
import re


DIRECTORY = Path("docs/stable-backports")
TAG = re.compile(r"carbonpanel-v[0-9]+\.[0-9]+\.[0-9]+")
CONTENT = Path("docs/carbon-panel/src/content/docs")
GENERATED_PAGES = {"api.mdx", "changelog.md", "changelog.mdx", "versions.mdx"}


def _contents(directory):
    for path in sorted(directory.rglob("*")):
        relative = path.relative_to(directory)
        if path.is_symlink():
            raise ValueError(f"Stable docs backport cannot contain symlinks: {path}")
        if not path.is_file():
            continue
        authored_page = (relative.is_relative_to(CONTENT)
                         and relative.suffix in {".md", ".mdx"}
                         and relative.name not in GENERATED_PAGES)
        compose_example = (relative == Path("docker-compose.yml")
                           or re.fullmatch(r"oidc/[a-z0-9-]+/docker-compose\.yaml",
                                           relative.as_posix()))
        if not (authored_page or compose_example):
            raise ValueError(f"Stable docs backport file is outside the docs and examples: {path}")
        yield relative, path.read_bytes().replace(b"\r\n", b"\n")


def fingerprint(root):
    """Include backport changes in the existing docs-only publication decision."""
    folder = Path(root) / DIRECTORY
    releases = {}
    for directory in sorted(folder.iterdir()) if folder.is_dir() else ():
        if not directory.is_dir() or directory.is_symlink() or not TAG.fullmatch(directory.name):
            raise ValueError(f"Stable docs backport must be named for a product tag: {directory}")
        releases[directory.name] = {
            path.as_posix(): hashlib.sha256(data).hexdigest()
            for path, data in _contents(directory)
        }
    return releases


def apply(root, snapshot, current):
    """Update only existing files in the exported snapshot for the matching tag."""
    tag = current.get("tag") or ""
    if current["channel"] != "stable" or not TAG.fullmatch(tag):
        return
    directory = Path(root) / DIRECTORY / tag
    if not directory.is_dir():
        return
    files = list(_contents(directory))
    for relative, _ in files:
        if not (snapshot / relative).is_file():
            raise ValueError(f"Stable docs backport target is missing at {tag}: {relative}")
    for relative, data in files:
        (snapshot / relative).write_bytes(data)
