// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Shared runtime for the public demo build. This module is only reachable from
// the demo-selected panel-transport/session modules; the ordinary Panel build
// never imports it. It owns the single per-session model, the typed handler
// registry, the explicit unavailable surface and the reset lifecycle.
import { create } from '@bufbuild/protobuf';
import type { DescService } from '@bufbuild/protobuf';
import type { ServiceImpl } from '@connectrpc/connect';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
	ModLoader,
	PermissionSchema,
	ServerSchema,
	ServerStatus,
	UserSchema,
	type Permission,
	type Server,
	type User
} from '$lib/proto/carbonpanel/v1/common_pb';
import type { LogEntry } from '$lib/proto/carbonpanel/v1/server_pb';
import { LogEntrySchema } from '$lib/proto/carbonpanel/v1/server_pb';
import {
	NodeSchema,
	NodeStatus,
	type Node as NodeMessage
} from '$lib/proto/carbonpanel/v1/node_pb';
import { findDemoFleet } from './fleet/registry';
import {
	DEMO_NODE_EDGE_ID,
	DEMO_NODE_LOCAL_ID,
	DEMO_SERVER_MODDED_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_VANILLA_ID
} from './ids';

export const DEMO_FIXTURE_VERSION = 1;
export const PUBLIC_DEMO_GLOBAL = '__CARBON_PUBLIC_DEMO__';

const NODE_LOCAL_ID = DEMO_NODE_LOCAL_ID;
const NODE_EDGE_ID = DEMO_NODE_EDGE_ID;
const NODE_LOCAL_MEMORY_MB = 16_384n;
const NODE_EDGE_MEMORY_MB = 8_192n;

const SEED_TIME = new Date('2026-12-01T09:00:00Z');

function at(minutes: number): Date {
	return new Date(SEED_TIME.getTime() + minutes * 60_000);
}

export interface DemoSession {
	token: string;
	user: User;
	permissions: Permission[];
}

export interface DemoModel {
	generation: number;
	session: DemoSession;
	nodes: NodeMessage[];
	servers: Server[];
	logs: Map<string, LogEntry[]>;
}

export interface RestRouteContext {
	params: Record<string, string>;
	request: Request;
}

export type RestHandler = (context: RestRouteContext) => Response | Promise<Response>;

export interface ServiceRegistration {
	service: DescService;
	implementation: Record<string, unknown>;
}

export interface DeniedRequest {
	kind: 'rest' | 'rpc' | 'socket' | 'external' | 'xhr' | 'navigation' | 'resource';
	method: string;
	url: string;
	reason: string;
}

export interface PublicDemoProperties {
	profile: 'public-demo';
	sourceRevision: string;
	fixtureVersion: number;
	generation: number;
	guardInstalled: boolean;
	session: { userId: string; username: string; authenticated: true };
	counts: { nodes: number; servers: number; running: number };
	services: Array<{ typeName: string; implemented: string[]; declared: string[] }>;
	restRoutes: string[];
	deniedRequests: DeniedRequest[];
}

function demoUser(): User {
	return create(UserSchema, {
		id: 'demo-operator',
		username: 'demo_operator',
		email: 'demo_operator@example.invalid',
		authProvider: 'demo',
		isActive: true,
		roles: ['admin'],
		localRoles: ['admin'],
		createdAt: timestampFromDate(at(-60 * 24 * 30))
	});
}

function demoPermissions(): Permission[] {
	return [
		create(PermissionSchema, {
			resource: '*',
			action: '*',
			objectId: '*'
		})
	];
}

