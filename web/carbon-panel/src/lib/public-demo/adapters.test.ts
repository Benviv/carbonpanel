// SPDX-License-Identifier: MPL-2.0
// Combined registration contract for the OSS-516/519/520 demo adapters. Each
// slice registers its generated service subset on one runtime and the local
// socket reads the same fleet model.
import test from 'node:test';
import assert from 'node:assert/strict';
import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import { ServerStatus } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	GetServerRequestSchema,
	StartServerRequestSchema
} from '$lib/proto/carbonpanel/v1/server_pb';
import { GetServerConfigRequestSchema } from '$lib/proto/carbonpanel/v1/config_pb';
import {
	ListDatapacksRequestSchema,
	SearchDatapacksRequestSchema
} from '$lib/proto/carbonpanel/v1/datapack_pb';
import {
	BindWorldRequestSchema,
	ListBindingsRequestSchema,
	ListWorldEntriesRequestSchema,
	UnbindWorldRequestSchema
} from '$lib/proto/carbonpanel/v1/world_pb';
import { ListWorldViewTargetsRequestSchema } from '$lib/proto/carbonpanel/v1/worldview_pb';
import {
	AuthMessageSchema,
	CommandMessageSchema,
	SubscribeMessageSchema,
	WSMessageType,
	WebSocketClientMessageSchema,
	WebSocketServerMessageSchema,
	type WebSocketClientMessage,
	type WebSocketServerMessage
} from '$lib/proto/carbonpanel/v1/websocket_pb';
import { PublicDemoRuntime } from './runtime';
import { registerPublicDemoFleet } from './fleet/register';
import { registerPublicDemoSettings } from './settings/register';
import { registerPublicDemoContent } from './content/register';
import { registerPublicDemoProxy } from './proxy/register';
import { registerPublicDemoPlayers } from './players/register';
import { registerPublicDemoStudio } from './studio/register';
import { LocalDemoSocket } from './socket';

function registered(runtime: PublicDemoRuntime, typeName: string) {
	return runtime.getServiceRegistrations().find((entry) => entry.service.typeName === typeName);
}

function implementation(runtime: PublicDemoRuntime, typeName: string) {
	const registration = registered(runtime, typeName);
	assert.ok(registration, `${typeName} is registered`);
	return registration.implementation as Record<string, (...args: unknown[]) => unknown>;
}

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	registerPublicDemoContent(runtime);
	registerPublicDemoProxy(runtime);
	registerPublicDemoPlayers(runtime);
	registerPublicDemoStudio(runtime);
	return runtime;
}

