# SPDX-License-Identifier: MPL-2.0
"""Workers version upload for upload_qualified_version, with injected HTTP only."""

import base64
import hashlib
import json
import mimetypes
from pathlib import Path, PurePosixPath
import re
import subprocess
from uuid import UUID, uuid4

from scripts import cloudflare_workers_promotion as promotion
from scripts import public_demo_artifact as artifact


GATE = "scripts/demo-gate"
MIME = mimetypes.MimeTypes()
for extension, mime in {".js": "text/javascript", ".mjs": "text/javascript", ".wasm": "application/wasm",
                        ".webmanifest": "application/manifest+json", ".woff2": "font/woff2",
                        ".woff": "font/woff", ".ttf": "font/ttf", ".otf": "font/otf",
                        ".map": "application/json", ".webp": "image/webp", ".avif": "image/avif"}.items():
    MIME.add_type(mime, extension)


def multipart(parts):
    """Encode multipart parts with fixed field names or hexadecimal content hashes."""
    boundary = uuid4().hex
    chunks = []
    for name, filename, mime, data in parts:
        disposition = f'Content-Disposition: form-data; name="{name}"'
        if filename:
            disposition += f'; filename="{filename}"'
        chunks.extend([f"--{boundary}\r\n{disposition}\r\nContent-Type: {mime}\r\n\r\n".encode(),
                       data, b"\r\n"])
    chunks.append(f"--{boundary}--\r\n".encode())
    return f"multipart/form-data; boundary={boundary}", b"".join(chunks)


def asset_manifest(files):
    promotion.require("index.html" in files, "demo upload needs index.html")
    manifest = {}
    objects = {}
    for path, data in sorted(files.items()):
        promotion.require(artifact.validate_relative_path(path) == path and not re.search(r"[?#%:\x00-\x1f\x7f]", path),
                          "demo asset path is not a canonical URL path")
        promotion.require(isinstance(data, bytes), "demo asset content must be immutable bytes")
        extension = PurePosixPath(path).suffix[1:]
        encoded = base64.b64encode(data)
        # The direct-upload reference client hashes the base64 content plus extension.
        key = hashlib.sha256(encoded + extension.encode()).hexdigest()[:32]
        mime = MIME.types_map[1].get("." + extension.lower(), "application/octet-stream")
        part = (key, key, mime, encoded)
        promotion.require(key not in objects or objects[key] == part, "asset hash collision")
        objects[key] = part
        manifest["/" + path] = {"hash": key, "size": len(data)}
    return manifest, objects


def pinned_blob(repository, revision, filename):
    promotion.require(isinstance(revision, str) and promotion.SHA.fullmatch(revision),
                      "host and route inputs require full commit SHAs")
    git = ["git", "--no-replace-objects", "--no-lazy-fetch", "-C", str(repository), "cat-file"]
    try:
        kind = subprocess.run([*git, "-t", revision], capture_output=True, check=True).stdout.strip()
        promotion.require(kind == b"commit", "host and route pins must name commits")
        return subprocess.run([*git, "blob", f"{revision}:{GATE}/{filename}"],
                              capture_output=True, check=True).stdout
    except (OSError, subprocess.CalledProcessError) as error:
        raise promotion.PromotionError(f"could not read pinned {filename} at {revision}") from error


def host_modules(files, repository, source_commit, host_commit):
    """Assemble candidate routes and reviewed Worker modules from immutable Git objects."""
    def script_hash(body):
        return base64.b64encode(hashlib.sha256(body).digest()).decode("ascii")

    # HTML parsing normalizes source line endings before evaluating an inline script.
    index = files["index.html"].replace(b"\r\n", b"\n").replace(b"\r", b"\n")
    inline = {script_hash(body) for attrs, body in
              re.findall(rb"<script\b([^>]*)>(.*?)</script\s*>", index, re.I | re.S)
              if not re.search(rb"(?:^|\s)src(?:\s|=|$)", attrs, re.I) and body.strip()}
    frame = set()
    for path, data in files.items():
        if not path.endswith(".js") or b"createApiReference" not in data:
            continue
        for body in re.findall(rb"<script>(.*?)<\\?/script>", data, re.S):
            if b"createApiReference" in body:
                for dark in (b"true", b"false"):
                    frame.add(script_hash(body.replace(b"${e}", dark)))
    matrix = json.loads(pinned_blob(repository, source_commit, "matrix.json"))
    routes = matrix.get("routes") if isinstance(matrix, dict) else None
    promotion.require(isinstance(routes, list) and all(
        isinstance(route, dict) and isinstance(route.get("path"), str) and route["path"].startswith("/")
        for route in routes), "pinned matrix must declare UI route paths")
    patterns = [route["path"] for route in routes]
    promotion.require("/" in patterns, "pinned matrix lacks the root UI route")
    constants = {"INLINE_SCRIPT_HASHES": sorted(inline), "FRAME_SCRIPT_HASHES": sorted(frame),
                 "ROUTE_PATTERNS": patterns,
                 "ASSET_PATHS": ["/" + path for path in sorted(files)]}
    generated = "".join(f"export const {name} = {json.dumps(value)};\n"
                        for name, value in constants.items()).encode()
    return [("index.js", "index.js", "application/javascript+module",
             pinned_blob(repository, host_commit, "workers-static-host.mjs")),
            ("allowlist.mjs", "allowlist.mjs", "application/javascript+module",
             pinned_blob(repository, host_commit, "allowlist.mjs")),
            ("generated.js", "generated.js", "application/javascript+module", generated)]


