#!/usr/bin/env python3
# SPDX-License-Identifier: MPL-2.0
"""Manual, dry-run-by-default Docker Hub tag-ref cleanup for atharvnaphade/carbonpanel.

This tool only deletes Docker Hub *tag references* through the Hub repository
tag API. It never touches GHCR, never touches any other repository, never uses
the OCI distribution manifest-by-digest delete endpoint, and never moves or
deletes the preserved channel tags stable/nightly/latest or exact product version tags.

Real deletions are action-time only: the script requires explicit --delete,
explicit --allow-tag values, a verified current Stable release, a verified
current Nightly+latest move with full digest parity across both registries and
matching live Pages channel markers, and proof that stable/nightly/latest are
present/bound before and after. Without those guards it fails closed.
"""
import argparse
from contextlib import nullcontext
import json
import os
from pathlib import Path
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parent.parent
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))
from scripts import dockerhub_description as hub_desc
from scripts import release as release_contract

REPOSITORY = "atharvnaphade/carbonpanel"
NAMESPACE = "atharvnaphade"
REPO_NAME = "carbonpanel"
PRESERVED_TAGS = tuple(sorted(release_contract.DOCKER_HUB_CHANNEL_TAGS))
# A tag name can be disposable while its manifest is still the live channel
# manifest. Deleting such an alias would remove bytes that a preserved tag owns.
BLOCKED_DIGEST_SHARE = "blocked-by-digest-share"
HUB_API = "https://hub.docker.com"
HUB_LOGIN_URL = HUB_API + "/v2/auth/token"
HUB_TAGS_URL = HUB_API + "/v2/namespaces/{namespace}/repositories/{name}/tags"
HUB_TAG_URL = HUB_TAGS_URL + "/{tag}"
LIVE_INDEX_URL = hub_desc.LIVE_INDEX_URL
DOCS_INDEX_URL = "https://carbonpanel.dev/docs/version-index.json"


class CleanupError(Exception):
    """A validation, guard, or Hub API failure."""


def validate_repository(repository):
    if repository != REPOSITORY:
        raise CleanupError("repository is not allowed: " + str(repository))
    return repository


def normalize_tag(tag):
    if not isinstance(tag, str) or not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}", tag):
        raise CleanupError("invalid Docker Hub tag name: " + repr(tag))
    return tag


def encode_tag(tag):
    return urllib.parse.quote(normalize_tag(tag), safe="")


def parse_allow_tags(values):
    tags = []
    seen = set()
    for value in values or []:
        tag = normalize_tag(value)
        if tag in seen:
            raise CleanupError("duplicate --allow-tag: " + tag)
        if release_contract.protected_dockerhub_tag(tag):
            raise CleanupError("preserved tag cannot be deleted: " + tag)
        seen.add(tag)
        tags.append(tag)
    return tags


def emit_outputs(values):
    output_path = os.environ.get("GITHUB_OUTPUT")
    if not output_path:
        return
    with open(output_path, "a", encoding="utf-8") as handle:
        for key, value in values.items():
            handle.write("{}={}\n".format(key, value))

def _json_request(url, *, method="GET", payload=None, token=None, opener=None, timeout=30):
    data = None
    headers = {"Accept": "application/json"}
    if payload is not None:
        data = json.dumps(payload).encode("utf-8")
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(url, data=data, headers=headers, method=method)
    opener = opener or urllib.request.urlopen
    try:
        with opener(request, timeout=timeout) as response:
            body = response.read()
            if not body:
                return None
            return json.loads(body.decode("utf-8"))
    except urllib.error.HTTPError as error:
        raise CleanupError("Docker Hub API {} {} returned HTTP {}".format(method, url, error.code)) from error
    except urllib.error.URLError as error:
        raise CleanupError("could not reach Docker Hub API {} {}: {}".format(method, url, error.reason)) from error


def hub_login(*, opener=None, timeout=30):
    user, password = hub_desc.docker_hub_credentials()
    hub_desc.require_credentials()
    payload = {"identifier": user, "secret": password}
    data = _json_request(HUB_LOGIN_URL, method="POST", payload=payload, opener=opener, timeout=timeout)
    token = (data or {}).get("access_token")
    if not token or not isinstance(token, str):
        raise CleanupError("Docker Hub login did not return a token")
    return token


