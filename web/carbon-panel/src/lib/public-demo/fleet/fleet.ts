// SPDX-License-Identifier: MPL-2.0
// In-memory synthetic fleet for the public demo. Handlers are explicit subsets
// of the generated Connect services. Every mutation stays inside this closure:
// no fetch, WebSocket, storage, timer, Docker or filesystem access.

import { clone, create } from '@bufbuild/protobuf';
import { TimestampSchema, timestampFromMs } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, type ServiceImpl } from '@connectrpc/connect';
import {
	NodeSchema,
	NodeService,
	NodeStatus,
	GetNodeResponseSchema,
	ListNodesResponseSchema,
	PingNodeResponseSchema,
	type GetNodeRequest,
	type ListNodesRequest,
	type Node,
	type PingNodeRequest
} from '../../proto/carbonpanel/v1/node_pb';
import {
	AdditionalPortSchema,
	DockerOverridesSchema,
	ModLoader,
	ServerSchema,
	ServerStatus,
	type Server
} from '../../proto/carbonpanel/v1/common_pb';
import {
	ClearServerLogsResponseSchema,
	CreateServerResponseSchema,
	DeepSleepServerResponseSchema,
	DeleteServerResponseSchema,
	GetNextAvailablePortResponseSchema,
	GetServerLogsResponseSchema,
	GetServerResponseSchema,
	ListServerPlayersResponseSchema,
	ListServersResponseSchema,
	LogEntrySchema,
	PauseServerResponseSchema,
	RecreateServerResponseSchema,
	RestartServerResponseSchema,
	SendCommandResponseSchema,
	ServerService,
	StartServerResponseSchema,
	StopServerResponseSchema,
	UpdateServerResponseSchema,
	type ClearServerLogsRequest,
	type CreateServerRequest,
	type DeepSleepServerRequest,
	type DeleteServerRequest,
	type GetNextAvailablePortRequest,
	type GetServerLogsRequest,
	type GetServerRequest,
	type ListServerPlayersRequest,
	type ListServersRequest,
	type LogEntry,
	type PauseServerRequest,
	type RecreateServerRequest,
	type RestartServerRequest,
	type SendCommandRequest,
	type StartServerRequest,
	type StopServerRequest,
	type UpdateServerRequest
} from '../../proto/carbonpanel/v1/server_pb';
import {
	DEMO_MAX_LOG_LINES,
	createSeedModel,
	type DemoFleetModel,
	type DemoServerRecord
} from './seed';
import type {
	DemoFleet,
	DemoFleetEvent,
	DemoFleetEvents,
	DemoFleetListener,
	DemoFleetState,
	DemoNodeMemoryCapacity,
	DemoNodeServiceHandlers,
	DemoServerMetrics,
	DemoServerRunningListener,
	DemoServerRunningReason,
	DemoServerServiceHandlers
} from './types';

const MIB = 1024 * 1024;
const DEFAULT_MEMORY_MB = 4096;
const DEFAULT_MAX_PLAYERS = 20;
const FIRST_GAME_PORT = 25_565;

const BLOCKED_COMMAND_MESSAGES: Partial<Record<ServerStatus, string>> = {
	[ServerStatus.PAUSED]: 'server is frozen (paused); resume the server before sending commands',
	[ServerStatus.DEEPSLEEP]:
		'server is in deep sleep; it wakes when a player connects — wake it first to run commands',
	[ServerStatus.STOPPING]: 'server is stopping; try again shortly'
};

function statusName(status: ServerStatus): string {
	switch (status) {
		case ServerStatus.CREATING:
			return 'creating';
		case ServerStatus.STARTING:
			return 'starting';
		case ServerStatus.RUNNING:
			return 'running';
		case ServerStatus.STOPPING:
			return 'stopping';
		case ServerStatus.STOPPED:
			return 'stopped';
		case ServerStatus.RESTARTING:
			return 'restarting';
		case ServerStatus.ERROR:
			return 'error';
		case ServerStatus.UNHEALTHY:
			return 'unhealthy';
		case ServerStatus.PAUSED:
			return 'paused';
		case ServerStatus.DEEPSLEEP:
			return 'deep_sleep';
		default:
			return 'unknown';
	}
}

function serverNotFound(): ConnectError {
	return new ConnectError('server not found', Code.NotFound);
}

function nodeNotFound(id: string): ConnectError {
	return new ConnectError(`node ${id} not found`, Code.NotFound);
}

function cloneLog(entry: LogEntry): LogEntry {
	return clone(LogEntrySchema, entry);
}

