// SPDX-License-Identifier: MPL-2.0

/**
 * Deterministic read-only fixtures for the server-detail content surfaces
 * (Files, Backups, Activity, Modules and installed mods/plugins).
 *
 * Everything here is synthetic and server-relative. No fixture references a
 * host path, a real downloadable archive, or an external provider URL.
 */

import { clone, create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
	ActivityLogEntrySchema,
	type ActivityLogEntry
} from '$lib/proto/carbonpanel/v1/activity_pb';
import { BackupRecordSchema, type BackupRecord } from '$lib/proto/carbonpanel/v1/backup_pb';
import {
	ModulePortSchema,
	ModuleSchema,
	ModuleStatus,
	ModuleTemplateSchema,
	ModuleTemplateType,
	type Module,
	type ModuleTemplate
} from '$lib/proto/carbonpanel/v1/module_pb';
import { ModSchema, type Mod } from '$lib/proto/carbonpanel/v1/mod_pb';
import {
	LifecycleOperationSchema,
	type LifecycleOperation
} from '$lib/proto/carbonpanel/v1/operation_pb';
import {
	DEMO_NODE_LOCAL_ID,
	DEMO_SERVER_MODDED_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_VANILLA_ID
} from '../../ids';
import type { MemoryDemoFileStore } from '../file-store';

const EPOCH = new Date('2026-12-04T12:00:00Z');
export const DEMO_SERVER_CONTENT_EPOCH_SECONDS = Math.floor(EPOCH.getTime() / 1000);

export const DEMO_CONTENT_SERVER_IDS = [
	DEMO_SERVER_VANILLA_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_MODDED_ID
] as const;

export type DemoContentServerId = (typeof DEMO_CONTENT_SERVER_IDS)[number];

export const DEMO_SERVER_NAMES: Record<DemoContentServerId, string> = {
	[DEMO_SERVER_VANILLA_ID]: 'Demo Vanilla',
	[DEMO_SERVER_PAPER_ID]: 'Demo Paper',
	[DEMO_SERVER_MODDED_ID]: 'Demo Modded'
};

export function isDemoContentServer(serverId: string): serverId is DemoContentServerId {
	return (DEMO_CONTENT_SERVER_IDS as readonly string[]).includes(serverId);
}

function at(minutes: number): Date {
	return new Date(EPOCH.getTime() + minutes * 60_000);
}

function binary(size: number, fill: number): Uint8Array {
	return new Uint8Array(size).fill(fill);
}

/**
 * Seed one bounded, server-relative file tree. The store's clock is fixed by
 * the caller, so every reset produces the same paths, sizes and timestamps.
 */
export function seedDemoServerFiles(
	serverId: DemoContentServerId,
	store: MemoryDemoFileStore
): void {
	const properties = (motd: string, maxPlayers: number) =>
		`motd=${motd}\nmax-players=${maxPlayers}\ndifficulty=normal\nonline-mode=true\n`;

	switch (serverId) {
		case DEMO_SERVER_VANILLA_ID:
			store.writeText('/server.properties', properties('Demo Vanilla | Carbon Panel sample', 10));
			store.writeText('/eula.txt', 'eula=true\n');
			store.writeText('/ops.json', '[]\n');
			store.writeText(
				'/logs/latest.log',
				'[12:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.1\n' +
					'[12:00:02] [Server thread/INFO]: Preparing level "world"\n' +
					'[12:00:05] [Server thread/INFO]: Done (2.874s)! For help, type "help"\n' +
					'[12:30:00] [Server thread/INFO]: Alex joined the game\n'
			);
			store.writeText(
				'/world/datapacks/README.txt',
				'Synthetic demo datapacks. No real provider downloads.\n'
			);
			store.writeBytes('/world/level.dat', binary(4096, 0x1a));
			store.writeBytes('/world/region/r.0.0.mca', binary(8192, 0x0b));
			break;
		case DEMO_SERVER_PAPER_ID:
			store.writeText('/server.properties', properties('Demo Paper | Carbon Panel sample', 20));
			store.writeText('/eula.txt', 'eula=true\n');
			store.writeText(
				'/config/paper-global.yml',
				'_version: 29\nsettings:\n  velocity:\n    enabled: false\n'
			);
			store.writeText(
				'/plugins/README.txt',
				'Synthetic Paper plugins live here. Installs are read-only in this demo.\n'
			);
			store.writeBytes('/plugins/demo-essentials-1.0.0.jar', binary(524_288, 0x50));
			store.writeBytes('/world/level.dat', binary(4096, 0x1b));
			break;
		case DEMO_SERVER_MODDED_ID:
			store.writeText('/server.properties', properties('Demo Modded | Carbon Panel sample', 8));
			store.writeText('/eula.txt', 'eula=true\n');
			store.writeText('/config/neoforge-common.toml', '[general]\nshowLoadWarnings = false\n');
			store.writeText(
				'/mods/README.txt',
				'Synthetic NeoForge mods live here. Installs are read-only in this demo.\n'
			);
			store.writeBytes('/mods/demo-neoforge-mod-1.0.0.jar', binary(786_432, 0x4e));
			store.writeBytes('/mods/demo-neoforge-lib-2.1.0.jar', binary(262_144, 0x4c));
			store.writeBytes('/world/level.dat', binary(4096, 0x1c));
			break;
	}
}

