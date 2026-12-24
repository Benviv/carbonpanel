// SPDX-License-Identifier: MPL-2.0

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import '../../../../test/dom-setup.mjs';
import {
	SearchDatapacksRequestSchema,
	InstallDatapackRequestSchema,
	UploadDatapackRequestSchema,
	ListDatapacksRequestSchema,
	DeleteDatapackRequestSchema
} from '../../proto/carbonpanel/v1/datapack_pb';
import {
	ConfigApplyWindow,
	DiscardUpdateBatchRequestSchema,
	GetUpdateBatchRequestSchema
} from '../../proto/carbonpanel/v1/config_pb';
import {
	SearchModsRequestSchema,
	GetModVersionsRequestSchema,
	InstallModsRequestSchema
} from '../../proto/carbonpanel/v1/mod_browse_pb';
import {
	GetWorldViewSessionRequestSchema,
	ListMapOverlaysRequestSchema,
	ListWorldViewTargetsRequestSchema,
	SetMapOverlayRequestSchema,
	WorldRefSchema,
	WorldRef_Kind,
	MapOverlaySchema
} from '../../proto/carbonpanel/v1/worldview_pb';
import {
	BindWorldRequestSchema,
	GetRevisionRequestSchema,
	ListBindingsRequestSchema,
	type BindWorldRequest,
	type BindWorldResponse,
	type GetRevisionRequest,
	type GetRevisionResponse,
	type ListBindingsRequest,
	type ListBindingsResponse
} from '../../proto/carbonpanel/v1/world_pb';
import { resolveEmbedSrc } from '../../features/worldview/session';
import { loaderSearchName } from '../../utils/mod-loader';
import { classifyPublicDemoNavigation, classifyPublicDemoRequest } from '../guard';
import { createSeedModel } from '../fleet/seed';
import { PublicDemoRuntime } from '../runtime';
import {
	DEMO_SERVER_MODDED_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_VANILLA_ID,
	DEMO_WORLD_MAP_ASSET
} from '../ids';
import {
	createDemoCatalogService,
	createDemoContentBundle,
	createDemoWorldLibraryService,
	createDemoWorldViewService,
	MemoryDemoFileStore,
	DEMO_DATAPACK_CATALOG,
	DEMO_MAP_IMAGE_SVG
} from './index';
import { createDemoSettingsSession } from '../settings';
import { registerPublicDemoContent } from './register';

const DEFERRED_BIND_REFUSAL =
	'Binding a world on the next restart or while idle is not supported; world binding publishes immediately, so bind with window now.';

function registeredWorldService(runtime: PublicDemoRuntime) {
	registerPublicDemoContent(runtime);
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.WorldService');
	assert.ok(registration, 'WorldService is registered');
	return registration.implementation as {
		bindWorld: (request: BindWorldRequest) => Promise<BindWorldResponse>;
		listBindings: (request: ListBindingsRequest) => Promise<ListBindingsResponse>;
		getRevision: (request: GetRevisionRequest) => Promise<GetRevisionResponse>;
	};
}

test('datapack catalog search is deterministic and filterable', async () => {
	const svc = createDemoCatalogService();
	const res = await svc.searchDatapacks(
		create(SearchDatapacksRequestSchema, {
			query: 'terrain',
			gameVersion: '1.21.1',
			limit: 10,
			offset: 0
		})
	);
	assert.equal(res.totalCount, 1);
	assert.equal(res.datapacks[0]?.name, 'Terra Sample');
	assert.deepEqual(res.warnings, []);
});

