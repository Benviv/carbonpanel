// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio mod management/catalog workflow:
// side rotation, exact PATCH/DELETE/POST/URL payloads, the CurseForge id-vs-slug
// lookup, generated ModBrowse request/mapping and the search error mapping.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { ApiFetch, ModItem, SearchModResult } from './mod-actions';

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
	searchOnlineMods
} = await import('./mod-actions');

interface RecordedRequest {
	url: string;
	init?: RequestInit;
}

function transport(handler: (url: string, init?: RequestInit) => Response) {
	const requests: RecordedRequest[] = [];
	const apiFetch: ApiFetch = (input, init) => {
		const url = typeof input === 'string' ? input : String(input);
		requests.push({ url, init });
		return handler(url, init);
	};
	return { apiFetch, requests };
}

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: { 'Content-Type': 'application/json' }
	});
}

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

const originalBrowseClient = rpcClient.modBrowse;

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

afterEach(() => {
	(rpcClient as unknown as { modBrowse: typeof originalBrowseClient }).modBrowse =
		originalBrowseClient;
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

	test('patches side and pinned with the exact body', async () => {
		const { apiFetch, requests } = transport(() => jsonResponse({}));
		await patchMod('pack-1', 'qa-mod', 'server', true, apiFetch);
		assert.deepEqual(requests, [
			{
				url: '/api/v1/packwiz/packs/pack-1/mods/qa-mod',
				init: {
					method: 'PATCH',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({ side: 'server', pinned: true })
				}
			}
		]);
	});

	test('surfaces the status when patching fails', async () => {
		const { apiFetch } = transport(() => jsonResponse({}, 409));
		await assert.rejects(patchMod('pack-1', 'm', 'both', false, apiFetch), /HTTP 409/);
	});

	test('shows the demo sentence from a JSON refusal instead of the status', async () => {
		const { apiFetch } = transport(() =>
			jsonResponse(
				{
					error: {
						code: 'public_demo_unavailable',
						message: 'Changing mods in a Studio pack is not available in the public demo.'
					}
				},
				501
			)
		);
		await assert.rejects(patchMod('pack-1', 'm', 'both', false, apiFetch), (error: Error) => {
			assert.equal(
				error.message,
				'Changing mods in a Studio pack is not available in the public demo.'
			);
			assert.doesNotMatch(error.message, /HTTP\s*501|\[unimplemented\]/i);
			return true;
		});
	});

	test('deletes a mod with no body', async () => {
		const { apiFetch, requests } = transport(() => jsonResponse({}));
		await removeModFromPack('pack-1', 'qa-mod', apiFetch);
		assert.deepEqual(requests, [
			{ url: '/api/v1/packwiz/packs/pack-1/mods/qa-mod', init: { method: 'DELETE' } }
		]);
	});

	test('posts a batch action with slugs and optional side', async () => {
		const { apiFetch, requests } = transport(() => jsonResponse({}));
		await batchModAction('pack-1', 'set_side', ['a', 'b'], 'client', apiFetch);
		assert.deepEqual(requests, [
			{
				url: '/api/v1/packwiz/packs/pack-1/mods/batch',
				init: {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({ action: 'set_side', slugs: ['a', 'b'], side: 'client' })
				}
			}
		]);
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

	test('posts a mapped mod with the exact body', async () => {
		const { apiFetch, requests } = transport(() => jsonResponse({}));
		const mod = modFromSearch(item(), { id: 'v1' }, 'both');
		await addModToPack('pack-1', mod, apiFetch);
		assert.deepEqual(requests, [
			{
				url: '/api/v1/packwiz/packs/pack-1/mods',
				init: {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({
						slug: 'qa-mod',
						name: 'QA Mod',
						file_name: 'mod.jar',
						side: 'both',
						platform: 'modrinth',
						project_id: 'proj-1',
						version_id: 'v1',
						download_url: '',
						pinned: false
					})
				}
			}
		]);
	});

	test('adds a URL mod with trimmed fields and returns the created name', async () => {
		const { apiFetch, requests } = transport(() => jsonResponse({ name: 'Custom' }));
		const result = await addUrlMod(
			'pack-1',
			{
				name: '  Custom  ',
				fileName: '  custom.jar  ',
				downloadUrl: '  https://example.test/custom.jar  ',
				side: 'client',
				pinned: true
			},
			apiFetch
		);
		assert.deepEqual(result, { name: 'Custom' });
		assert.deepEqual(requests, [
			{
				url: '/api/v1/packwiz/packs/pack-1/mods/url',
				init: {
					method: 'POST',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({
						name: 'Custom',
						file_name: 'custom.jar',
						download_url: 'https://example.test/custom.jar',
						side: 'client',
						pinned: true
					})
				}
			}
		]);
	});

	test('uses response text as the URL-mod error when present', async () => {
		const { apiFetch } = transport(() => new Response('bad url', { status: 400 }));
		await assert.rejects(
			addUrlMod(
				'pack-1',
				{ name: '', fileName: '', downloadUrl: 'x', side: 'both', pinned: false },
				apiFetch
			),
			{ message: 'bad url' }
		);
	});
});
