// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// A disposable static origin used to exercise a demo artifact exactly as a
// controlled public host would serve it: loopback only, GET/HEAD only, no
// credentials, reserved backend prefixes refused with JSON, SPA fallback for
// extensionless UI routes and the opaque dot-bearing world key, and no CORS. It
// is a test fixture for the host contract, not a product server and not a mock
// of the application's data model.

import { createHash } from 'node:crypto';
import { createReadStream, existsSync, readFileSync, statSync } from 'node:fs';
import { createServer } from 'node:http';
import { extname, join, resolve, sep } from 'node:path';
import { isReservedPath, isSpaFallbackPath, normalizeRequestPath } from './allowlist.mjs';

export { isSpaFallbackPath } from './allowlist.mjs';

const MIME = new Map([
  ['.html', 'text/html; charset=utf-8'],
  ['.js', 'text/javascript; charset=utf-8'],
  ['.mjs', 'text/javascript; charset=utf-8'],
  ['.css', 'text/css; charset=utf-8'],
  ['.map', 'application/json; charset=utf-8'],
  ['.json', 'application/json; charset=utf-8'],
  ['.webmanifest', 'application/manifest+json; charset=utf-8'],
  ['.txt', 'text/plain; charset=utf-8'],
  ['.xml', 'application/xml; charset=utf-8'],
  ['.svg', 'image/svg+xml'],
  ['.png', 'image/png'],
  ['.jpg', 'image/jpeg'],
  ['.jpeg', 'image/jpeg'],
  ['.gif', 'image/gif'],
  ['.webp', 'image/webp'],
  ['.avif', 'image/avif'],
  ['.ico', 'image/x-icon'],
  ['.woff', 'font/woff'],
  ['.woff2', 'font/woff2'],
  ['.ttf', 'font/ttf'],
  ['.otf', 'font/otf'],
  ['.eot', 'application/vnd.ms-fontobject'],
  ['.wasm', 'application/wasm'],
  ['.prbm', 'application/octet-stream'],
  ['.bin', 'application/octet-stream'],
  ['.zip', 'application/zip'],
  ['.gz', 'application/gzip'],
  ['.br', 'application/octet-stream'],
]);

export const CONTENT_SECURITY_POLICY = [
  "default-src 'self'",
  "script-src 'self'",
  "style-src 'self' 'unsafe-inline'",
  "img-src 'self' data: blob:",
  "font-src 'self'",
  "media-src 'self' blob:",
  "connect-src 'self'",
  "worker-src 'self' blob:",
  "frame-src 'self'",
  "manifest-src 'self'",
  "object-src 'none'",
  "base-uri 'none'",
  "form-action 'none'",
  "frame-ancestors 'self'",
].join('; ');

/**
 * SvelteKit's static shell embeds one inline bootstrap script. A strict
 * `script-src 'self'` host would block it, so the disposable origin hashes the
 * inline scripts it is about to serve instead of allowing `unsafe-inline`.
 */