test('datapack install/list/delete mutates in-memory state and reset restores seed', async () => {
	const svc = createDemoCatalogService();
	await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId: 'demo-server-vanilla',
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1'
		})
	);
	let list = await svc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: 'demo-server-vanilla' })
	);
	assert.ok(list.datapacks.some((d) => d.fileName === 'villager-tweaks.zip'));

	await svc.deleteDatapack(
		create(DeleteDatapackRequestSchema, {
			serverId: 'demo-server-vanilla',
			fileName: 'villager-tweaks.zip'
		})
	);
	list = await svc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: 'demo-server-vanilla' })
	);
	assert.ok(!list.datapacks.some((d) => d.fileName === 'villager-tweaks.zip'));

	svc.reset();
	list = await svc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: 'demo-server-vanilla' })
	);
	assert.ok(list.datapacks.some((d) => d.fileName === 'terra-sample.zip'));
});

test('a staged datapack install creates the next-restart batch and leaves the live list unchanged', async () => {
	const session = createDemoSettingsSession([DEMO_SERVER_VANILLA_ID]);
	const svc = createDemoCatalogService(session.state);
	const serverId = DEMO_SERVER_VANILLA_ID;
	const before = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	const empty = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(empty.open, false);

	const res = await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	assert.equal(res.staged, true);
	assert.equal(res.datapack?.fileName, 'villager-tweaks.zip');

	const batch = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(batch.open, true);
	assert.equal(batch.window, ConfigApplyWindow.NEXT_RESTART);
	assert.equal(batch.revision, 1n);
	assert.deepEqual(
		batch.items.map((item) => ({ kind: item.kind, action: item.action, summary: item.summary })),
		[{ kind: 'datapack', action: 'install', summary: 'install villager-tweaks.zip' }]
	);

	const after = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	assert.deepEqual(
		after.datapacks.map((d) => d.fileName),
		before.datapacks.map((d) => d.fileName),
		'staging does not install the archive into the live world'
	);
});

test('an open batch refuses a staged datapack with an empty reviewed id and mutates nothing', async () => {
	const session = createDemoSettingsSession([DEMO_SERVER_VANILLA_ID]);
	const svc = createDemoCatalogService(session.state);
	const serverId = DEMO_SERVER_VANILLA_ID;
	await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);

	const before = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	await assert.rejects(
		() =>
			svc.uploadDatapack(
				create(UploadDatapackRequestSchema, {
					serverId,
					uploadSessionId: 'up-unreviewed',
					fileName: 'unreviewed.zip',
					stage: true,
					expectedBatchId: '',
					expectedBatchRevision: 0n
				})
			),
		(error: unknown) =>
			error instanceof ConnectError &&
			error.code === Code.FailedPrecondition &&
			/already has an open batch; refresh the batch before staging/.test(error.message)
	);

	const batch = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(batch.revision, 1n, 'the refusal does not bump the reviewed batch');
	assert.equal(batch.items.length, 1, 'the refusal does not add an item');
	const after = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	assert.deepEqual(
		after.datapacks.map((d) => d.fileName),
		before.datapacks.map((d) => d.fileName),
		'the refusal does not install the archive'
	);
});

test('a staged datapack refuses a replaced batch id', async () => {
	const session = createDemoSettingsSession([DEMO_SERVER_VANILLA_ID]);
	const svc = createDemoCatalogService(session.state);
	const serverId = DEMO_SERVER_VANILLA_ID;
	await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	const current = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);

	await assert.rejects(
		() =>
			svc.uploadDatapack(
				create(UploadDatapackRequestSchema, {
					serverId,
					uploadSessionId: 'up-wrong-id',
					fileName: 'wrong-id.zip',
					stage: true,
					expectedBatchId: 'batch-demo-replaced',
					expectedBatchRevision: current.revision
				})
			),
		(error: unknown) =>
			error instanceof ConnectError &&
			error.code === Code.FailedPrecondition &&
			/is not the reviewed batch/.test(error.message)
	);
	const after = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(after.revision, current.revision);
	assert.equal(after.items.length, 1);
});

