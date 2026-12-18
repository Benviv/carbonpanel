// SPDX-License-Identifier: MPL-2.0
// Package-local contract tests for the synthetic demo fleet. These exercise
// the same typed handler methods a Connect adapter will mount.

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	ClearServerLogsRequestSchema,
	CreateServerRequestSchema,
	DeepSleepServerRequestSchema,
	DeleteServerRequestSchema,
	GetNextAvailablePortRequestSchema,
	GetServerLogsRequestSchema,
	GetServerRequestSchema,
	ListServerPlayersRequestSchema,
	ListServersRequestSchema,
	PauseServerRequestSchema,
	RecreateServerRequestSchema,
	RestartServerRequestSchema,
	SendCommandRequestSchema,
	StartServerRequestSchema,
	StopServerRequestSchema,
	UpdateServerRequestSchema
} from '../../proto/carbonpanel/v1/server_pb';
import {
	GetNodeRequestSchema,
	ListNodesRequestSchema,
	NodeStatus,
	PingNodeRequestSchema
} from '../../proto/carbonpanel/v1/node_pb';
import { ModLoader, ServerStatus } from '../../proto/carbonpanel/v1/common_pb';
import { createDemoFleet } from './index';
import type { DemoFleetEvent } from './types';

function isCode(code: Code) {
	return (error: unknown) => error instanceof ConnectError && error.code === code;
}

test('the package has no network, storage, timer or randomness access', () => {
	const directory = dirname(fileURLToPath(import.meta.url));
	const forbidden = [
		'fetch(',
		'new WebSocket',
		'localStorage',
		'sessionStorage',
		'Date.now',
		'Math.random',
		'setTimeout(',
		'setInterval('
	];
	for (const file of ['fleet.ts', 'seed.ts', 'types.ts', 'index.ts']) {
		const source = readFileSync(join(directory, file), 'utf8');
		for (const token of forbidden) {
			assert.equal(source.includes(token), false, `${file} must not contain ${token}`);
		}
	}
});

test('seed is deterministic and derives node stats from the same fleet state', () => {
	const fleet = createDemoFleet();
	const nodes = fleet.nodeService.listNodes(create(ListNodesRequestSchema)).nodes;
	assert.deepEqual(
		nodes.map((node) => node.id),
		['demo-node-local', 'demo-node-edge']
	);
	assert.equal(nodes[0].status, NodeStatus.ONLINE);
	assert.equal(nodes[0].isLocal, true);
	assert.equal(nodes[0].serverCount, 2);
	assert.equal(nodes[0].runningCount, 1);
	assert.equal(nodes[0].allocatedMemoryMb, 6144n);
	assert.equal(nodes[0].availableMemoryMb, 10240n);
	assert.equal(nodes[1].serverCount, 1);
	assert.equal(nodes[1].runningCount, 0);
	assert.equal(nodes[1].allocatedMemoryMb, 6144n);
	assert.equal(nodes[1].availableMemoryMb, 2048n);

	const servers = fleet.serverService.listServers(create(ListServersRequestSchema)).servers;
	assert.deepEqual(
		servers.map((server) => server.name),
		['Demo Vanilla', 'Demo Paper', 'Demo Modded']
	);
	assert.deepEqual(
		servers.map((server) => server.status),
		[ServerStatus.RUNNING, ServerStatus.STOPPED, ServerStatus.STOPPED]
	);
	assert.deepEqual(
		servers.map((server) => server.modLoader),
		[ModLoader.VANILLA, ModLoader.PAPER, ModLoader.NEOFORGE]
	);
	assert.equal(servers[0].playersOnline, 3);
	assert.deepEqual(servers[0].playerSample, ['Alex', 'River', 'Sam']);
	assert.equal(servers[0].nodeId, 'demo-node-local');
	assert.equal(servers[2].nodeId, 'demo-node-edge');
	assert.equal(servers[2].loaderVersion, '21.1.84');
	assert.ok(fleet.state.logs('demo-server-vanilla').length >= 6);
});

test('two fleets keep independent state', () => {
	const first = createDemoFleet();
	const second = createDemoFleet();

	first.serverService.startServer(
		create(StartServerRequestSchema, { id: 'demo-server-paper', requestId: 'first-start' })
	);

	assert.equal(first.state.server('demo-server-paper')?.status, ServerStatus.RUNNING);
	assert.equal(second.state.server('demo-server-paper')?.status, ServerStatus.STOPPED);
	assert.equal(first.state.revision() > second.state.revision(), true);
});

