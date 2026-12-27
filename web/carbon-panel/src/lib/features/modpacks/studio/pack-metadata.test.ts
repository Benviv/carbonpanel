// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio metadata/content workflow:
// PackwizService.GetPack / UpdatePack request and mapping (including empty
// datapack_folder, JSON-encoded options and int64 file_size), MC-version
// change rule and the export content breakdown.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { StudioPack, StudioPackMod } from './pack-metadata';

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
	allPackContentMods,
	fetchStudioPack,
	isMcVersionChanged,
	saveStudioPack,
	summarizePackContent
} = await import('./pack-metadata');

function pack(overrides: Partial<StudioPack> = {}): StudioPack {
	return {
		id: 'pack-1',
		name: 'Odyssey',
		author: 'Admin',
		version: '1.0.0',
		mc_version: '1.20.1',
		mod_loader: 'fabric',
		loader_version: 'latest',
		updated_at: '2026-01-01T00:00:00Z',
		mods: [],
		...overrides
	};
}

function mod(overrides: Partial<StudioPackMod> = {}): StudioPackMod {
	return {
		slug: 'a-mod',
		name: 'A Mod',
		file_name: 'a.jar',
		side: 'both',
		platform: 'modrinth',
		project_id: 'AANobbMI',
		version_id: 'v1',
		download_url: 'https://example.test/a.jar',
		...overrides
	};
}

const originalPackwizClient = rpcClient.packwiz;

interface RecordedUpdatePack {
	request: { packId: string; pack?: Record<string, unknown> };
	options?: unknown;
}

function stubGetPack(
	handler: (request: { packId: string }, options?: unknown) => Promise<{ pack?: unknown }>
) {
	const requests: Array<{ packId: string }> = [];
	const optionsSeen: unknown[] = [];
	(rpcClient as unknown as { packwiz: Record<string, unknown> }).packwiz = {
		getPack: async (request: { packId: string }, options?: unknown) => {
			requests.push(request);
			optionsSeen.push(options);
			return handler(request, options);
		}
	};
	return { requests, optionsSeen };
}

function stubUpdatePack(
	handler: (
		request: { packId: string; pack?: Record<string, unknown> },
		options?: unknown
	) => Promise<{ success: boolean }>
) {
	const calls: RecordedUpdatePack[] = [];
	(rpcClient as unknown as { packwiz: Record<string, unknown> }).packwiz = {
		updatePack: async (
			request: { packId: string; pack?: Record<string, unknown> },
			options?: unknown
		) => {
			calls.push({ request, options });
			return handler(request, options);
		}
	};
	return calls;
}