function cloneServer(record: DemoServerRecord): Server {
	return clone(ServerSchema, record.server);
}

function cloneTimestamp(server: Server, fallbackMs: number) {
	return server.updatedAt ? clone(TimestampSchema, server.updatedAt) : timestampFromMs(fallbackMs);
}

function nodeStats(model: DemoFleetModel, node: Node) {
	const assigned = model.servers
		.map((record) => record.server)
		.filter((server) => server.nodeId === node.id);
	const allocatedMemoryMb = assigned.reduce(
		(total, server) => total + BigInt(Math.max(0, server.memory)),
		0n
	);
	const limitMb = node.maxMemoryMb > 0n ? node.maxMemoryMb : node.totalMemoryMb;
	const availableMemoryMb =
		limitMb > 0n ? (limitMb > allocatedMemoryMb ? limitMb - allocatedMemoryMb : 0n) : 0n;
	return {
		allocatedMemoryMb,
		availableMemoryMb,
		limitMb,
		serverCount: assigned.length,
		runningCount: assigned.filter((server) => server.status === ServerStatus.RUNNING).length
	};
}

function nodeWithStats(model: DemoFleetModel, node: Node): Node {
	const copy = clone(NodeSchema, node);
	const stats = nodeStats(model, node);
	copy.allocatedMemoryMb = stats.allocatedMemoryMb;
	copy.availableMemoryMb = stats.availableMemoryMb;
	copy.serverCount = stats.serverCount;
	copy.runningCount = stats.runningCount;
	copy.totalMemoryMb = copy.totalMemoryMb > 0n ? copy.totalMemoryMb : copy.maxMemoryMb;
	return copy;
}

function requireNode(model: DemoFleetModel, id: string): Node {
	if (!id) throw new ConnectError('node ID is required', Code.InvalidArgument);
	const node = model.nodes.find((entry) => entry.id === id);
	if (!node) throw nodeNotFound(id);
	return node;
}

function requireServer(model: DemoFleetModel, id: string): DemoServerRecord {
	const record = model.servers.find((entry) => entry.server.id === id);
	if (!record) throw serverNotFound();
	return record;
}

function usedPorts(model: DemoFleetModel): number[] {
	return [
		...new Set(model.servers.map((record) => record.server.port).filter((port) => port > 0))
	].sort((left, right) => left - right);
}

function nextAvailablePort(model: DemoFleetModel): number {
	const used = new Set(usedPorts(model));
	let port = FIRST_GAME_PORT;
	while (used.has(port)) {
		port++;
		if (port > 65_535) {
			throw new ConnectError('no available ports', Code.ResourceExhausted);
		}
	}
	return port;
}

function javaVersionFor(mcVersion: string): number {
	const minor = Number(/^1\.(\d+)/.exec(mcVersion)?.[1] ?? '21');
	return minor >= 20 ? 21 : 17;
}

function tpsCommandFor(loader: ModLoader): string {
	switch (loader) {
		case ModLoader.NEOFORGE:
			return 'neoforge tps';
		case ModLoader.FORGE:
			return 'forge tps';
		case ModLoader.PAPER:
		case ModLoader.SPIGOT:
		case ModLoader.BUKKIT:
		case ModLoader.PURPUR:
		case ModLoader.FOLIA:
			return 'tps';
		default:
			return 'tps';
	}
}

function dockerImageFor(loader: ModLoader, javaVersion: number): string {
	switch (loader) {
		case ModLoader.NEOFORGE:
			return `itzg/minecraft-server:java${javaVersion}-neoforge`;
		case ModLoader.FORGE:
			return `itzg/minecraft-server:java${javaVersion}-forge`;
		case ModLoader.FABRIC:
			return `itzg/minecraft-server:java${javaVersion}-fabric`;
		case ModLoader.PAPER:
			return `itzg/minecraft-server:java${javaVersion}-paper`;
		default:
			return `itzg/minecraft-server:java${javaVersion}`;
	}
}

function commandBlockedReason(status: ServerStatus): string | undefined {
	if (status === ServerStatus.RUNNING) return undefined;
	return BLOCKED_COMMAND_MESSAGES[status] ?? 'server is not running';
}

/**
 * Name the first field the public demo cannot apply. UpdateServer only owns
 * server metadata here; container runtime changes need Docker and must fail
 * loudly instead of being accepted as a no-op success.
 */