test('a staged datapack refuses a stale batch revision', async () => {
	const session = createDemoSettingsSession([DEMO_SERVER_VANILLA_ID]);
	const svc = createDemoCatalogService(session.state);
	const serverId = DEMO_SERVER_VANILLA_ID;
	await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	const current = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);

	await assert.rejects(
		() =>
			svc.uploadDatapack(
				create(UploadDatapackRequestSchema, {
					serverId,
					uploadSessionId: 'up-stale-revision',
					fileName: 'stale-revision.zip',
					stage: true,
					expectedBatchId: current.batchId,
					expectedBatchRevision: current.revision + 1n
				})
			),
		(error: unknown) =>
			error instanceof ConnectError &&
			error.code === Code.FailedPrecondition &&
			/changed since it was reviewed/.test(error.message)
	);
	const after = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(after.revision, current.revision);
	assert.equal(after.items.length, 1);
});

test('a matching reviewed batch joins a staged upload, bumps revision and keeps the live list unchanged', async () => {
	const session = createDemoSettingsSession([DEMO_SERVER_VANILLA_ID]);
	const svc = createDemoCatalogService(session.state);
	const serverId = DEMO_SERVER_VANILLA_ID;
	await svc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	const reviewed = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	const before = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));

	const res = await svc.uploadDatapack(
		create(UploadDatapackRequestSchema, {
			serverId,
			uploadSessionId: 'up-matching',
			fileName: 'custom-pack.zip',
			stage: true,
			expectedBatchId: reviewed.batchId,
			expectedBatchRevision: reviewed.revision
		})
	);
	assert.equal(res.staged, true);
	assert.equal(res.message, 'Datapack staged. The world was not changed.');

	const joined = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(joined.revision, reviewed.revision + 1n);
	assert.deepEqual(
		joined.items.map((item) => ({ kind: item.kind, action: item.action, summary: item.summary })),
		[
			{ kind: 'datapack', action: 'install', summary: 'install villager-tweaks.zip' },
			{ kind: 'datapack', action: 'upload', summary: 'upload custom-pack.zip' }
		]
	);
	const after = await svc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	assert.deepEqual(
		after.datapacks.map((d) => d.fileName),
		before.datapacks.map((d) => d.fileName)
	);
});

test('applying a staged datapack installs it exactly once and discarding drops it', async () => {
	const serverId = DEMO_SERVER_VANILLA_ID;
	const applySession = createDemoSettingsSession([serverId]);
	const applySvc = createDemoCatalogService(applySession.state);
	await applySvc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	assert.equal(applySession.applyOpenBatch(serverId), true);
	let installed = await applySvc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	assert.equal(
		installed.datapacks.filter((d) => d.fileName === 'villager-tweaks.zip').length,
		1,
		'the applied datapack appears once'
	);
	assert.equal(applySession.applyOpenBatch(serverId), false, 'the batch is closed after applying');
	installed = await applySvc.listDatapacks(create(ListDatapacksRequestSchema, { serverId }));
	assert.equal(
		installed.datapacks.filter((d) => d.fileName === 'villager-tweaks.zip').length,
		1,
		'replaying apply cannot duplicate the installed datapack'
	);

	const discardSession = createDemoSettingsSession([serverId]);
	const discardSvc = createDemoCatalogService(discardSession.state);
	await discardSvc.installDatapack(
		create(InstallDatapackRequestSchema, {
			serverId,
			datapackId: 'demo-villager-tweaks',
			gameVersion: '1.21.1',
			stage: true,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	const batch = await discardSession.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	const item = batch.items.find((candidate) => candidate.kind === 'datapack');
	assert.ok(item);
	await discardSession.config.discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId,
			itemId: item.id,
			expectedBatchId: batch.batchId,
			expectedBatchRevision: batch.revision
		})
	);
	const afterDiscard = await discardSvc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId })
	);
	assert.ok(!afterDiscard.datapacks.some((d) => d.fileName === 'villager-tweaks.zip'));
	assert.equal(
		(await discardSession.config.getUpdateBatch(create(GetUpdateBatchRequestSchema, { serverId })))
			.open,
		false
	);
	assert.equal(discardSession.applyOpenBatch(serverId), false);
});