function demoNodes(servers: Server[]): NodeMessage[] {
	const localServers = servers.filter((server) => server.nodeId === NODE_LOCAL_ID);
	const allocated = localServers.reduce((total, server) => total + BigInt(server.memory), 0n);
	const running = localServers.filter((server) => server.status === ServerStatus.RUNNING).length;
	return [
		create(NodeSchema, {
			id: NODE_LOCAL_ID,
			name: 'Demo Local',
			host: 'unix:///var/run/docker.sock',
			advertisedIp: '127.0.0.1',
			enabled: true,
			status: NodeStatus.ONLINE,
			isLocal: true,
			maxMemoryMb: NODE_LOCAL_MEMORY_MB,
			maxServers: 20,
			serverCount: localServers.length,
			runningCount: running,
			allocatedMemoryMb: allocated,
			totalMemoryMb: NODE_LOCAL_MEMORY_MB,
			availableMemoryMb: NODE_LOCAL_MEMORY_MB - allocated,
			createdAt: timestampFromDate(at(-60 * 24 * 45)),
			updatedAt: timestampFromDate(at(-3))
		}),
		create(NodeSchema, {
			id: NODE_EDGE_ID,
			name: 'Demo Edge',
			host: 'tcp://demo-edge.invalid:2376',
			advertisedIp: '192.0.2.10',
			enabled: true,
			status: NodeStatus.ONLINE,
			isLocal: false,
			maxMemoryMb: NODE_EDGE_MEMORY_MB,
			maxServers: 8,
			serverCount: 0,
			runningCount: 0,
			allocatedMemoryMb: 0n,
			totalMemoryMb: NODE_EDGE_MEMORY_MB,
			availableMemoryMb: NODE_EDGE_MEMORY_MB,
			createdAt: timestampFromDate(at(-60 * 24 * 40)),
			updatedAt: timestampFromDate(at(-12))
		})
	];
}

function demoServers(): Server[] {
	const base = {
		nodeId: NODE_LOCAL_ID,
		createdAt: timestampFromDate(at(-60 * 24 * 20)),
		updatedAt: timestampFromDate(at(-2)),
		joinObservationKind: 'stopped'
	};
	return [
		create(ServerSchema, {
			...base,
			id: DEMO_SERVER_VANILLA_ID,
			name: 'Demo Vanilla',
			description: 'A synthetic running vanilla Survival server.',
			modLoader: ModLoader.VANILLA,
			mcVersion: '1.21.4',
			status: ServerStatus.RUNNING,
			port: 25565,
			maxPlayers: 20,
			memory: 4_096,
			dataPath: '/demo/servers/demo-server-vanilla',
			containerId: 'demo-container-vanilla',
			lastStarted: timestampFromDate(at(-14)),
			javaVersion: 21,
			dockerImage: 'itzg/minecraft-server:java21',
			autoStart: true,
			memoryUsage: 2_600n,
			cpuPercent: 12.4,
			diskUsage: 3_100_000_000n,
			diskTotal: 50_000_000_000n,
			playersOnline: 2,
			worldSize: 2_800_000_000n,
			tps: 20,
			slpAvailable: true,
			slpLatencyMs: 8n,
			motd: 'Carbon Panel public demo',
			serverVersion: '1.21.4',
			protocolVersion: 769,
			playerSample: ['demo_ada', 'demo_bren'],
			maxPlayersSlp: 20,
			joinObservationKind: 'playable',
			updatedAt: timestampFromDate(at(-2))
		}),
		create(ServerSchema, {
			...base,
			id: DEMO_SERVER_PAPER_ID,
			name: 'Demo Paper',
			description: 'A synthetic stopped Paper server.',
			modLoader: ModLoader.PAPER,
			mcVersion: '1.21.4',
			status: ServerStatus.STOPPED,
			port: 25566,
			maxPlayers: 10,
			memory: 3_072,
			dataPath: '/demo/servers/demo-server-paper',
			javaVersion: 21,
			dockerImage: 'itzg/minecraft-server:java21',
			autoStart: false,
			diskUsage: 1_700_000_000n,
			diskTotal: 50_000_000_000n,
			worldSize: 1_500_000_000n,
			updatedAt: timestampFromDate(at(-5))
		}),
		create(ServerSchema, {
			...base,
			id: DEMO_SERVER_MODDED_ID,
			name: 'Demo Modded',
			description: 'A synthetic stopped NeoForge server.',
			modLoader: ModLoader.NEOFORGE,
			loaderVersion: '21.1.84',
			mcVersion: '1.21.1',
			status: ServerStatus.STOPPED,
			port: 25567,
			maxPlayers: 8,
			memory: 6_144,
			dataPath: '/demo/servers/demo-server-modded',
			javaVersion: 21,
			dockerImage: 'itzg/minecraft-server:java21',
			autoStart: false,
			diskUsage: 4_200_000_000n,
			diskTotal: 50_000_000_000n,
			worldSize: 4_000_000_000n,
			updatedAt: timestampFromDate(at(-9))
		})
	];
}