def enumerate_tags(*, repository=REPOSITORY, opener=None, timeout=30, page_size=100):
    validate_repository(repository)
    url = HUB_TAGS_URL.format(namespace=NAMESPACE, name=REPO_NAME) + "?page_size={}".format(page_size)
    tags = []
    seen = set()
    while url:
        payload = _json_request(url, method="GET", opener=opener, timeout=timeout)
        if not isinstance(payload, dict):
            raise CleanupError("Docker Hub tags response was not an object")
        results = payload.get("results")
        if not isinstance(results, list):
            raise CleanupError("Docker Hub tags response missing results list")
        for item in results:
            if not isinstance(item, dict) or not isinstance(item.get("name"), str):
                raise CleanupError("Docker Hub tag entry is malformed")
            name = normalize_tag(item["name"])
            if name in seen:
                raise CleanupError("Docker Hub tags response contains duplicate tag: " + name)
            seen.add(name)
            tags.append({
                "name": name,
                "digest": item.get("digest"),
                "tag_last_pushed": item.get("tag_last_pushed"),
                "last_updated": item.get("last_updated"),
            })
        next_url = payload.get("next")
        if next_url is not None and not isinstance(next_url, str):
            raise CleanupError("Docker Hub tags response has invalid next link")
        url = next_url
    return tags


def delete_tag_reference(tag, *, repository=REPOSITORY, token, opener=None, timeout=30):
    validate_repository(repository)
    encoded = encode_tag(tag)
    if release_contract.protected_dockerhub_tag(tag):
        raise CleanupError("preserved tag cannot be deleted: " + tag)
    url = HUB_TAG_URL.format(namespace=NAMESPACE, name=REPO_NAME, tag=encoded)
    _json_request(url, method="DELETE", token=token, opener=opener, timeout=timeout)
    return {"tag": tag, "url": url, "method": "DELETE", "deleted": True}

def tags_by_name(tags):
    if not isinstance(tags, list):
        raise CleanupError("tags must be a list")
    mapping = {}
    for item in tags:
        if not isinstance(item, dict):
            raise CleanupError("tag entry must be an object")
        name = normalize_tag(item.get("name", ""))
        if name in mapping:
            raise CleanupError("duplicate tag entry: " + name)
        mapping[name] = item
    return mapping


def ensure_preserved_present(tags):
    present = tags_by_name(tags)
    missing = [tag for tag in PRESERVED_TAGS if tag not in present]
    if missing:
        raise CleanupError("preserved tags are missing: " + ", ".join(missing))
    return present


def require_tag_digest(name, item):
    digest = item.get("digest")
    if not isinstance(digest, str) or not release_contract.valid_digest(digest):
        raise CleanupError("missing or invalid digest metadata for tag: " + name)
    return digest


def preserved_tag_digests(present):
    """Map a manifest digest to the preserved tag names that own it.

    The protected set includes the channel aliases checked by
    ensure_preserved_bound and every exact product version protected by the
    version guard. Any other tag sharing one of these digests is an alias of
    live published bytes, not surplus. Missing protected metadata prevents
    the planner from proving that any allowlisted candidate is independent.
    """
    owners = {}
    for name, item in present.items():
        if not release_contract.protected_dockerhub_tag(name):
            continue
        digest = require_tag_digest(name, item)
        owners.setdefault(digest, set()).add(name)
    return {digest: sorted(names) for digest, names in owners.items()}


def blocked_digest_share_error(plan):
    details = "; ".join(
        "{} shares a digest with preserved tag(s) {}".format(
            entry["tag"], ", ".join(entry["preserved_tags"]))
        for entry in plan["blocked"])
    return CleanupError(
        "refusing to delete digest-shared tag(s) [{}]: {}".format(
            BLOCKED_DIGEST_SHARE, details))


def plan_cleanup(tags, allowed_tags):
    present = ensure_preserved_present(tags)
    allowed = parse_allow_tags(allowed_tags)
    unknown = [tag for tag in allowed if tag not in present]
    if unknown:
        raise CleanupError("allowlisted tags are not present in the repository: " + ", ".join(unknown))
    protected_digests = preserved_tag_digests(present) if allowed else {}
    deletable = []
    blocked = []
    skipped_preserved = []
    ignored = []
    for name in sorted(present):
        if release_contract.protected_dockerhub_tag(name):
            skipped_preserved.append(name)
            continue
        if name in allowed:
            digest = require_tag_digest(name, present[name])
            owners = protected_digests.get(digest)
            if owners:
                blocked.append({
                    "tag": name,
                    "reason": BLOCKED_DIGEST_SHARE,
                    "preserved_tags": owners,
                })
            else:
                deletable.append(name)
        else:
            ignored.append(name)
    return {
        "repository": REPOSITORY,
        "preserved": skipped_preserved,
        "allowed": allowed,
        "delete": deletable,
        "blocked": blocked,
        "ignored": ignored,
        "noop": len(deletable) == 0,
    }