class VersionUploadProvider:
    """The caller supplies an authenticated transport(method, URL, bytes, headers).

    The transport supplies account authorization when the headers omit it. Asset
    buckets use the session bearer instead. There is no default network client.
    """

    def __init__(self, account_id, script_name, transport, *, repository, host_commit):
        promotion.require(isinstance(account_id, str) and promotion.ACCOUNT.fullmatch(account_id),
                          "invalid Workers account ID")
        promotion.require(isinstance(script_name, str) and re.fullmatch("[a-z0-9][a-z0-9-]{0,62}", script_name),
                          "invalid Workers script name")
        promotion.require(isinstance(host_commit, str) and promotion.SHA.fullmatch(host_commit),
                          "trusted host pin must be a full commit SHA")
        self.root = f"{promotion.API}/accounts/{account_id}/workers"
        self.script = f"{self.root}/scripts/{script_name}"
        self.transport = transport
        self.repository = Path(repository)
        self.host_commit = host_commit

    def _request(self, method, url, body=None, headers=None, allowed_statuses=(200, 201)):
        response = self.transport(method, url, body, headers or {})
        status = response.get("status")
        promotion.require(status in allowed_statuses, f"Workers {method} request failed (HTTP {status})")
        try:
            payload = json.loads(response.get("body"))
        except (TypeError, ValueError) as error:
            raise promotion.PromotionError("Workers response did not contain JSON") from error
        promotion.require(isinstance(payload, dict) and payload.get("success") is True,
                          "Workers response did not confirm success")
        return status, payload.get("result")

    def upload_static_version(self, files, annotations):
        metadata = promotion._version_metadata(annotations, "upload")
        promotion.require(metadata["metadata"] == "message" and set(annotations) == {"workers/message"},
                          "qualified version metadata is required")
        message = json.loads(annotations["workers/message"][len(promotion.VERSION_METADATA_PREFIX):])
        message["host_source_commit"] = self.host_commit
        annotations = {"workers/message": promotion.VERSION_METADATA_PREFIX + artifact.canonical_json(message)}
        manifest, objects = asset_manifest(files)
        modules = host_modules(files, self.repository, metadata["source_commit"], self.host_commit)
        _, session = self._request("POST", self.script + "/assets-upload-session",
                                   json.dumps({"manifest": manifest}).encode(),
                                   {"Content-Type": "application/json"})
        promotion.require(isinstance(session, dict) and isinstance(session.get("jwt"), str)
                          and session["jwt"].strip() and isinstance(session.get("buckets"), list),
                          "Workers returned an invalid asset session")
        buckets = session["buckets"]
        requested = set()
        for bucket in buckets:
            promotion.require(isinstance(bucket, list) and bucket, "invalid asset bucket")
            for key in bucket:
                promotion.require(isinstance(key, str) and key in objects and key not in requested,
                                  "bucket refers to an unknown or repeated asset hash")
                requested.add(key)
        completion = session["jwt"] if not buckets else None
        for index, bucket in enumerate(buckets):
            mime, body = multipart(objects[key] for key in bucket)
            # Cloudflare returns HTTP 202 for intermediate asset buckets and 201 with the completion JWT on the last bucket.
            allowed = (201,) if index == len(buckets) - 1 else (200, 202)
            status, result = self._request("POST", self.root + "/assets/upload?base64=true", body,
                                           {"Content-Type": mime, "Authorization": "Bearer " + session["jwt"]},
                                           allowed_statuses=allowed)
            jwt = result.get("jwt") if isinstance(result, dict) else None
            if index == len(buckets) - 1:
                promotion.require(status == 201 and isinstance(jwt, str) and jwt.strip(),
                                  "asset upload did not return a completion token")
                completion = jwt
            else:
                promotion.require(not jwt, "premature asset completion token")
        version = {"main_module": "index.js", "compatibility_date": "2026-11-01",
                   "annotations": annotations, "bindings": [{"name": "ASSETS", "type": "assets"}],
                   "assets": {"jwt": completion, "config": {"run_worker_first": True,
                             "html_handling": "none", "not_found_handling": "none"}}}
        mime, body = multipart([("metadata", None, "application/json", json.dumps(version).encode()), *modules])
        _, result = self._request("POST", self.script + "/versions", body, {"Content-Type": mime})
        return result

    def version_identity(self, version_id):
        # The qualified upload seam also validates the canonical returned UUID.
        promotion.require(str(UUID(version_id)) == version_id, "invalid Workers version UUID")
        _, result = self._request("GET", self.script + "/versions/" + version_id)
        promotion.require(isinstance(result, dict) and result.get("id") == version_id,
                          "read-back version ID differs from the upload")
        annotations = result.get("annotations")
        metadata = promotion._version_metadata(annotations, "read-back")
        promotion.require(metadata["metadata"] == "message", "read-back lacks the pinned host identity")
        message = json.loads(annotations["workers/message"][len(promotion.VERSION_METADATA_PREFIX):])
        promotion.require(message.get("host_source_commit") == self.host_commit,
                          "read-back host revision differs from the trusted pin")
        return {"version_id": version_id, **metadata}