function demoLogs(): Map<string, LogEntry[]> {
	const lines = (messages: string[]): LogEntry[] =>
		messages.map((message, index) =>
			create(LogEntrySchema, {
				timestamp: timestampFromDate(at(-15 + index)),
				message,
				level: 'INFO',
				source: 'demo'
			})
		);
	return new Map([
		[
			DEMO_SERVER_VANILLA_ID,
			lines([
				'[09:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.4',
				'[09:00:02] [Server thread/INFO]: Preparing level "world"',
				'[09:00:04] [Server thread/INFO]: Done (2.114s)! For help, type "help"',
				'[09:00:08] [Server thread/INFO]: demo_ada joined the game',
				'[09:00:12] [Server thread/INFO]: demo_bren joined the game'
			])
		],
		[
			DEMO_SERVER_PAPER_ID,
			lines([
				'[08:40:00] [Server thread/INFO]: Starting minecraft server version 1.21.4',
				'[08:40:03] [Server thread/INFO]: Done (2.809s)! For help, type "help"',
				'[08:41:00] [Server thread/INFO]: Stopping server'
			])
		],
		[
			DEMO_SERVER_MODDED_ID,
			lines([
				'[08:10:00] [Server thread/INFO]: Starting minecraft server version 1.21.1',
				'[08:10:06] [Server thread/INFO]: NeoForge 21.1.84 initialized',
				'[08:11:00] [Server thread/INFO]: Stopping server'
			])
		]
	]);
}

/** Build a fresh deterministic model. Reset replaces the whole object. */
export function createDemoModel(generation = 0): DemoModel {
	const servers = demoServers();
	return {
		generation,
		session: {
			// A local placeholder, never a real credential and never persisted.
			token: `demo-session-${generation + 1}`,
			user: demoUser(),
			permissions: demoPermissions()
		},
		nodes: demoNodes(servers),
		servers,
		logs: demoLogs()
	};
}

function normalizePath(path: string): string {
	const withoutQuery = path.split('?')[0].split('#')[0];
	if (withoutQuery.length > 1 && withoutQuery.endsWith('/')) return withoutQuery.slice(0, -1);
	return withoutQuery;
}

function matchRestPath(pattern: string, pathname: string): Record<string, string> | null {
	const patternParts = normalizePath(pattern).split('/');
	const pathParts = normalizePath(pathname).split('/');
	if (patternParts.length !== pathParts.length) return null;
	const params: Record<string, string> = {};
	for (let index = 0; index < patternParts.length; index++) {
		const expected = patternParts[index];
		const actual = pathParts[index];
		if (expected.startsWith(':')) {
			if (!actual) return null;
			params[expected.slice(1)] = decodeURIComponent(actual);
		} else if (expected !== actual) {
			return null;
		}
	}
	return params;
}

export class PublicDemoRuntime {
	private model: DemoModel = createDemoModel();
	private registryVersionValue = 0;
	private readonly services = new Map<string, ServiceRegistration>();
	private readonly restHandlers = new Map<
		string,
		{ method: string; pattern: string; handler: RestHandler }
	>();
	private readonly denied: DeniedRequest[] = [];
	private readonly teardowns = new Set<() => void>();
	private readonly resetListeners = new Set<() => void>();
	private guardInstalled = false;

	get registryVersion(): number {
		return this.registryVersionValue;
	}

	get currentModel(): DemoModel {
		return this.model;
	}

	markGuardInstalled(): void {
		this.guardInstalled = true;
	}

	registerService<Desc extends DescService>(
		service: Desc,
		implementation: Partial<ServiceImpl<Desc>>
	): void {
		const existing = this.services.get(service.typeName);
		const merged = {
			...(existing?.implementation ?? {}),
			...(implementation as Record<string, unknown>)
		};
		this.services.set(service.typeName, { service, implementation: merged });
		this.registryVersionValue++;
	}

	getServiceRegistrations(): ServiceRegistration[] {
		return [...this.services.values()];
	}

	registerRestHandler(method: string, pattern: string, handler: RestHandler): void {
		const normalizedMethod = method.toUpperCase();
		const normalizedPattern = normalizePath(pattern);
		this.restHandlers.set(`${normalizedMethod} ${normalizedPattern}`, {
			method: normalizedMethod,
			pattern: normalizedPattern,
			handler
		});
	}

