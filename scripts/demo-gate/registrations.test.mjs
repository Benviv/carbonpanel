// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { readMatrix } from './inventory.mjs';
import {
  declarationRegistrationIssues,
  resolveImplementation,
  scanRegistrations,
} from './registrations.mjs';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const DEMO = join(ROOT, 'web', 'carbon-panel', 'src', 'lib', 'public-demo');

function servicesFrom(matrix) {
  return scanRegistrations(ROOT, {
    knownServices: new Set(matrix.services.map((service) => service.name)),
  });
}

test('the public-demo registration adapters resolve without ambiguity', () => {
  const matrix = readMatrix();
  const registration = servicesFrom(matrix);
  assert.deepEqual(registration.issues, []);
  assert.ok(registration.services.size >= 15, `resolved ${registration.services.size} services`);
});

test('every modeled method is mounted and every unavailable method is unregistered', () => {
  const matrix = readMatrix();
  const { services } = servicesFrom(matrix);
  assert.deepEqual(declarationRegistrationIssues(matrix, services), []);
});

test('the scanner resolves object creators, member adapters and class instances', () => {
  const proxy = resolveImplementation(
    join(DEMO, 'proxy', 'register.ts'),
    'createDemoProxyService()',
  );
  assert.equal(proxy.resolved, true);
  assert.ok(proxy.keys.has('getProxyListeners'));

  const fleet = resolveImplementation(
    join(DEMO, 'fleet', 'register.ts'),
    'fleet.serverService',
  );
  assert.equal(fleet.resolved, true);
  assert.ok(fleet.keys.has('updateServer'), [...fleet.keys].join(', '));

  const files = resolveImplementation(
    join(DEMO, 'content', 'register.ts'),
    'serverContent.files',
  );
  assert.equal(files.resolved, true);
  assert.ok(files.keys.has('getFile'), [...files.keys].join(', '));

  const config = resolveImplementation(
    join(DEMO, 'settings', 'register.ts'),
    'session.config',
  );
  assert.equal(config.resolved, true);
  assert.ok(config.keys.has('updateServerConfig'), [...config.keys].join(', '));
});

