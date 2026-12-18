// SPDX-License-Identifier: MPL-2.0
// Deterministic seed for the public demo fleet. The values mirror the shape of
// the review stack (one running vanilla world, two stopped Paper/modded worlds)
// but are entirely synthetic: no real host, credential, container or network
// target is referenced.

import { create } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { NodeSchema, NodeStatus, type Node } from '../../proto/carbonpanel/v1/node_pb';
import {
	ModLoader,
	ServerSchema,
	ServerStatus,
	type Server
} from '../../proto/carbonpanel/v1/common_pb';
import { LogEntrySchema, type LogEntry } from '../../proto/carbonpanel/v1/server_pb';
import {
	DEMO_NODE_EDGE_ID,
	DEMO_NODE_LOCAL_ID,
	DEMO_SERVER_MODDED_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_VANILLA_ID
} from '../ids';

/** Fixed logical start. Every demo timestamp is an offset from this instant. */
export const DEMO_FLEET_EPOCH_MS = Date.UTC(2026, 11, 4, 12, 0, 0);
export const DEMO_MAX_LOG_LINES = 250;

export interface DemoServerRecord {
	server: Server;
	logs: LogEntry[];
}

export interface DemoFleetModel {
	nodes: Node[];
	servers: DemoServerRecord[];
	idempotency: Map<string, string>;
	nextServer: number;
	nextContainer: number;
	clockMs: number;
	revision: number;
}

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const MIB = 1024 * 1024;

function stamp(offsetMs: number) {
	return timestampFromMs(DEMO_FLEET_EPOCH_MS + offsetMs);
}

function logAt(
	offsetMs: number,
	level: string,
	source: string,
	message: string,
	flags: { command?: boolean; error?: boolean } = {}
) {
	return create(LogEntrySchema, {
		timestamp: timestampFromMs(DEMO_FLEET_EPOCH_MS + offsetMs),
		message,
		level,
		source,
		isCommand: flags.command ?? false,
		isError: flags.error ?? false
	});
}

function serverRecord(server: Server, logs: LogEntry[]): DemoServerRecord {
	return { server, logs };
}