test('start, stop, pause, deep sleep and restart update one shared record', () => {
	const fleet = createDemoFleet();
	assert.equal(
		fleet.serverService.startServer(
			create(StartServerRequestSchema, { id: 'demo-server-paper', requestId: 'start-paper' })
		).status,
		'starting'
	);
	let paper = fleet.state.server('demo-server-paper');
	assert.equal(paper?.status, ServerStatus.RUNNING);
	assert.equal(paper?.tps, 20);
	assert.ok((paper?.lastStarted?.seconds ?? 0n) > 0n);

	fleet.serverService.pauseServer(
		create(PauseServerRequestSchema, { id: 'demo-server-paper', requestId: 'pause-paper' })
	);
	paper = fleet.state.server('demo-server-paper');
	assert.equal(paper?.status, ServerStatus.PAUSED);
	assert.equal(paper?.cpuPercent, 0);
	assert.equal(paper?.playersOnline, 0);

	fleet.serverService.startServer(
		create(StartServerRequestSchema, { id: 'demo-server-paper', requestId: 'resume-paper' })
	);
	assert.equal(fleet.state.server('demo-server-paper')?.status, ServerStatus.RUNNING);

	assert.equal(
		fleet.serverService.deepSleepServer(
			create(DeepSleepServerRequestSchema, {
				id: 'demo-server-paper',
				requestId: 'sleep-paper'
			})
		).status,
		'deepsleep'
	);
	paper = fleet.state.server('demo-server-paper');
	assert.equal(paper?.status, ServerStatus.DEEPSLEEP);
	assert.equal(paper?.memoryUsage, 0n);
	assert.equal(paper?.playersOnline, 0);

	assert.equal(
		fleet.serverService.restartServer(
			create(RestartServerRequestSchema, { id: 'demo-server-paper', requestId: 'restart-paper' })
		).status,
		'restarting'
	);
	assert.equal(fleet.state.server('demo-server-paper')?.status, ServerStatus.RUNNING);

	assert.equal(
		fleet.serverService.stopServer(
			create(StopServerRequestSchema, { id: 'demo-server-paper', requestId: 'stop-paper' })
		).status,
		'stopped'
	);
	paper = fleet.state.server('demo-server-paper');
	assert.equal(paper?.status, ServerStatus.STOPPED);
	assert.equal(paper?.tps, 0);
	assert.equal(paper?.memoryUsage, 0n);
	assert.ok(paper?.containerId, 'a stopped demo server still owns its synthetic container');
});

test('create returns the normal stopped/running shape and refuses bad input', () => {
	const fleet = createDemoFleet();
	const created = fleet.serverService.createServer(
		create(CreateServerRequestSchema, {
			name: 'Demo Created',
			description: 'Created by the package test.',
			mcVersion: '1.21.1',
			modLoader: ModLoader.PAPER,
			port: 25_568,
			memory: 1024,
			maxPlayers: 4,
			nodeId: 'demo-node-local',
			requestId: 'create-one'
		})
	).server;

	assert.equal(created?.status, ServerStatus.STOPPED);
	assert.equal(created?.containerId, 'demo-container-created-1');
	assert.equal(created?.nodeId, 'demo-node-local');
	assert.equal(created?.tpsCommand, 'tps');
	assert.equal(fleet.serverService.listServers(create(ListServersRequestSchema)).servers.length, 4);
	assert.equal(fleet.state.nodes()[0].allocatedMemoryMb, 7168n);

	const replay = fleet.serverService.createServer(
		create(CreateServerRequestSchema, {
			name: 'Demo Created',
			mcVersion: '1.21.1',
			port: 25_568,
			requestId: 'create-one'
		})
	).server;
	assert.equal(replay?.id, created?.id);
	assert.equal(fleet.serverService.listServers(create(ListServersRequestSchema)).servers.length, 4);

	assert.throws(
		() =>
			fleet.serverService.createServer(
				create(CreateServerRequestSchema, {
					name: 'Port Clash',
					mcVersion: '1.21.1',
					port: 25_568,
					requestId: 'create-port-clash'
				})
			),
		isCode(Code.InvalidArgument)
	);
	assert.throws(
		() =>
			fleet.serverService.createServer(
				create(CreateServerRequestSchema, {
					name: 'No Node',
					mcVersion: '1.21.1',
					port: 25_569,
					nodeId: 'missing-node'
				})
			),
		isCode(Code.NotFound)
	);
	assert.throws(
		() =>
			fleet.serverService.createServer(
				create(CreateServerRequestSchema, {
					name: 'Too Large',
					mcVersion: '1.21.1',
					port: 25_570,
					memory: 20_000,
					nodeId: 'demo-node-local'
				})
			),
		isCode(Code.ResourceExhausted)
	);
	assert.throws(
		() =>
			fleet.serverService.createServer(
				create(CreateServerRequestSchema, {
					name: '',
					mcVersion: '1.21.1',
					port: 25_571
				})
			),
		isCode(Code.InvalidArgument)
	);

	assert.equal(
		fleet.serverService.startServer(
			create(StartServerRequestSchema, { id: created!.id, requestId: 'start-created' })
		).status,
		'starting'
	);
	assert.equal(fleet.state.server(created!.id)?.status, ServerStatus.RUNNING);
});