type BackupSeed = {
	name: string;
	sizeBytes: bigint;
	minutesAgo: number;
	locked: boolean;
	status: string;
};

const BACKUP_SEEDS: Record<DemoContentServerId, BackupSeed[]> = {
	[DEMO_SERVER_VANILLA_ID]: [
		{
			name: 'demo-vanilla-daily-2026-12-04',
			sizeBytes: 268_435_456n,
			minutesAgo: 60,
			locked: true,
			status: 'completed'
		},
		{
			name: 'demo-vanilla-daily-2026-12-03',
			sizeBytes: 267_911_168n,
			minutesAgo: 24 * 60,
			locked: false,
			status: 'completed'
		},
		{
			name: 'demo-vanilla-manual-before-update',
			sizeBytes: 264_241_152n,
			minutesAgo: 3 * 24 * 60,
			locked: false,
			status: 'completed'
		}
	],
	[DEMO_SERVER_PAPER_ID]: [
		{
			name: 'demo-paper-daily-2026-12-03',
			sizeBytes: 201_326_592n,
			minutesAgo: 24 * 60,
			locked: false,
			status: 'completed'
		},
		{
			name: 'demo-paper-manual-before-plugin-install',
			sizeBytes: 199_229_440n,
			minutesAgo: 6 * 24 * 60,
			locked: false,
			status: 'completed'
		}
	],
	[DEMO_SERVER_MODDED_ID]: [
		{
			name: 'demo-modded-daily-2026-12-03',
			sizeBytes: 1_181_116_416n,
			minutesAgo: 24 * 60,
			locked: true,
			status: 'completed'
		},
		{
			name: 'demo-modded-manual-before-loader-pin',
			sizeBytes: 1_174_405_120n,
			minutesAgo: 9 * 24 * 60,
			locked: false,
			status: 'completed'
		}
	]
};

export function demoBackups(serverId: DemoContentServerId): BackupRecord[] {
	return BACKUP_SEEDS[serverId].map((seed) =>
		create(BackupRecordSchema, {
			id: `demo-backup-${serverId.replace('demo-server-', '')}-${seed.name}`,
			serverId,
			name: seed.name,
			sizeBytes: seed.sizeBytes,
			sha256: '',
			locked: seed.locked,
			status: seed.status,
			createdAt: timestampFromDate(at(-seed.minutesAgo))
		})
	);
}

function properties(value: Record<string, unknown>): string {
	return JSON.stringify(value);
}

type ActivitySeed = {
	event: string;
	actor: string;
	minutesAgo: number;
	subjectType: string;
	properties: Record<string, unknown>;
};