afterEach(() => {
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function protoPack(overrides: Record<string, unknown> = {}) {
	return {
		id: 'pack-1',
		name: 'Odyssey',
		author: 'Admin',
		version: '1.0.0',
		mcVersion: '1.20.1',
		modLoader: 'fabric',
		loaderVersion: 'latest',
		updatedAt: '2026-01-01T00:00:00Z',
		mods: [],
		datapacks: [],
		resourcepacks: [],
		shaderpacks: [],
		datapackFolder: '',
		options: '',
		...overrides
	};
}

function protoMod(overrides: Record<string, unknown> = {}) {
	return {
		slug: 'a-mod',
		name: 'A Mod',
		fileName: 'a.jar',
		side: 'both',
		platform: 'modrinth',
		projectId: 'AANobbMI',
		versionId: 'v1',
		downloadUrl: 'https://example.test/a.jar',
		fileSize: 42n,
		pinned: false,
		kind: '',
		optional: false,
		default: false,
		optionDescription: '',
		hash: '',
		hashFormat: '',
		sha512: '',
		...overrides
	};
}

describe('studio metadata/content workflow', () => {
	test('loads a project via PackwizService.GetPack with silent options and pure field mapping', async () => {
		const { requests, optionsSeen } = stubGetPack(async () => ({
			pack: protoPack({
				mods: [protoMod({ kind: 'mod', hashFormat: 'sha512', hash: 'abc' })],
				datapackFolder: 'world/datapacks',
				options: '{"datapack-folder":"world/datapacks","acceptable-game-versions":["1.20.1"]}'
			})
		}));
		const loaded = await fetchStudioPack('pack-1');
		assert.deepEqual(requests, [{ packId: 'pack-1' }]);
		assert.deepEqual(optionsSeen, [silentCallOptions]);
		assert.deepEqual(loaded, {
			id: 'pack-1',
			name: 'Odyssey',
			author: 'Admin',
			version: '1.0.0',
			mc_version: '1.20.1',
			mod_loader: 'fabric',
			loader_version: 'latest',
			updated_at: '2026-01-01T00:00:00Z',
			mods: [
				{
					slug: 'a-mod',
					name: 'A Mod',
					file_name: 'a.jar',
					side: 'both',
					platform: 'modrinth',
					project_id: 'AANobbMI',
					version_id: 'v1',
					download_url: 'https://example.test/a.jar',
					file_size: 42,
					pinned: false,
					optional: false,
					default: false,
					kind: 'mod',
					hash: 'abc',
					hash_format: 'sha512'
				}
			],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapack_folder: 'world/datapacks',
			options: {
				'datapack-folder': 'world/datapacks',
				'acceptable-game-versions': ['1.20.1']
			}
		});
		assert.doesNotThrow(() => JSON.stringify(loaded));
	});

	test('omits empty datapack_folder and options so defaults and PUT stay REST-compatible', async () => {
		stubGetPack(async () => ({ pack: protoPack({ datapackFolder: '', options: '' }) }));
		const loaded = await fetchStudioPack('pack-1');
		assert.ok(loaded);
		assert.equal('datapack_folder' in loaded, false);
		assert.equal('options' in loaded, false);
	});

	test('throws on malformed or non-object options JSON instead of dropping options', async () => {
		stubGetPack(async () => ({ pack: protoPack({ options: '{bad' }) }));
		await assert.rejects(fetchStudioPack('pack-1'), /could not be parsed as JSON/);

		for (const raw of ['[]', '"str"', 'null', '42']) {
			stubGetPack(async () => ({ pack: protoPack({ options: raw }) }));
			await assert.rejects(fetchStudioPack('pack-1'), /must be a JSON object/);
		}
	});

	test('returns null when GetPack omits pack', async () => {
		stubGetPack(async () => ({ pack: undefined }));
		assert.equal(await fetchStudioPack('pack-1'), null);
	});

	test('propagates Connect errors when loading fails', async () => {
		stubGetPack(async () => {
			throw new ConnectError('pack not found', Code.NotFound);
		});
		await assert.rejects(fetchStudioPack('missing'), /pack not found/);
	});

	test('saves the whole pack via PackwizService.UpdatePack with JSON options', async () => {
		const calls = stubUpdatePack(async () => ({ success: true }));
		const record = pack({
			mods: [mod({ file_size: 42 })],
			datapacks: [mod({ slug: 'a-datapack' })],
			datapack_folder: 'world/datapacks',
			options: { 'datapack-folder': 'world/datapacks' }
		});
		await saveStudioPack('pack-1', record);
		assert.equal(calls.length, 1);
		assert.equal(calls[0].options, silentCallOptions);
		assert.equal(calls[0].request.packId, 'pack-1');
		const sent = calls[0].request.pack as Record<string, unknown>;
		assert.equal(sent.name, 'Odyssey');
		assert.equal(sent.mcVersion, '1.20.1');
		assert.equal(sent.datapackFolder, 'world/datapacks');
		assert.equal(sent.options, '{"datapack-folder":"world/datapacks"}');
		assert.equal((sent.mods as Array<Record<string, unknown>>)[0].fileSize, 42n);
		assert.equal((sent.datapacks as Array<Record<string, unknown>>)[0].slug, 'a-datapack');
	});

	test('propagates Connect errors when saving fails', async () => {
		stubUpdatePack(async () => {
			throw new ConnectError('failed to update pack', Code.Internal);
		});
		await assert.rejects(saveStudioPack('pack-1', pack()), /failed to update pack/);
	});

	test('only reports an MC-version change when a baseline exists and differs', () => {
		assert.equal(isMcVersionChanged('', '1.20.1'), false);
		assert.equal(isMcVersionChanged('1.20.1', '1.20.1'), false);
		assert.equal(isMcVersionChanged('1.20.1', '1.21.1'), true);
	});

	test('collects all exported content in the historical order', () => {
		assert.deepEqual(
			allPackContentMods(
				pack({
					mods: [mod({ slug: 'mod' })],
					datapacks: [mod({ slug: 'dp' })],
					resourcepacks: [mod({ slug: 'rp' })],
					shaderpacks: [mod({ slug: 'sp' })]
				})
			).map((m) => m.slug),
			['mod', 'dp', 'rp', 'sp']
		);
		assert.deepEqual(allPackContentMods(pack()), []);
	});

	test('computes the historical content breakdown including numeric CF ids', () => {
		const mods = [
			mod({ slug: 'both', side: 'both', pinned: true }),
			mod({ slug: 'client', side: 'client' }),
			mod({ slug: 'server', side: 'server' }),
			mod({
				slug: 'cf-ok',
				side: 'server',
				platform: 'curseforge',
				project_id: '238222',
				version_id: '4635832'
			}),
			mod({ slug: 'cf-slug', side: 'server', platform: 'curseforge', project_id: 'not-numeric' })
		];
		assert.deepEqual(summarizePackContent(mods, 3), {
			total: 5,
			both: 1,
			client: 1,
			server: 3,
			pinned: 1,
			clientOnly: 1,
			curseforgeReady: 1,
			overrides: 3
		});
	});

	test('tolerates an absent mods list in the breakdown', () => {
		assert.deepEqual(summarizePackContent(undefined as unknown as StudioPackMod[], 0), {
			total: 0,
			both: 0,
			client: 0,
			server: 0,
			pinned: 0,
			clientOnly: 0,
			curseforgeReady: 0,
			overrides: 0
		});
	});
});