	restRouteKeys(): string[] {
		return [...this.restHandlers.keys()];
	}

	async dispatchRest(method: string, pathname: string, request: Request): Promise<Response | null> {
		const normalizedMethod = method.toUpperCase();
		for (const route of this.restHandlers.values()) {
			if (
				route.method !== normalizedMethod &&
				!(route.method === 'GET' && normalizedMethod === 'HEAD')
			) {
				continue;
			}
			const params = matchRestPath(route.pattern, pathname);
			if (!params) continue;
			return await route.handler({ params, request });
		}
		return null;
	}

	recordDenied(kind: DeniedRequest['kind'], method: string, url: string, reason: string): void {
		this.denied.push({ kind, method, url, reason });
		if (this.denied.length > 50) this.denied.shift();
	}

	registerTeardown(teardown: () => void): () => void {
		this.teardowns.add(teardown);
		return () => this.teardowns.delete(teardown);
	}

	onReset(listener: () => void): () => void {
		this.resetListeners.add(listener);
		return () => this.resetListeners.delete(listener);
	}

	properties(): PublicDemoProperties {
		// Once OSS-516's fleet is registered it is the single source of truth;
		// the runtime model is only the pre-registration boot fallback.
		const fleet = findDemoFleet(this);
		const servers = fleet ? fleet.state.servers() : this.model.servers;
		const nodes = fleet ? fleet.state.nodes() : this.model.nodes;
		return {
			profile: 'public-demo',
			sourceRevision:
				typeof __DEMO_SOURCE_REVISION__ !== 'undefined' && __DEMO_SOURCE_REVISION__
					? __DEMO_SOURCE_REVISION__
					: typeof __APP_VERSION__ !== 'undefined'
						? __APP_VERSION__
						: 'unknown',
			fixtureVersion: DEMO_FIXTURE_VERSION,
			generation: this.model.generation,
			guardInstalled: this.guardInstalled,
			session: {
				userId: this.model.session.user.id,
				username: this.model.session.user.username,
				authenticated: true
			},
			counts: {
				nodes: nodes.length,
				servers: servers.length,
				running: servers.filter((server) => server.status === ServerStatus.RUNNING).length
			},
			services: [...this.services.values()].map((registration) => ({
				typeName: registration.service.typeName,
				implemented: Object.keys(registration.implementation),
				declared: Object.keys(registration.service.method)
			})),
			restRoutes: this.restRouteKeys(),
			deniedRequests: [...this.denied]
		};
	}

	/**
	 * Reset the current tab: fence late work, close simulated sockets and
	 * rebuild the seed. Registered handlers stay installed; read the model from
	 * `currentModel` rather than capturing it to survive a reset.
	 */
	reset(): DemoModel {
		for (const teardown of this.teardowns) {
			try {
				teardown();
			} catch {
				// A single simulated resource must not block the reset.
			}
		}
		this.teardowns.clear();
		for (const listener of this.resetListeners) {
			try {
				listener();
			} catch {
				// Reset listeners are isolated like teardown hooks.
			}
		}
		this.denied.length = 0;
		this.model = createDemoModel(this.model.generation + 1);
		this.registryVersionValue++;
		return this.model;
	}
}

let runtime: PublicDemoRuntime | null = null;

export function getPublicDemoRuntime(): PublicDemoRuntime {
	if (runtime) return runtime;
	const globalRuntime = (globalThis as Record<string, unknown>)[PUBLIC_DEMO_GLOBAL];
	if (globalRuntime instanceof PublicDemoRuntime) {
		runtime = globalRuntime;
		return runtime;
	}
	runtime = new PublicDemoRuntime();
	(globalThis as Record<string, unknown>)[PUBLIC_DEMO_GLOBAL] = runtime;
	return runtime;
}

/** Registration helpers for adapters that arrive after the foundation. */
export function registerPublicDemoService<Desc extends DescService>(
	service: Desc,
	implementation: Partial<ServiceImpl<Desc>>
): void {
	getPublicDemoRuntime().registerService(service, implementation);
}

export function registerPublicDemoRestHandler(
	method: string,
	pattern: string,
	handler: RestHandler
): void {
	getPublicDemoRuntime().registerRestHandler(method, pattern, handler);
}

export function getPublicDemoProperties(): PublicDemoProperties {
	return getPublicDemoRuntime().properties();
}
