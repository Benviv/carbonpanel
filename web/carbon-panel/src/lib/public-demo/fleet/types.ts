// SPDX-License-Identifier: MPL-2.0
// Browser-only contract for the synthetic fleet used by the public demo.
// No network, storage or timer access belongs in this package.

import type { Timestamp } from '@bufbuild/protobuf/wkt';
import type {
	Node,
	GetNodeRequest,
	GetNodeResponse,
	ListNodesRequest,
	ListNodesResponse,
	PingNodeRequest,
	PingNodeResponse
} from '../../proto/carbonpanel/v1/node_pb';
import type { Server, ServerStatus } from '../../proto/carbonpanel/v1/common_pb';
import type {
	ClearServerLogsRequest,
	ClearServerLogsResponse,
	CreateServerRequest,
	CreateServerResponse,
	DeepSleepServerRequest,
	DeepSleepServerResponse,
	DeleteServerRequest,
	DeleteServerResponse,
	GetNextAvailablePortRequest,
	GetNextAvailablePortResponse,
	GetServerLogsRequest,
	GetServerLogsResponse,
	GetServerRequest,
	GetServerResponse,
	ListServerPlayersRequest,
	ListServerPlayersResponse,
	ListServersRequest,
	ListServersResponse,
	PauseServerRequest,
	PauseServerResponse,
	RecreateServerRequest,
	RecreateServerResponse,
	RestartServerRequest,
	RestartServerResponse,
	SendCommandRequest,
	SendCommandResponse,
	StartServerRequest,
	StartServerResponse,
	StopServerRequest,
	StopServerResponse,
	UpdateServerRequest,
	UpdateServerResponse,
	LogEntry
} from '../../proto/carbonpanel/v1/server_pb';

/**
 * Runtime metrics pushed for one synthetic server. Values are deliberately
 * plain numbers/bigints so a socket adapter can encode them without importing
 * this package's internals.
 */
export interface DemoServerMetrics {
	readonly serverId: string;
	readonly status: ServerStatus;
	readonly cpuPercent: number;
	readonly memoryUsageMb: bigint;
	readonly playersOnline: number;
	readonly tps: number;
	readonly diskUsageBytes: bigint;
	readonly worldSizeBytes: bigint;
	readonly observedAt: Timestamp;
}

/**
 * Events a demo socket adapter can translate to the production WebSocket
 * envelopes. State is already committed when an event is delivered.
 */
export type DemoFleetEvent =
	| {
			readonly type: 'log';
			readonly serverId: string;
			readonly log: LogEntry;
	  }
	| {
			readonly type: 'logs';
			readonly serverId: string;
			readonly logs: LogEntry[];
			readonly source: 'snapshot' | 'clear';
	  }
	| {
			readonly type: 'metrics';
			readonly serverId: string;
			readonly metrics: DemoServerMetrics;
	  }
	| {
			readonly type: 'commandResult';
			readonly serverId: string;
			readonly success: boolean;
			readonly output: string;
			readonly error: string;
	  }
	| { readonly type: 'reset' };

export type DemoFleetListener = (event: DemoFleetEvent) => void;

/** Why the fleet put a server into RUNNING. */
export type DemoServerRunningReason = 'start' | 'restart' | 'recreate';

/** Delivered synchronously after a start, restart or recreate commits RUNNING. */
export interface DemoServerRunningEvent {
	readonly serverId: string;
	readonly reason: DemoServerRunningReason;
}

export type DemoServerRunningListener = (event: DemoServerRunningEvent) => void;

/**
 * The owning node's memory picture for one server, read from the same model
 * that backs ListNodes/GetNode. `allocatedMb` already includes the server's
 * current allocation, so an increase is admitted against
 * `allocatedMb + (requested - currentMemoryMb)`.
 */
export interface DemoNodeMemoryCapacity {
	readonly nodeId: string;
	readonly nodeName: string;
	readonly limitMb: bigint;
	readonly allocatedMb: bigint;
	readonly currentMemoryMb: number;
}

