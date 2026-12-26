// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio maintenance workflows:
// PackwizService.CheckUpdates and RefreshPack calls, slug-keyed update map
// with available count derived from `updateAvailable`, empty update lists,
// silent call options and Connect error propagation.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { ModUpdateInfo } from './pack-maintenance';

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
	toast: { error: () => {}, success: () => {}, info: () => {} }
}));

const { Code, ConnectError } = await import('@connectrpc/connect');
const { rpcClient, silentCallOptions } = await import('$lib/api/rpc-client');
const { fetchPackUpdates, refreshPack } = await import('./pack-maintenance');

const originalPackwizClient = rpcClient.packwiz;

interface MaintenanceClient {
	checkUpdates: (
		request: { packId: string; kind: string },
		options?: unknown
	) => Promise<{ updates: unknown[] }>;
	refreshPack: (
		request: { packId: string },
		options?: unknown
	) => Promise<{ success: boolean; message: string }>;
}

function stubPackwiz(overrides: Partial<MaintenanceClient> = {}) {
	const stub: MaintenanceClient = {
		checkUpdates: async () => {
			throw new Error('unexpected checkUpdates call');
		},
		refreshPack: async () => {
			throw new Error('unexpected refreshPack call');
		},
		...overrides
	};
	(rpcClient as unknown as { packwiz: MaintenanceClient }).packwiz = stub;
	return stub;
}

afterEach(() => {
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function protoUpdate(overrides: Record<string, unknown> & { slug: string }) {
	return {
		name: overrides.slug,
		kind: 'mod',
		platform: 'modrinth',
		currentVersionId: 'v1',
		latestVersionId: 'v2',
		latestFileName: 'mod.jar',
		latestDownloadUrl: 'https://example.test/mod.jar',
		latestHashFormat: '',
		latestHash: '',
		latestSha512: '',
		changelog: '',
		updateAvailable: false,
		pinned: false,
		...overrides
	};
}

function update(overrides: Partial<ModUpdateInfo> & { slug: string }): ModUpdateInfo {
	return {
		name: overrides.slug,
		platform: 'modrinth',
		current_version_id: 'v1',
		latest_version_id: 'v2',
		latest_file_name: 'mod.jar',
		latest_download_url: 'https://example.test/mod.jar',
		update_available: false,
		pinned: false,
		...overrides
	};
}

describe('studio pack maintenance', () => {
	test('keys updates by slug and counts only available updates', async () => {
		const requests: Array<{ packId: string; kind: string }> = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			checkUpdates: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return {
					updates: [
						protoUpdate({ slug: 'stale', updateAvailable: true }),
						protoUpdate({ slug: 'fresh', updateAvailable: false })
					]
				};
			}
		});
		const result = await fetchPackUpdates('pack-1');
		assert.deepEqual(result.updates, {
			stale: update({ slug: 'stale', update_available: true }),
			fresh: update({ slug: 'fresh', update_available: false })
		});
		assert.equal(result.availableCount, 1);
		assert.deepEqual(requests, [{ packId: 'pack-1', kind: '' }]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('treats an empty updates list as empty', async () => {
		stubPackwiz({ checkUpdates: async () => ({ updates: [] }) });
		assert.deepEqual(await fetchPackUpdates('pack-1'), {
			updates: {},
			availableCount: 0
		});
	});

	test('propagates Connect errors when the update check fails', async () => {
		stubPackwiz({
			checkUpdates: async () => {
				throw new ConnectError('pack not found', Code.NotFound);
			}
		});
		await assert.rejects(fetchPackUpdates('pack-1'), /pack not found/);
	});

	test('calls PackwizService.RefreshPack with silent options', async () => {
		const requests: Array<{ packId: string }> = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			refreshPack: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { success: true, message: 'ok' };
			}
		});
		await refreshPack('pack-1');
		assert.deepEqual(requests, [{ packId: 'pack-1' }]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('propagates Connect errors when refresh fails', async () => {
		stubPackwiz({
			refreshPack: async () => {
				throw new ConnectError('refresh unavailable', Code.FailedPrecondition);
			}
		});
		await assert.rejects(refreshPack('pack-1'), /refresh unavailable/);
	});
});