def _load_json_file(path):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, ValueError) as error:
        raise CleanupError("cannot read JSON fixture: " + str(path) + ": " + str(error)) from error


def fetch_live_pages_indexes(*, opener=None, timeout=30):
    opener = opener or urllib.request.urlopen
    indexes = []
    for url in (LIVE_INDEX_URL, DOCS_INDEX_URL):
        try:
            with opener(url, timeout=timeout) as response:
                raw = response.read()
        except urllib.error.HTTPError as error:
            raise CleanupError("live Pages index returned HTTP {} for {}".format(error.code, url)) from error
        except urllib.error.URLError as error:
            raise CleanupError("could not reach live Pages index {}: {}".format(url, error.reason)) from error
        try:
            indexes.append(json.loads(raw.decode("utf-8")))
        except (ValueError, UnicodeDecodeError) as error:
            raise CleanupError("live Pages index is not valid JSON: " + url) from error
    if json.dumps(indexes[0], sort_keys=True) != json.dumps(indexes[1], sort_keys=True):
        raise CleanupError("live Pages channel markers disagree between /version-index.json and /docs/version-index.json")
    return indexes[0]


def load_live_index(*, live_index_fixture=None, opener=None):
    if live_index_fixture:
        index = _load_json_file(live_index_fixture)
        return hub_desc.stable_identity(index, "live published version index fixture")
    return hub_desc.stable_identity(hub_desc.fetch_live_index(opener=opener), "live published version index")


def load_pages_index(*, pages_index_fixture=None, opener=None):
    if pages_index_fixture:
        index = _load_json_file(pages_index_fixture)
        return index
    return fetch_live_pages_indexes(opener=opener)


def _normalize_observations(document):
    if isinstance(document, list):
        return release_contract._coerce_observation_map(document)
    if isinstance(document, dict):
        # Accept either {registry: observation} or {"observations": [...]} shapes.
        if "observations" in document and isinstance(document["observations"], list):
            return release_contract._coerce_observation_map(document["observations"])
        return document
    raise CleanupError("observations fixture must be an object or list")


def _observation_digest(observation):
    if not isinstance(observation, dict):
        return None
    digest = observation.get("manifest_digest") or observation.get("digest")
    if isinstance(digest, str) and digest.startswith("sha256:"):
        return digest
    manifest = observation.get("manifest")
    if isinstance(manifest, dict):
        digest = manifest.get("digest") or manifest.get("manifest_digest")
        if isinstance(digest, str) and digest.startswith("sha256:"):
            return digest
    return None


def _observation_revision(observation):
    if not isinstance(observation, dict):
        return None
    revision = observation.get("revision")
    if isinstance(revision, str) and revision:
        return revision
    config = observation.get("config")
    if isinstance(config, dict):
        labels = ((config.get("config") or {}).get("Labels") or {})
        revision = labels.get("org.opencontainers.image.revision")
        if isinstance(revision, str) and revision:
            return revision
    return None


def verify_registry_parity(observations, *, expected_digest, expected_revision, label):
    obs = _normalize_observations(observations)
    ok, reason = release_contract.channel_oci_parity(obs, expected_digest, expected_revision)
    if not ok:
        raise CleanupError(label + " does not have full digest parity across both registries: " + reason)
    # Also require both registries present explicitly.
    for registry in release_contract.CHANNEL_REGISTRIES:
        item = obs.get(registry)
        if not isinstance(item, dict):
            raise CleanupError(label + " missing registry observation: " + registry)
        digest = _observation_digest(item)
        revision = _observation_revision(item)
        if digest != expected_digest:
            raise CleanupError(label + " digest mismatch for " + registry)
        if revision != expected_revision:
            raise CleanupError(label + " revision mismatch for " + registry)
    return obs