function unsupportedUpdateField(request: UpdateServerRequest): string | undefined {
	if (request.port !== undefined) return 'port';
	if (request.maxPlayers !== 0) return 'max players';
	if (request.memory !== 0) return 'memory';
	if (request.modLoader !== '') return 'mod loader';
	if (request.mcVersion !== '') return 'Minecraft version';
	if (request.dockerImage !== '') return 'Docker image';
	if (request.autoStart !== undefined) return 'auto-start';
	if (request.detached !== undefined) return 'detached mode';
	if (request.tpsCommand !== undefined) return 'TPS command';
	if (request.modpackId !== '') return 'modpack';
	if (request.modpackVersionId !== '') return 'modpack version';
	if (request.additionalPorts.length > 0) return 'additional ports';
	if (request.dockerOverrides !== undefined) return 'Docker overrides';
	if (request.autoHibernate !== undefined) return 'freeze on idle';
	if (request.idleTimeoutMinutes !== undefined) return 'idle timeout';
	if (request.autoDeepSleep !== undefined) return 'deep sleep';
	if (request.deepSleepTimeoutMinutes !== undefined) return 'deep sleep timeout';
	if (request.loaderVersion !== undefined) return 'loader version';
	return undefined;
}

/**
 * Build one independent synthetic fleet. Call once per demo tab/session.
 */