test('a non-staged datapack upload still writes the live fixture store', async () => {
	const svc = createDemoCatalogService();
	const res = await svc.uploadDatapack(
		create(UploadDatapackRequestSchema, {
			serverId: DEMO_SERVER_VANILLA_ID,
			uploadSessionId: 'up-live',
			fileName: 'live-pack.zip',
			stage: false
		})
	);
	assert.equal(res.staged, false);
	assert.equal(res.message, 'Uploaded to demo fixture store');
	const list = await svc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: DEMO_SERVER_VANILLA_ID })
	);
	assert.ok(list.datapacks.some((d) => d.fileName === 'live-pack.zip'));
});

test('mod browse provides deterministic search, versions and install response', async () => {
	const svc = createDemoCatalogService();
	const search = await svc.searchMods(
		create(SearchModsRequestSchema, { query: 'lumen', serverId: 'demo-server-vanilla' })
	);
	assert.equal(search.count, 1);
	assert.equal(search.results[0]?.slug, 'lumen-perf');

	const versions = await svc.getModVersions(
		create(GetModVersionsRequestSchema, {
			serverId: 'demo-server-vanilla',
			project: 'demo-sodium-like',
			platform: 'modrinth'
		})
	);
	assert.equal(versions.count, 1);
	assert.equal(versions.versions[0]?.fileName, 'lumen-perf-1.2.0.jar');

	const install = await svc.installMods(
		create(InstallModsRequestSchema, {
			serverId: 'demo-server-vanilla',
			items: [
				{
					name: 'Lumen Perf',
					fileName: 'lumen-perf-1.2.0.jar',
					downloadUrl: 'demo://mods/lumen-perf-1.2.0.jar'
				}
			]
		})
	);
	assert.equal(install.success, true);
	assert.deepEqual(install.errors, []);
});