def verify_stable_release_guard(*, live_index_fixture=None, pages_index_fixture=None,
                                releases_fixture=None, stable_observations_fixture=None,
                                manifest_fixture=None, opener=None):
    baseline = hub_desc.resolve_stable(ROOT / "docs/version-index.json")
    if live_index_fixture:
        live = hub_desc.stable_identity(_load_json_file(live_index_fixture), "live published version index")
    else:
        live = hub_desc.stable_identity(hub_desc.fetch_live_index(opener=opener), "live published version index")
    stable = hub_desc.choose_stable(baseline, live)
    pages = load_pages_index(pages_index_fixture=pages_index_fixture, opener=opener)
    channels = (pages.get("channels") or {})
    stable_channel = (channels.get("stable") or {})
    stable_image = (stable_channel.get("image") or {})
    marker_digest = stable_channel.get("digest") or stable_image.get("digest")
    marker_revision = stable_channel.get("commit") or stable_image.get("revision")
    marker_tag = stable_channel.get("tag") or (pages.get("stable") or {}).get("tag")
    marker_version = stable_channel.get("version") or (pages.get("stable") or {}).get("version")
    if marker_tag != stable["tag"] or marker_version != stable["version"]:
        raise CleanupError("live Pages stable marker does not match the verified stable release identity")
    if marker_digest != stable["digest"] or marker_revision != stable["commit"]:
        raise CleanupError("live Pages stable marker does not match the verified stable digest/revision")
    if stable["image_tag"] != "stable" or stable_image.get("tag") != "stable":
        raise CleanupError("both public indexes must advertise the Stable alias")

    releases_json = _load_json_file(releases_fixture) if releases_fixture else None
    observations = _load_json_file(stable_observations_fixture) if stable_observations_fixture else None
    manifest = _load_json_file(manifest_fixture) if manifest_fixture else None
    ok, reason, evidence = hub_desc.prove_stable_publication(
        stable, releases_json=releases_json, observations=observations, manifest=manifest)
    if not ok:
        raise CleanupError("stable release is not verified for cleanup: " + reason)
    return {
        "stable": stable,
        "pages": pages,
        "stable_guard_reason": reason,
        "stable_evidence": evidence,
    }


def verify_nightly_latest_move_guard(*, pages, nightly_observations_fixture=None,
                                     latest_observations_fixture=None,
                                     nightly_observations=None, latest_observations=None):
    channels = (pages.get("channels") or {})
    nightly = (channels.get("nightly") or {})
    nightly_image = (nightly.get("image") or {})
    expected_digest = nightly_image.get("digest")
    expected_revision = nightly_image.get("revision") or nightly.get("commit")
    if not isinstance(expected_digest, str) or not expected_digest.startswith("sha256:"):
        raise CleanupError("live Pages nightly marker is missing digest")
    if not isinstance(expected_revision, str) or not hub_desc.COMMIT_RE.fullmatch(expected_revision):
        raise CleanupError("live Pages nightly marker is missing revision")

    if nightly_observations is None:
        if not nightly_observations_fixture:
            nightly_observations = release_contract.channel_observe("nightly")
        else:
            nightly_observations = _load_json_file(nightly_observations_fixture)
    if latest_observations is None:
        if not latest_observations_fixture:
            latest_observations = release_contract.channel_observe("latest")
        else:
            latest_observations = _load_json_file(latest_observations_fixture)

    nightly_obs = verify_registry_parity(nightly_observations, expected_digest=expected_digest,
                                         expected_revision=expected_revision, label="nightly")
    latest_obs = verify_registry_parity(latest_observations, expected_digest=expected_digest,
                                        expected_revision=expected_revision, label="latest")

    # Ensure the two channel observations describe the same move.
    nightly_digests = {_observation_digest(v) for v in _normalize_observations(nightly_obs).values()}
    latest_digests = {_observation_digest(v) for v in _normalize_observations(latest_obs).values()}
    if nightly_digests != {expected_digest} or latest_digests != {expected_digest}:
        raise CleanupError("nightly/latest observations do not agree on the same digest")

    return {
        "nightly_digest": expected_digest,
        "nightly_revision": expected_revision,
        "nightly_observations": nightly_obs,
        "latest_observations": latest_obs,
    }