test('UpdateServer applies editable metadata and reads back through GetServer and ListServers', () => {
	const fleet = createDemoFleet();
	const before = fleet.serverService.getServer(
		create(GetServerRequestSchema, { id: 'demo-server-paper' })
	).server;
	const beforeUpdatedAt = before?.updatedAt;

	const updated = fleet.serverService.updateServer(
		create(UpdateServerRequestSchema, {
			id: 'demo-server-paper',
			name: '  Renamed Paper  ',
			description: 'Updated by the overview editor.'
		})
	).server;

	assert.equal(updated?.id, 'demo-server-paper');
	assert.equal(updated?.name, 'Renamed Paper');
	assert.equal(updated?.description, 'Updated by the overview editor.');
	assert.notDeepEqual(updated?.updatedAt, beforeUpdatedAt, 'a save advances updatedAt');
	assert.ok(updated?.updatedAt, 'the read-back carries the new timestamp');

	const readBack = fleet.serverService.getServer(
		create(GetServerRequestSchema, { id: 'demo-server-paper' })
	).server;
	assert.equal(readBack?.name, 'Renamed Paper');
	assert.equal(readBack?.description, 'Updated by the overview editor.');
	assert.deepEqual(readBack?.updatedAt, updated?.updatedAt);

	const listed = fleet.serverService
		.listServers(create(ListServersRequestSchema))
		.servers.find((entry) => entry.id === 'demo-server-paper');
	assert.equal(listed?.name, 'Renamed Paper');
	assert.equal(listed?.description, 'Updated by the overview editor.');
	assert.deepEqual(listed?.updatedAt, updated?.updatedAt);
});

test('UpdateServer keeps unknown servers NotFound and refuses invalid or unsupported edits', () => {
	const fleet = createDemoFleet();
	assert.throws(
		() =>
			fleet.serverService.updateServer(
				create(UpdateServerRequestSchema, { id: 'missing-server', name: 'Nope' })
			),
		isCode(Code.NotFound)
	);
	assert.throws(
		() =>
			fleet.serverService.updateServer(
				create(UpdateServerRequestSchema, { id: 'demo-server-paper', name: '   ' })
			),
		isCode(Code.InvalidArgument)
	);
	assert.throws(
		() =>
			fleet.serverService.updateServer(
				create(UpdateServerRequestSchema, { id: 'demo-server-paper' })
			),
		isCode(Code.InvalidArgument)
	);

	// Runtime fields are rejected instead of being accepted as a no-op save.
	assert.throws(
		() =>
			fleet.serverService.updateServer(
				create(UpdateServerRequestSchema, { id: 'demo-server-paper', memory: 8192 })
			),
		isCode(Code.Unimplemented)
	);
	assert.equal(fleet.state.server('demo-server-paper')?.name, 'Demo Paper');
	assert.equal(fleet.state.server('demo-server-paper')?.memory, 4096);
});

