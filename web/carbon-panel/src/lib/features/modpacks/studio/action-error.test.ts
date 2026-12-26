// SPDX-License-Identifier: MPL-2.0
// Display-copy regression for Studio action failures. Each case drives the real
// feature helper against the public-demo PackwizService (Connect) or remaining
// REST adapter endpoints, then asserts the exact sentence the route/content
// panel shows via `actionErrorMessage` — not generic copy or raw status text.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
import type { PublicDemoRuntime as DemoRuntime } from '$lib/public-demo/runtime';
import type { ApiFetch } from './mod-actions';
import type { StudioPack } from './pack-metadata';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

// The demo register pulls in the RPC client, whose transport imports the toast
// interceptor and SvelteKit runtime modules. Stub them here so this file passes
// on its own instead of depending on another test file's global mock registry.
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
mock.module('svelte-sonner', () => ({
	toast: { error: () => {}, success: () => {}, warning: () => {}, info: () => {} }
}));

const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { rpcClient } = await import('$lib/api/rpc-client');
const { PackwizService } = await import('$lib/proto/carbonpanel/v1/packwiz_pb');
const { PublicDemoRuntime } = await import('$lib/public-demo/runtime');
const { registerPublicDemoStudio } = await import('$lib/public-demo/studio/register');
const { actionErrorMessage } = await import('./action-error');
const { patchMod, removeModFromPack } = await import('./mod-actions');
const { deletePackFile, savePackFile } = await import('./pack-resources');
const { fetchPackUpdates, refreshPack } = await import('./pack-maintenance');
const { saveStudioPack } = await import('./pack-metadata');

const originalPackwizClient = rpcClient.packwiz;

afterEach(() => {
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function demoApiFetch(runtime: DemoRuntime): ApiFetch {
	return async (input, init) => {
		const url = new URL(String(input), 'http://demo.local');
		const request = new Request(url, init);
		const response = await runtime.dispatchRest(
			init?.method ?? 'GET',
			`${url.pathname}${url.search}`,
			request
		);
		assert.ok(response, `${init?.method ?? 'GET'} ${url.pathname} has a demo handler`);
		return response;
	};
}

async function displayedError(promise: Promise<unknown>, fallback: string): Promise<string> {
	try {
		await promise;
		throw new Error('expected the action to refuse');
	} catch (error) {
		return actionErrorMessage(error, fallback);
	}
}

function demoRuntime(): DemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoStudio(runtime);
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz = createClient(
		PackwizService,
		transport
	);
	return runtime;
}

function pack(): StudioPack {
	return {
		id: 'not-in-demo',
		name: 'Missing Demo Pack',
		author: 'Demo Operator',
		version: '1.0.0',
		mc_version: '1.21.1',
		mod_loader: 'fabric',
		loader_version: 'latest',
		updated_at: '2026-12-01T09:00:00.000Z',
		mods: []
	};
}

const MOD_REFUSAL = 'Changing mods in a Studio pack is not available in the public demo.';
const MISSING_PACK = 'This modpack is not available in the public demo.';

describe('studio action display copy', () => {
	test('mod side keeps the demo sentence', async () => {
		demoRuntime();
		const message = await displayedError(
			patchMod('sample', 'demo-terrain-tweaks', 'server', false),
			'Failed to update mod side'
		);
		assert.equal(message, MOD_REFUSAL);
		assert.doesNotMatch(message, /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	});

	test('mod pin keeps the demo sentence', async () => {
		demoRuntime();
		const message = await displayedError(
			patchMod('sample', 'demo-hud-notes', 'both', true),
			'Failed to update mod'
		);
		assert.equal(message, MOD_REFUSAL);
	});

	test('remove mod keeps the demo sentence', async () => {
		demoRuntime();
		const message = await displayedError(
			removeModFromPack('sample', 'demo-terrain-tweaks'),
			'Failed to remove mod'
		);
		assert.equal(message, MOD_REFUSAL);
	});

	test('override delete of a missing path keeps the demo sentence', async () => {
		const runtime = demoRuntime();
		const message = await displayedError(
			deletePackFile('sample', 'config/does-not-exist.json', demoApiFetch(runtime)),
			'Failed to delete override file'
		);
		assert.equal(message, 'That override file is not available in the public demo.');
	});

	test('metadata save keeps the demo sentence', async () => {
		const runtime = demoRuntime();
		const message = await displayedError(
			saveStudioPack('not-in-demo', pack(), demoApiFetch(runtime)),
			'Failed to save modpack settings'
		);
		assert.equal(message, MISSING_PACK);
	});

	test('update check keeps the demo sentence', async () => {
		demoRuntime();
		const message = await displayedError(
			fetchPackUpdates('not-in-demo'),
			'Failed to check mod updates'
		);
		assert.equal(message, MISSING_PACK);
	});

	test('refresh keeps the demo sentence', async () => {
		demoRuntime();
		const message = await displayedError(
			refreshPack('not-in-demo'),
			'Failed to refresh pack index'
		);
		assert.equal(message, MISSING_PACK);
	});

	test('save override keeps the demo sentence', async () => {
		const runtime = demoRuntime();
		const message = await displayedError(
			savePackFile('sample', '   ', 'content', demoApiFetch(runtime)),
			'Failed to save override file'
		);
		assert.equal(message, 'Enter a file path to save an override.');
	});

	test('ordinary errors keep their message and unknown errors use the fallback', () => {
		assert.equal(
			actionErrorMessage(new Error('permission denied'), 'Failed to save'),
			'permission denied'
		);
		assert.equal(
			actionErrorMessage(new Error('[failed_precondition] try later'), 'Failed to save'),
			'try later'
		);
		assert.equal(actionErrorMessage({}, 'Failed to save'), 'Failed to save');
	});
});