def ensure_preserved_bound(tags, *, stable_digest, nightly_digest):
    present = ensure_preserved_present(tags)
    expected = {
        "stable": stable_digest,
        "nightly": nightly_digest,
        "latest": nightly_digest,
    }
    for name, digest in expected.items():
        item = present[name]
        observed = item.get("digest")
        if not isinstance(observed, str) or not observed:
            raise CleanupError("preserved tag is missing digest metadata: " + name)
        if observed != digest:
            raise CleanupError("preserved tag is not bound to the verified digest: " + name)
    return present

def _load_tags_fixture(path):
    data = _load_json_file(path)
    if isinstance(data, dict) and "results" in data:
        data = data["results"]
    if not isinstance(data, list):
        raise CleanupError("tags fixture must be a list or a Hub-style object with results")
    # Normalize into our shape.
    tags = []
    for item in data:
        if isinstance(item, str):
            item = {"name": item}
        if not isinstance(item, dict):
            raise CleanupError("tag fixture entry must be an object or string")
        tags.append({
            "name": normalize_tag(item.get("name", "")),
            "digest": item.get("digest"),
            "tag_last_pushed": item.get("tag_last_pushed"),
            "last_updated": item.get("last_updated"),
        })
    # validate uniqueness/preserved presence etc via tags_by_name later
    tags_by_name(tags)
    return tags


def command_plan(arguments):
    validate_repository(arguments.repository)
    if arguments.tags_fixture:
        tags = _load_tags_fixture(arguments.tags_fixture)
    else:
        tags = enumerate_tags(repository=arguments.repository)
    plan = plan_cleanup(tags, arguments.allow_tag)
    plan["dry_run"] = not arguments.delete
    plan["delete_requested"] = bool(arguments.delete)
    plan["enumerated_count"] = len(tags)
    print(json.dumps(plan, sort_keys=True))
    emit_outputs({
        "repository": plan["repository"],
        "dry_run": str(plan["dry_run"]).lower(),
        "noop": str(plan["noop"]).lower(),
        "delete_count": len(plan["delete"]),
        "delete_tags": ",".join(plan["delete"]),
        "blocked_count": len(plan["blocked"]),
        "blocked_tags": ",".join(entry["tag"] for entry in plan["blocked"]),
    })
    if plan["blocked"]:
        raise blocked_digest_share_error(plan)
    return 0


def command_execute(arguments):
    validate_repository(arguments.repository)
    allowed = parse_allow_tags(arguments.allow_tag)
    if not arguments.delete:
        # Explicit dry-run path: still do full planning/guard evaluation? No, dry-run should not need credentials.
        # But we must enumerate and plan.
        return command_plan(arguments)
    if not allowed:
        raise CleanupError("--delete requires at least one explicit --allow-tag")
    if not arguments.i_understand_delete_tag_refs_only:
        raise CleanupError("--delete requires --i-understand-delete-tag-refs-only")

    # Guards before any delete.
    stable_guard = verify_stable_release_guard(
        live_index_fixture=arguments.live_index_fixture,
        pages_index_fixture=arguments.pages_index_fixture,
        releases_fixture=arguments.releases_fixture,
        stable_observations_fixture=arguments.stable_observations_fixture,
        manifest_fixture=arguments.manifest_fixture)
    move_guard = verify_nightly_latest_move_guard(
        pages=stable_guard["pages"],
        nightly_observations_fixture=arguments.nightly_observations_fixture,
        latest_observations_fixture=arguments.latest_observations_fixture)

    if arguments.tags_fixture:
        tags = _load_tags_fixture(arguments.tags_fixture)
    else:
        tags = enumerate_tags(repository=arguments.repository)
    plan = plan_cleanup(tags, allowed)
    if plan["blocked"]:
        summary = {
            "repository": REPOSITORY,
            "dry_run": False,
            "deleted": [],
            "blocked": plan["blocked"],
            "reason": BLOCKED_DIGEST_SHARE,
        }
        print(json.dumps(summary, sort_keys=True))
        emit_outputs({
            "noop": str(plan["noop"]).lower(),
            "delete_count": "0",
            "blocked_count": len(plan["blocked"]),
            "blocked_tags": ",".join(entry["tag"] for entry in plan["blocked"]),
        })
        raise blocked_digest_share_error(plan)
    ensure_preserved_bound(tags, stable_digest=stable_guard["stable"]["digest"],
                           nightly_digest=move_guard["nightly_digest"])
    if plan["noop"]:
        summary = {
            "repository": REPOSITORY,
            "dry_run": False,
            "deleted": [],
            "noop": True,
            "preserved_verified": True,
            "stable_version": stable_guard["stable"]["version"],
            "nightly_digest": move_guard["nightly_digest"],
        }
        print(json.dumps(summary, sort_keys=True))
        emit_outputs({"noop": "true", "delete_count": "0"})
        return 0

    # Action-time delete path.
    token = hub_login(timeout=arguments.timeout)
    deleted = []
    failures = []
    for tag in plan["delete"]:
        try:
            deleted.append(delete_tag_reference(tag, repository=arguments.repository,
                                                token=token, timeout=arguments.timeout))
        except CleanupError as error:
            failures.append({"tag": tag, "error": str(error)})
            break

    # Post-check: preserved tags must still be present/bound.
    if arguments.tags_after_fixture:
        tags_after = _load_tags_fixture(arguments.tags_after_fixture)
    else:
        tags_after = enumerate_tags(repository=arguments.repository, timeout=arguments.timeout)
    post_problem = None
    try:
        ensure_preserved_bound(tags_after, stable_digest=stable_guard["stable"]["digest"],
                               nightly_digest=move_guard["nightly_digest"])
    except CleanupError as error:
        post_problem = str(error)

    summary = {
        "repository": REPOSITORY,
        "dry_run": False,
        "deleted": [item["tag"] for item in deleted],
        "failed": failures,
        "noop": False,
        "post_preserved_ok": post_problem is None,
        "stable_version": stable_guard["stable"]["version"],
        "nightly_digest": move_guard["nightly_digest"],
    }
    print(json.dumps(summary, sort_keys=True))
    emit_outputs({
        "noop": "false",
        "delete_count": len(deleted),
        "deleted_tags": ",".join(item["tag"] for item in deleted),
        "post_preserved_ok": str(post_problem is None).lower(),
    })
    if failures or post_problem:
        if post_problem:
            raise CleanupError("post-delete preserved-tag guard failed: " + post_problem)
        raise CleanupError("tag deletion failed after partial progress: " + failures[0]["error"])
    return 0