test('applyRuntimePatch refuses fractional memory as a typed error', () => {
	const fleet = createDemoFleet();
	assert.throws(
		() => fleet.applyRuntimePatch('demo-server-paper', { memory: 4096.5 }),
		isCode(Code.InvalidArgument)
	);
	assert.throws(
		() => fleet.applyRuntimePatch('demo-server-paper', { memory: 0 }),
		isCode(Code.InvalidArgument)
	);
	assert.equal(fleet.state.server('demo-server-paper')?.memory, 4096);
});

test('lifecycle and console refusals use typed Connect codes', () => {
	const fleet = createDemoFleet();
	assert.throws(
		() =>
			fleet.serverService.pauseServer(
				create(PauseServerRequestSchema, { id: 'demo-server-paper', requestId: 'pause-stopped' })
			),
		isCode(Code.FailedPrecondition)
	);
	assert.throws(
		() =>
			fleet.serverService.deepSleepServer(
				create(DeepSleepServerRequestSchema, {
					id: 'demo-server-paper',
					requestId: 'sleep-stopped'
				})
			),
		isCode(Code.FailedPrecondition)
	);
	assert.throws(
		() => fleet.serverService.getServer(create(GetServerRequestSchema, { id: 'missing' })),
		isCode(Code.NotFound)
	);
	assert.throws(
		() =>
			fleet.serverService.sendCommand(
				create(SendCommandRequestSchema, { id: 'demo-server-paper', command: 'list' })
			),
		isCode(Code.FailedPrecondition)
	);
	assert.throws(
		() =>
			fleet.serverService.sendCommand(
				create(SendCommandRequestSchema, { id: 'demo-server-vanilla', command: '   ' })
			),
		isCode(Code.InvalidArgument)
	);
	assert.throws(
		() =>
			fleet.serverService.clearServerLogs(create(ClearServerLogsRequestSchema, { id: 'missing' })),
		isCode(Code.NotFound)
	);
});

test('console allowlist, log snapshot and command result events share one state', () => {
	const fleet = createDemoFleet();
	const lifecycleEvents: DemoFleetEvent[] = [];
	fleet.events.subscribe((event) => lifecycleEvents.push(event));
	fleet.serverService.startServer(
		create(StartServerRequestSchema, { id: 'demo-server-paper', requestId: 'event-start' })
	);
	assert.ok(lifecycleEvents.some((event) => event.type === 'metrics'));
	assert.ok(lifecycleEvents.some((event) => event.type === 'log'));

	const events: DemoFleetEvent[] = [];
	const unsubscribe = fleet.events.subscribeLogs('demo-server-vanilla', 4, (event) =>
		events.push(event)
	);

	assert.equal(events[0].type, 'logs');
	if (events[0].type === 'logs') {
		assert.equal(events[0].source, 'snapshot');
		assert.equal(events[0].logs.length, 4);
	}

	const listed = fleet.serverService.sendCommand(
		create(SendCommandRequestSchema, { id: 'demo-server-vanilla', command: 'list' })
	);
	assert.equal(listed.success, true);
	assert.match(listed.output, /There are 3 of a max of 10 players online: Alex, River, Sam/);

	const said = fleet.serverService.sendCommand(
		create(SendCommandRequestSchema, { id: 'demo-server-vanilla', command: 'say Hello demo' })
	);
	assert.equal(said.success, true);
	assert.equal(said.output, '[Server] Hello demo');

	const refused = fleet.serverService.sendCommand(
		create(SendCommandRequestSchema, { id: 'demo-server-vanilla', command: 'op Alex' })
	);
	assert.equal(refused.success, false);
	assert.match(refused.error, /not available in this demo/);

	assert.ok(events.some((event) => event.type === 'commandResult' && event.success));
	assert.ok(events.some((event) => event.type === 'commandResult' && !event.success));
	assert.ok(events.some((event) => event.type === 'log' && event.log.isCommand));
	assert.ok(
		fleet.state.logs('demo-server-vanilla').some((entry) => entry.message === '[Server] Hello demo')
	);

	fleet.serverService.clearServerLogs(
		create(ClearServerLogsRequestSchema, { id: 'demo-server-vanilla' })
	);
	assert.equal(
		fleet.serverService.getServerLogs(
			create(GetServerLogsRequestSchema, { id: 'demo-server-vanilla', tail: 100 })
		).logs.length,
		0
	);
	assert.ok(events.some((event) => event.type === 'logs' && event.source === 'clear'));
	unsubscribe();
});