test('mod browse filters results and versions by the requested loader and MC version', async () => {
	const svc = createDemoCatalogService();
	const seed = createSeedModel();
	const seeded = (serverId: string) => {
		const server = seed.servers.find((record) => record.server.id === serverId)?.server;
		assert.ok(server, `${serverId} is in the fleet seed`);
		return server;
	};

	// Read the shipped Paper server's own loader/version from the fleet seed
	// instead of asking for a version the fleet never serves. The public demo
	// dialog sends the server prop, so this is the version that must work.
	const shippedPaperServer = seeded(DEMO_SERVER_PAPER_ID);
	assert.equal(shippedPaperServer.mcVersion, '1.21.1');
	const fleetPaper = await svc.searchMods(
		create(SearchModsRequestSchema, {
			query: '',
			serverId: DEMO_SERVER_PAPER_ID,
			loader: loaderSearchName(shippedPaperServer.modLoader),
			mcVersion: shippedPaperServer.mcVersion
		})
	);
	assert.deepEqual(
		fleetPaper.results.map((result) => result.id),
		['demo-paper-essentials'],
		'the fleet-seeded Paper server has a compatible plugin'
	);
	assert.ok(
		fleetPaper.results.every(
			(result) => !result.id.includes('fabric') && !result.id.includes('sodium')
		),
		'Paper still never sees Fabric mods'
	);

	// The same plugin stays compatible with 1.21.4 as well.
	const shippedPaper = await svc.searchMods(
		create(SearchModsRequestSchema, {
			query: '',
			serverId: DEMO_SERVER_PAPER_ID,
			loader: 'paper',
			mcVersion: '1.21.4'
		})
	);
	assert.deepEqual(
		shippedPaper.results.map((result) => result.id),
		['demo-paper-essentials'],
		'the Paper plugin also covers the 1.21.4 request'
	);
	assert.ok(
		shippedPaper.results.every(
			(result) => !result.id.includes('fabric') && !result.id.includes('sodium')
		),
		'Paper still never sees Fabric mods'
	);

	const fabric = await svc.searchMods(
		create(SearchModsRequestSchema, {
			query: '',
			serverId: DEMO_SERVER_MODDED_ID,
			loader: 'fabric',
			mcVersion: '1.21.1'
		})
	);
	assert.ok(fabric.results.length > 0);
	assert.ok(fabric.results.every((result) => result.platform === 'modrinth'));

	const shippedNeoForgeServer = seeded(DEMO_SERVER_MODDED_ID);
	assert.equal(shippedNeoForgeServer.mcVersion, '1.21.1');
	const shippedNeoForge = await svc.searchMods(
		create(SearchModsRequestSchema, {
			query: '',
			serverId: DEMO_SERVER_MODDED_ID,
			loader: loaderSearchName(shippedNeoForgeServer.modLoader),
			mcVersion: shippedNeoForgeServer.mcVersion
		})
	);
	assert.deepEqual(
		shippedNeoForge.results.map((result) => result.id).sort(),
		['demo-map-addon', 'demo-neoforge-gameplay'],
		'the fleet-seeded NeoForge server has a useful compatible result set'
	);
	assert.ok(
		shippedNeoForge.results.every(
			(result) => !result.id.includes('fabric') && !result.id.includes('sodium')
		),
		'NeoForge never sees Fabric mods either'
	);

	const paperVersions = await svc.getModVersions(
		create(GetModVersionsRequestSchema, {
			serverId: DEMO_SERVER_PAPER_ID,
			project: 'demo-sodium-like',
			loader: loaderSearchName(shippedPaperServer.modLoader),
			mcVersion: shippedPaperServer.mcVersion
		})
	);
	assert.equal(paperVersions.count, 0);

	const fleetPaperVersions = await svc.getModVersions(
		create(GetModVersionsRequestSchema, {
			serverId: DEMO_SERVER_PAPER_ID,
			project: 'demo-paper-essentials',
			loader: loaderSearchName(shippedPaperServer.modLoader),
			mcVersion: shippedPaperServer.mcVersion
		})
	);
	assert.equal(fleetPaperVersions.count, 1);
	assert.equal(fleetPaperVersions.versions[0]?.fileName, 'paper-essentials-1.0.0.jar');

	const paperPluginVersions = await svc.getModVersions(
		create(GetModVersionsRequestSchema, {
			serverId: DEMO_SERVER_PAPER_ID,
			project: 'demo-paper-essentials',
			loader: 'paper',
			mcVersion: '1.21.4'
		})
	);
	assert.equal(paperPluginVersions.count, 1);
	assert.equal(paperPluginVersions.versions[0]?.fileName, 'paper-essentials-1.0.0.jar');

	const fabricVersions = await svc.getModVersions(
		create(GetModVersionsRequestSchema, {
			serverId: DEMO_SERVER_MODDED_ID,
			project: 'demo-sodium-like',
			loader: 'fabric',
			mcVersion: '1.21.1'
		})
	);
	assert.equal(fabricVersions.count, 1);
});

test('memory file store enforces bounds and prevents traversal', () => {
	const store = new MemoryDemoFileStore({ maxBytes: 256, maxEntries: 8, maxFileBytes: 128 });
	store.mkdir('/safe');
	store.writeText('/safe/a.txt', 'hello');
	assert.equal(store.readText('/safe/a.txt'), 'hello');

	assert.throws(() => store.readText('/safe/../../etc/passwd'), /Invalid path|File not found/);
	assert.throws(() => store.writeText('/safe/big.txt', 'x'.repeat(200)), /size limit|memory limit/);
});

test('world library service supports import/list/revision/reset contract', async () => {
	const svc = createDemoWorldLibraryService();
	const imported = await svc.importWorld({
		source: 'url',
		url: 'demo://imports/new-world.zip',
		displayName: 'New Demo World',
		requestId: 'import-test-1'
	});
	assert.equal(imported.job?.phase, 'complete');
	assert.ok(imported.revision?.id);

	const revisions = await svc.listRevisions(imported.job!.worldEntryId);
	assert.ok(revisions.length >= 1);
	const fetched = await svc.getRevision(revisions[0]!.id);
	assert.equal(fetched?.id, revisions[0]?.id);

	svc.reset();
	const afterReset = await svc.getRevision(revisions[0]!.id);
	assert.equal(afterReset, undefined);
});