export interface DemoFleetEvents {
	/** Subscribe to every event on this fleet instance. */
	subscribe(listener: DemoFleetListener): () => void;
	/**
	 * Deliver the current tail as a `logs` snapshot, then forward live log,
	 * metric, command-result and reset events. Throws NotFound for an unknown
	 * server so a socket adapter can refuse the subscription.
	 */
	subscribeLogs(serverId: string, tail: number, listener: DemoFleetListener): () => void;
}

/**
 * Read-only snapshots. Every returned message is cloned, so callers cannot
 * mutate the model that backs the handlers.
 */
export interface DemoFleetState {
	nodes(): Node[];
	servers(): Server[];
	server(id: string): Server | undefined;
	logs(serverId: string, tail?: number): LogEntry[];
	metrics(serverId: string): DemoServerMetrics | undefined;
	/** Increments when Reset replaces the model. */
	generation(): number;
	/** Increments after every state mutation. */
	revision(): number;
}

/** Explicit, typed subset of NodeService implemented by the demo. */
export interface DemoNodeServiceHandlers {
	listNodes(request: ListNodesRequest): ListNodesResponse;
	getNode(request: GetNodeRequest): GetNodeResponse;
	pingNode(request: PingNodeRequest): PingNodeResponse;
}

/** Explicit, typed subset of ServerService implemented by the demo. */
export interface DemoServerServiceHandlers {
	listServers(request: ListServersRequest): ListServersResponse;
	getServer(request: GetServerRequest): GetServerResponse;
	getServerLogs(request: GetServerLogsRequest): GetServerLogsResponse;
	clearServerLogs(request: ClearServerLogsRequest): ClearServerLogsResponse;
	getNextAvailablePort(request: GetNextAvailablePortRequest): GetNextAvailablePortResponse;
	createServer(request: CreateServerRequest): CreateServerResponse;
	updateServer(request: UpdateServerRequest): UpdateServerResponse;
	deleteServer(request: DeleteServerRequest): DeleteServerResponse;
	startServer(request: StartServerRequest): StartServerResponse;
	stopServer(request: StopServerRequest): StopServerResponse;
	pauseServer(request: PauseServerRequest): PauseServerResponse;
	deepSleepServer(request: DeepSleepServerRequest): DeepSleepServerResponse;
	restartServer(request: RestartServerRequest): RestartServerResponse;
	recreateServer(request: RecreateServerRequest): RecreateServerResponse;
	sendCommand(request: SendCommandRequest): SendCommandResponse;
	listServerPlayers(request: ListServerPlayersRequest): ListServerPlayersResponse;
}

/**
 * One independently editable demo fleet. Build one per tab/session; never
 * share it between visitors.
 */
export interface DemoFleet {
	readonly nodeService: DemoNodeServiceHandlers;
	readonly serverService: DemoServerServiceHandlers;
	readonly state: DemoFleetState;
	readonly events: DemoFleetEvents;
	/**
	 * Notify when a server reaches RUNNING through start, restart or recreate.
	 * Settings uses this local seam to apply only NEXT_RESTART batches. Listeners
	 * persist across `reset()`, like the registered service handlers.
	 */
	onServerRunning(listener: DemoServerRunningListener): () => void;
	/**
	 * Read the owning node's memory limit and current allocation for a server.
	 * Settings uses this before accepting a scheduled memory increase; the
	 * values come from the same nodeStats projection ListNodes/GetNode return.
	 * Unknown/deleted servers return undefined.
	 */
	nodeMemoryCapacity(serverId: string): DemoNodeMemoryCapacity | undefined;
	/**
	 * Apply a committed Settings runtime patch to the synthetic server. Only
	 * fields the fleet can render are accepted; the allocation is visible
	 * through GetServer and node stats afterwards.
	 */
	applyRuntimePatch(serverId: string, patch: { memory?: number }): void;
	/** Rebuild the documented seed, invalidate created IDs and emit `reset`. */
	reset(): void;
}