function inlineScriptHashes(root) {
  const indexPath = join(root, 'index.html');
  if (!existsSync(indexPath)) return [];
  const html = readFileSync(indexPath, 'utf8');
  const hashes = [];
  const pattern = /<script(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/gi;
  let match;
  while ((match = pattern.exec(html))) {
    const body = match[1];
    if (!body.trim()) continue;
    hashes.push(createHash('sha256').update(body).digest('base64'));
  }
  return hashes;
}

function contentSecurityPolicy(root) {
  const hashes = inlineScriptHashes(root);
  if (hashes.length === 0) return CONTENT_SECURITY_POLICY;
  const scriptSrc = ["'self'", ...hashes.map((hash) => `'sha256-${hash}'`)].join(' ');
  return CONTENT_SECURITY_POLICY.replace("script-src 'self'", `script-src ${scriptSrc}`);
}

const HOST_HEADERS = Object.freeze({
  'Cache-Control': 'no-store',
  'X-Content-Type-Options': 'nosniff',
  'Referrer-Policy': 'no-referrer',
  'Cross-Origin-Opener-Policy': 'same-origin',
  'Cross-Origin-Resource-Policy': 'same-origin',
  'Permissions-Policy': 'geolocation=(), camera=(), microphone=(), interest-cohort=()',
});

function hasTraversalSegment(target) {
  let path = String(target ?? '').split('?')[0].split('#')[0];
  for (let round = 0; round < 4; round++) {
    const separated = path.replace(/\\/g, '/');
    let next;
    try {
      next = decodeURIComponent(separated);
    } catch {
      // Malformed encodings are refused by the normal path resolver.
      return false;
    }
    if (next === path) break;
    path = next;
  }
  return `/${path}`.replace(/^\/+/, '/').split('/').includes('..');
}

/**
 * Resolve a URL pathname inside `root`, refusing traversal and NUL bytes.
 * Returns `{ path }` or `{ error: 'bad_request' | 'forbidden' }`.
 */
export function resolveStaticPath(root, pathname) {
  let decoded;
  try {
    decoded = decodeURIComponent(pathname);
  } catch {
    return { error: 'bad_request' };
  }
  if (decoded.includes('\0')) return { error: 'bad_request' };
  const relative = decoded.replace(/^[/\\]+/, '');
  const absolute = resolve(root, relative || '.');
  if (absolute !== root && !absolute.startsWith(root + sep)) {
    return { error: 'forbidden' };
  }
  return { path: absolute };
}

function contentType(pathname) {
  return MIME.get(extname(pathname).toLowerCase()) ?? 'application/octet-stream';
}

/**
 * Start a loopback-only static origin for `root`.
 *
 * `log` records every request the host saw, so a run can compare the host's
 * view with the browser capture. `close()` is idempotent.
 */
export async function startStaticOrigin({ root, csp = true } = {}) {
  if (!root) throw new Error('static origin requires a root directory');
  const absoluteRoot = resolve(root);
  if (!existsSync(absoluteRoot)) throw new Error(`artifact directory does not exist: ${absoluteRoot}`);
  const policy = csp ? contentSecurityPolicy(absoluteRoot) : null;
  const log = [];

  const server = createServer((req, res) => {
    const method = (req.method ?? 'GET').toUpperCase();
    // Treat the request target as a path, never as a URL with an authority: a
    // leading `//` or `/\` must not become another host and hide its prefix.
    const pathname = normalizeRequestPath(req.url ?? '/');
    const entry = { method, path: pathname ?? req.url ?? '/', status: 0 };
    log.push(entry);

    const finish = (status, headers, body) => {
      entry.status = status;
      res.writeHead(status, headers);
      if (method === 'HEAD' || body === undefined) res.end();
      else res.end(body);
    };
    const json = (status, payload) =>
      finish(status, {
        ...HOST_HEADERS,
        'Content-Type': 'application/json; charset=utf-8',
      }, JSON.stringify(payload));

    if (method !== 'GET' && method !== 'HEAD') {
      return json(405, { error: 'method_not_allowed' });
    }
    if (pathname === null) {
      // Ambiguous encodings are refused before any static resolution, so they
      // can never fall through to the SPA shell.
      return json(400, { error: 'bad_request' });
    }
    if (hasTraversalSegment(req.url ?? '/')) {
      // URL normalisation would collapse `..` before static resolution and
      // could turn a traversal attempt into a valid extensionless UI route.
      // Refuse the raw request instead of serving HTML for it.
      return json(404, { error: 'not_found' });
    }
    if (isReservedPath(pathname)) {
      // A reserved prefix is an explicit refusal, never SPA HTML. A 200 here
      // would let a client treat a missing backend as a working endpoint.
      return json(404, { error: 'reserved_path' });
    }

    const resolved = resolveStaticPath(absoluteRoot, pathname);
    if (resolved.error === 'bad_request') return json(400, { error: 'bad_request' });
    if (resolved.error === 'forbidden') return json(403, { error: 'forbidden' });

    let file = resolved.path;
    if (existsSync(file) && statSync(file).isDirectory()) {
      file = join(file, 'index.html');
    }

    if (!existsSync(file) || !statSync(file).isFile()) {
      // A missing file with an extension is a 404 even for GET/HEAD. Only a UI
      // route (extensionless, or an opaque world key) may receive the SPA
      // shell.
      if (!isSpaFallbackPath(pathname)) return json(404, { error: 'not_found' });
      file = join(absoluteRoot, 'index.html');
      if (!existsSync(file)) return json(500, { error: 'artifact_has_no_index_html' });
    }

    const stat = statSync(file);
    const headers = {
      ...HOST_HEADERS,
      'Content-Type': contentType(file),
      'Content-Length': String(stat.size),
      ...(csp ? { 'Content-Security-Policy': policy } : {}),
    };
    entry.status = 200;
    entry.contentType = headers['Content-Type'];
    res.writeHead(200, headers);
    if (method === 'HEAD') return res.end();
    const stream = createReadStream(file);
    stream.on('error', () => {
      if (!res.headersSent) res.writeHead(500, headers);
      res.destroy();
    });
    stream.pipe(res);
  });

  await new Promise((resolveListen, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      server.off('error', reject);
      resolveListen();
    });
  });
  const address = server.address();
  const origin = `http://127.0.0.1:${address.port}`;
  let closed = false;

  return {
    origin,
    port: address.port,
    log,
    close: async () => {
      if (closed) return;
      closed = true;
      await new Promise((resolveClose, reject) => {
        server.close((error) => (error ? reject(error) : resolveClose()));
        // The origin is disposable; do not wait for keep-alive sockets to
        // time out after a run has already collected its evidence.
        server.closeAllConnections?.();
      });
    },
  };
}