const ACTIVITY_SEEDS: Record<DemoContentServerId, ActivitySeed[]> = {
	[DEMO_SERVER_VANILLA_ID]: [
		{
			event: 'player.whitelist.add',
			actor: 'demo_operator',
			minutesAgo: 12,
			subjectType: 'player',
			properties: { target_name: 'Alex', outcome: 'success' }
		},
		{
			event: 'server.restart',
			actor: 'demo_operator',
			minutesAgo: 120,
			subjectType: 'server',
			properties: { outcome: 'success', reason: 'scheduled maintenance' }
		},
		{
			event: 'world_view.overlay.set',
			actor: 'demo_operator',
			minutesAgo: 180,
			subjectType: 'server',
			properties: { outcome: 'success', level_name: 'world' }
		}
	],
	[DEMO_SERVER_PAPER_ID]: [
		{
			event: 'server.stop',
			actor: 'demo_operator',
			minutesAgo: 24 * 60,
			subjectType: 'server',
			properties: { outcome: 'success' }
		},
		{
			event: 'mod.install',
			actor: 'demo_operator',
			minutesAgo: 6 * 24 * 60,
			subjectType: 'mod',
			properties: {
				outcome: 'success',
				display_name: 'Demo Essentials',
				file: 'demo-essentials-1.0.0.jar'
			}
		}
	],
	[DEMO_SERVER_MODDED_ID]: [
		{
			event: 'server.start',
			actor: 'demo_operator',
			minutesAgo: 2 * 24 * 60,
			subjectType: 'server',
			properties: { outcome: 'success' }
		},
		{
			event: 'world.bind',
			actor: 'demo_operator',
			minutesAgo: 9 * 24 * 60,
			subjectType: 'server',
			properties: { outcome: 'success', level_name: 'world' }
		}
	]
};

export function demoActivity(serverId: DemoContentServerId): ActivityLogEntry[] {
	return ACTIVITY_SEEDS[serverId].map((seed) =>
		create(ActivityLogEntrySchema, {
			id: `demo-activity-${serverId.replace('demo-server-', '')}-${seed.event}-${seed.minutesAgo}`,
			actorId: 'demo-operator',
			actorName: seed.actor,
			ip: '203.0.113.10',
			event: seed.event,
			subjectType: seed.subjectType,
			subjectId:
				seed.subjectType === 'player'
					? 'demo-player-alex'
					: seed.subjectType === 'mod'
						? 'demo-essentials-1.0.0.jar'
						: serverId,
			properties: properties(seed.properties),
			createdAt: timestampFromDate(at(-seed.minutesAgo)),
			requestId: ''
		})
	);
}

type OperationSeed = {
	kind: string;
	minutesAgo: number;
	phase: string;
	outcome: string;
	nextAction: string;
	reason: string;
};

const OPERATION_SEEDS: Record<DemoContentServerId, OperationSeed[]> = {
	[DEMO_SERVER_VANILLA_ID]: [
		{
			kind: 'restart',
			minutesAgo: 120,
			phase: 'complete',
			outcome: 'success',
			nextAction: 'none',
			reason: 'Server restarted successfully.'
		}
	],
	[DEMO_SERVER_PAPER_ID]: [
		{
			kind: 'stop',
			minutesAgo: 24 * 60,
			phase: 'complete',
			outcome: 'success',
			nextAction: 'none',
			reason: 'Server stopped successfully.'
		}
	],
	[DEMO_SERVER_MODDED_ID]: [
		{
			kind: 'start',
			minutesAgo: 2 * 24 * 60,
			phase: 'complete',
			outcome: 'success',
			nextAction: 'none',
			reason: 'Server started successfully.'
		}
	]
};

export function demoOperations(serverId: DemoContentServerId): LifecycleOperation[] {
	return OPERATION_SEEDS[serverId].map((seed) =>
		create(LifecycleOperationSchema, {
			id: `demo-operation-${serverId.replace('demo-server-', '')}-${seed.kind}`,
			serverId,
			kind: seed.kind,
			phase: seed.phase,
			outcome: seed.outcome,
			nextAction: seed.nextAction,
			reason: seed.reason,
			holdsLock: false,
			hasContainer: true,
			endpointGeneration: 1n,
			lastError: '',
			startedAt: timestampFromDate(at(-seed.minutesAgo)),
			updatedAt: timestampFromDate(at(-seed.minutesAgo + 1)),
			requestId: '',
			nodeId: DEMO_NODE_LOCAL_ID,
			requestKey: `demo-request-${seed.kind}`,
			reasonCode: '',
			correlation: 'matched'
		})
	);
}