test('an object spread keeps the base handlers visible beside an override', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/fleet/fleet.ts': `
export const fleet = {
  nodeService: {
    listNodes() {},
    getNode() {},
  },
};
`,
    'web/carbon-panel/src/lib/public-demo/fleet/register.ts': `
import { fleet } from './fleet.ts';

registerService(NodeService, {
  ...fleet.nodeService,
  scanNodes() {
    throw new Error('not modeled');
  },
});
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.deepEqual(registration.issues, []);
    const node = registration.services.get('NodeService');
    assert.ok(node, 'NodeService is registered');
    assert.deepEqual([...node.methods].sort(), ['getNode', 'listNodes', 'scanNodes']);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('an unresolved spread in a registration object is reported, not silently accepted', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/fleet/register.ts': `
registerService(NodeService, {
  ...missingBase,
  extra() {},
});
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.equal(registration.services.size, 0);
    assert.equal(registration.issues.length, 1, registration.issues.join('\n'));
    assert.ok(
      registration.issues[0].includes('NodeService') &&
        registration.issues[0].includes('cannot resolve'),
      registration.issues.join('\n'),
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('a factory returning an unresolved spread is reported, not silently accepted', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/fleet/service.ts': `
export function createNodeService() {
  return {
    ...missingBase,
    extra() {},
  };
}
`,
    'web/carbon-panel/src/lib/public-demo/fleet/register.ts': `
import { createNodeService } from './service.ts';

registerService(NodeService, createNodeService());
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.equal(registration.services.size, 0);
    assert.equal(registration.issues.length, 1, registration.issues.join('\n'));
    assert.ok(
      registration.issues[0].includes('NodeService') &&
        registration.issues[0].includes('cannot resolve'),
      registration.issues.join('\n'),
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('a partially unresolved spread is propagated through a nested object', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/fleet/service.ts': `
const base = {
  ...missingBase,
  listNodes() {},
};
export const nodeService = {
  ...base,
  extra() {},
};
`,
    'web/carbon-panel/src/lib/public-demo/fleet/register.ts': `
import { nodeService } from './service.ts';

registerService(NodeService, nodeService);
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.equal(registration.services.size, 0);
    assert.equal(registration.issues.length, 1, registration.issues.join('\n'));
    assert.ok(
      registration.issues[0].includes('NodeService') &&
        registration.issues[0].includes('cannot resolve'),
      registration.issues.join('\n'),
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('a modeled declaration without a registration fails (PlayerService stale style)', () => {
  const matrix = readMatrix();
  const { services } = servicesFrom(matrix);
  services.delete('PlayerService');
  const issues = declarationRegistrationIssues(matrix, services);
  const player = issues.find((issue) => issue.includes('PlayerService.GetPlayer'));
  assert.ok(player, issues.join('\n'));
  assert.match(player, /modeled but PlayerService has no registered handler getPlayer/);
});

test('a modeled declaration missing from its registered subset fails (ProxyService/UpdateServer/FileService styles)', () => {
  const matrix = readMatrix();
  const cases = [
    ['ProxyService', 'getProxyListeners', 'ProxyService.GetProxyListeners'],
    ['ServerService', 'updateServer', 'ServerService.UpdateServer'],
    ['FileService', 'getFile', 'FileService.GetFile'],
  ];
  for (const [service, handler, methodKey] of cases) {
    const { services } = servicesFrom(matrix);
    const entry = services.get(service);
    assert.ok(entry, `${service} is registered`);
    entry.methods.delete(handler);
    const issues = declarationRegistrationIssues(matrix, services);
    assert.ok(
      issues.some((issue) => issue.includes(methodKey) && issue.includes(`handler ${handler}`)),
      `${methodKey}: ${issues.join('\n')}`,
    );
  }
});

test('an unavailable declaration that is actually registered fails', () => {
  const matrix = readMatrix();
  const method = matrix.methods.find(
    (entry) => entry.status === 'unavailable' && entry.service === 'FileService',
  );
  assert.ok(method, 'FileService has an unavailable method');
  const { services } = servicesFrom(matrix);
  services.get(method.service).methods.add(
    method.method[0].toLowerCase() + method.method.slice(1),
  );
  const issues = declarationRegistrationIssues(matrix, services);
  assert.ok(
    issues.some((issue) => issue.includes(method.key) && issue.includes('is unavailable but')),
    issues.join('\n'),
  );
});

/** Write a synthetic public-demo tree under a fresh temporary root. */
function tempDemoTree(files) {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-registrations-'));
  for (const [relative, contents] of Object.entries(files)) {
    const file = join(root, ...relative.split('/'));
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, contents);
  }
  return root;
}

test('a multiline registration with leading whitespace and comments resolves its factory', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/proxy/service.ts': `
export function createDemoProxyService() {
  // The adapter only exposes read operations.
  return {
    getProxyListeners() {},
    createProxyListener() {},
  };
}
`,
    'web/carbon-panel/src/lib/public-demo/proxy/register.ts': `
import { createDemoProxyService } from './service.ts';

// Register the read-only proxy adapter after the fleet.
registerService(
  ProxyService,
  createDemoProxyService({
    /* Resolved at request time. */
    serverExists: (serverId) => Boolean(serverId),
  }),
);
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.deepEqual(registration.issues, []);
    const proxy = registration.services.get('ProxyService');
    assert.ok(proxy, 'ProxyService is registered');
    assert.deepEqual(
      [...proxy.methods].sort(),
      ['createProxyListener', 'getProxyListeners'],
    );
    assert.deepEqual(proxy.sites, [
      'web/carbon-panel/src/lib/public-demo/proxy/register.ts',
    ]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('an unresolved or empty registration expression is reported, not silently accepted', () => {
  const root = tempDemoTree({
    'web/carbon-panel/src/lib/public-demo/broken/register.ts': `
registerService(
  BrokenService,
  missingFactory({}),
);

registerService(
  EmptyService,
);
`,
  });
  try {
    const registration = scanRegistrations(root);
    assert.equal(registration.services.size, 0);
    assert.equal(registration.issues.length, 2, registration.issues.join('\n'));
    assert.ok(
      registration.issues.some(
        (issue) => issue.includes('BrokenService') && issue.includes('cannot resolve'),
      ),
      registration.issues.join('\n'),
    );
    assert.ok(
      registration.issues.some(
        (issue) => issue.includes('EmptyService') && issue.includes('cannot resolve'),
      ),
      registration.issues.join('\n'),
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