export function createSeedModel(): DemoFleetModel {
	const nodes: Node[] = [
		create(NodeSchema, {
			id: DEMO_NODE_LOCAL_ID,
			name: 'Demo Local',
			host: 'unix:///var/run/docker.sock',
			advertisedIp: '127.0.0.1',
			isLocal: true,
			enabled: true,
			status: NodeStatus.ONLINE,
			maxMemoryMb: 16_384n,
			maxServers: 20,
			totalMemoryMb: 16_384n,
			storageRoot: '',
			controllerStorageRoot: '',
			lastHeartbeat: stamp(-30_000),
			createdAt: stamp(-90 * DAY),
			updatedAt: stamp(-HOUR)
		}),
		create(NodeSchema, {
			id: DEMO_NODE_EDGE_ID,
			name: 'Demo Edge',
			host: 'tcp://demo-edge.invalid:2376',
			advertisedIp: '192.0.2.10',
			isLocal: false,
			enabled: true,
			status: NodeStatus.ONLINE,
			maxMemoryMb: 8192n,
			maxServers: 10,
			totalMemoryMb: 8192n,
			storageRoot: '/srv/carbon/demo',
			controllerStorageRoot: '/mnt/carbon-demo-edge',
			lastHeartbeat: stamp(-45_000),
			createdAt: stamp(-60 * DAY),
			updatedAt: stamp(-2 * HOUR)
		})
	];

	const vanilla = create(ServerSchema, {
		id: DEMO_SERVER_VANILLA_ID,
		name: 'Demo Vanilla',
		description: 'A running vanilla survival world with a small online roster.',
		modLoader: ModLoader.VANILLA,
		mcVersion: '1.21.1',
		status: ServerStatus.RUNNING,
		port: 25_565,
		maxPlayers: 10,
		memory: 2048,
		dataPath: '/var/lib/carbon-panel/servers/demo-server-vanilla',
		containerId: 'demo-container-vanilla',
		lastStarted: stamp(-2 * HOUR),
		javaVersion: 21,
		dockerImage: 'itzg/minecraft-server:java21',
		autoStart: true,
		tpsCommand: 'tps',
		autoHibernate: true,
		idleTimeoutMinutes: 30,
		autoDeepSleep: true,
		deepSleepTimeoutMinutes: 60,
		memoryUsage: 1536n,
		cpuPercent: 7.5,
		diskUsage: 512n * BigInt(MIB),
		diskTotal: 8192n * BigInt(MIB),
		playersOnline: 3,
		worldSize: 268_435_456n,
		tps: 20,
		slpAvailable: true,
		slpLatencyMs: 12n,
		motd: 'Demo Vanilla | Carbon Panel sample',
		serverVersion: '1.21.1',
		protocolVersion: 767,
		playerSample: ['Alex', 'River', 'Sam'],
		maxPlayersSlp: 10,
		nodeId: DEMO_NODE_LOCAL_ID,
		joinObservationKind: 'playable',
		joinObservedAt: stamp(-5_000),
		lastGoodJoinAt: stamp(-5_000),
		createdAt: stamp(-90 * DAY),
		updatedAt: stamp(-5_000)
	});

	const paper = create(ServerSchema, {
		id: DEMO_SERVER_PAPER_ID,
		name: 'Demo Paper',
		description: 'A stopped Paper server with a sample plugin installed.',
		modLoader: ModLoader.PAPER,
		mcVersion: '1.21.1',
		status: ServerStatus.STOPPED,
		port: 25_566,
		maxPlayers: 20,
		memory: 4096,
		dataPath: '/var/lib/carbon-panel/servers/demo-server-paper',
		containerId: 'demo-container-paper',
		lastStarted: stamp(-DAY),
		javaVersion: 21,
		dockerImage: 'itzg/minecraft-server:java21',
		autoStart: false,
		tpsCommand: 'tps',
		autoHibernate: false,
		autoDeepSleep: false,
		diskUsage: 384n * BigInt(MIB),
		diskTotal: 8192n * BigInt(MIB),
		worldSize: 196_608_000n,
		slpAvailable: false,
		motd: 'Demo Paper | Carbon Panel sample',
		serverVersion: '1.21.1',
		protocolVersion: 767,
		maxPlayersSlp: 20,
		nodeId: DEMO_NODE_LOCAL_ID,
		joinObservationKind: 'stopped',
		createdAt: stamp(-30 * DAY),
		updatedAt: stamp(-3 * HOUR)
	});

	const modded = create(ServerSchema, {
		id: DEMO_SERVER_MODDED_ID,
		name: 'Demo Modded',
		description: 'A stopped NeoForge modded example with its own pinned loader.',
		modLoader: ModLoader.NEOFORGE,
		loaderVersion: '21.1.84',
		mcVersion: '1.21.1',
		status: ServerStatus.STOPPED,
		port: 25_567,
		maxPlayers: 8,
		memory: 6144,
		dataPath: '/var/lib/carbon-panel/servers/demo-server-modded',
		containerId: 'demo-container-modded',
		lastStarted: stamp(-2 * DAY),
		javaVersion: 21,
		dockerImage: 'itzg/minecraft-server:java21-neoforge',
		autoStart: false,
		tpsCommand: 'neoforge tps',
		autoHibernate: false,
		autoDeepSleep: true,
		deepSleepTimeoutMinutes: 90,
		diskUsage: 1536n * BigInt(MIB),
		diskTotal: 8192n * BigInt(MIB),
		worldSize: 1_181_116_416n,
		slpAvailable: false,
		motd: 'Demo Modded | Carbon Panel sample',
		serverVersion: '1.21.1',
		protocolVersion: 767,
		maxPlayersSlp: 8,
		nodeId: DEMO_NODE_EDGE_ID,
		joinObservationKind: 'stopped',
		createdAt: stamp(-20 * DAY),
		updatedAt: stamp(-2 * DAY)
	});

	const vanillaLogs = [
		logAt(-2 * HOUR, 'INFO', 'server', 'Starting minecraft server version 1.21.1'),
		logAt(-2 * HOUR + 2_000, 'INFO', 'server', 'Loading properties'),
		logAt(-2 * HOUR + 5_000, 'INFO', 'server', 'Preparing level "world"'),
		logAt(-2 * HOUR + 9_000, 'INFO', 'server', 'Done (2.874s)! For help, type "help"'),
		logAt(-30 * MINUTE, 'INFO', 'server', 'Alex joined the game'),
		logAt(-29 * MINUTE, 'INFO', 'server', 'River joined the game'),
		logAt(-28 * MINUTE, 'INFO', 'server', 'Sam joined the game'),
		logAt(-10 * MINUTE, 'INFO', 'server', 'Saving the game (this may take a moment!)'),
		logAt(-9 * MINUTE, 'INFO', 'server', 'Saved the game')
	];

	const paperLogs = [
		logAt(-DAY, 'INFO', 'server', 'Starting minecraft server version 1.21.1'),
		logAt(-DAY + 2_000, 'INFO', 'server', 'Loading Paper configuration'),
		logAt(-DAY + 6_000, 'INFO', 'server', 'Done (1.932s)! For help, type "help"'),
		logAt(-DAY + 8_000, 'INFO', 'server', 'Stopping the server'),
		logAt(-DAY + 9_000, 'INFO', 'server', 'Saving worlds'),
		logAt(-DAY + 10_000, 'INFO', 'server', 'Server stopped')
	];

	const moddedLogs = [
		logAt(-2 * DAY, 'INFO', 'server', 'Starting minecraft server version 1.21.1'),
		logAt(-2 * DAY + 3_000, 'INFO', 'server', 'Loading NeoForge mods (47 mods)'),
		logAt(-2 * DAY + 12_000, 'INFO', 'server', 'Done (8.431s)! For help, type "help"'),
		logAt(-2 * DAY + 15_000, 'INFO', 'server', 'Stopping the server'),
		logAt(-2 * DAY + 16_000, 'INFO', 'server', 'Saving worlds'),
		logAt(-2 * DAY + 17_000, 'INFO', 'server', 'Server stopped')
	];

	return {
		nodes,
		servers: [
			serverRecord(vanilla, vanillaLogs),
			serverRecord(paper, paperLogs),
			serverRecord(modded, moddedLogs)
		],
		idempotency: new Map(),
		nextServer: 1,
		nextContainer: 1,
		clockMs: DEMO_FLEET_EPOCH_MS,
		revision: 0
	};
}
