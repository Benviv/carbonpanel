// SPDX-License-Identifier: MPL-2.0
// Route-level proof that the public-demo Studio list and deep link render data
// from local REST routes, and that an unknown id renders one demo sentence
// rather than a raw HTTP status.
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import '../../../../test/dom-setup.mjs';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

const pageState = {
	url: new URL('http://localhost/modpacks/studio'),
	params: {} as Record<string, string>,
	data: {}
};

mock.module('$app/navigation', () => ({
	goto: async () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	invalidateAll: async () => {},
	onNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: async () => {}
}));
mock.module('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path.replace(/\[(\w+)\]/g, (_, key: string) => params?.[key] ?? `:${key}`),
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({ page: pageState }));

const flush = async (ms = 40) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 10_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

const original = {
	fetch: globalThis.fetch,
	xhr: window.XMLHttpRequest,
	websocket: window.WebSocket,
	sendBeacon: navigator.sendBeacon,
	open: window.open
};
let cleanup: (() => void) | null = null;

const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { PackwizService } = await import('$lib/proto/carbonpanel/v1/packwiz_pb');
const { rpcClient } = await import('$lib/api/rpc-client');
const { PublicDemoRuntime } = await import('../runtime');
const { registerPublicDemoStudio } = await import('./register');
const { installPublicDemoNetworkGuard } = await import('../guard');
const runtime = new PublicDemoRuntime();
registerPublicDemoStudio(runtime);
const packwizTransport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});
const originalPackwiz = rpcClient.packwiz;
(rpcClient as unknown as { packwiz: typeof originalPackwiz }).packwiz = createClient(
	PackwizService,
	packwizTransport
);
const { mount, unmount } = await import('svelte');

before(() => {
	delete (window as Window & { __carbonPublicDemoGuard?: boolean }).__carbonPublicDemoGuard;
	assert.equal(installPublicDemoNetworkGuard(runtime), true);
});

after(() => {
	cleanup?.();
	(rpcClient as unknown as { packwiz: typeof originalPackwiz }).packwiz = originalPackwiz;
	globalThis.fetch = original.fetch;
	window.XMLHttpRequest = original.xhr;
	window.WebSocket = original.websocket;
	if (original.sendBeacon) navigator.sendBeacon = original.sendBeacon;
	window.open = original.open;
	delete (window as Window & { __carbonPublicDemoGuard?: boolean }).__carbonPublicDemoGuard;
	document.body.innerHTML = '';
});

async function mountPage(component: unknown, params: Record<string, string>) {
	cleanup?.();
	document.body.innerHTML = '';
	runtime.reset();
	pageState.params = params;
	pageState.url = new URL(
		params.id ? `/modpacks/studio/${params.id}` : '/modpacks/studio',
		'http://localhost'
	);
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(component as never, { target, props: {} });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};
	await flush(120);
	return target;
}

function assertNoTransportText(target: HTMLElement) {
	assert.doesNotMatch(target.textContent ?? '', /HTTP\s*501|\[unimplemented\]|not implemented/i);
}

test(
	'the Studio list renders seeded projects without a transport refusal',
	{ timeout: 20_000 },
	async () => {
		const { default: StudioList } = await import('../../../routes/modpacks/studio/+page.svelte');
		const target = await mountPage(StudioList, {});
		await waitFor(
			() => (target.textContent ?? '').includes('Studio Sample Pack'),
			'the seeded Studio project renders'
		);
		assert.match(target.textContent ?? '', /Studio Sample Pack/);
		assert.match(target.textContent ?? '', /Studio Starter Pack/);
		assertNoTransportText(target);
	}
);

test(
	'the sample deep link renders, and an unknown id shows one demo sentence',
	{ timeout: 20_000 },
	async () => {
		const { default: StudioDetail } =
			await import('../../../routes/modpacks/studio/[id]/+page.svelte');

		const sample = await mountPage(StudioDetail, { id: 'sample' });
		await waitFor(
			() => (sample.textContent ?? '').includes('Studio Sample Pack'),
			'the sample deep link renders its project'
		);
		assertNoTransportText(sample);

		const originalError = console.error;
		console.error = () => {};
		try {
			const missing = await mountPage(StudioDetail, { id: 'not-in-demo' });
			await waitFor(
				() =>
					(missing.textContent ?? '').includes('This modpack is not available in the public demo.'),
				'the unknown deep link renders the demo refusal'
			);
			assertNoTransportText(missing);
			assert.doesNotMatch(missing.textContent ?? '', /HTTP\s*404/i);
		} finally {
			console.error = originalError;
		}
	}
);
