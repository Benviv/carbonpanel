# SPDX-License-Identifier: MPL-2.0
"""Mirror approved Panel manifests without building or writing a legacy tag."""

import argparse
import json
import re
import subprocess
from urllib.error import HTTPError
from urllib.parse import urlencode, urljoin, urlsplit
from urllib.request import Request, urlopen

from scripts.release import RegistryError, observe_reference, valid_digest

DOCKER_SOURCE = "docker.io/atharvnaphade/carbonpanel"
DOCKER_TARGET = "docker.io/carbonmine/carbon-panel"
GHCR_SOURCE = "ghcr.io/athndev/carbonpanel"
GHCR_TARGET = "ghcr.io/carbon-mine/carbonpanel"
CHANNELS = ("stable", "nightly", "latest")
VERSION_INDEX = "https://carbonpanel.dev/version-index.json"
RELEASE_DOWNLOADS = "https://github.com/carbon-mine/carbonpanel/releases/download"
TAG_PATTERN = re.compile(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}")
VERSION_PATTERN = re.compile(r"\d+\.\d+\.\d+(?:-(?:alpha|beta|rc)\.\d+)?")
BUILD_TAG_PATTERN = re.compile(r"sha-[a-f0-9]{40}")


def fetch_json(url, headers=None):
    data, _ = fetch_page(url, headers)
    return data


def fetch_page(url, headers=None):
    request = Request(url, headers={"User-Agent": "carbonpanel-registry-mirror", **(headers or {})})
    with urlopen(request, timeout=30) as response:
        return json.load(response), response.headers.get("Link")


def source_tags(source):
    if source == DOCKER_SOURCE:
        repo = source.removeprefix("docker.io/")
        endpoint = f"https://hub.docker.com/v2/repositories/{repo}/tags/"
        tags = []
        page_number = 1
        while True:
            response = fetch_json(f"{endpoint}?page_size=100&page={page_number}")
            tags.extend(entry["name"] for entry in response["results"])
            if not response["next"]:
                break
            if not response["results"]:
                raise RegistryError("Unexpected empty Docker Hub inventory page")
            page_number += 1
        if len(tags) != response["count"]:
            raise RegistryError("Docker Hub inventory changed during pagination")
    elif source == GHCR_SOURCE:
        repo = source.removeprefix("ghcr.io/")
        params = urlencode({"service": "ghcr.io", "scope": f"repository:{repo}:pull"})
        token = fetch_json(f"https://ghcr.io/token?{params}")["token"]
        endpoint = f"https://ghcr.io/v2/{repo}/tags/list"
        page = f"{endpoint}?n=100"
        tags = []
        visited = set()
        while page:
            if page in visited:
                raise RegistryError("Repeated GHCR inventory page")
            visited.add(page)
            response, link = fetch_page(page, {"Authorization": f"Bearer {token}"})
            tags.extend(response["tags"])
            page = None
            if link:
                match = re.fullmatch(r'<([^<>]+)>;\s*rel="next"', link)
                if not match:
                    raise RegistryError("Unexpected GHCR inventory pagination link")
                page = urljoin(endpoint, match[1])
                if urlsplit(page)._replace(query="", fragment="").geturl() != endpoint:
                    raise RegistryError("Unexpected GHCR inventory pagination endpoint")
    else:
        raise RegistryError("Unexpected source registry")
    if not tags or len(set(tags)) != len(tags) or any(not TAG_PATTERN.fullmatch(tag) for tag in tags):
        raise RegistryError("Invalid source tag inventory")
    return tags


def lookup(reference):
    state, details = observe_reference(reference, strict=True)
    if state == "unknown":
        raise RegistryError(f"Could not verify {reference}")
    return details["digest"] if state == "present" else None


def has_public_release(tag, digest):
    git_tag = f"carbonpanel-v{tag}"
    try:
        receipt = fetch_json(f"{RELEASE_DOWNLOADS}/{git_tag}/release-manifest.json")
    except HTTPError as error:
        if error.code == 404:
            return False
        raise
    if (receipt.get("git_tag"), receipt.get("semver"), receipt.get("image_digest")) != (git_tag, tag, digest):
        raise RegistryError(f"{tag} does not match the public release manifest")
    return True


def plan_copies(source, target, tags, version_index, backfill, observe=lookup, published=has_public_release):
    expected = {
        name: version_index["channels"][name]["image"]["digest"]
        for name in ("stable", "nightly")
    }
    if not all(map(valid_digest, expected.values())):
        raise RegistryError("The live version index has an invalid channel digest")
    expected["latest"] = expected["stable"]
    selected = set(tags) if backfill else {
        tag for tag in tags if tag in CHANNELS or VERSION_PATTERN.fullmatch(tag)
    }
    if not set(CHANNELS).issubset(selected):
        raise RegistryError("The source inventory is missing a channel alias")

    result = []
    for tag in sorted(selected, key=lambda value: (value in CHANNELS, value)):
        digest = observe(f"{source}:{tag}")
        if not valid_digest(digest):
            raise RegistryError(f"Missing source tag {source}:{tag}")
        if tag in expected and digest != expected[tag]:
            raise RegistryError(f"{source}:{tag} disagrees with the live channel receipt")
        current = observe(f"{target}:{tag}")
        if current and current != digest and (tag not in CHANNELS or target == GHCR_TARGET):
            raise RegistryError(f"Refusing to replace existing tag {target}:{tag}")
        if not backfill and tag not in CHANNELS and not current and not published(tag, digest):
            print(f"Awaiting a public release manifest for {source}:{tag}", flush=True)
            continue
        result.append((tag, digest, current != digest))
    return result


def mirror(source, target, pending, observe=lookup, run=subprocess.run):
    for tag, digest, copy in pending:
        if copy:
            if tag in CHANNELS and observe(f"{source}:{tag}") != digest:
                raise RegistryError(f"{source}:{tag} changed during the mirror")
            run(["docker", "buildx", "imagetools", "create", "--prefer-index=false",
                 "--tag", f"{target}:{tag}", f"{source}@{digest}"], check=True)
        if observe(f"{target}:{tag}") != digest:
            raise RegistryError(f"Digest verification failed for {target}:{tag}")
        print(f"Verified {target}:{tag} {digest}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--registry", choices=("docker", "ghcr"), required=True)
    parser.add_argument("--backfill", action="store_true")
    parser.add_argument("--skip-ghcr-build-tag", help="Omit one confirmed unpullable legacy build tag")
    args = parser.parse_args()
    if args.registry == "ghcr" and not args.backfill:
        parser.error("GHCR mirroring is a historical backfill")
    if args.skip_ghcr_build_tag and (
        args.registry != "ghcr" or not BUILD_TAG_PATTERN.fullmatch(args.skip_ghcr_build_tag)
    ):
        parser.error("--skip-ghcr-build-tag requires a GHCR backfill and a full sha- build tag")
    source, target = ((DOCKER_SOURCE, DOCKER_TARGET) if args.registry == "docker"
                      else (GHCR_SOURCE, GHCR_TARGET))
    tags = source_tags(source)
    if args.skip_ghcr_build_tag:
        tags.remove(args.skip_ghcr_build_tag)
        print(f"Omitting legacy build {source}:{args.skip_ghcr_build_tag} as requested", flush=True)
    plan = plan_copies(source, target, tags, fetch_json(VERSION_INDEX), args.backfill)
    mirror(source, target, plan)


if __name__ == "__main__":
    try:
        main()
    except (RegistryError, OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error)) from error