test('worldview service returns safe same-origin session paths and mutable overlays', async () => {
	const svc = createDemoWorldViewService();
	const targets = await svc.listWorldViewTargets(create(ListWorldViewTargetsRequestSchema, {}));
	assert.ok(targets.targets.length >= 1);

	const session = await svc.getWorldViewSession(
		create(GetWorldViewSessionRequestSchema, {
			serverId: 'demo-server-vanilla',
			worldRef: create(WorldRefSchema, {
				kind: WorldRef_Kind.SERVER_LOCAL,
				serverId: 'demo-server-vanilla',
				levelName: 'world'
			})
		})
	);
	assert.equal(resolveEmbedSrc(session.proxyPath), session.proxyPath);
	assert.equal(session.proxyPath, DEMO_WORLD_MAP_ASSET);
	assert.ok(
		Number(session.expiresAt?.seconds ?? 0n) * 1000 > Date.now(),
		'the demo map session must not start expired'
	);
	const base = 'http://localhost/';
	assert.equal(classifyPublicDemoRequest(new URL(session.proxyPath, base), 'GET').allowed, true);
	assert.equal(classifyPublicDemoNavigation(new URL(session.proxyPath, base)).allowed, true);

	await svc.setMapOverlay(
		create(SetMapOverlayRequestSchema, {
			serverId: 'demo-server-vanilla',
			overlay: create(MapOverlaySchema, {
				id: 'ov-test',
				serverId: 'demo-server-vanilla',
				worldRef: create(WorldRefSchema, {
					kind: WorldRef_Kind.SERVER_LOCAL,
					serverId: 'demo-server-vanilla',
					levelName: 'world'
				}),
				dimension: 'minecraft:overworld',
				kind: 'poi',
				x: 1,
				z: 2,
				label: 'Test Pin',
				style: 'green',
				owner: 'demo-operator'
			})
		})
	);
	const overlays = await svc.listMapOverlays(
		create(ListMapOverlaysRequestSchema, {
			serverId: 'demo-server-vanilla',
			dimension: 'minecraft:overworld'
		})
	);
	assert.ok(overlays.overlays.some((o) => o.id === 'ov-test'));
});

test('the demo map proxy path is a real bundled SVG document', () => {
	const path = fileURLToPath(new URL('./assets/demo-world-map.svg', import.meta.url));
	const asset = readFileSync(path, 'utf8');
	assert.equal(DEMO_WORLD_MAP_ASSET, '/demo/maps/demo-world.svg');
	assert.equal(asset.trim(), DEMO_MAP_IMAGE_SVG.trim());
	const parsed = new DOMParser().parseFromString(asset, 'image/svg+xml');
	assert.equal(parsed.documentElement.tagName.toLowerCase(), 'svg');
	assert.equal(parsed.querySelector('parsererror'), null);
	assert.equal(parsed.documentElement.getAttribute('viewBox'), '0 0 320 200');
});

test('world library bind and unbind mutate the model and list bindings agree', async () => {
	const svc = createDemoWorldLibraryService();
	const before = await svc.listBindings({ serverId: DEMO_SERVER_MODDED_ID });
	assert.deepEqual(before, []);

	const bound = await svc.bindWorld({
		serverId: DEMO_SERVER_MODDED_ID,
		levelName: 'world',
		revisionId: 'rev-demo-creative-1',
		window: 'now',
		requestId: 'bind-test'
	});
	assert.equal(bound.outcome, 'applied');

	const after = await svc.listBindings({ serverId: DEMO_SERVER_MODDED_ID });
	assert.equal(after.length, 1);
	assert.equal(after[0]?.revisionId, 'rev-demo-creative-1');
	assert.equal(after[0]?.generation, 1n);
	assert.equal((await svc.getRevision('rev-demo-creative-1'))?.bound, true);

	const unbound = await svc.unbindWorld({
		serverId: DEMO_SERVER_MODDED_ID,
		levelName: 'world',
		requestId: 'unbind-test'
	});
	assert.equal(unbound.removed, true);
	assert.deepEqual(await svc.listBindings({ serverId: DEMO_SERVER_MODDED_ID }), []);
	// The seeded Paper binding still references this revision.
	assert.equal((await svc.getRevision('rev-demo-creative-1'))?.bound, true);

	await assert.rejects(
		() =>
			svc.resolveWorldOperation({
				serverId: DEMO_SERVER_MODDED_ID,
				operationId: 'op-test',
				action: 'recover'
			}),
		(error: unknown) => error instanceof ConnectError && error.code === Code.Unimplemented
	);
});