test('recreate replaces the container and resets that log stream', () => {
	const fleet = createDemoFleet();
	const before = fleet.state.server('demo-server-vanilla');
	const events: DemoFleetEvent[] = [];
	const stopListening = fleet.events.subscribe((event) => events.push(event));

	assert.equal(
		fleet.serverService.recreateServer(
			create(RecreateServerRequestSchema, { id: 'demo-server-vanilla' })
		).status,
		'recreated'
	);
	const after = fleet.state.server('demo-server-vanilla');
	assert.notEqual(after?.containerId, before?.containerId);
	assert.equal(after?.status, ServerStatus.RUNNING);
	assert.equal(fleet.state.logs('demo-server-vanilla').length, 2);
	assert.ok(events.some((event) => event.type === 'logs' && event.source === 'clear'));
	stopListening();
});

test('metrics, player reads and node ping stay consistent with state', () => {
	const fleet = createDemoFleet();
	const stats = fleet.state.metrics('demo-server-vanilla');
	assert.equal(stats?.status, ServerStatus.RUNNING);
	assert.equal(stats?.memoryUsageMb, 1536n);
	assert.equal(stats?.playersOnline, 3);
	assert.equal(stats?.tps, 20);
	assert.ok(stats?.observedAt);

	const players = fleet.serverService.listServerPlayers(
		create(ListServerPlayersRequestSchema, { serverId: 'demo-server-vanilla' })
	);
	assert.deepEqual(players.players, ['Alex', 'River', 'Sam']);
	assert.equal(players.onlineCount, 3);
	assert.equal(
		fleet.serverService.listServerPlayers(
			create(ListServerPlayersRequestSchema, { serverId: 'demo-server-paper' })
		).onlineCount,
		0
	);

	assert.equal(
		fleet.nodeService.pingNode(create(PingNodeRequestSchema, { id: 'demo-node-local' })).success,
		true
	);
	assert.equal(
		fleet.nodeService.pingNode(create(PingNodeRequestSchema, { id: 'demo-node-edge' })).latencyMs,
		18n
	);
	assert.equal(
		fleet.serverService.getNextAvailablePort(create(GetNextAvailablePortRequestSchema)).port,
		25_568
	);
});

test('delete removes only that server and reset restores the documented seed', () => {
	const fleet = createDemoFleet();
	const created = fleet.serverService.createServer(
		create(CreateServerRequestSchema, {
			name: 'Temporary',
			mcVersion: '1.21.1',
			port: 25_568,
			nodeId: 'demo-node-local'
		})
	).server!;
	const events: DemoFleetEvent[] = [];
	fleet.events.subscribe((event) => events.push(event));
	const generation = fleet.state.generation();

	fleet.serverService.deleteServer(create(DeleteServerRequestSchema, { id: created.id }));
	assert.equal(fleet.serverService.listServers(create(ListServersRequestSchema)).servers.length, 3);
	assert.equal(fleet.state.server(created.id), undefined);
	assert.equal(fleet.state.nodes()[0].allocatedMemoryMb, 6144n);

	fleet.serverService.startServer(
		create(StartServerRequestSchema, { id: 'demo-server-paper', requestId: 'before-reset' })
	);
	assert.equal(fleet.state.server('demo-server-paper')?.status, ServerStatus.RUNNING);

	fleet.reset();
	assert.equal(fleet.state.generation(), generation + 1);
	assert.equal(fleet.serverService.listServers(create(ListServersRequestSchema)).servers.length, 3);
	assert.equal(fleet.state.server('demo-server-paper')?.status, ServerStatus.STOPPED);
	assert.equal(fleet.state.server(created.id), undefined);
	assert.ok(events.some((event) => event.type === 'reset'));
	assert.ok(fleet.state.logs('demo-server-vanilla').length >= 6);
});

test('unknown node and server reads refuse with NotFound', () => {
	const fleet = createDemoFleet();
	assert.throws(
		() => fleet.nodeService.getNode(create(GetNodeRequestSchema, { id: 'missing' })),
		isCode(Code.NotFound)
	);
	assert.throws(
		() => fleet.nodeService.pingNode(create(PingNodeRequestSchema, { id: 'missing' })),
		isCode(Code.NotFound)
	);
	assert.equal(fleet.state.logs('missing').length, 0);
	assert.equal(fleet.state.metrics('missing'), undefined);
});
