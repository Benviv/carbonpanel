// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  classifyRequest,
  classifyRequests,
  isReservedPath,
  isStaticPath,
  normalizeRequestPath,
} from './allowlist.mjs';

const ORIGIN = 'http://127.0.0.1:4173';
const request = (overrides = {}) => ({
  url: `${ORIGIN}/`,
  method: 'GET',
  resourceType: 'document',
  isNavigation: true,
  headers: {},
  ...overrides,
});

test('same-origin navigations and declared static assets are allowed', () => {
  for (const value of [
    request(),
    request({ url: `${ORIGIN}/servers/seed-vanilla`, resourceType: 'document' }),
    request({ url: `${ORIGIN}/_app/immutable/chunks/app.js`, resourceType: 'script', isNavigation: false }),
    request({ url: `${ORIGIN}/_app/immutable/assets/app.css`, resourceType: 'stylesheet', isNavigation: false }),
    request({ url: `${ORIGIN}/data/fleet.json`, resourceType: 'fetch', isNavigation: false }),
    request({ url: `${ORIGIN}/maps/tiles/0.prbm`, resourceType: 'image', isNavigation: false }),
    request({ url: `${ORIGIN}/favicon.ico`, resourceType: 'other', isNavigation: false }),
  ]) {
    assert.equal(classifyRequest(value, ORIGIN).allowed, true, value.url);
  }
});

test('external, socket, reserved, credentialed, mutating and unknown requests fail closed', () => {
  const cases = [
    [request({ url: 'https://demo-gate.invalid/telemetry.json', resourceType: 'fetch' }), 'external'],
    [request({ url: 'ws://127.0.0.1:4173/ws', resourceType: 'websocket', isNavigation: false }), 'websocket'],
    [request({ url: `${ORIGIN}/api/v1/servers`, resourceType: 'fetch', isNavigation: false }), 'reserved'],
    [request({ url: `${ORIGIN}/ws`, resourceType: 'fetch', isNavigation: false }), 'reserved'],
    [
      request({
        url: `${ORIGIN}/carbonpanel.v1.ServerService/ListServers`,
        resourceType: 'fetch',
        isNavigation: false,
      }),
      'reserved',
    ],
    [request({ headers: { Authorization: 'Bearer token' } }), 'credentials'],
    [request({ headers: { cookie: 'cp_session=abc' } }), 'credentials'],
    [request({ url: `${ORIGIN}/greeting`, resourceType: 'fetch', isNavigation: false }), 'unknown'],
    [request({ method: 'POST', isNavigation: false, resourceType: 'fetch' }), 'mutation'],
    [request({ url: `${ORIGIN}/%61pi/v1/servers`, resourceType: 'fetch', isNavigation: false }), 'reserved'],
  ];
  for (const [value, kind] of cases) {
    const result = classifyRequest(value, ORIGIN);
    assert.equal(result.allowed, false, value.url);
    assert.equal(result.kind, kind, `${value.url} => ${result.kind}`);
  }
});

test('URL userinfo is a credential even on the demo origin', () => {
  const result = classifyRequest(request({ url: `${ORIGIN.replace('http://', 'http://user:pw@')}/` }), ORIGIN);
  assert.equal(result.allowed, false);
  assert.equal(result.kind, 'credentials');
});

test('encoded traversal-looking API path stays reserved and a non-absolute URL fails closed', () => {
  assert.equal(
    classifyRequest(request({ url: `${ORIGIN}/%61pi/v1/servers`, resourceType: 'fetch', isNavigation: false }), ORIGIN).kind,
    'reserved',
  );
  const protocolRelative = classifyRequest(
    request({ url: '//demo-gate.invalid/app.js', resourceType: 'script', isNavigation: false }),
    ORIGIN,
  );
  assert.equal(protocolRelative.allowed, false);
  assert.equal(protocolRelative.kind, 'malformed');
});

test('local data and blob assets are inline, not network destinations', () => {
  assert.equal(classifyRequest(request({ url: 'data:image/png;base64,AAAA', resourceType: 'image' }), ORIGIN).kind, 'inline');
  assert.equal(classifyRequest(request({ url: 'blob:http://127.0.0.1:4173/abc', resourceType: 'image' }), ORIGIN).kind, 'inline');
  assert.equal(classifyRequest(request({ url: 'about:blank', resourceType: 'document' }), ORIGIN).kind, 'inline');
});

test('reserved and static path helpers match whole segments and real extensions', () => {
  assert.equal(isReservedPath('/api'), true);
  assert.equal(isReservedPath('/api/v1/servers'), true);
  assert.equal(isReservedPath('/apiary'), false);
  assert.equal(isReservedPath('/ws'), true);
  assert.equal(isReservedPath('/carbonpanel.v1.ServerService/ListServers'), true);
  assert.equal(isStaticPath('/_app/app.js'), true);
  assert.equal(isStaticPath('/servers'), false);
  assert.equal(isStaticPath('/data.json'), true);
});

test('encoded backslashes, authority-like slashes, case and double encoding stay reserved', () => {
  const reserved = [
    '/%5Capi/v1',
    '/%5capi',
    '/%5C%5Capi/v1',
    '/%5Cws',
    '/%5Ccarbonpanel.v1.ServerService/ListServers',
    '//api/health',
    '/API/health',
    '/%2561pi/health',
    '/rpc/v1',
    '/grpc.reflection.v1.ServerReflection',
    '/readyz',
    '/openapi.json',
    '/api.v1.ServerService/ListServers',
  ];
  for (const path of reserved) {
    const normalized = normalizeRequestPath(path);
    assert.ok(normalized !== null, `${path} normalizes`);
    assert.equal(isReservedPath(normalized), true, `${path} => ${normalized}`);
    const result = classifyRequest(
      request({ url: `${ORIGIN}${path}`, resourceType: 'fetch', isNavigation: false }),
      ORIGIN,
    );
    assert.equal(result.allowed, false, path);
    assert.equal(result.kind, 'reserved', `${path} => ${result.kind}`);
  }
  assert.equal(normalizeRequestPath('/servers//new'), '/servers//new');
  assert.equal(normalizeRequestPath('/%zz'), null);
  assert.equal(normalizeRequestPath('/%00'), null);
});

test('classification reports every violation and counts kinds, including sockets', () => {
  const result = classifyRequests(
    [
      request(),
      request({ url: 'https://demo-gate.invalid/x.js', resourceType: 'script', isNavigation: false }),
      request({ url: `${ORIGIN}/api/v1/servers`, resourceType: 'fetch', isNavigation: false }),
    ],
    ORIGIN,
    [{ url: 'ws://127.0.0.1:4173/ws' }],
  );
  assert.equal(result.allowed, false);
  assert.equal(result.violations.length, 3);
  assert.deepEqual(result.violations.map((item) => item.kind).sort(), ['external', 'reserved', 'websocket']);
  assert.equal(result.counts.document, 1);
  assert.equal(result.counts.websocket, 1);
});
