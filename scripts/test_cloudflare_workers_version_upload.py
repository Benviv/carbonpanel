# SPDX-License-Identifier: MPL-2.0
import base64
from contextlib import redirect_stdout
from email import policy
from email.parser import BytesParser
import hashlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch
import zipfile

from scripts import cloudflare_workers_promotion as promotion
from scripts import cloudflare_workers_upload_proof as proof
from scripts import cloudflare_workers_version_upload as upload
from scripts import public_demo_artifact as artifact
from scripts import test_public_demo_artifact as fixtures


ACCOUNT = "0" * 32
VERSION = "aedcbeaa-2576-41fe-aac3-a2d14481ded9"


def annotations(source_commit):
    return {"workers/message": promotion.version_message(source_commit, "sha256:" + "1" * 64,
                                                         "sha256:" + "2" * 64)}


def envelope(result, status=200):
    return {"status": status, "body": json.dumps({"success": True, "result": result})}


def decode_parts(body, headers):
    parsed = BytesParser(policy=policy.default).parsebytes(
        b"Content-Type: " + headers["Content-Type"].encode() + b"\r\n\r\n" + body)
    return {part.get_param("name", header="Content-Disposition"): part for part in parsed.iter_parts()}


class VersionUploadTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temporary = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temporary.cleanup)
        cls.repository = Path(temporary.name)
        gate = cls.repository / upload.GATE
        gate.mkdir(parents=True)

        def git(*args):
            return subprocess.run(["git", "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid",
                                   "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", *args],
                                  cwd=cls.repository, capture_output=True, check=True).stdout.decode().strip()

        git("init")
        paths = ["/", "/library/:id", "/servers/:id", "/worlds/:server/:world"]
        (gate / "matrix.json").write_text(json.dumps({"routes": [{"path": path} for path in paths]}),
                                          encoding="utf-8")
        git("add", ".")
        git("commit", "-m", "candidate routes")
        cls.source_commit = git("rev-parse", "HEAD")
        # The qualified candidate may predate the host adapter. The reviewed
        # host revision and ambient checkout deliberately have other routes.
        (gate / "matrix.json").unlink()
        source = Path(__file__).resolve().parent / "demo-gate"
        for name in ("workers-static-host.mjs", "allowlist.mjs"):
            (gate / name).write_bytes((source / name).read_bytes())
        git("add", "-A")
        git("commit", "-m", "trusted host")
        cls.host_commit = git("rev-parse", "HEAD")
        (gate / "matrix.json").write_text('{"routes": [{"path": null}]}', encoding="utf-8")
        git("add", ".")
        git("commit", "-m", "invalid routes")
        cls.invalid_routes_commit = git("rev-parse", "HEAD")
        (gate / "workers-static-host.mjs").write_text("throw Error('dirty checkout')", encoding="utf-8")
        cls.annotations = annotations(cls.source_commit)

    def provider(self, transport):
        return upload.VersionUploadProvider(ACCOUNT, "demo", transport,
                                            repository=self.repository, host_commit=self.host_commit)

    def test_qualified_archive_to_new_version_and_authenticated_readback(self):
        fixture = fixtures.PublicDemoArtifactTest()
        fixture.setUp()
        self.addCleanup(fixture.tearDown)
        fixtures.write_demo_build(fixture.site, source=self.source_commit)
        fixture.receipt.write_text(json.dumps(fixtures.version_index(commit=self.source_commit)), encoding="utf-8")
        with redirect_stdout(io.StringIO()), patch.object(fixtures, "COMMIT", self.source_commit):
            fixture.write_promotion_archive()
            fixture.write_last_good()
            args = fixture.verify_args()
            qualification = artifact.verify_promotion(args)
        with zipfile.ZipFile(args.archive) as bundle:
            expected = {"/" + name: bundle.read(name) for name in bundle.namelist()
                        if name != artifact.MANIFEST_NAME}
        snapshots = {}
        observed = {}
        script = f"{promotion.API}/accounts/{ACCOUNT}/workers/scripts/demo"
        uploads = f"{promotion.API}/accounts/{ACCOUNT}/workers/assets/upload?base64=true"

        def transport(method, url, body, headers):
            if (method, url) == ("POST", script + "/assets-upload-session"):
                manifest = json.loads(body)["manifest"]
                self.assertEqual(set(manifest), set(expected))
                for path, data in expected.items():
                    key = hashlib.sha256(base64.b64encode(data) + Path(path).suffix[1:].encode()).hexdigest()[:32]
                    self.assertEqual(manifest[path], {"size": len(data), "hash": key})
                    snapshots[key] = data
                keys = list(snapshots)
                return envelope({"buckets": [keys[:1], keys[1:]], "jwt": "session"})
            if (method, url) == ("POST", uploads):
                self.assertEqual(headers["Authorization"], "Bearer session")
                for key, part in decode_parts(body, headers).items():
                    if snapshots[key] == expected["/index.html"]:
                        self.assertEqual(part.get_content_type(), "text/html")
                    if snapshots[key] == expected["/demo.json"]:
                        self.assertEqual(part.get_content_type(), "application/json")
                    observed[key] = base64.b64decode(part.get_payload(decode=True), validate=True)
                if observed == snapshots:
                    return envelope({"jwt": "completion"}, 201)
                return envelope({}, 202)
            if (method, url) == ("POST", script + "/versions"):
                parts = decode_parts(body, headers)
                self.assertEqual(set(parts), {"metadata", "index.js", "allowlist.mjs", "generated.js"})
                metadata.update(json.loads(parts["metadata"].get_payload(decode=True)))
                message = metadata["annotations"]["workers/message"]
                identity = json.loads(message.removeprefix(promotion.VERSION_METADATA_PREFIX))
                self.assertEqual(identity["source_commit"], self.source_commit)
                self.assertEqual(identity["host_source_commit"], self.host_commit)
                self.assertEqual(metadata["assets"], {"jwt": "completion", "config": {
                    "run_worker_first": True, "html_handling": "none", "not_found_handling": "none"}})
                self.assertEqual(metadata["bindings"], [{"type": "assets", "name": "ASSETS"}])
                self.assertNotIn("Authorization", headers)
                return envelope({"id": VERSION}, 201)
            self.assertEqual((method, url), ("GET", script + "/versions/" + VERSION))
            return envelope({"id": VERSION, "annotations": metadata["annotations"]})

        metadata = {}
        provider = self.provider(transport)
        version = proof.upload_qualified_version(qualification, args.source_commit, args.archive, args.receipt,
                                                 fixture.root / "artifact" / artifact.MANIFEST_NAME, provider)
        self.assertEqual(version, VERSION)
        self.assertEqual(observed, snapshots)

    def test_asset_reuse_skips_bucket_upload(self):
        transport = Mock(side_effect=[envelope({"buckets": [], "jwt": "reuse"}),
                                      envelope({"id": VERSION})])
        provider = self.provider(transport)
        self.assertEqual(provider.upload_static_version({"index.html": b"index"}, self.annotations)["id"], VERSION)
        self.assertEqual(transport.call_count, 2)
        method, url, body, headers = transport.call_args.args
        self.assertEqual((method, url.rsplit("/", 1)[-1]), ("POST", "versions"))
        metadata = json.loads(decode_parts(body, headers)["metadata"].get_payload(decode=True))
        self.assertEqual(metadata["assets"]["jwt"], "reuse")

    def test_non_final_bucket_accepts_202_and_rejects_202_elsewhere(self):
        files = {"index.html": b"index", "demo.json": b"{}"}
        manifest, _ = upload.asset_manifest(files)
        first = manifest["/demo.json"]["hash"]
        second = manifest["/index.html"]["hash"]
        for case, responses, message in [
            ("session-202", [envelope({"buckets": [[first], [second]], "jwt": "session"}, 202)], "HTTP 202"),
            ("premature-jwt-202", [envelope({"buckets": [[first], [second]], "jwt": "session"}),
                                   envelope({"jwt": "early"}, 202)], "premature asset completion token"),
            ("final-bucket-202", [envelope({"buckets": [[first], [second]], "jwt": "session"}),
                                  envelope({}, 202), envelope({"jwt": "completion"}, 202)], "HTTP 202"),
            ("version-202", [envelope({"buckets": [[first], [second]], "jwt": "session"}),
                             envelope({}, 202), envelope({"jwt": "completion"}, 201),
                             envelope({"id": VERSION}, 202)], "HTTP 202"),
        ]:
            with self.subTest(case=case):
                provider = self.provider(Mock(side_effect=responses))
                with self.assertRaisesRegex(promotion.PromotionError, message):
                    provider.upload_static_version(files, self.annotations)

    def test_invalid_bucket_or_missing_completion_cannot_create_version(self):
        files = {"index.html": b"index"}
        key = upload.asset_manifest(files)[0]["/index.html"]["hash"]
        for buckets, extra in [([["unknown"]], []), ([[key], [key]], []), ([[key]], [envelope({})])]:
            with self.subTest(buckets=buckets):
                transport = Mock(side_effect=[envelope({"buckets": buckets, "jwt": "session"}), *extra])
                provider = self.provider(transport)
                with self.assertRaises(promotion.PromotionError):
                    provider.upload_static_version(files, self.annotations)
                self.assertFalse(any(c.args[1].endswith("/versions") for c in transport.call_args_list))

    def test_readback_requires_matching_response_id(self):
        provider = self.provider(Mock(return_value=envelope({
            "id": "different", "annotations": self.annotations})))
        with self.assertRaisesRegex(promotion.PromotionError, "read-back version ID"):
            provider.version_identity(VERSION)

    def test_readback_requires_reviewed_host_revision(self):
        for host_pin in (None, self.source_commit):
            with self.subTest(host_pin=host_pin):
                message = json.loads(self.annotations["workers/message"].removeprefix(promotion.VERSION_METADATA_PREFIX))
                if host_pin is not None:
                    message["host_source_commit"] = host_pin
                recorded = {"workers/message": promotion.VERSION_METADATA_PREFIX + json.dumps(message)}
                provider = self.provider(Mock(return_value=envelope({"id": VERSION, "annotations": recorded})))
                with self.assertRaisesRegex(promotion.PromotionError, "host revision"):
                    provider.version_identity(VERSION)

    def test_invalid_or_missing_pinned_inputs_refuse_before_registration(self):
        for candidate, host in [(self.host_commit, self.host_commit), (self.source_commit, self.source_commit),
                                (self.invalid_routes_commit, self.host_commit),
                                ("f" * 40, self.host_commit), (self.source_commit, "HEAD")]:
            with self.subTest(candidate=candidate, host=host):
                transport = Mock()
                with self.assertRaises(promotion.PromotionError):
                    provider = upload.VersionUploadProvider(ACCOUNT, "demo", transport, repository=self.repository,
                                                            host_commit=host)
                    provider.upload_static_version({"index.html": b"index"}, annotations(candidate))
                transport.assert_not_called()

    def test_invalid_asset_url_fails_before_registration(self):
        for path in ("a/../index.html", "a%2fb", "a?x", "//other.com/p"):
            with self.subTest(path=path):
                transport = Mock()
                provider = self.provider(transport)
                with self.assertRaises(artifact.ArtifactError):
                    provider.upload_static_version({"index.html": b"index", path: b"alias"}, self.annotations)
                transport.assert_not_called()

    def test_generated_worker_routes_and_csp_without_network(self):
        files = {"index.html": b"<script>boot()</script>", "version.json": b"{}", "plain": b"plain",
                 "library/present.pdf": b"fixture",
                 "données/example image.webp": b"picture"}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "package.json").write_text('{"type":"module"}', encoding="utf8")
            for name, _, _, data in upload.host_modules(files, self.repository, self.source_commit, self.host_commit):
                (root / name).write_bytes(data)
            subprocess.run(["node", "--input-type=module", "-e", """
                import assert from 'node:assert/strict';
                import { createHash } from 'node:crypto';
                import worker from './index.js';
                const hits = [];
                const env = {ASSETS: {async fetch(req) {
                  const path = new URL(req.url).pathname;
                  assert.equal(req.headers.has('cookie'), false);
                  hits.push(path);
                  return new Response(path, {headers: {'Set-Cookie': 'forbidden'}});
                }}};
                for (const [path, method, status, asset] of [
                  ['/', 'GET', 200, '/index.html'], ['/servers/abc', 'GET', 200, '/index.html'],
                  ['/library/missing.pdf', 'GET', 404], ['/library/missing.pdf', 'HEAD', 404],
                  ['/library/present.pdf', 'GET', 200, '/library/present.pdf'],
                  ['/worlds/demo/w1.YWJj', 'GET', 200, '/index.html'],
                  ['/worlds/demo/not.a.world.key', 'GET', 404],
                  ['/version.json', 'HEAD', 200, '/version.json'], ['/plain', 'GET', 200, '/plain'],
                  ['/donn%C3%A9es/example%20image.webp', 'GET', 200, '/donn%C3%A9es/example%20image.webp'],
                  ['/ws', 'GET', 404], ['/unknown', 'GET', 404], ['/absent.js', 'GET', 404],
                  ['/servers/abc', 'POST', 405],
                ]) {
                  const before = hits.length;
                  const req = new Request('https://demo.example' + path, {method, headers: {cookie:'x=y'}});
                  const response = await worker.fetch(req, env);
                  assert.equal(response.status, status, path);
                  assert.deepEqual(hits.slice(before), asset ? [asset] : []);
                  assert.equal(response.headers.has('set-cookie'), false);
                  assert.equal(response.headers.get('cache-control'), 'no-store, no-transform');
                  if (method === 'HEAD') assert.equal(await response.text(), '');
                  const hash = createHash('sha256').update('boot()').digest('base64');
                  assert.ok(response.headers.get('content-security-policy').includes(hash));
                }
            """], cwd=root, check=True, capture_output=True, text=True)
