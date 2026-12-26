// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio mod management/catalog workflow:
// side rotation, generated PackwizService mutation requests/mapping, the
// CurseForge id-vs-slug lookup, generated ModBrowse request/mapping and the
// search error mapping.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { ModItem, SearchModResult } from './mod-actions';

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
const {
	addModToPack,
	addUrlMod,
	batchModAction,
	findModVersions,
	modFromSearch,
	nextModSide,
	patchMod,
	removeModFromPack,
	searchOnlineMods,
	toProtoPackMod
} = await import('./mod-actions');

interface BrowseRequest {
	serverId: string;
	query?: string;
	project?: string;
	platform: string;
	loader: string;
	mcVersion: string;
}

interface BrowseClient {
	searchMods: (request: BrowseRequest, options?: unknown) => Promise<{ results: unknown[] }>;
	getModVersions: (request: BrowseRequest, options?: unknown) => Promise<{ versions: unknown[] }>;
}

interface PackwizClient {
	addPackMod: (request: Record<string, unknown>, options?: unknown) => Promise<unknown>;
	addUrlMod: (
		request: Record<string, unknown>,
		options?: unknown
	) => Promise<{ mod?: { name: string } }>;
	updatePackMod: (request: Record<string, unknown>, options?: unknown) => Promise<unknown>;
	deletePackMod: (request: Record<string, unknown>, options?: unknown) => Promise<unknown>;
	batchPackMods: (request: Record<string, unknown>, options?: unknown) => Promise<unknown>;
}

const originalBrowseClient = rpcClient.modBrowse;
const originalPackwizClient = rpcClient.packwiz;

function stubBrowse(overrides: Partial<BrowseClient> = {}): BrowseClient {
	const stub: BrowseClient = {
		searchMods: async () => {
			throw new Error('unexpected searchMods call');
		},
		getModVersions: async () => {
			throw new Error('unexpected getModVersions call');
		},
		...overrides
	};
	(rpcClient as unknown as { modBrowse: BrowseClient }).modBrowse = stub;
	return stub;
}

function stubPackwiz(overrides: Partial<PackwizClient> = {}): PackwizClient {
	const stub: PackwizClient = {
		addPackMod: async () => {
			throw new Error('unexpected addPackMod call');
		},
		addUrlMod: async () => {
			throw new Error('unexpected addUrlMod call');
		},
		updatePackMod: async () => {
			throw new Error('unexpected updatePackMod call');
		},
		deletePackMod: async () => {
			throw new Error('unexpected deletePackMod call');
		},
		batchPackMods: async () => {
			throw new Error('unexpected batchPackMods call');
		},
		...overrides
	};
	(rpcClient as unknown as { packwiz: PackwizClient }).packwiz = stub;
	return stub;
}