def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    plan = sub.add_parser("plan", help="Enumerate tags and print a dry-run deletion plan")
    plan.add_argument("--repository", default=REPOSITORY)
    plan.add_argument("--tags-fixture", help="Offline fixture: JSON tag list/object")
    plan.add_argument("--allow-tag", action="append", default=[], help="Exact tag allowed for deletion")
    plan.add_argument("--delete", action="store_true", help="Report delete mode (plan only; no deletions)")
    plan.set_defaults(handler=command_plan)

    execute = sub.add_parser("execute", help="Dry-run by default; delete only with explicit opt-in and guards")
    execute.add_argument("--repository", default=REPOSITORY)
    execute.add_argument("--tags-fixture", help="Offline fixture: JSON tag list/object")
    execute.add_argument("--tags-after-fixture", help="Offline fixture: tags after delete")
    execute.add_argument("--allow-tag", action="append", default=[], help="Exact tag allowed for deletion")
    execute.add_argument("--delete", action="store_true", help="Actually delete allowed tag refs (action-time only)")
    execute.add_argument("--i-understand-delete-tag-refs-only", action="store_true",
                        help="Required with --delete; confirms tag-ref-only deletion")
    execute.add_argument("--live-index-fixture", help="Offline fixture: published version index")
    execute.add_argument("--pages-index-fixture", help="Offline fixture: live Pages version index")
    execute.add_argument("--releases-fixture", help="Offline fixture: GitHub releases pages")
    execute.add_argument("--stable-observations-fixture", help="Offline fixture: stable channel observations")
    execute.add_argument("--nightly-observations-fixture", help="Offline fixture: nightly channel observations")
    execute.add_argument("--latest-observations-fixture", help="Offline fixture: latest channel observations")
    execute.add_argument("--manifest-fixture", help="Offline fixture: release manifest")
    execute.add_argument("--timeout", type=int, default=30)
    execute.set_defaults(handler=command_execute)

    return parser


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        if args.command == "execute" and args.delete and any(
            value for key, value in vars(args).items() if key.endswith("_fixture")
        ):
            raise CleanupError("deletion requires live evidence; fixture arguments cannot be used")
        return args.handler(args)
    except (CleanupError, hub_desc.DescriptionError) as error:
        print(str(error), file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
