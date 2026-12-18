// SPDX-License-Identifier: MPL-2.0
// Contract coverage for the public-demo typed Connect dispatch: real generated
// clients, a local router, explicit Unimplemented for missing methods, and no
// window.fetch fallthrough.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

mock.module('svelte-sonner', () => ({
	toast: { error: () => {}, success: () => {} }
}));
mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: false }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/'), params: {}, data: {} }
}));

const { Code, ConnectError, createClient } = await import('@connectrpc/connect');
const { AuthService } = await import('$lib/proto/carbonpanel/v1/auth_pb');
const { NodeService } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { ServerService } = await import('$lib/proto/carbonpanel/v1/server_pb');
const { NodeStatus } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { createPanelTransport } = await import('./transport');
const { getPublicDemoRuntime } = await import('./runtime');

const originalFetch = globalThis.fetch;

afterEach(() => {
	globalThis.fetch = originalFetch;
	getPublicDemoRuntime().reset();
});

function clients() {
	const transport = createPanelTransport();
	return {
		auth: createClient(AuthService, transport),
		node: createClient(NodeService, transport),
		server: createClient(ServerService, transport)
	};
}

test('real generated clients resolve the synthetic session and boot fleet locally', async () => {
	let fetchCalls = 0;
	globalThis.fetch = (async () => {
		fetchCalls++;
		throw new Error('the demo transport must not use fetch');
	}) as typeof fetch;

	const { auth, node, server } = clients();
	const status = await auth.getAuthStatus({});
	assert.equal(status.localAuthEnabled, true);
	assert.equal(status.firstUserSetup, false);
	assert.equal(status.anonymousAccessEnabled, false);

	const current = await auth.getCurrentUser({});
	assert.equal(current.user?.username, 'demo_operator');
	assert.equal(current.permissions[0]?.resource, '*');

	const nodes = await node.listNodes({});
	assert.equal(nodes.nodes.length, 2);
	assert.equal(nodes.nodes.filter((entry) => entry.status === NodeStatus.ONLINE).length, 2);

	const servers = await server.listServers({ fullStats: true });
	assert.deepEqual(
		servers.servers.map((entry) => entry.name),
		['Demo Vanilla', 'Demo Paper', 'Demo Modded']
	);
	assert.equal(servers.servers.filter((entry) => entry.status === ServerStatus.RUNNING).length, 1);
	const running = servers.servers.find((entry) => entry.status === ServerStatus.RUNNING);
	assert.ok(running);
	assert.ok(Number(running.memoryUsage) > 0 && Number(running.memoryUsage) <= running.memory);

	const detail = await server.getServer({ id: 'demo-server-vanilla' });
	assert.equal(detail.server?.name, 'Demo Vanilla');
	const logs = await server.getServerLogs({ id: 'demo-server-vanilla', tail: 2 });
	assert.equal(logs.logs.length, 2);

	assert.equal(fetchCalls, 0, 'no demo RPC may fall through to window.fetch');
});

test('missing methods and unknown services fail with typed Unimplemented', async () => {
	const { server } = clients();
	await assert.rejects(
		() => server.startServer({ id: 'demo-server-vanilla' }),
		(error) => error instanceof ConnectError && error.code === Code.Unimplemented
	);
	await assert.rejects(
		() => server.getServer({ id: 'not-seeded' }),
		(error) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('reset returns a fresh deterministic model without losing registrations', async () => {
	const runtime = getPublicDemoRuntime();
	const before = runtime.currentModel;
	const after = runtime.reset();
	assert.notEqual(after, before);
	assert.equal(after.generation, before.generation + 1);
	assert.equal(runtime.properties().counts.servers, 3);

	const { auth } = clients();
	const status = await auth.getAuthStatus({});
	assert.equal(status.localAuthEnabled, true);
});