test('every slice registers its services and methods on the demo runtime', async () => {
	const runtime = combinedRuntime();
	const properties = runtime.properties();
	assert.deepEqual(properties.counts, { nodes: 2, servers: 3, running: 1 });
	const byName = new Map(properties.services.map((service) => [service.typeName, service]));

	const expected: Array<[string, string]> = [
		['carbonpanel.v1.NodeService', 'pingNode'],
		['carbonpanel.v1.ServerService', 'startServer'],
		['carbonpanel.v1.MinecraftService', 'getMinecraftVersions'],
		['carbonpanel.v1.ModpackService', 'searchModpacks'],
		['carbonpanel.v1.ModpackService', 'getIndexerStatus'],
		['carbonpanel.v1.UploadService', 'initUpload'],
		['carbonpanel.v1.ConfigService', 'getServerConfig'],
		['carbonpanel.v1.TaskService', 'listTasks'],
		['carbonpanel.v1.DatapackService', 'searchDatapacks'],
		['carbonpanel.v1.ModBrowseService', 'searchMods'],
		['carbonpanel.v1.FileService', 'listFiles'],
		['carbonpanel.v1.BackupService', 'listBackups'],
		['carbonpanel.v1.ActivityService', 'listActivityLogs'],
		['carbonpanel.v1.ModuleService', 'listModules'],
		['carbonpanel.v1.ModService', 'listMods'],
		['carbonpanel.v1.OperationService', 'listOperations'],
		['carbonpanel.v1.WorldService', 'listWorldEntries'],
		['carbonpanel.v1.WorldViewService', 'listWorldViewTargets'],
		['carbonpanel.v1.ProxyService', 'getProxyStatus'],
		['carbonpanel.v1.PlayerService', 'listPlayers']
	];
	for (const [typeName, method] of expected) {
		const service = byName.get(typeName);
		assert.ok(service, `${typeName} is registered`);
		assert.ok(service.implemented.includes(method), `${typeName}.${method} is registered`);
	}

	// Mutations stay absent rather than becoming generic successes.
	const fileService = byName.get('carbonpanel.v1.FileService');
	assert.ok(fileService);
	assert.deepEqual(fileService.implemented.sort(), ['getFile', 'listFiles']);
	const modBrowse = byName.get('carbonpanel.v1.ModBrowseService');
	assert.ok(modBrowse);
	assert.ok(!modBrowse.implemented.includes('installMods'));

	const server = implementation(runtime, 'carbonpanel.v1.ServerService');
	const started = (await server.startServer(
		create(StartServerRequestSchema, { id: 'demo-server-paper' })
	)) as { status: string };
	assert.equal(started.status, 'starting');

	const minecraft = implementation(runtime, 'carbonpanel.v1.MinecraftService');
	const versions = (await minecraft.getMinecraftVersions({})) as {
		versions: Array<{ id: string }>;
		latest: string;
	};
	assert.ok(versions.versions.length >= 3);
	assert.equal(versions.latest, versions.versions[0]?.id);
	const loaders = (await minecraft.getModLoaders({})) as {
		modloaders: Array<{ name: string }>;
	};
	assert.ok(loaders.modloaders.some((loader) => loader.name === 'fabric'));
	const builds = (await minecraft.getLoaderVersions({
		loader: 'fabric',
		mcVersion: versions.latest
	})) as { versions: string[] };
	assert.ok(builds.versions.length >= 1);

	const modpacks = implementation(runtime, 'carbonpanel.v1.ModpackService');
	const library = (await modpacks.searchModpacks({
		query: '',
		page: 1,
		pageSize: 10
	})) as { modpacks: Array<{ id: string; name: string; indexer: string }>; total: number };
	assert.equal(library.total, 1);
	assert.equal(library.modpacks[0]?.name, 'Atlas Expedition');
	// The synthetic preset is not credited to a real provider.
	assert.equal(library.modpacks[0]?.indexer, 'demo');
	const packVersions = (await modpacks.getModpackVersions({
		id: library.modpacks[0]!.id
	})) as { versions: Array<{ id: string; gameVersions: string[] }> };
	assert.ok(packVersions.versions[0]?.gameVersions.includes('1.21.1'));

	const config = implementation(runtime, 'carbonpanel.v1.ConfigService');
	const edited = (await config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'demo-server-vanilla' })
	)) as { categories: unknown[] };
	assert.ok(edited.categories.length > 0);

	const datapacks = implementation(runtime, 'carbonpanel.v1.DatapackService');
	const found = (await datapacks.searchDatapacks(
		create(SearchDatapacksRequestSchema, {
			query: 'terrain',
			gameVersion: '1.21.1',
			limit: 10,
			offset: 0
		})
	)) as { totalCount: number };
	assert.equal(found.totalCount, 1);

	const world = implementation(runtime, 'carbonpanel.v1.WorldService');
	const entries = (await world.listWorldEntries(create(ListWorldEntriesRequestSchema, {}))) as {
		entries: unknown[];
	};
	assert.ok(entries.entries.length >= 2);

	const worldView = implementation(runtime, 'carbonpanel.v1.WorldViewService');
	const targets = (await worldView.listWorldViewTargets(
		create(ListWorldViewTargetsRequestSchema, {})
	)) as { targets: unknown[] };
	assert.ok(targets.targets.length >= 1);

	const proxy = implementation(runtime, 'carbonpanel.v1.ProxyService');
	const proxyStatus = (await proxy.getProxyStatus({})) as {
		enabled: boolean;
		listeners: unknown[];
	};
	assert.equal(proxyStatus.enabled, false);
	assert.deepEqual(proxyStatus.listeners, []);

	// Reset restores the fleet while leaving the registrations mounted.
	runtime.reset();
	const detail = (await server.getServer(
		create(GetServerRequestSchema, { id: 'demo-server-paper' })
	)) as { server?: { status: ServerStatus } };
	assert.equal(detail.server?.status, ServerStatus.STOPPED);
	assert.ok(registered(runtime, 'carbonpanel.v1.ServerService'));
});