test('bound flags follow every binding, including two servers and two revisions', async () => {
	const svc = createDemoWorldLibraryService();

	// The vanilla server is seeded on atlas revision 2. Move the Paper server
	// (seeded on the creative revision) onto revision 1 of the same atlas entry.
	const bound = await svc.bindWorld({
		serverId: DEMO_SERVER_PAPER_ID,
		levelName: 'world',
		revisionId: 'rev-demo-atlas-1',
		window: 'now',
		requestId: 'bind-atlas-1'
	});
	assert.equal(bound.outcome, 'applied');

	// Revision 2 is still bound by the vanilla server; binding revision 1 must
	// not clear it. Both revisions of the entry report bound.
	assert.equal((await svc.getRevision('rev-demo-atlas-2'))?.bound, true);
	assert.equal((await svc.getRevision('rev-demo-atlas-1'))?.bound, true);
	const vanilla = await svc.listBindings({ serverId: DEMO_SERVER_VANILLA_ID });
	assert.equal(vanilla[0]?.revisionId, 'rev-demo-atlas-2');
	const paper = await svc.listBindings({ serverId: DEMO_SERVER_PAPER_ID });
	assert.equal(paper[0]?.revisionId, 'rev-demo-atlas-1');

	// Unbinding one of two servers on the same revision keeps the flag set.
	await svc.bindWorld({
		serverId: DEMO_SERVER_MODDED_ID,
		levelName: 'world',
		revisionId: 'rev-demo-atlas-2',
		window: 'now',
		requestId: 'bind-second'
	});
	await svc.unbindWorld({
		serverId: DEMO_SERVER_VANILLA_ID,
		levelName: 'world',
		requestId: 'unbind-first'
	});
	assert.equal(
		(await svc.getRevision('rev-demo-atlas-2'))?.bound,
		true,
		'another server still binds revision 2'
	);

	await svc.unbindWorld({
		serverId: DEMO_SERVER_MODDED_ID,
		levelName: 'world',
		requestId: 'unbind-last'
	});
	assert.equal(
		(await svc.getRevision('rev-demo-atlas-2'))?.bound,
		false,
		'the last binding of revision 2 clears the flag'
	);
	assert.equal((await svc.getRevision('rev-demo-atlas-1'))?.bound, true);
});

test('the registered world service still binds immediately for the now window', async () => {
	const runtime = new PublicDemoRuntime();
	const world = registeredWorldService(runtime);

	const bound = await world.bindWorld(
		create(BindWorldRequestSchema, {
			serverId: DEMO_SERVER_MODDED_ID,
			levelName: 'world',
			revisionId: 'rev-demo-creative-1',
			window: 'now',
			requestId: 'bind-now'
		})
	);
	assert.equal(bound.outcome, 'applied');
	const bindings = await world.listBindings(
		create(ListBindingsRequestSchema, { serverId: DEMO_SERVER_MODDED_ID })
	);
	assert.equal(bindings.bindings.length, 1);
	assert.equal(bindings.bindings[0]?.revisionId, 'rev-demo-creative-1');
});