/**
 * Per-runtime copies of the template seed. The guarded read-path clone is in
 * `listModuleTemplates`: a returned template never aliases this runtime's seed,
 * so a visitor mutation cannot leak into the next read. Keeping the reset copy
 * separate also isolates the module-level fixture from every runtime.
 */
export function cloneDemoModuleTemplates(): ModuleTemplate[] {
	return DEMO_MODULE_TEMPLATES.map((template) => clone(ModuleTemplateSchema, template));
}

const DEMO_MODULE_TEMPLATES: ModuleTemplate[] = [
	create(ModuleTemplateSchema, {
		id: 'demo-template-metrics',
		name: 'Demo Metrics',
		description: 'Synthetic metrics sidecar for the public demo fleet.',
		type: ModuleTemplateType.BUILTIN,
		dockerImage: 'demo/metrics:1',
		category: 'monitoring',
		icon: 'Activity',
		requiresServer: true,
		supportsProxy: false,
		healthCheckPath: '/health',
		healthCheckPort: 9100,
		ports: [
			create(ModulePortSchema, {
				name: 'Metrics',
				containerPort: 9100,
				hostPort: 19100,
				protocol: 'tcp',
				proxyEnabled: false,
				exposePublic: false
			})
		],
		createdAt: timestampFromDate(at(-90 * 24 * 60)),
		updatedAt: timestampFromDate(at(-7 * 24 * 60))
	}),
	create(ModuleTemplateSchema, {
		id: 'demo-template-map',
		name: 'Demo Map Sidecar',
		description: 'Synthetic map companion sidecar; no external renderer or URL.',
		type: ModuleTemplateType.BUILTIN,
		dockerImage: 'demo/map:1',
		category: 'maps',
		icon: 'Map',
		requiresServer: true,
		supportsProxy: true,
		healthCheckPath: '/health',
		healthCheckPort: 8100,
		ports: [
			create(ModulePortSchema, {
				name: 'Map',
				containerPort: 8100,
				hostPort: 18100,
				protocol: 'tcp',
				proxyEnabled: true,
				exposePublic: false
			})
		],
		createdAt: timestampFromDate(at(-90 * 24 * 60)),
		updatedAt: timestampFromDate(at(-10 * 24 * 60))
	})
];

const MODULE_SEEDS: Record<
	DemoContentServerId,
	Array<{
		id: string;
		name: string;
		templateId: string;
		status: ModuleStatus;
		containerId: string;
		memory: number;
		cpuLimit: number;
		autoStart: boolean;
		memoryUsage: number;
		cpuPercent: number;
		minutesAgo: number;
	}>
> = {
	[DEMO_SERVER_VANILLA_ID]: [
		{
			id: 'demo-module-vanilla-metrics',
			name: 'Demo Metrics',
			templateId: 'demo-template-metrics',
			status: ModuleStatus.RUNNING,
			containerId: 'demo-module-metrics-01',
			memory: 128,
			cpuLimit: 0.5,
			autoStart: true,
			memoryUsage: 64,
			cpuPercent: 6.4,
			minutesAgo: 120
		}
	],
	[DEMO_SERVER_PAPER_ID]: [
		{
			id: 'demo-module-paper-map',
			name: 'Demo Map Sidecar',
			templateId: 'demo-template-map',
			status: ModuleStatus.STOPPED,
			containerId: '',
			memory: 256,
			cpuLimit: 1,
			autoStart: false,
			memoryUsage: 0,
			cpuPercent: 0,
			minutesAgo: 24 * 60
		}
	],
	[DEMO_SERVER_MODDED_ID]: [
		{
			id: 'demo-module-modded-metrics',
			name: 'Demo Metrics',
			templateId: 'demo-template-metrics',
			status: ModuleStatus.STOPPED,
			containerId: '',
			memory: 128,
			cpuLimit: 0.5,
			autoStart: false,
			memoryUsage: 0,
			cpuPercent: 0,
			minutesAgo: 2 * 24 * 60
		}
	]
};