test('world bind/unbind read back through the registered WorldService', async () => {
	const runtime = combinedRuntime();
	const world = implementation(runtime, 'carbonpanel.v1.WorldService');

	const before = (await world.listBindings(
		create(ListBindingsRequestSchema, { serverId: 'demo-server-modded' })
	)) as { bindings: Array<{ revisionId: string }> };
	assert.equal(before.bindings.length, 0);

	const bound = (await world.bindWorld(
		create(BindWorldRequestSchema, {
			serverId: 'demo-server-modded',
			levelName: 'world',
			revisionId: 'rev-demo-atlas-2',
			window: 'now',
			requestId: 'adapter-bind'
		})
	)) as { outcome: string };
	assert.equal(bound.outcome, 'applied');

	const after = (await world.listBindings(
		create(ListBindingsRequestSchema, { serverId: 'demo-server-modded' })
	)) as { bindings: Array<{ revisionId: string }> };
	assert.equal(after.bindings.length, 1);
	assert.equal(after.bindings[0]?.revisionId, 'rev-demo-atlas-2');

	const unbound = (await world.unbindWorld(
		create(UnbindWorldRequestSchema, {
			serverId: 'demo-server-modded',
			levelName: 'world',
			requestId: 'adapter-unbind'
		})
	)) as { removed: boolean };
	assert.equal(unbound.removed, true);
	const empty = (await world.listBindings(
		create(ListBindingsRequestSchema, { serverId: 'demo-server-modded' })
	)) as { bindings: unknown[] };
	assert.equal(empty.bindings.length, 0);
});

test('content and settings fixtures use the canonical demo server IDs', async () => {
	const runtime = combinedRuntime();
	const datapacks = implementation(runtime, 'carbonpanel.v1.DatapackService');
	const installed = (await datapacks.listDatapacks(
		create(ListDatapacksRequestSchema, { serverId: 'demo-server-vanilla' })
	)) as { datapacks: Array<{ fileName: string }> };
	assert.ok(installed.datapacks.some((entry) => entry.fileName === 'terra-sample.zip'));

	const worldView = implementation(runtime, 'carbonpanel.v1.WorldViewService');
	const targets = (await worldView.listWorldViewTargets(
		create(ListWorldViewTargetsRequestSchema, {})
	)) as { targets: Array<{ serverId: string; nodeId: string }> };
	assert.ok(targets.targets.length >= 2);
	for (const target of targets.targets) {
		assert.match(target.serverId, /^demo-server-/);
		assert.equal(target.nodeId, 'demo-node-local');
	}
});

function send(socket: LocalDemoSocket, message: WebSocketClientMessage): void {
	socket.send(toBinary(WebSocketClientMessageSchema, message));
}

async function messages(
	socket: LocalDemoSocket,
	action: () => void
): Promise<WebSocketServerMessage[]> {
	const received: WebSocketServerMessage[] = [];
	socket.onmessage = (event) => {
		const data = (event as MessageEvent).data as ArrayBuffer;
		received.push(fromBinary(WebSocketServerMessageSchema, new Uint8Array(data)));
	};
	action();
	await Promise.resolve();
	return received;
}

test('the local socket reads the registered fleet model', async () => {
	const runtime = combinedRuntime();
	const socket = new LocalDemoSocket('/ws', runtime);
	await new Promise<void>((resolve) => {
		socket.onopen = () => resolve();
	});

	await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_AUTH,
				payload: { case: 'auth', value: create(AuthMessageSchema, { token: 'demo' }) }
			})
		)
	);

	const subscribed = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
				payload: {
					case: 'subscribe',
					value: create(SubscribeMessageSchema, { serverId: 'demo-server-vanilla', tail: 2 })
				}
			})
		)
	);
	assert.equal(subscribed[0]?.type, WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBED);
	const logs = subscribed.find((message) => message.type === WSMessageType.WS_MESSAGE_TYPE_LOGS);
	assert.equal(logs?.payload.case, 'logs');
	assert.equal(logs?.payload.case === 'logs' ? logs.payload.value.logs.length : 0, 2);

	const command = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_COMMAND,
				payload: {
					case: 'command',
					value: create(CommandMessageSchema, {
						serverId: 'demo-server-vanilla',
						command: 'say hello'
					})
				}
			})
		)
	);
	const result = command.find(
		(message) => message.type === WSMessageType.WS_MESSAGE_TYPE_COMMAND_RESULT
	);
	assert.equal(result?.payload.case, 'commandResult');
	assert.equal(
		result?.payload.case === 'commandResult' ? result.payload.value.success : false,
		true
	);
	socket.close();
});
