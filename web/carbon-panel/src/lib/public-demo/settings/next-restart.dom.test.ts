// SPDX-License-Identifier: MPL-2.0
// Real-DOM proof that a header lifecycle action which publishes a NEXT_RESTART
// batch refreshes the shared scheduled-batch view in place. The card clears
// without a route remount, AT_TIME/IDLE batches stay staged, and a different
// server's card is not invalidated by an unrelated restart.
import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import { create } from '@bufbuild/protobuf';
import { get } from 'svelte/store';
import type { ConfigApplyWindow as ConfigApplyWindowValue } from '$lib/proto/carbonpanel/v1/config_pb';
import '../../../../test/dom-setup.mjs';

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
mock.module('$app/env', () => ({ browser: true }));
let demoProfile = true;
mock.module('$lib/api/panel-session', () => ({ isPublicDemoSession: () => demoProfile }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/servers/demo-server-vanilla'), params: {}, data: {} }
}));
mock.module('svelte-sonner', () => ({
	toast: {
		error: () => {},
		success: () => {},
		info: () => {}
	}
}));

const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { ConfigService, ConfigApplyWindow, UpdateServerConfigRequestSchema } =
	await import('$lib/proto/carbonpanel/v1/config_pb');
const { RestartServerRequestSchema } = await import('$lib/proto/carbonpanel/v1/server_pb');
const { PublicDemoRuntime } = await import('../runtime');
const { getDemoFleet, registerPublicDemoFleet } = await import('../fleet/register');
const { registerPublicDemoSettings } = await import('./register');
const { mount, unmount } = await import('svelte');
const { rpcClient } = await import('$lib/api/rpc-client');
const { resetScheduledBatch, scheduledBatch } = await import('$lib/stores/scheduled-batch');
const { default: ScheduledChanges } =
	await import('$lib/components/server-ui/ScheduledChanges.svelte');

const VANILLA = 'demo-server-vanilla';
const PAPER = 'demo-server-paper';

const runtime = new PublicDemoRuntime();
registerPublicDemoFleet(runtime);
registerPublicDemoSettings(runtime);
const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});
const originalConfig = rpcClient.config;
(rpcClient as unknown as { config: unknown }).config = createClient(ConfigService, transport);

function config() {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.ConfigService');
	assert.ok(registration, 'ConfigService is registered');
	return registration.implementation as {
		updateServerConfig(request: unknown): Promise<unknown>;
	};
}

async function stage(serverId: string, value: string, window: ConfigApplyWindowValue) {
	await config().updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: value },
			stage: true,
			window,
			applyAtUnix: window === ConfigApplyWindow.AT_TIME ? 1_800_000_000n : 0n,
			idleMinutes: window === ConfigApplyWindow.IDLE ? 10 : 0,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
}

async function restart(serverId: string) {
	await getDemoFleet(runtime).serverService.restartServer(
		create(RestartServerRequestSchema, { id: serverId, requestId: `restart-${serverId}` })
	);
}

const flush = async (ms = 60) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 5_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	(rpcClient as unknown as { config: unknown }).config = originalConfig;
	document.body.innerHTML = '';
});

async function mountCard(serverId: string): Promise<HTMLElement> {
	cleanup?.();
	document.body.innerHTML = '';
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ScheduledChanges as never, {
		target,
		props: { serverId }
	});
	cleanup = () => {
		unmount(instance as never);
		target.remove();
		cleanup = null;
	};
	await flush(80);
	return target;
}

test('a restart clears the NEXT_RESTART card without remounting the route', async () => {
	runtime.reset();
	resetScheduledBatch();
	await stage(VANILLA, 'applied by restart', ConfigApplyWindow.NEXT_RESTART);
	const target = await mountCard(VANILLA);
	await waitFor(
		() => target.querySelector('[data-testid="scheduled-changes"]') !== null,
		'the staged card renders before the restart'
	);
	assert.equal(get(scheduledBatch).open, true);

	await restart(VANILLA);

	await waitFor(
		() => target.querySelector('[data-testid="scheduled-changes"]') === null,
		'the card clears after the restart publishes the batch'
	);
	assert.equal(get(scheduledBatch).open, false);
	assert.equal(get(scheduledBatch).items.length, 0);
});

test('AT_TIME and IDLE batches stay staged after a restart', async () => {
	for (const [label, window] of [
		['AT_TIME', ConfigApplyWindow.AT_TIME],
		['IDLE', ConfigApplyWindow.IDLE]
	] as const) {
		runtime.reset();
		resetScheduledBatch();
		await stage(VANILLA, `${label} stays staged`, window);
		const target = await mountCard(VANILLA);
		await waitFor(
			() => target.querySelector('[data-testid="scheduled-changes"]') !== null,
			`the ${label} card renders before the restart`
		);

		await restart(VANILLA);
		await flush(120);

		assert.ok(
			target.querySelector('[data-testid="scheduled-changes"]'),
			`the ${label} card remains staged after a restart`
		);
		assert.equal(get(scheduledBatch).open, true, `${label} remains open`);
		assert.equal(get(scheduledBatch).window, label.toLowerCase());
	}
});

test('restarting one server does not clear another server staged card', async () => {
	runtime.reset();
	resetScheduledBatch();
	await stage(VANILLA, 'vanilla stays staged', ConfigApplyWindow.NEXT_RESTART);
	await stage(PAPER, 'paper applies first', ConfigApplyWindow.NEXT_RESTART);
	const target = await mountCard(VANILLA);
	await waitFor(
		() => target.querySelector('[data-testid="scheduled-changes"]') !== null,
		'the vanilla card renders'
	);

	// The notification is scoped to Paper, so Vanilla's view must not reload.
	await restart(PAPER);
	await flush(120);
	assert.ok(
		target.querySelector('[data-testid="scheduled-changes"]'),
		'the vanilla card stays visible after Paper restarts'
	);
	assert.equal(get(scheduledBatch).open, true);

	await restart(VANILLA);
	await waitFor(
		() => target.querySelector('[data-testid="scheduled-changes"]') === null,
		'the vanilla card clears only when Vanilla itself restarts'
	);
	assert.equal(get(scheduledBatch).open, false);
});

test('the ordinary profile ignores a synthetic lifecycle notification', async () => {
	demoProfile = false;
	try {
		runtime.reset();
		resetScheduledBatch();
		await stage(
			VANILLA,
			'ordinary card waits for a normal refresh',
			ConfigApplyWindow.NEXT_RESTART
		);
		const target = await mountCard(VANILLA);
		await waitFor(
			() => target.querySelector('[data-testid="scheduled-changes"]') !== null,
			'the ordinary card loads normally'
		);
		await restart(VANILLA);
		await flush(120);
		assert.equal(get(scheduledBatch).open, true);
		assert.ok(target.querySelector('[data-testid="scheduled-changes"]'));
	} finally {
		cleanup?.();
		demoProfile = true;
	}
});
