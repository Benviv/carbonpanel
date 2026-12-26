// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { request as httpRequest } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { resolveStaticPath, startStaticOrigin } from './static-origin.mjs';

const WORLD_KEY =
  '/worlds/demo-server-vanilla/w1.WzIsImRlbW8tc2VydmVyLXZhbmlsbGEiLCJ3b3JsZCIsIiIsIiJd';

function fixture() {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-origin-'));
  writeFileSync(join(root, 'index.html'), '<!doctype html><html><body>shell</body></html>');
  writeFileSync(join(root, 'app.js'), 'console.log("app")');
  mkdirSync(join(root, 'data'));
  writeFileSync(join(root, 'data', 'fleet.json'), '{"servers":[]}');
  return root;
}

/** Send a raw request target; fetch normalises literal dot segments client-side. */
function rawGet(origin, path) {
  const { hostname, port } = new URL(origin);
  return new Promise((resolveGet, reject) => {
    const request = httpRequest({ hostname, port, path, method: 'GET' }, (response) => {
      let body = '';
      response.setEncoding('utf8');
      response.on('data', (chunk) => {
        body += chunk;
      });
      response.on('end', () => {
        resolveGet({
          status: response.statusCode,
          contentType: response.headers['content-type'] ?? '',
          body,
        });
      });
    });
    request.on('error', reject);
    request.end();
  });
}

test('static origin serves the shell, declared assets and SPA deep links', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    assert.match(origin.origin, /^http:\/\/127\.0\.0\.1:\d+$/);
    const shell = await fetch(`${origin.origin}/servers/seed/deep`);
    assert.equal(shell.status, 200);
    assert.match(shell.headers.get('content-type'), /text\/html/);
    assert.match(await shell.text(), /shell/);

    const app = await fetch(`${origin.origin}/app.js`);
    assert.equal(app.status, 200);
    assert.match(app.headers.get('content-type'), /javascript/);
    const json = await fetch(`${origin.origin}/data/fleet.json`);
    assert.equal(json.status, 200);
    assert.match(json.headers.get('content-type'), /application\/json/);

    const head = await fetch(`${origin.origin}/app.js`, { method: 'HEAD' });
    assert.equal(head.status, 200);
    assert.equal(await head.text(), '');
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('the opaque world deep link receives the SPA shell while dot assets stay 404', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    const world = await fetch(`${origin.origin}${WORLD_KEY}`);
    assert.equal(world.status, 200);
    assert.match(world.headers.get('content-type'), /text\/html/);
    assert.match(await world.text(), /shell/);

    for (const path of [
      '/assets/x.js',
      '/x.php',
      '/nested/missing.json',
      '/worlds/demo-server-vanilla/w2.unknown-key',
    ]) {
      const response = await fetch(`${origin.origin}${path}`);
      assert.equal(response.status, 404, path);
      assert.match(response.headers.get('content-type'), /application\/json/, path);
      assert.doesNotMatch(await response.text(), /<html/, path);
    }
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('a dotted parent directory does not turn an extensionless final segment into an asset', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    const shell = await fetch(`${origin.origin}/foo.bar/baz`);
    assert.equal(shell.status, 200);
    assert.match(shell.headers.get('content-type'), /text\/html/);
    assert.match(await shell.text(), /shell/);

    const asset = await fetch(`${origin.origin}/foo.bar/baz.js`);
    assert.equal(asset.status, 404);
    assert.match(asset.headers.get('content-type'), /application\/json/);
    assert.doesNotMatch(await asset.text(), /<html/);
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('raw traversal and encoded or NUL paths are refused instead of serving the shell', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    for (const path of [
      '/../outside',
      '/%2e%2e/outside',
      '/..%2f..%2fetc%2fpasswd',
      '/%252e%252e/outside',
    ]) {
      const response = await rawGet(origin.origin, path);
      assert.equal(response.status, 404, path);
      assert.match(response.contentType, /application\/json/, path);
      assert.doesNotMatch(response.body, /<html/, path);
    }
    const nul = await fetch(`${origin.origin}/%00/app.js`);
    assert.equal(nul.status, 400);
    assert.match(nul.headers.get('content-type'), /application\/json/);
    assert.doesNotMatch(await nul.text(), /<html/);
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('reserved prefixes, missing assets and mutations never receive SPA HTML', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    for (const path of [
      '/api',
      '/api/v1/servers',
      '/ws',
      '/carbonpanel.v1.ServerService/ListServers',
      '/missing-asset.js',
      '/nested/missing.json',
      '/%5Capi/v1',
      '/%5capi',
      '/%5C%5Capi/v1',
      '/%5Cws',
      '/%5Ccarbonpanel.v1.ServerService/ListServers',
      '//api/health',
      '/API/health',
      '/%2561pi/health',
      '/rpc/v1',
      '/readyz',
      '/openapi.json',
    ]) {
      const response = await fetch(`${origin.origin}${path}`);
      assert.equal(response.status, 404, path);
      assert.match(response.headers.get('content-type'), /application\/json/, path);
      assert.doesNotMatch(await response.text(), /<html/, path);
    }
    const post = await fetch(`${origin.origin}/`, { method: 'POST' });
    assert.equal(post.status, 405);
    const put = await fetch(`${origin.origin}/app.js`, { method: 'PUT' });
    assert.equal(put.status, 405);
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('path resolution refuses traversal, encoded traversal and NUL bytes', () => {
  const root = fixture();
  try {
    assert.equal(resolveStaticPath(root, '/app.js').error, undefined);
    assert.equal(resolveStaticPath(root, '/../outside').error, 'forbidden');
    assert.equal(resolveStaticPath(root, '/%2e%2e/outside').error, 'forbidden');
    assert.equal(resolveStaticPath(root, '/%00/app.js').error, 'bad_request');
    assert.equal(resolveStaticPath(root, '/%zz').error, 'bad_request');
    const traversal = resolveStaticPath(root, '/..%2f..%2fetc%2fpasswd');
    assert.equal(traversal.error, 'forbidden');
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('the host contract sends restrictive security headers and no CORS', async () => {
  const root = fixture();
  const origin = await startStaticOrigin({ root });
  try {
    const response = await fetch(`${origin.origin}/`);
    await response.text();
    assert.match(response.headers.get('content-security-policy'), /connect-src 'self'/);
    assert.match(response.headers.get('content-security-policy'), /object-src 'none'/);
    assert.equal(response.headers.get('x-content-type-options'), 'nosniff');
    assert.equal(response.headers.get('referrer-policy'), 'no-referrer');
    assert.equal(response.headers.get('access-control-allow-origin'), null);
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});

test('inline boot scripts are allowed by hash without unsafe-inline', async () => {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-origin-inline-'));
  writeFileSync(
    join(root, 'index.html'),
    '<!doctype html><html><body><script>window.__boot = 1;</script></body></html>',
  );
  const origin = await startStaticOrigin({ root });
  try {
    const response = await fetch(`${origin.origin}/`);
    await response.text();
    const policy = response.headers.get('content-security-policy');
    assert.match(policy, /script-src 'self' 'sha256-[A-Za-z0-9+/=]+'/);
    assert.doesNotMatch(policy, /script-src [^;]*unsafe-inline/);
  } finally {
    await origin.close();
    rmSync(root, { recursive: true, force: true });
  }
});
