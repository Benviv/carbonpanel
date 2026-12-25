// SPDX-License-Identifier: MPL-2.0
// Focused contract for the public demo's PlayerService: synthetic reads plus
// an explicit refusal for every mutation. These exercise the same typed
// handlers the demo runtime mounts, including the fleet player sample.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import {
	BanPlayerRequestSchema,
	BulkPlayerActionRequestSchema,
	GetPlayerDeepDataRequestSchema,
	GetPlayerRequestSchema,
	GetPlayerSkinRequestSchema,
	KickPlayerRequestSchema,
	ListPlayerAccessRequestSchema,
	ListPlayerCapabilitiesRequestSchema,
	ListPlayerHistoryRequestSchema,
	ListPlayerSessionsRequestSchema,
	ListPlayersRequestSchema,
	LookupPlayerRequestSchema,
	PardonPlayerRequestSchema,
	PlayerCapability,
	PlayerDataSource,
	PlayerLookupStatus,
	PlayerPresence,
	PlayerService,
	PlayerSupportState,
	RefreshPlayerSkinRequestSchema,
	SetOperatorRequestSchema,
	SetWhitelistEntryRequestSchema,
	UndoPlayerActionRequestSchema
} from '../../proto/carbonpanel/v1/player_pb';
import {
	ListServerPlayersRequestSchema,
	StopServerRequestSchema
} from '../../proto/carbonpanel/v1/server_pb';
import type { DemoServerServiceHandlers } from '../fleet/types';
import { registerPublicDemoFleet } from '../fleet/register';
import { PublicDemoRuntime } from '../runtime';
import { DEMO_PLAYER_IDENTITY_KEYS } from './fixtures';
import { registerPublicDemoPlayers } from './register';
import { createDemoPlayerService, type DemoPlayerService } from './service';

const PNG_SIGNATURE = [137, 80, 78, 71, 13, 10, 26, 10];

function playerImplementation(runtime: PublicDemoRuntime): DemoPlayerService {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === PlayerService.typeName);
	assert.ok(registration, 'PlayerService is registered');
	return registration.implementation as unknown as DemoPlayerService;
}

function summarySnapshot(service: DemoPlayerService) {
	return service
		.listPlayers(create(ListPlayersRequestSchema, { sortBy: 'name' }))
		.players.map((player) => ({
			identityKey: player.ref?.identityKey,
			name: player.ref?.name,
			uuid: player.ref?.uuid,
			serverId: player.serverId,
			presence: player.presence,
			whitelisted: player.whitelisted,
			operator: player.operator,
			banned: player.banned,
			skinRef: player.skinRef
		}));
}

