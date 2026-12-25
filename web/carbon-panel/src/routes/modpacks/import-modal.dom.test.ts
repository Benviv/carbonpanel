// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the ordinary Modpacks page: the Import trigger must
// still open the import dialog outside the public-demo session.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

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
	resolve: (path: string, params?: Record<string, string>) =>
		path.replace(/\[(\w+)\]/g, (_, key: string) => params?.[key] ?? `:${key}`),
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/modpacks'), params: {}, data: {}, state: {} }
}));

const errorToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: () => {},
		warning: () => {},
		info: () => {}
	}
}));

const flush = async (ms = 80) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 15_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

function buttonByExactText(
	text: string,
	root: ParentNode = document
): HTMLButtonElement | undefined {
	return [...root.querySelectorAll<HTMLButtonElement>('button')].find(
		(button) => (button.textContent ?? '').replace(/\s+/g, ' ').trim() === text
	);
}

const { rpcClient } = await import('$lib/api/rpc-client');
const modpackClient = rpcClient.modpack as unknown as Record<string, unknown>;
const minecraftClient = rpcClient.minecraft as unknown as Record<string, unknown>;
const originals = {
	modpack: {
		getIndexerStatus: modpackClient.getIndexerStatus,
		listFavorites: modpackClient.listFavorites,
		searchModpacks: modpackClient.searchModpacks,
		syncModpacks: modpackClient.syncModpacks
	},
	minecraft: {
		getMinecraftVersions: minecraftClient.getMinecraftVersions,
		getModLoaders: minecraftClient.getModLoaders
	}
};
Object.assign(modpackClient, {
	getIndexerStatus: async () => ({ indexers: [] }),
	listFavorites: async () => ({ modpacks: [] }),
	searchModpacks: async (request: { indexer?: string }) => ({
		modpacks: [],
		total: request?.indexer === 'manual' ? 0 : 1,
		page: 1,
		pageSize: 20
	}),
	syncModpacks: async () => ({ syncedCount: 0 })
});
Object.assign(minecraftClient, {
	getMinecraftVersions: async () => ({ versions: [] }),
	getModLoaders: async () => ({ modloaders: [] })
});

const { mount, unmount } = await import('svelte');
let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	Object.assign(modpackClient, originals.modpack);
	Object.assign(minecraftClient, originals.minecraft);
	document.body.innerHTML = '';
});

test('the ordinary Import trigger still opens the import dialog', { timeout: 20_000 }, async () => {
	const { default: ModpacksPage } = await import('./+page.svelte');
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ModpacksPage as never, { target });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};

	await waitFor(
		() => buttonByExactText('Import modpack', target) !== undefined,
		'the ordinary Import trigger renders'
	);
	buttonByExactText('Import modpack', target)?.click();
	await waitFor(
		() => document.querySelector('[role="dialog"]') !== null,
		'the ordinary import dialog opens'
	);

	const dialog = document.querySelector('[role="dialog"]');
	assert.ok(dialog, 'the import dialog is present');
	assert.match(dialog.textContent ?? '', /Import modpack/);
	assert.ok(
		[...dialog.querySelectorAll('button')].some((button) =>
			(button.textContent ?? '').includes('From URL')
		),
		'the URL import method is available outside the demo'
	);
	assert.equal(errorToasts.length, 0, 'the ordinary trigger emits no refusal');
});