export function demoModules(
	serverId: DemoContentServerId,
	templateSeed: readonly ModuleTemplate[] = DEMO_MODULE_TEMPLATES
): Module[] {
	const templates = new Map(templateSeed.map((template) => [template.id, template]));
	return MODULE_SEEDS[serverId].map((seed) => {
		const template = templates.get(seed.templateId);
		return create(ModuleSchema, {
			id: seed.id,
			name: seed.name,
			serverId,
			templateId: seed.templateId,
			containerId: seed.containerId,
			status: seed.status,
			memory: seed.memory,
			cpuLimit: seed.cpuLimit,
			autoStart: seed.autoStart,
			followServerLifecycle: true,
			detached: false,
			createdAt: timestampFromDate(at(-seed.minutesAgo)),
			updatedAt: timestampFromDate(at(-Math.min(seed.minutesAgo, 30))),
			lastStarted:
				seed.status === ModuleStatus.RUNNING ? timestampFromDate(at(-seed.minutesAgo)) : undefined,
			memoryUsage: seed.memoryUsage,
			cpuPercent: seed.cpuPercent,
			serverName: DEMO_SERVER_NAMES[serverId],
			templateName: template?.name ?? seed.templateId,
			ports: (template?.ports ?? []).map((port) => clone(ModulePortSchema, port)),
			createdByUserId: 'demo-operator',
			createdByUsername: 'demo_operator'
		});
	});
}

export function demoModuleById(
	moduleId: string,
	templateSeed: readonly ModuleTemplate[] = DEMO_MODULE_TEMPLATES
): Module | undefined {
	for (const serverId of DEMO_CONTENT_SERVER_IDS) {
		const module = demoModules(serverId, templateSeed).find(
			(candidate) => candidate.id === moduleId
		);
		if (module) return module;
	}
	return undefined;
}

const MOD_SEEDS: Record<
	DemoContentServerId,
	Array<{
		id: string;
		fileName: string;
		displayName: string;
		description: string;
		version: string;
		fileSize: bigint;
		enabled: boolean;
		minutesAgo: number;
	}>
> = {
	[DEMO_SERVER_VANILLA_ID]: [],
	[DEMO_SERVER_PAPER_ID]: [
		{
			id: 'demo-plugin-essentials',
			fileName: 'demo-essentials-1.0.0.jar',
			displayName: 'Demo Essentials',
			description: 'Synthetic Paper plugin used to exercise the installed-content table.',
			version: '1.0.0',
			fileSize: 524_288n,
			enabled: true,
			minutesAgo: 6 * 24 * 60
		}
	],
	[DEMO_SERVER_MODDED_ID]: [
		{
			id: 'demo-neoforge-mod',
			fileName: 'demo-neoforge-mod-1.0.0.jar',
			displayName: 'Demo NeoForge Mod',
			description: 'Synthetic NeoForge gameplay mod for the public demo fleet.',
			version: '1.0.0',
			fileSize: 786_432n,
			enabled: true,
			minutesAgo: 9 * 24 * 60
		},
		{
			id: 'demo-neoforge-lib',
			fileName: 'demo-neoforge-lib-2.1.0.jar',
			displayName: 'Demo NeoForge Library',
			description: 'Synthetic NeoForge library mod; disabled to show the filter state.',
			version: '2.1.0',
			fileSize: 262_144n,
			enabled: false,
			minutesAgo: 9 * 24 * 60
		}
	]
};

export function demoMods(serverId: DemoContentServerId): Mod[] {
	return MOD_SEEDS[serverId].map((seed) =>
		create(ModSchema, {
			id: seed.id,
			serverId,
			fileName: seed.fileName,
			displayName: seed.displayName,
			description: seed.description,
			version: seed.version,
			fileSize: seed.fileSize,
			uploadedAt: timestampFromDate(at(-seed.minutesAgo)),
			updatedAt: timestampFromDate(at(-seed.minutesAgo)),
			enabled: seed.enabled
		})
	);
}
