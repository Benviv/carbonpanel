// SPDX-License-Identifier: MPL-2.0
// Contract coverage for the public-demo proxy adapter: every read resolves to
// an explicit not-enabled/not-configured state and mutations/secrets stay
// typed Unimplemented instead of being faked.
import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import {
	GetProxyListenersRequestSchema,
	GetProxyRoutesRequestSchema,
	GetProxyStatusRequestSchema,
	GetServerRoutingRequestSchema,
	ProxyService
} from '../../proto/carbonpanel/v1/proxy_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoProxy } from './register';
import { createDemoProxyService } from './proxy-service';

test('proxy reads report not enabled without listeners, routes or secrets', () => {
	const proxy = createDemoProxyService();

	const status = proxy.getProxyStatus(create(GetProxyStatusRequestSchema));
	assert.equal(status.enabled, false);
	assert.equal(status.running, false);
	assert.equal(status.baseUrl, '');
	assert.equal(status.listenPort, 0);
	assert.deepEqual(status.listenPorts, []);
	assert.deepEqual(status.listeners, []);
	assert.equal(status.activeRoutes, 0);

	assert.deepEqual(proxy.getProxyRoutes(create(GetProxyRoutesRequestSchema)).routes, []);
	assert.deepEqual(proxy.getProxyListeners(create(GetProxyListenersRequestSchema)).listeners, []);

	const routing = proxy.getServerRouting(
		create(GetServerRoutingRequestSchema, { serverId: 'demo-server-vanilla' })
	);
	assert.equal(routing.proxyEnabled, false);
	assert.equal(routing.proxyHostname, '');
	assert.equal(routing.suggestedHostname, '');
	assert.equal(routing.baseUrl, '');
	assert.equal(routing.listenPort, 0);
	assert.equal(routing.proxyListenerId, '');
	assert.equal(routing.currentRoute, undefined);

	assert.throws(
		() =>
			proxy.getServerRouting(
				create(GetServerRoutingRequestSchema, { serverId: 'demo-server-missing' })
			),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('registered proxy reads answer generated clients instead of Unimplemented', async () => {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoProxy(runtime);
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
	const proxy = createClient(ProxyService, transport);

	const status = await proxy.getProxyStatus({});
	assert.equal(status.enabled, false);
	assert.deepEqual(status.listeners, []);
	assert.deepEqual((await proxy.getProxyRoutes({})).routes, []);
	assert.deepEqual((await proxy.getProxyListeners({})).listeners, []);
	const routing = await proxy.getServerRouting({ serverId: 'demo-server-paper' });
	assert.equal(routing.proxyEnabled, false);
	assert.equal(routing.proxyHostname, '');
	await assert.rejects(
		() => proxy.getServerRouting({ serverId: 'demo-server-missing' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('proxy mutation and secret methods remain typed Unimplemented', async () => {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoProxy(runtime);
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
	const proxy = createClient(ProxyService, transport);
	const unimplemented = (error: unknown) =>
		error instanceof ConnectError && error.code === Code.Unimplemented;

	await assert.rejects(() => proxy.updateProxyConfig({ enabled: true }), unimplemented);
	await assert.rejects(
		() => proxy.createProxyListener({ name: 'public', port: 25565 }),
		unimplemented
	);
	await assert.rejects(() => proxy.rotateVelocitySecret({}), unimplemented);
	await assert.rejects(() => proxy.getVelocitySecret({}), unimplemented);
});