afterEach(() => {
	(rpcClient as unknown as { modBrowse: typeof originalBrowseClient }).modBrowse =
		originalBrowseClient;
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function item(overrides: Partial<SearchModResult> = {}): SearchModResult {
	return {
		id: 'proj-1',
		slug: 'qa-mod',
		title: 'QA Mod',
		description: '',
		icon_url: '',
		author: '',
		downloads: 0,
		categories: [],
		platform: 'modrinth',
		...overrides
	};
}

function browseResult(overrides: Record<string, unknown> = {}) {
	return {
		id: 'proj-1',
		slug: 'qa-mod',
		title: 'QA Mod',
		description: 'A QA mod',
		iconUrl: 'https://cdn.test/qa.png',
		author: 'QA',
		downloads: 1234n,
		categories: ['utility'],
		platform: 'modrinth',
		clientSide: 'required',
		serverSide: 'optional',
		installed: false,
		...overrides
	};
}

function version(overrides: Record<string, unknown> = {}) {
	return {
		id: 'v1',
		versionNumber: '1.0.0',
		name: 'QA Mod',
		versionType: 'release',
		fileName: 'qa-1.0.0.jar',
		downloadUrl: 'https://cdn.test/qa-1.0.0.jar',
		fileSize: 42n,
		dependencies: [],
		...overrides
	};
}

describe('studio mod management', () => {
	test('rotates sides in the historical order with a safe fallback', () => {
		assert.equal(nextModSide('both'), 'server');
		assert.equal(nextModSide('server'), 'client');
		assert.equal(nextModSide('client'), 'both');
		assert.equal(nextModSide('unknown'), 'both');
	});

	test('updates side and pinned via PackwizService.UpdatePackMod', async () => {
		const requests: Record<string, unknown>[] = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			updatePackMod: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { success: true };
			}
		});
		await patchMod('pack-1', 'qa-mod', 'server', true);
		assert.deepEqual(requests, [
			{ packId: 'pack-1', slug: 'qa-mod', side: 'server', pinned: true }
		]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('propagates Connect errors when updating a mod fails', async () => {
		stubPackwiz({
			updatePackMod: async () => {
				throw new ConnectError(
					'Changing mods in a Studio pack is not available in the public demo.',
					Code.FailedPrecondition
				);
			}
		});
		await assert.rejects(patchMod('pack-1', 'm', 'both', false), (error: Error) => {
			assert.equal(
				error.message,
				'[failed_precondition] Changing mods in a Studio pack is not available in the public demo.'
			);
			return true;
		});
	});

	test('deletes a mod via PackwizService.DeletePackMod', async () => {
		const requests: Record<string, unknown>[] = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			deletePackMod: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { success: true };
			}
		});
		await removeModFromPack('pack-1', 'qa-mod');
		assert.deepEqual(requests, [{ packId: 'pack-1', slug: 'qa-mod' }]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('calls PackwizService.BatchPackMods with slugs and side fallback', async () => {
		const requests: Record<string, unknown>[] = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			batchPackMods: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { success: true, count: 2, results: [] };
			}
		});
		await batchModAction('pack-1', 'set_side', ['a', 'b'], 'client');
		await batchModAction('pack-1', 'pin', ['a'], undefined);
		assert.deepEqual(requests, [
			{ packId: 'pack-1', action: 'set_side', slugs: ['a', 'b'], side: 'client' },
			{ packId: 'pack-1', action: 'pin', slugs: ['a'], side: '' }
		]);
		assert.deepEqual(optionsSeen, [silentCallOptions, silentCallOptions]);
	});

	test('searches with trimmed query, lowercased loader and the none server', async () => {
		const requests: BrowseRequest[] = [];
		let searchOptions: unknown;
		stubBrowse({
			searchMods: async (request, options) => {
				requests.push(request);
				searchOptions = options;
				return { results: [browseResult()] };
			}
		});

		const result = await searchOnlineMods('  qa  ', 'modrinth', 'FABRIC', '1.20.1');

		assert.deepEqual(result, {
			results: [
				item({
					description: 'A QA mod',
					icon_url: 'https://cdn.test/qa.png',
					author: 'QA',
					downloads: 1234,
					categories: ['utility']
				})
			],
			error: ''
		});
		assert.deepEqual(requests, [
			{
				serverId: 'none',
				query: 'qa',
				platform: 'modrinth',
				loader: 'fabric',
				mcVersion: '1.20.1'
			}
		]);
		// Silent: the route renders search failures inline instead of a toast.
		assert.equal(searchOptions, silentCallOptions);
	});

	test('returns the Connect error message instead of throwing', async () => {
		stubBrowse({
			searchMods: async () => {
				throw new ConnectError('rate limited', Code.ResourceExhausted);
			}
		});

		assert.deepEqual(await searchOnlineMods('qa', 'modrinth', 'fabric', '1.20.1'), {
			results: [],
			error: 'rate limited'
		});
	});

	test('uses a default search error when the failure has no message', async () => {
		stubBrowse({
			searchMods: async () => {
				throw {};
			}
		});

		assert.deepEqual(await searchOnlineMods('qa', 'modrinth', 'fabric', '1.20.1'), {
			results: [],
			error: 'Search request failed'
		});
	});

	test('looks up CurseForge versions by id, other platforms by slug', async () => {
		const requests: BrowseRequest[] = [];
		const optionsSeen: unknown[] = [];
		stubBrowse({
			getModVersions: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { versions: [version()] };
			}
		});

		await findModVersions(item({ platform: 'curseforge' }), 'FABRIC', '1.20.1');
		await findModVersions(item({ slug: 'qa-mod' }), 'fabric', '1.20.1');

		assert.deepEqual(requests, [
			{
				serverId: 'none',
				project: 'proj-1',
				platform: 'curseforge',
				loader: 'fabric',
				mcVersion: '1.20.1'
			},
			{
				serverId: 'none',
				project: 'qa-mod',
				platform: 'modrinth',
				loader: 'fabric',
				mcVersion: '1.20.1'
			}
		]);
		// Silent: version failures become the route's own toast/inline message.
		assert.deepEqual(optionsSeen, [silentCallOptions, silentCallOptions]);
	});

	test('maps versions and int64 fields to JSON-safe Studio values', async () => {
		stubBrowse({
			getModVersions: async () => ({
				versions: [
					version({
						fileSize: 9007199254740991n,
						dependencies: [
							{
								projectId: 'fapi',
								versionId: 'v9',
								dependencyType: 'required',
								title: 'Fabric API'
							}
						]
					})
				]
			})
		});

		const versions = await findModVersions(item(), 'fabric', '1.20.1');

		assert.deepEqual(versions, [
			{
				id: 'v1',
				name: 'QA Mod',
				version_number: '1.0.0',
				version_type: 'release',
				file_name: 'qa-1.0.0.jar',
				download_url: 'https://cdn.test/qa-1.0.0.jar',
				file_size: 9007199254740991,
				dependencies: [{ project_id: 'fapi', version_id: 'v9', dependency_type: 'required' }]
			}
		]);
		assert.doesNotThrow(() => JSON.stringify(versions));
	});

	test('throws when the version lookup fails', async () => {
		stubBrowse({
			getModVersions: async () => {
				throw new ConnectError('not found', Code.NotFound);
			}
		});

		await assert.rejects(findModVersions(item(), 'fabric', '1.20.1'), {
			message: 'No compatible versions found'
		});
	});

	test('maps a chosen version into a pack mod with legacy field fallbacks', () => {
		const mapped = modFromSearch(
			item(),
			{
				id: 'v1',
				fileName: 'legacy.jar',
				downloadUrl: 'https://example.test/legacy.jar',
				fileSize: 9
			},
			'server'
		);
		assert.deepEqual(mapped, {
			slug: 'qa-mod',
			name: 'QA Mod',
			file_name: 'legacy.jar',
			side: 'server',
			platform: 'modrinth',
			project_id: 'proj-1',
			version_id: 'v1',
			download_url: 'https://example.test/legacy.jar',
			file_size: 9,
			pinned: false
		} satisfies ModItem);
	});

	test('adds a mapped mod via PackwizService.AddPackMod with bigint fileSize', async () => {
		const requests: Record<string, unknown>[] = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			addPackMod: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { success: true };
			}
		});
		const mod = modFromSearch(item(), { id: 'v1', fileSize: 42 }, 'both');
		await addModToPack('pack-1', mod);
		assert.deepEqual(requests, [
			{
				packId: 'pack-1',
				mod: {
					slug: 'qa-mod',
					name: 'QA Mod',
					fileName: 'mod.jar',
					side: 'both',
					platform: 'modrinth',
					projectId: 'proj-1',
					versionId: 'v1',
					downloadUrl: '',
					fileSize: 42n,
					pinned: false,
					kind: '',
					optional: false,
					default: false,
					optionDescription: '',
					hash: '',
					hashFormat: '',
					sha512: ''
				},
				resolveDependencies: false,
				loader: '',
				mcVersion: ''
			}
		]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('clamps invalid, negative and unsafe fileSize values to 0n', () => {
		const baseMod = modFromSearch(item(), { id: 'v1' }, 'both');
		for (const file_size of [undefined, Number.NaN, Number.POSITIVE_INFINITY, -5, 1e20]) {
			assert.equal(toProtoPackMod({ ...baseMod, file_size }).fileSize, 0n);
		}
		assert.equal(toProtoPackMod({ ...baseMod, file_size: 42.9 }).fileSize, 42n);
		assert.equal(
			toProtoPackMod({ ...baseMod, file_size: Number.MAX_SAFE_INTEGER }).fileSize,
			BigInt(Number.MAX_SAFE_INTEGER)
		);
	});

	test('adds a URL mod with trimmed fields and returns the created name', async () => {
		const requests: Record<string, unknown>[] = [];
		const optionsSeen: unknown[] = [];
		stubPackwiz({
			addUrlMod: async (request, options) => {
				requests.push(request);
				optionsSeen.push(options);
				return { mod: { name: 'Custom' } };
			}
		});
		const result = await addUrlMod('pack-1', {
			name: '  Custom  ',
			fileName: '  custom.jar  ',
			downloadUrl: '  https://example.test/custom.jar  ',
			side: 'client',
			pinned: true
		});
		assert.deepEqual(result, { name: 'Custom' });
		assert.deepEqual(requests, [
			{
				packId: 'pack-1',
				name: 'Custom',
				fileName: 'custom.jar',
				downloadUrl: 'https://example.test/custom.jar',
				side: 'client',
				pinned: true
			}
		]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
	});

	test('fails cleanly when AddUrlMod omits the created mod or throws', async () => {
		stubPackwiz({ addUrlMod: async () => ({ mod: undefined }) });
		await assert.rejects(
			addUrlMod('pack-1', {
				name: '',
				fileName: '',
				downloadUrl: 'x',
				side: 'both',
				pinned: false
			}),
			{ message: 'Failed to add direct URL mod' }
		);

		stubPackwiz({
			addUrlMod: async () => {
				throw new ConnectError('bad url', Code.InvalidArgument);
			}
		});
		await assert.rejects(
			addUrlMod('pack-1', {
				name: '',
				fileName: '',
				downloadUrl: 'x',
				side: 'both',
				pinned: false
			}),
			/bad url/
		);
	});
});