test('player fixtures are deterministic and use the demo server identities', () => {
	const first = createDemoPlayerService();
	const second = createDemoPlayerService();
	assert.deepEqual(summarySnapshot(first), summarySnapshot(second));

	const players = first.listPlayers(create(ListPlayersRequestSchema, {})).players;
	assert.deepEqual(
		players.map((player) => player.ref?.identityKey).sort(),
		[...DEMO_PLAYER_IDENTITY_KEYS].sort()
	);
	for (const player of players) {
		assert.equal(player.serverId, 'demo-server-vanilla');
		assert.match(
			player.ref?.uuid ?? '',
			/^[0-9a-f]{8}-[0-9a-f]{4}-3[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
		);
		assert.equal(player.skinAvailable, true);
		assert.equal(player.skinRef, `demo-skin-${player.ref?.identityKey}`);
	}
});

test('ListPlayers, LookupPlayer and GetPlayer read back one coherent identity', () => {
	const service = createDemoPlayerService();
	const roster = service.listPlayers(create(ListPlayersRequestSchema, { query: 'demo_ada' }));
	assert.equal(roster.players.length, 1);
	const summary = roster.players[0]!;
	assert.equal(summary.ref?.name, 'demo_ada');
	assert.equal(summary.presence, PlayerPresence.RECENTLY_SEEN);
	assert.equal(summary.whitelisted, true);

	const lookup = service.lookupPlayer(
		create(LookupPlayerRequestSchema, { query: 'demo_ada', includeSkin: true })
	);
	assert.equal(lookup.status, PlayerLookupStatus.FOUND);
	assert.equal(lookup.name, 'demo_ada');
	assert.equal(lookup.uuid, summary.ref?.uuid);
	assert.equal(lookup.observedIdentityKey, 'demo_ada');
	assert.equal(lookup.observation?.source, PlayerDataSource.PANEL_DB);
	assert.equal(lookup.skin?.contentType, 'image/png');
	assert.ok((lookup.skin?.data.length ?? 0) > 0);

	const byUuid = service.lookupPlayer(
		create(LookupPlayerRequestSchema, { query: summary.ref?.uuid ?? '' })
	);
	assert.equal(byUuid.status, PlayerLookupStatus.FOUND);
	assert.equal(byUuid.observedIdentityKey, 'demo_ada');

	const detail = service.getPlayer(
		create(GetPlayerRequestSchema, { identityKey: 'demo_ada' })
	).detail;
	assert.equal(detail?.ref?.identityKey, 'demo_ada');
	assert.equal(detail?.ref?.name, 'demo_ada');
	assert.equal(detail?.primaryServerId, 'demo-server-vanilla');
	assert.ok((detail?.character.length ?? 0) > 0);
	assert.ok((detail?.progress.length ?? 0) > 0);

	const unknown = service.lookupPlayer(
		create(LookupPlayerRequestSchema, { query: 'missing_player' })
	);
	assert.equal(unknown.status, PlayerLookupStatus.NOT_FOUND);
	assert.equal(unknown.name, '');
	assert.equal(unknown.uuid, '');
	assert.equal(unknown.observedIdentityKey, '');
	assert.throws(
		() => service.getPlayer(create(GetPlayerRequestSchema, { identityKey: 'missing_player' })),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('GetPlayer resolves only inside the requested demo server', () => {
	const service = createDemoPlayerService();
	const known = service.getPlayer(
		create(GetPlayerRequestSchema, {
			identityKey: 'demo_ada',
			serverId: 'demo-server-vanilla'
		})
	).detail;
	assert.equal(known?.ref?.identityKey, 'demo_ada');
	assert.equal(known?.primaryServerId, 'demo-server-vanilla');

	for (const request of [
		{ identityKey: 'demo_ada', serverId: 'demo-server-paper' },
		{ identityKey: 'demo_ada', serverId: 'demo-server-modded' },
		{ identityKey: 'demo_ada', serverId: 'unknown-demo-server' },
		{ identityKey: 'missing_player', serverId: 'demo-server-vanilla' }
	]) {
		assert.throws(
			() => service.getPlayer(create(GetPlayerRequestSchema, request)),
			(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound,
			`${request.identityKey} must not resolve in ${request.serverId}`
		);
	}

	// An empty server_id keeps the documented cross-server detail lookup.
	const crossServer = service.getPlayer(
		create(GetPlayerRequestSchema, { identityKey: 'demo_ada' })
	).detail;
	assert.equal(crossServer?.ref?.identityKey, 'demo_ada');
});

test('sessions, access, history, capabilities and deep data are modeled honestly', () => {
	const service = createDemoPlayerService();
	const sessions = service.listPlayerSessions(
		create(ListPlayerSessionsRequestSchema, {
			identityKey: 'demo_ada',
			serverId: 'demo-server-vanilla'
		})
	).sessions;
	assert.ok(sessions.length >= 1);
	assert.ok(sessions.every((session) => session.identityKey === 'demo_ada'));

	const access = service.listPlayerAccess(
		create(ListPlayerAccessRequestSchema, {
			identityKey: 'demo_bren',
			serverId: 'demo-server-vanilla'
		})
	).states;
	assert.equal(access[0]?.banned, true);
	assert.match(access[0]?.banReason ?? '', /griefing/);

	const history = service.listPlayerHistory(
		create(ListPlayerHistoryRequestSchema, {
			identityKey: 'demo_bren',
			serverId: 'demo-server-vanilla',
			limit: 10
		})
	).entries;
	assert.equal(history[0]?.action, 'ban');

	const capabilities = service.listPlayerCapabilities(
		create(ListPlayerCapabilitiesRequestSchema, { serverId: 'demo-server-vanilla' })
	).capabilities;
	const management = capabilities.find(
		(entry) => entry.capability === PlayerCapability.MANAGEMENT_PROTOCOL
	);
	const bridge = capabilities.find((entry) => entry.capability === PlayerCapability.BRIDGE_VITALS);
	assert.equal(management?.state, PlayerSupportState.SUPPORTED);
	assert.equal(bridge?.state, PlayerSupportState.DECISION_PENDING);

	const deep = service.getPlayerDeepData(
		create(GetPlayerDeepDataRequestSchema, {
			identityKey: 'demo_alex',
			serverId: 'demo-server-vanilla',
			kind: 'stats'
		})
	);
	assert.ok(deep.fields.length > 0);
	assert.ok(deep.snapshotNote.length > 0);
});

test('deep data serves seeded advancements and types unknown kinds', () => {
	const service = createDemoPlayerService();
	const read = (identityKey: string, kind: string) =>
		service.getPlayerDeepData(
			create(GetPlayerDeepDataRequestSchema, {
				identityKey,
				serverId: 'demo-server-vanilla',
				kind
			})
		);

	const advancements = read('demo_alex', 'ADVANCEMENTS ');
	assert.ok(advancements.fields.length > 1);
	const total = advancements.fields.find((entry) => entry.name === 'advancements');
	assert.equal(total?.value, '67');
	assert.equal(total?.unit, 'completed');
	assert.ok(
		advancements.fields.some((entry) => entry.name.startsWith('minecraft:')),
		'the seeded advancement sample names real synthetic milestones'
	);
	const stats = read('demo_alex', 'stats');
	assert.equal(
		stats.fields.find((entry) => entry.name === 'advancements')?.value,
		total?.value,
		'advancement totals agree with the progress snapshot'
	);

	const ada = read('demo_ada', 'advancements');
	assert.equal(
		ada.fields.find((entry) => entry.name === 'advancements')?.value,
		'52',
		'each player reports its own seeded completion count'
	);
	assert.ok(read('demo_alex', 'character').fields.length > 0);

	assert.throws(
		() => read('demo_alex', 'inventory'),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);
});

test('the roster and fleet player sample agree while a server runs and stops', () => {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoPlayers(runtime);
	const service = playerImplementation(runtime);
	const serverRegistration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.ServerService');
	assert.ok(serverRegistration);
	const serverService = serverRegistration.implementation as unknown as DemoServerServiceHandlers;

	const online = service
		.listPlayers(create(ListPlayersRequestSchema, { stateFilter: 'online' }))
		.players.map((player) => player.ref?.name)
		.sort();
	const sample = serverService
		.listServerPlayers(create(ListServerPlayersRequestSchema, { serverId: 'demo-server-vanilla' }))
		.players.sort();
	assert.deepEqual(online, sample);
	assert.deepEqual(online, ['Alex', 'River', 'Sam']);

	assert.equal(
		service.listPlayers(create(ListPlayersRequestSchema, { serverId: 'demo-server-paper' })).players
			.length,
		0
	);
	assert.equal(
		serverService.listServerPlayers(
			create(ListServerPlayersRequestSchema, { serverId: 'demo-server-paper' })
		).players.length,
		0
	);

	serverService.stopServer(create(StopServerRequestSchema, { id: 'demo-server-vanilla' }));
	assert.equal(
		service.listPlayers(create(ListPlayersRequestSchema, { stateFilter: 'online' })).players.length,
		0
	);
	assert.equal(
		serverService.listServerPlayers(
			create(ListServerPlayersRequestSchema, { serverId: 'demo-server-vanilla' })
		).players.length,
		0
	);
});

test('skin assets are bundled PNG bytes with no external URL', () => {
	const service = createDemoPlayerService();
	for (const identityKey of DEMO_PLAYER_IDENTITY_KEYS) {
		const skinRef = `demo-skin-${identityKey}`;
		for (const kind of ['face', 'skin', 'portrait', 'cape']) {
			const asset = service.getPlayerSkin(
				create(GetPlayerSkinRequestSchema, {
					identityKey,
					skinRef,
					kind,
					serverId: 'demo-server-vanilla'
				})
			).asset;
			assert.ok(asset);
			assert.equal(asset.contentType, 'image/png');
			assert.equal(asset.fromCache, true);
			assert.deepEqual([...asset.data.slice(0, 8)], PNG_SIGNATURE);
			assert.ok(asset.data.length > 0 && asset.data.length <= 4096);
			const text = new TextDecoder().decode(asset.data);
			assert.doesNotMatch(text, /https?:\/\//i);
		}
	}
	const lookup = service.lookupPlayer(
		create(LookupPlayerRequestSchema, { query: 'Alex', includeSkin: true })
	);
	assert.deepEqual([...(lookup.skin?.data.slice(0, 8) ?? [])], PNG_SIGNATURE);
	assert.ok((lookup.skin?.data.length ?? 0) <= 4096);

	const asset = (kind: string) =>
		service.getPlayerSkin(
			create(GetPlayerSkinRequestSchema, {
				identityKey: 'demo_alex',
				skinRef: 'demo-skin-demo_alex',
				kind,
				serverId: 'demo-server-vanilla'
			})
		).asset;
	const skin = asset('skin');
	const cape = asset('cape');
	const face = asset('face');
	const portrait = asset('portrait');
	assert.ok(skin && cape && face && portrait);
	assert.notDeepEqual([...cape.data], [...skin.data], 'cape is not the skin texture');
	assert.notDeepEqual([...cape.data], [...face.data], 'cape is not the face');
	assert.notDeepEqual([...cape.data], [...portrait.data], 'cape is not the portrait');
	assert.throws(
		() => asset('hat'),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument,
		'unknown skin kinds never fall back to a face'
	);
	assert.throws(
		() => asset(''),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument,
		'a missing skin kind is not silently accepted'
	);
});

test('mutating player procedures refuse with a specific public-demo sentence', async () => {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoPlayers(runtime);
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === PlayerService.typeName);
	assert.ok(registration);
	const service = registration.implementation as unknown as DemoPlayerService;
	const transport = createRouterTransport((router) => {
		router.service(
			PlayerService,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	});
	const client = createClient(PlayerService, transport);

	const refusals = [
		{
			method: 'kickPlayer',
			message: 'Kicking players is unavailable in the public demo; no player was changed.',
			call: () =>
				client.kickPlayer(
					create(KickPlayerRequestSchema, {
						serverId: 'demo-server-vanilla',
						identityKey: 'demo_alex'
					})
				)
		},
		{
			method: 'banPlayer',
			message: 'Banning players is unavailable in the public demo; no ban was recorded.',
			call: () =>
				client.banPlayer(
					create(BanPlayerRequestSchema, {
						serverId: 'demo-server-vanilla',
						identityKey: 'demo_bren'
					})
				)
		},
		{
			method: 'pardonPlayer',
			message: 'Pardoning players is unavailable in the public demo; no ban was lifted.',
			call: () =>
				client.pardonPlayer(
					create(PardonPlayerRequestSchema, {
						serverId: 'demo-server-vanilla',
						identityKey: 'demo_bren'
					})
				)
		},
		{
			method: 'setOperator',
			message:
				'Changing operator status is unavailable in the public demo; no permission was changed.',
			call: () =>
				client.setOperator(
					create(SetOperatorRequestSchema, {
						serverId: 'demo-server-vanilla',
						identityKey: 'demo_alex',
						remove: false
					})
				)
		},
		{
			method: 'setWhitelistEntry',
			message:
				'Changing the allowlist is unavailable in the public demo; no allowlist entry was changed.',
			call: () =>
				client.setWhitelistEntry(
					create(SetWhitelistEntryRequestSchema, {
						serverId: 'demo-server-vanilla',
						playerQuery: 'NewName'
					})
				)
		},
		{
			method: 'bulkPlayerAction',
			message: 'Bulk player actions are unavailable in the public demo; no player was changed.',
			call: () =>
				client.bulkPlayerAction(
					create(BulkPlayerActionRequestSchema, { serverId: 'demo-server-vanilla', kind: 'ban' })
				)
		},
		{
			method: 'undoPlayerAction',
			message: 'Undoing player actions is unavailable in the public demo; nothing was changed.',
			call: () =>
				client.undoPlayerAction(
					create(UndoPlayerActionRequestSchema, {
						serverId: 'demo-server-vanilla',
						undoToken: 'demo-token'
					})
				)
		},
		{
			method: 'refreshPlayerSkin',
			message:
				'Refreshing player skins is unavailable in the public demo; no external profile was contacted.',
			call: () =>
				client.refreshPlayerSkin(
					create(RefreshPlayerSkinRequestSchema, {
						serverId: 'demo-server-vanilla',
						identityKey: 'demo_alex'
					})
				)
		}
	];

	const before = summarySnapshot(service);
	for (const { method, message, call } of refusals) {
		await assert.rejects(call, (error: unknown) => {
			assert.ok(error instanceof ConnectError, `${method} rejects with a ConnectError`);
			assert.equal(error.code, Code.FailedPrecondition, `${method} refuses, not Unimplemented`);
			assert.equal(error.rawMessage, message, `${method} uses the bounded demo sentence`);
			return true;
		});
	}
	assert.deepEqual(summarySnapshot(service), before, 'refusals leave the player roster unchanged');

	const implemented = runtime
		.properties()
		.services.find((entry) => entry.typeName === PlayerService.typeName)?.implemented;
	for (const { method } of refusals) {
		assert.ok(implemented?.includes(method), `${method} is mounted as a typed refusal`);
	}
});

test('player reads, deep data and bundled skins are isolated between demo visitors', () => {
	const runtimeA = new PublicDemoRuntime();
	const runtimeB = new PublicDemoRuntime();
	registerPublicDemoPlayers(runtimeA);
	registerPublicDemoPlayers(runtimeB);
	const serviceA = playerImplementation(runtimeA);
	const serviceB = playerImplementation(runtimeB);

	const first = serviceA.listPlayers(create(ListPlayersRequestSchema, { sortBy: 'name' }));
	const firstB = serviceB.listPlayers(create(ListPlayersRequestSchema, { sortBy: 'name' }));
	assert.notEqual(first.players, firstB.players);
	const original = first.players[0]?.ref?.name;
	assert.ok(original);
	if (first.players[0]?.ref) first.players[0].ref.name = 'tampered';

	const reread = serviceA.listPlayers(create(ListPlayersRequestSchema, { sortBy: 'name' }));
	assert.notEqual(reread.players[0]?.ref?.name, 'tampered');
	assert.equal(reread.players[0]?.ref?.name, original);
	assert.equal(
		serviceB.listPlayers(create(ListPlayersRequestSchema, { sortBy: 'name' })).players[0]?.ref
			?.name,
		original
	);

	const readSkin = (service: DemoPlayerService, kind: string) =>
		service.getPlayerSkin(
			create(GetPlayerSkinRequestSchema, {
				identityKey: 'demo_alex',
				skinRef: 'demo-skin-demo_alex',
				kind,
				serverId: 'demo-server-vanilla'
			})
		).asset;
	const readDetail = (service: DemoPlayerService) =>
		service.getPlayer(
			create(GetPlayerRequestSchema, {
				identityKey: 'demo_alex',
				serverId: 'demo-server-vanilla'
			})
		).detail;
	const readAdvancements = (service: DemoPlayerService) =>
		service.getPlayerDeepData(
			create(GetPlayerDeepDataRequestSchema, {
				identityKey: 'demo_alex',
				serverId: 'demo-server-vanilla',
				kind: 'advancements'
			})
		).fields;

	const skinA = readSkin(serviceA, 'face');
	assert.ok(skinA);
	skinA.data[0] = 0;
	assert.equal(readSkin(serviceB, 'face')?.data[0], PNG_SIGNATURE[0]);
	assert.equal(readSkin(serviceA, 'face')?.data[0], PNG_SIGNATURE[0]);

	const capeA = readSkin(serviceA, 'cape');
	assert.ok(capeA);
	capeA.data[0] = 0;
	assert.equal(readSkin(serviceB, 'cape')?.data[0], PNG_SIGNATURE[0]);
	assert.equal(readSkin(serviceA, 'cape')?.data[0], PNG_SIGNATURE[0]);

	const detailA = readDetail(serviceA);
	const detailB = readDetail(serviceB);
	assert.notEqual(detailA, detailB);
	const detailName = detailA?.ref?.name;
	assert.ok(detailName);
	if (detailA?.ref) detailA.ref.name = 'tampered-detail';
	assert.equal(readDetail(serviceA)?.ref?.name, detailName);
	assert.equal(readDetail(serviceB)?.ref?.name, detailName);

	const advancementsA = readAdvancements(serviceA);
	const advancementsB = readAdvancements(serviceB);
	assert.notEqual(advancementsA, advancementsB);
	const advancementValue = advancementsA[0]?.value;
	assert.ok(advancementValue);
	advancementsA[0].value = 'tampered-advancement';
	assert.equal(readAdvancements(serviceA)[0]?.value, advancementValue);
	assert.equal(readAdvancements(serviceB)[0]?.value, advancementValue);

	runtimeA.reset();
	assert.ok(
		serviceA.listPlayers(create(ListPlayersRequestSchema, {})).players.length > 0,
		'a reset visitor keeps its read-only player directory'
	);
	assert.ok(
		serviceB.listPlayers(create(ListPlayersRequestSchema, {})).players.length > 0,
		'resetting one demo visitor must not clear another'
	);
	assert.ok(readDetail(serviceA)?.ref?.identityKey, 'detail reads survive a reset');
	assert.ok(readAdvancements(serviceA).length > 0, 'deep advancement reads survive a reset');
	assert.deepEqual(
		[...(readSkin(serviceA, 'cape')?.data.slice(0, 8) ?? [])],
		PNG_SIGNATURE,
		'cape reads survive a reset'
	);
});