export function createDemoFleet(): DemoFleet {
	let model = createSeedModel();
	let generation = 0;
	let revision = 0;
	const listeners = new Set<DemoFleetListener>();
	const runningListeners = new Set<DemoServerRunningListener>();

	function bump(target: DemoFleetModel = model): number {
		revision++;
		target.revision = revision;
		return revision;
	}

	function now(target: DemoFleetModel): ReturnType<typeof timestampFromMs> {
		target.clockMs += 1000;
		bump(target);
		return timestampFromMs(target.clockMs);
	}

	function deliver(listener: DemoFleetListener, event: DemoFleetEvent): void {
		try {
			listener(event);
		} catch {
			// A misbehaving socket adapter must not break a handler or other listeners.
		}
	}

	function emit(event: DemoFleetEvent): void {
		for (const listener of [...listeners]) deliver(listener, event);
	}

	function notifyRunning(record: DemoServerRecord, reason: DemoServerRunningReason): void {
		const event = { serverId: record.server.id, reason };
		for (const listener of [...runningListeners]) {
			try {
				listener(event);
			} catch {
				// A local settings listener must not break the lifecycle handler.
			}
		}
	}

	function metricsFor(record: DemoServerRecord, fallbackMs: number): DemoServerMetrics {
		const server = record.server;
		return {
			serverId: server.id,
			status: server.status,
			cpuPercent: server.cpuPercent,
			memoryUsageMb: server.memoryUsage,
			playersOnline: server.playersOnline,
			tps: server.tps,
			diskUsageBytes: server.diskUsage,
			worldSizeBytes: server.worldSize,
			observedAt: cloneTimestamp(server, fallbackMs)
		};
	}

	function emitMetrics(record: DemoServerRecord): void {
		emit({
			type: 'metrics',
			serverId: record.server.id,
			metrics: metricsFor(record, model.clockMs)
		});
	}

	function makeLog(
		level: string,
		source: string,
		message: string,
		flags: { command?: boolean; error?: boolean } = {}
	): LogEntry {
		return create(LogEntrySchema, {
			timestamp: now(model),
			message,
			level,
			source,
			isCommand: flags.command ?? false,
			isError: flags.error ?? false
		});
	}

	function appendLog(record: DemoServerRecord, entry: LogEntry): void {
		record.logs.push(entry);
		if (record.logs.length > DEMO_MAX_LOG_LINES) {
			record.logs.splice(0, record.logs.length - DEMO_MAX_LOG_LINES);
		}
		emit({ type: 'log', serverId: record.server.id, log: cloneLog(entry) });
	}

	function appendLogs(record: DemoServerRecord, entries: LogEntry[]): void {
		for (const entry of entries) appendLog(record, entry);
	}

	function setRunning(
		record: DemoServerRecord,
		keepPlayers: boolean,
		reason: DemoServerRunningReason
	): void {
		const stamp = now(model);
		const server = record.server;
		server.status = ServerStatus.RUNNING;
		server.statusReason = '';
		server.lastStarted = stamp;
		server.memoryUsage = BigInt(Math.floor(Math.max(1, server.memory) * 0.72));
		server.cpuPercent = 8.4;
		server.tps = 20;
		server.playersOnline = keepPlayers ? server.playersOnline : 0;
		server.playerSample = keepPlayers ? [...server.playerSample] : [];
		server.slpAvailable = true;
		server.slpLatencyMs = 9n;
		server.joinObservationKind = 'playable';
		server.joinObservedAt = stamp;
		server.lastGoodJoinAt = stamp;
		server.updatedAt = stamp;
		notifyRunning(record, reason);
	}

	function setStopped(record: DemoServerRecord, persistedContainer: boolean): void {
		const stamp = now(model);
		const server = record.server;
		server.status = ServerStatus.STOPPED;
		server.statusReason = '';
		server.memoryUsage = 0n;
		server.cpuPercent = 0;
		server.tps = 0;
		server.playersOnline = 0;
		server.playerSample = [];
		server.slpAvailable = false;
		server.slpLatencyMs = 0n;
		server.joinObservationKind = 'stopped';
		server.joinObservedAt = undefined;
		server.lastGoodJoinAt = undefined;
		if (!persistedContainer) server.containerId = '';
		server.updatedAt = stamp;
	}

	function setPaused(record: DemoServerRecord): void {
		const stamp = now(model);
		const server = record.server;
		server.status = ServerStatus.PAUSED;
		server.statusReason = '';
		server.cpuPercent = 0;
		server.tps = 0;
		server.slpAvailable = false;
		server.joinObservationKind = 'unobserved';
		server.joinObservedAt = undefined;
		server.updatedAt = stamp;
	}

	function setDeepSleep(record: DemoServerRecord): void {
		const stamp = now(model);
		const server = record.server;
		server.status = ServerStatus.DEEPSLEEP;
		server.statusReason = '';
		server.memoryUsage = 0n;
		server.cpuPercent = 0;
		server.tps = 0;
		server.playersOnline = 0;
		server.playerSample = [];
		server.slpAvailable = false;
		server.slpLatencyMs = 0n;
		server.joinObservationKind = 'stopped';
		server.joinObservedAt = undefined;
		server.lastGoodJoinAt = undefined;
		server.updatedAt = stamp;
	}

	/**
	 * Commit a staged runtime patch from Settings. The demo only models the
	 * container allocation, so an absent/refused memory value is not accepted
	 * here; Settings validates the request before calling.
	 */
	function applyRuntimePatch(serverId: string, patch: { memory?: number }): void {
		const record = requireServer(model, serverId);
		const memory = patch.memory;
		// Proto carries an int32, but this public method can be called directly
		// with a fraction. Reject it before any BigInt conversion can throw.
		if (memory === undefined || !Number.isInteger(memory) || memory <= 0) {
			throw new ConnectError('memory must be a positive whole number of MiB', Code.InvalidArgument);
		}
		const stamp = now(model);
		record.server.memory = memory;
		if (record.server.status === ServerStatus.RUNNING) {
			record.server.memoryUsage = BigInt(Math.floor(Math.max(1, memory) * 0.72));
		}
		record.server.updatedAt = stamp;
	}

	/** The node projection Settings admits a scheduled memory increase against. */
	function nodeMemoryCapacity(serverId: string): DemoNodeMemoryCapacity | undefined {
		const record = model.servers.find((entry) => entry.server.id === serverId);
		if (!record) return undefined;
		const node = model.nodes.find((entry) => entry.id === record.server.nodeId);
		if (!node) return undefined;
		const stats = nodeStats(model, node);
		return {
			nodeId: node.id,
			nodeName: node.name,
			limitMb: stats.limitMb,
			allocatedMb: stats.allocatedMemoryMb,
			currentMemoryMb: record.server.memory
		};
	}

	function resolveNode(memoryMb: number, requestedNodeId: string): Node {
		const memory = BigInt(Math.max(0, memoryMb));
		if (requestedNodeId) {
			const node = requireNode(model, requestedNodeId);
			if (!node.enabled) {
				throw new ConnectError(`specified node ${node.name} is disabled`, Code.FailedPrecondition);
			}
			if (node.status !== NodeStatus.ONLINE) {
				throw new ConnectError(`specified node ${node.name} is offline`, Code.FailedPrecondition);
			}
			const stats = nodeStats(model, node);
			if (node.maxServers > 0 && stats.serverCount >= node.maxServers) {
				throw new ConnectError(
					`node ${node.name} has no free server slots`,
					Code.ResourceExhausted
				);
			}
			if (stats.limitMb > 0n && stats.allocatedMemoryMb + memory > stats.limitMb) {
				throw new ConnectError(`node ${node.name} has insufficient memory`, Code.ResourceExhausted);
			}
			return node;
		}

		const node = model.nodes.find((candidate) => {
			if (!candidate.enabled || candidate.status !== NodeStatus.ONLINE) return false;
			const stats = nodeStats(model, candidate);
			if (candidate.maxServers > 0 && stats.serverCount >= candidate.maxServers) return false;
			return stats.limitMb <= 0n || stats.allocatedMemoryMb + memory <= stats.limitMb;
		});
		if (!node) {
			throw new ConnectError(
				'no Docker nodes available: register and enable a node in Settings before creating servers',
				Code.ResourceExhausted
			);
		}
		return node;
	}

	function readLogs(serverId: string, tail = DEMO_MAX_LOG_LINES): LogEntry[] {
		const record = model.servers.find((entry) => entry.server.id === serverId);
		if (!record) return [];
		const limit = tail > 0 ? Math.min(tail, DEMO_MAX_LOG_LINES) : DEMO_MAX_LOG_LINES;
		return record.logs.slice(-limit).map(cloneLog);
	}

	function appendStartLogs(record: DemoServerRecord): void {
		appendLogs(record, [
			makeLog('INFO', 'server', `Starting ${record.server.name}...`),
			makeLog('INFO', 'server', 'Done (2.174s)! For help, type "help"')
		]);
	}

	function appendStopLogs(record: DemoServerRecord): void {
		appendLogs(record, [
			makeLog('INFO', 'server', 'Stopping the server'),
			makeLog('INFO', 'server', 'Saving worlds'),
			makeLog('INFO', 'server', 'Server stopped')
		]);
	}

	const nodeService = {
		listNodes(_request: ListNodesRequest) {
			return create(ListNodesResponseSchema, {
				nodes: model.nodes.map((node) => nodeWithStats(model, node))
			});
		},
		getNode(request: GetNodeRequest) {
			const node = requireNode(model, request.id);
			return create(GetNodeResponseSchema, { node: nodeWithStats(model, node) });
		},
		pingNode(request: PingNodeRequest) {
			const node = requireNode(model, request.id);
			const online = node.status === NodeStatus.ONLINE;
			const latency = node.isLocal ? 4n : 18n;
			return create(PingNodeResponseSchema, {
				success: online,
				message: online ? 'Node is online' : 'Node is offline',
				status: online ? NodeStatus.ONLINE : NodeStatus.OFFLINE,
				latencyMs: online ? latency : 0n
			});
		}
	} satisfies DemoNodeServiceHandlers & Partial<ServiceImpl<typeof NodeService>>;

	const serverService = {
		listServers(_request: ListServersRequest) {
			return create(ListServersResponseSchema, {
				servers: model.servers.map(cloneServer)
			});
		},
		getServer(request: GetServerRequest) {
			return create(GetServerResponseSchema, {
				server: cloneServer(requireServer(model, request.id))
			});
		},
		getServerLogs(request: GetServerLogsRequest) {
			const record = requireServer(model, request.id);
			if (!record.server.containerId) {
				return create(GetServerLogsResponseSchema, { logs: [], total: 0 });
			}
			const tail = request.tail > 0 ? request.tail : 100;
			const logs = readLogs(record.server.id, tail);
			return create(GetServerLogsResponseSchema, { logs, total: logs.length });
		},
		clearServerLogs(request: ClearServerLogsRequest) {
			const record = requireServer(model, request.id);
			if (!record.server.containerId) {
				throw new ConnectError('server container not created', Code.FailedPrecondition);
			}
			record.logs = [];
			bump();
			emit({ type: 'logs', serverId: record.server.id, logs: [], source: 'clear' });
			return create(ClearServerLogsResponseSchema);
		},
		getNextAvailablePort(_request: GetNextAvailablePortRequest) {
			const port = nextAvailablePort(model);
			return create(GetNextAvailablePortResponseSchema, {
				port,
				usedPorts: usedPorts(model).map((used) => ({ port: used, inUse: true }))
			});
		},
		createServer(request: CreateServerRequest) {
			const name = request.name.trim();
			const mcVersion = request.mcVersion.trim();
			if (!name || !mcVersion) {
				throw new ConnectError('name and MC version are required', Code.InvalidArgument);
			}

			const requestId = request.requestId.trim();
			if (requestId) {
				const existingId = model.idempotency.get(requestId);
				const existing = existingId
					? model.servers.find((record) => record.server.id === existingId)
					: undefined;
				if (existing) {
					return create(CreateServerResponseSchema, { server: cloneServer(existing) });
				}
			}

			const memory = request.memory > 0 ? request.memory : DEFAULT_MEMORY_MB;
			const maxPlayers = request.maxPlayers > 0 ? request.maxPlayers : DEFAULT_MAX_PLAYERS;
			const modLoader = request.modLoader || ModLoader.VANILLA;
			const node = resolveNode(memory, request.nodeId.trim());
			const proxyHostname = request.proxyHostname.trim();
			const proxyListenerId = request.proxyListenerId.trim();
			const isProxied = proxyHostname !== '';

			if (!isProxied) {
				if (request.port <= 0) {
					throw new ConnectError('port is required for non-proxy servers', Code.InvalidArgument);
				}
				if (usedPorts(model).includes(request.port)) {
					throw new ConnectError('port already in use', Code.InvalidArgument);
				}
			}

			const port = isProxied && request.port <= 0 ? nextAvailablePort(model) : request.port;
			const sequence = model.nextServer++;
			const containerSequence = model.nextContainer++;
			const id = `demo-server-created-${sequence}`;
			const containerId = `demo-container-created-${containerSequence}`;
			const createdAt = timestampFromMs(model.clockMs);
			const startImmediately = request.startImmediately;
			const server = create(ServerSchema, {
				id,
				name,
				description: request.description,
				modLoader,
				mcVersion,
				loaderVersion: request.loaderVersion,
				status: startImmediately ? ServerStatus.RUNNING : ServerStatus.STOPPED,
				port,
				proxyHostname,
				proxyListenerId,
				proxyPort: isProxied ? FIRST_GAME_PORT : 0,
				maxPlayers,
				memory,
				dataPath: `/var/lib/carbon-panel/servers/${id}`,
				containerId,
				lastStarted: startImmediately ? createdAt : undefined,
				javaVersion: javaVersionFor(mcVersion),
				dockerImage: request.dockerImage || dockerImageFor(modLoader, javaVersionFor(mcVersion)),
				autoStart: request.autoStart,
				detached: request.detached,
				tpsCommand: tpsCommandFor(modLoader),
				autoHibernate: request.autoHibernate,
				idleTimeoutMinutes: request.autoHibernate ? 30 : 0,
				autoDeepSleep: request.autoDeepSleep,
				deepSleepTimeoutMinutes: request.autoDeepSleep ? 60 : 0,
				memoryUsage: startImmediately ? BigInt(Math.floor(memory * 0.72)) : 0n,
				cpuPercent: startImmediately ? 8.4 : 0,
				diskUsage: 0n,
				diskTotal: 8192n * BigInt(MIB),
				playersOnline: 0,
				worldSize: 0n,
				tps: startImmediately ? 20 : 0,
				additionalPorts: request.additionalPorts.map((portEntry) =>
					clone(AdditionalPortSchema, portEntry)
				),
				dockerOverrides: request.dockerOverrides
					? clone(DockerOverridesSchema, request.dockerOverrides)
					: undefined,
				createdAt,
				updatedAt: createdAt,
				slpAvailable: startImmediately,
				slpLatencyMs: startImmediately ? 9n : 0n,
				motd: `${name} | Carbon Panel demo`,
				serverVersion: mcVersion,
				protocolVersion: 767,
				playerSample: [],
				maxPlayersSlp: maxPlayers,
				nodeId: node.id,
				joinObservationKind: startImmediately ? 'playable' : 'stopped',
				joinObservedAt: startImmediately ? createdAt : undefined,
				lastGoodJoinAt: startImmediately ? createdAt : undefined
			});

			const record: DemoServerRecord = { server, logs: [] };
			model.servers.push(record);
			if (requestId) model.idempotency.set(requestId, id);
			bump();

			if (startImmediately) {
				appendStartLogs(record);
			} else {
				appendLog(
					record,
					makeLog('INFO', 'server', `Container ${containerId} prepared; server is stopped.`)
				);
			}
			emitMetrics(record);
			return create(CreateServerResponseSchema, { server: cloneServer(record) });
		},
		updateServer(request: UpdateServerRequest) {
			const record = requireServer(model, request.id);

			// The Overview editor sends a partial diff. An empty name means the
			// field was not included, matching the production UpdateServer; a
			// blank string that trims to nothing is a real validation failure.
			const name = request.name.trim();
			if (request.name !== '' && name === '') {
				throw new ConnectError('server name cannot be blank', Code.InvalidArgument);
			}

			const unsupported = unsupportedUpdateField(request);
			if (unsupported) {
				throw new ConnectError(
					`editing ${unsupported} is not available in the public demo`,
					Code.Unimplemented
				);
			}

			if (name === '' && request.description === '') {
				throw new ConnectError('no supported changes were provided', Code.InvalidArgument);
			}

			const stamp = now(model);
			if (name !== '') record.server.name = name;
			if (request.description !== '') record.server.description = request.description;
			record.server.updatedAt = stamp;

			return create(UpdateServerResponseSchema, { server: cloneServer(record) });
		},
		deleteServer(request: DeleteServerRequest) {
			const record = requireServer(model, request.id);
			model.servers = model.servers.filter((entry) => entry !== record);
			for (const [key, serverId] of [...model.idempotency]) {
				if (serverId === record.server.id) model.idempotency.delete(key);
			}
			bump();
			return create(DeleteServerResponseSchema);
		},
		startServer(request: StartServerRequest) {
			const record = requireServer(model, request.id);
			if (record.server.status === ServerStatus.RUNNING) {
				return create(StartServerResponseSchema, { status: 'running' });
			}
			if (
				record.server.status === ServerStatus.CREATING ||
				record.server.status === ServerStatus.STARTING ||
				record.server.status === ServerStatus.STOPPING ||
				record.server.status === ServerStatus.RESTARTING
			) {
				throw new ConnectError(
					`server is ${statusName(record.server.status)}; wait for the current operation to finish`,
					Code.FailedPrecondition
				);
			}
			const keepPlayers = record.server.status === ServerStatus.PAUSED;
			setRunning(record, keepPlayers, 'start');
			appendStartLogs(record);
			emitMetrics(record);
			return create(StartServerResponseSchema, { status: 'starting' });
		},
		stopServer(request: StopServerRequest) {
			const record = requireServer(model, request.id);
			if (record.server.status === ServerStatus.STOPPED) {
				return create(StopServerResponseSchema, { status: 'stopped' });
			}
			setStopped(record, true);
			appendStopLogs(record);
			emitMetrics(record);
			return create(StopServerResponseSchema, { status: 'stopped' });
		},
		pauseServer(request: PauseServerRequest) {
			const record = requireServer(model, request.id);
			if (!record.server.containerId) {
				throw new ConnectError('server has no container', Code.FailedPrecondition);
			}
			if (record.server.status !== ServerStatus.RUNNING) {
				throw new ConnectError(
					`server is ${statusName(record.server.status)}; only a running server can be frozen`,
					Code.FailedPrecondition
				);
			}
			setPaused(record);
			appendLog(record, makeLog('INFO', 'panel', 'Server frozen by operator.'));
			emitMetrics(record);
			return create(PauseServerResponseSchema, { status: 'paused' });
		},
		deepSleepServer(request: DeepSleepServerRequest) {
			const record = requireServer(model, request.id);
			if (!record.server.containerId) {
				throw new ConnectError('server has no container', Code.FailedPrecondition);
			}
			if (record.server.status !== ServerStatus.RUNNING) {
				throw new ConnectError(
					`server is ${statusName(record.server.status)}; only a running server can be put into deep sleep`,
					Code.FailedPrecondition
				);
			}
			setDeepSleep(record);
			appendLog(record, makeLog('INFO', 'panel', 'Server entered deep sleep.'));
			emitMetrics(record);
			return create(DeepSleepServerResponseSchema, { status: 'deepsleep' });
		},
		restartServer(request: RestartServerRequest) {
			const record = requireServer(model, request.id);
			setRunning(record, false, 'restart');
			appendLogs(record, [
				makeLog('INFO', 'server', 'Restarting the server...'),
				makeLog('INFO', 'server', 'Done (2.381s)! For help, type "help"')
			]);
			emitMetrics(record);
			return create(RestartServerResponseSchema, { status: 'restarting' });
		},
		recreateServer(request: RecreateServerRequest) {
			const record = requireServer(model, request.id);
			record.server.containerId = `demo-container-created-${model.nextContainer++}`;
			record.logs = [];
			bump();
			emit({ type: 'logs', serverId: record.server.id, logs: [], source: 'clear' });
			setRunning(record, false, 'recreate');
			appendStartLogs(record);
			emitMetrics(record);
			return create(RecreateServerResponseSchema, { status: 'recreated' });
		},
		sendCommand(request: SendCommandRequest) {
			const record = requireServer(model, request.id);
			if (!record.server.containerId) {
				throw new ConnectError('server container not found', Code.FailedPrecondition);
			}
			const blocked = commandBlockedReason(record.server.status);
			if (blocked) throw new ConnectError(blocked, Code.FailedPrecondition);

			const command = request.command.trim();
			if (!command) {
				throw new ConnectError('command is required', Code.InvalidArgument);
			}
			const silent = request.silent ?? false;
			if (!silent) {
				appendLog(record, makeLog('COMMAND', 'console', command, { command: true }));
			}

			const response = executeDemoCommand(record, command);
			if (response.success && response.output && !silent) {
				appendLog(record, makeLog('INFO', 'server', response.output));
			}
			emit({
				type: 'commandResult',
				serverId: record.server.id,
				success: response.success,
				output: response.output,
				error: response.error
			});
			return create(SendCommandResponseSchema, response);
		},
		listServerPlayers(request: ListServerPlayersRequest) {
			const record = requireServer(model, request.serverId);
			const players =
				record.server.status === ServerStatus.RUNNING
					? record.server.playerSample.slice(0, Math.max(0, record.server.playersOnline))
					: [];
			return create(ListServerPlayersResponseSchema, {
				players,
				onlineCount: players.length
			});
		}
	} satisfies DemoServerServiceHandlers & Partial<ServiceImpl<typeof ServerService>>;

	function executeDemoCommand(
		record: DemoServerRecord,
		command: string
	): { success: boolean; output: string; error: string } {
		const normalized = command.startsWith('/') ? command.slice(1).trim() : command;
		const [verb, ...rest] = normalized.split(/\s+/);
		const argument = rest.join(' ').trim();
		switch (verb.toLowerCase()) {
			case 'list': {
				const players = record.server.playerSample.slice(
					0,
					Math.max(0, record.server.playersOnline)
				);
				const suffix = players.length > 0 ? `: ${players.join(', ')}` : '';
				return {
					success: true,
					output: `There are ${players.length} of a max of ${record.server.maxPlayers} players online${suffix}`,
					error: ''
				};
			}
			case 'tps':
				return {
					success: true,
					output: 'TPS from last 1m, 5m, 15m: 20.0, 20.0, 20.0',
					error: ''
				};
			case 'say': {
				if (!argument) {
					return { success: false, output: '', error: 'Message is required. Use say <message>.' };
				}
				if (argument.length > 200 || /[\r\n]/.test(argument)) {
					return {
						success: false,
						output: '',
						error: 'Message must be 1-200 characters on one line.'
					};
				}
				return { success: true, output: `[Server] ${argument}`, error: '' };
			}
			default:
				return {
					success: false,
					output: '',
					error: 'Command is not available in this demo. Use list, tps, or say <message>.'
				};
		}
	}

	const state: DemoFleetState = {
		nodes() {
			return model.nodes.map((node) => nodeWithStats(model, node));
		},
		servers() {
			return model.servers.map(cloneServer);
		},
		server(id: string) {
			const record = model.servers.find((entry) => entry.server.id === id);
			return record ? cloneServer(record) : undefined;
		},
		logs(serverId: string, tail = DEMO_MAX_LOG_LINES) {
			return readLogs(serverId, tail);
		},
		metrics(serverId: string) {
			const record = model.servers.find((entry) => entry.server.id === serverId);
			return record ? metricsFor(record, model.clockMs) : undefined;
		},
		generation() {
			return generation;
		},
		revision() {
			return revision;
		}
	};

	const events: DemoFleetEvents = {
		subscribe(listener: DemoFleetListener) {
			listeners.add(listener);
			return () => listeners.delete(listener);
		},
		subscribeLogs(serverId: string, tail: number, listener: DemoFleetListener) {
			if (!model.servers.some((entry) => entry.server.id === serverId)) {
				throw serverNotFound();
			}
			deliver(listener, {
				type: 'logs',
				serverId,
				logs: readLogs(serverId, tail),
				source: 'snapshot'
			});
			const wrapped: DemoFleetListener = (event) => {
				if (event.type === 'reset' || event.serverId === serverId) deliver(listener, event);
			};
			listeners.add(wrapped);
			return () => listeners.delete(wrapped);
		}
	};

	return {
		nodeService,
		serverService,
		state,
		events,
		onServerRunning(listener: DemoServerRunningListener) {
			runningListeners.add(listener);
			return () => runningListeners.delete(listener);
		},
		nodeMemoryCapacity,
		applyRuntimePatch,
		reset() {
			model = createSeedModel();
			generation++;
			revision++;
			model.revision = revision;
			emit({ type: 'reset' });
		}
	};
}