test('the registered world service treats an empty window like now and binds immediately', async () => {
	const runtime = new PublicDemoRuntime();
	const world = registeredWorldService(runtime);

	const bound = await world.bindWorld(
		create(BindWorldRequestSchema, {
			serverId: DEMO_SERVER_MODDED_ID,
			levelName: 'world',
			revisionId: 'rev-demo-creative-1',
			window: '',
			requestId: 'bind-empty'
		})
	);
	assert.equal(bound.outcome, 'applied');
	const bindings = await world.listBindings(
		create(ListBindingsRequestSchema, { serverId: DEMO_SERVER_MODDED_ID })
	);
	assert.equal(bindings.bindings.length, 1);
	assert.equal(bindings.bindings[0]?.revisionId, 'rev-demo-creative-1');
	const revision = await world.getRevision(
		create(GetRevisionRequestSchema, { revisionId: 'rev-demo-creative-1' })
	);
	assert.equal(revision.revision?.bound, true);
});

test('the registered world service refuses deferred bind windows without mutating demo state', async () => {
	const runtime = new PublicDemoRuntime();
	const world = registeredWorldService(runtime);
	const serverId = DEMO_SERVER_MODDED_ID;
	const revisionId = 'rev-demo-atlas-1';

	for (const window of ['next_restart', 'idle']) {
		await assert.rejects(
			() =>
				world.bindWorld(
					create(BindWorldRequestSchema, {
						serverId,
						levelName: 'world',
						revisionId,
						window,
						requestId: `bind-${window}`
					})
				),
			(error: unknown) =>
				error instanceof ConnectError &&
				error.code === Code.FailedPrecondition &&
				error.rawMessage === DEFERRED_BIND_REFUSAL
		);
		const bindings = await world.listBindings(create(ListBindingsRequestSchema, { serverId }));
		assert.deepEqual(bindings.bindings, [], `the ${window} refusal does not create a binding`);
		const revision = await world.getRevision(create(GetRevisionRequestSchema, { revisionId }));
		assert.equal(
			revision.revision?.bound,
			false,
			`the ${window} refusal leaves the revision unbound`
		);
	}
});

test('installed mod state reads back after install and resets with the catalog', async () => {
	const svc = createDemoCatalogService();
	assert.deepEqual(svc.listInstalledMods(DEMO_SERVER_PAPER_ID), []);
	const install = await svc.installMods(
		create(InstallModsRequestSchema, {
			serverId: DEMO_SERVER_PAPER_ID,
			items: [
				{
					name: 'Lumen Perf',
					fileName: 'lumen-perf-1.2.0.jar',
					downloadUrl: 'demo://mods/lumen-perf-1.2.0.jar'
				}
			]
		})
	);
	assert.equal(install.success, true);
	assert.deepEqual(svc.listInstalledMods(DEMO_SERVER_PAPER_ID), ['lumen-perf-1.2.0.jar']);

	svc.reset();
	assert.deepEqual(svc.listInstalledMods(DEMO_SERVER_PAPER_ID), []);
});

test('seeded datapacks belong to the canonical demo server', async () => {
	const svc = createDemoCatalogService();
	const installed = await svc.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: DEMO_SERVER_VANILLA_ID })
	);
	assert.ok(installed.datapacks.some((d) => d.fileName === 'terra-sample.zip'));
});

test('content bundle seeds bounded files and resets as a unit', async () => {
	const bundle = createDemoContentBundle();
	assert.ok(DEMO_DATAPACK_CATALOG.length >= 3);
	assert.ok(DEMO_MAP_IMAGE_SVG.includes('<svg'));
	assert.equal(
		bundle.files.readText('/config/server.properties').includes('Carbon Panel Demo'),
		true
	);
	assert.ok(bundle.files.stat('/world/demo-map-preview.svg'));

	bundle.files.writeText('/config/server.properties', 'motd=changed\n');
	bundle.reset();
	assert.equal(
		bundle.files.readText('/config/server.properties').includes('Carbon Panel Demo'),
		true
	);
});
