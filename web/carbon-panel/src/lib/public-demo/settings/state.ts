// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import {
	ConfigApplyWindow,
	type ConfigCategory,
	type ConfigProperty,
	ConfigCategorySchema,
	ConfigPropertySchema,
	type GetUpdateBatchResponse,
	GetUpdateBatchResponseSchema,
	StagedUpdateItemSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import {
	type ScheduledTask,
	ScheduledTaskSchema,
	type TaskExecution,
	TaskExecutionSchema,
	TaskStatus,
	TaskType,
	ScheduleType,
	ExecutionStatus
} from '$lib/proto/carbonpanel/v1/task_pb';
import type { InstalledDatapack } from '$lib/proto/carbonpanel/v1/datapack_pb';
import { DEMO_SERVER_VANILLA_ID } from '../ids';
import type { DemoNodeMemoryCapacity } from '../fleet/types';
import { createDemoIdentityState, type DemoIdentityState } from './identity';

// The fleet owns the node-memory projection; Settings consumes the one
// exported shape instead of keeping a structurally identical second interface.
export type { DemoNodeMemoryCapacity } from '../fleet/types';

export interface DemoConfigPropertySeed {
	key: string;
	label: string;
	value: string;
	defaultValue?: string;
	type: string;
	description: string;
	required?: boolean;
	system?: boolean;
	ephemeral?: boolean;
	envVar?: string;
	options?: string[];
}

export interface DemoConfigCategorySeed {
	name: string;
	properties: DemoConfigPropertySeed[];
}

export interface DemoUpdateBatchItem {
	id: string;
	kind: string;
	action: string;
	summary: string;
	/** Server-local datapack waiting in this batch (demo simulation). */
	stagedDatapack?: InstalledDatapack;
}

/**
 * The runtime fields the demo can apply honestly on the next restart. The
 * generated ServerRuntimePatch is wider; unsupported fields are refused when
 * staged instead of being accepted as a no-op.
 */
export interface DemoRuntimePatch {
	memory?: number;
}

export interface DemoUpdateBatch {
	id: string;
	serverId: string;
	window: ConfigApplyWindow;
	applyAtUnix: bigint;
	idleMinutes: number;
	revision: bigint;
	legacyCron: boolean;
	items: DemoUpdateBatchItem[];
	/** Staged config key/value diffs waiting in this batch (demo simulation). */
	stagedConfig?: Record<string, string>;
	/** Staged Server-owned runtime patch waiting in this batch. */
	stagedRuntime?: Required<DemoRuntimePatch>;
}

export interface DemoTaskRecord {
	task: ScheduledTask;
	executions: TaskExecution[];
}

/** Downstream existence check for servers created after the settings seed. */
export type DemoSettingsServerExists = (serverId: string) => boolean;

/** Apply a committed runtime patch to the fleet read model. */
export type DemoRuntimePatchApplier = (serverId: string, patch: DemoRuntimePatch) => void;

/** Move a committed datapack into the content lane's installed list. */
export type DemoStagedDatapackApplier = (serverId: string, datapack: InstalledDatapack) => void;

export type DemoNodeMemoryCapacityLookup = (serverId: string) => DemoNodeMemoryCapacity | undefined;

/**
 * The last publication refusal from the fleet start/restart/recreate seam. The
 * batch stays open and the live allocation is unchanged, so this message lets
 * the seam explain why the restart did not apply the staged change.
 */
export interface DemoBatchApplyError {
	serverId: string;
	message: string;
}

export interface DemoSettingsSessionState {
	serverConfigs: Map<string, ConfigCategory[]>;
	globalSettings: ConfigCategory[];
	batches: Map<string, DemoUpdateBatch>;
	tasks: Map<string, DemoTaskRecord[]>;
	/** Synthetic users, roles and permission matrix; never a real identity store. */
	identity: DemoIdentityState;
	nextBatchSeq: number;
	nextItemSeq: number;
	nextTaskSeq: number;
	nextExecutionSeq: number;
	/**
	 * The runtime/fleet owns server creation. Settings only consults this
	 * resolver when a request names a server outside the seeded set, so an ID
	 * that never existed still fails closed with NotFound.
	 */
	serverExists?: DemoSettingsServerExists;
	/**
	 * The fleet owns the server read model. Committing a staged runtime patch
	 * calls this so the applied allocation is visible through GetServer too.
	 */
	applyRuntimePatch?: DemoRuntimePatchApplier;
	/**
	 * The content lane owns the installed datapack list. Committing a staged
	 * datapack item calls this so the applied archive is visible through
	 * ListDatapacks and never applied twice.
	 */
	applyStagedDatapack?: DemoStagedDatapackApplier;
	/**
	 * The fleet owns node capacity. A scheduled memory increase is refused when
	 * the owning node cannot fit it; a standalone settings session without a
	 * fleet skips admission rather than inventing a limit.
	 */
	nodeMemoryCapacity?: DemoNodeMemoryCapacityLookup;
	/** Last batch refused when a restart tried to publish it. */
	lastBatchApplyError?: DemoBatchApplyError;
}

function cloneProperty(seed: DemoConfigPropertySeed): ConfigProperty {
	return create(ConfigPropertySchema, {
		key: seed.key,
		label: seed.label,
		value: seed.value,
		defaultValue: seed.defaultValue,
		type: seed.type,
		description: seed.description,
		required: seed.required ?? false,
		system: seed.system ?? false,
		ephemeral: seed.ephemeral ?? false,
		envVar: seed.envVar ?? '',
		options: seed.options ?? []
	});
}

function cloneCategory(seed: DemoConfigCategorySeed): ConfigCategory {
	return create(ConfigCategorySchema, {
		name: seed.name,
		properties: seed.properties.map(cloneProperty)
	});
}

function cloneCategories(seeds: DemoConfigCategorySeed[]): ConfigCategory[] {
	return seeds.map(cloneCategory);
}

export function cloneConfigCategories(categories: ConfigCategory[]): ConfigCategory[] {
	return categories.map((category) =>
		create(ConfigCategorySchema, {
			name: category.name,
			properties: category.properties.map((property) =>
				create(ConfigPropertySchema, {
					key: property.key,
					label: property.label,
					value: property.value,
					defaultValue: property.defaultValue,
					type: property.type,
					description: property.description,
					required: property.required,
					system: property.system,
					ephemeral: property.ephemeral,
					envVar: property.envVar,
					options: [...property.options]
				})
			)
		})
	);
}

export const DEFAULT_DEMO_SERVER_ID = DEMO_SERVER_VANILLA_ID;

const DEFAULT_SERVER_CONFIG: DemoConfigCategorySeed[] = [
	{
		name: 'Server Settings',
		properties: [
			{
				key: 'MOTD',
				label: 'Message of the Day',
				value: 'A Carbon Panel demo server',
				defaultValue: 'A Minecraft Server',
				type: 'text',
				description: 'Shown in the server list.',
				envVar: 'MOTD'
			},
			{
				key: 'MAX_PLAYERS',
				label: 'Max Players',
				value: '20',
				defaultValue: '20',
				type: 'number',
				description: 'Maximum concurrent players.',
				envVar: 'MAX_PLAYERS'
			},
			{
				key: 'DIFFICULTY',
				label: 'Difficulty',
				value: 'normal',
				defaultValue: 'easy',
				type: 'select',
				description: 'Game difficulty.',
				envVar: 'DIFFICULTY',
				options: ['peaceful', 'easy', 'normal', 'hard']
			}
		]
	},
	{
		name: 'Game Settings',
		properties: [
			{
				key: 'PVP',
				label: 'PVP',
				value: 'true',
				defaultValue: 'true',
				type: 'checkbox',
				description: 'Allow player combat.',
				envVar: 'PVP'
			},
			{
				key: 'VIEW_DISTANCE',
				label: 'View Distance',
				value: '10',
				defaultValue: '10',
				type: 'number',
				description: 'Server view distance in chunks.',
				envVar: 'VIEW_DISTANCE'
			}
		]
	},
	{
		name: 'Ops/Admins',
		properties: [
			{
				key: 'OPS',
				label: 'Operators',
				value: 'demo-operator',
				type: 'text',
				description: 'Comma-separated operator usernames.',
				envVar: 'OPS'
			}
		]
	}
];

const DEFAULT_GLOBAL_SETTINGS: DemoConfigCategorySeed[] = [
	{
		name: 'Server Settings',
		properties: [
			{
				key: 'TZ',
				label: 'Timezone',
				value: 'UTC',
				defaultValue: 'UTC',
				type: 'text',
				description: 'Default container timezone.',
				envVar: 'TZ'
			}
		]
	},
	{
		name: 'Ops/Admins',
		properties: [
			{
				key: 'OPS',
				label: 'Default Operators',
				value: 'demo-operator',
				type: 'text',
				description: 'Default operators applied to new servers.',
				envVar: 'OPS'
			}
		]
	}
];

export function createDefaultDemoServerConfig(): ConfigCategory[] {
	return cloneCategories(DEFAULT_SERVER_CONFIG);
}

export function createDefaultDemoGlobalSettings(): ConfigCategory[] {
	return cloneCategories(DEFAULT_GLOBAL_SETTINGS);
}

function seedTask(serverId: string): ScheduledTask {
	return create(ScheduledTaskSchema, {
		id: `task-demo-backup-${serverId}`,
		serverId,
		name: 'Nightly backup',
		description: 'Create a backup every night.',
		taskType: TaskType.BACKUP,
		status: TaskStatus.ENABLED,
		schedule: ScheduleType.CRON,
		cronExpr: '0 3 * * *',
		timezone: 'UTC',
		config: JSON.stringify({ backupName: 'nightly', compress: true, retentionDays: 7 }),
		timeout: 300,
		retryCount: 1,
		retryDelay: 30,
		requireOnline: false,
		failureNotify: true,
		createdAt: timestampFromMs(Date.UTC(2026, 0, 1, 0, 0, 0)),
		updatedAt: timestampFromMs(Date.UTC(2026, 0, 1, 0, 0, 0)),
		nextRun: timestampFromMs(Date.UTC(2026, 11, 5, 3, 0, 0))
	});
}

function seedExecution(serverId: string, taskId: string): TaskExecution {
	return create(TaskExecutionSchema, {
		id: `exec-demo-backup-1-${serverId}`,
		taskId,
		serverId,
		status: ExecutionStatus.COMPLETED,
		startedAt: timestampFromMs(Date.UTC(2026, 11, 4, 3, 0, 0)),
		endedAt: timestampFromMs(Date.UTC(2026, 11, 4, 3, 0, 12)),
		duration: 12000n,
		output: 'Backup completed.',
		error: '',
		retryNum: 0,
		trigger: 'scheduled'
	});
}

function seedServerSettings(state: DemoSettingsSessionState, serverId: string): void {
	state.serverConfigs.set(serverId, createDefaultDemoServerConfig());
	const task = seedTask(serverId);
	state.tasks.set(serverId, [{ task, executions: [seedExecution(serverId, task.id)] }]);
}

/**
 * Resolve settings for a seeded server or one created later in the fleet. The
 * default config and task seeds are reused verbatim; an ID the runtime does not
 * know about returns false so callers keep throwing NotFound.
 */
export function ensureDemoServerSettings(
	state: DemoSettingsSessionState,
	serverId: string
): boolean {
	const known = state.serverConfigs.has(serverId);
	if (state.serverExists) {
		// The fleet owns existence. Consulting it on every access also drops
		// stale settings/tasks/batches for a server deleted this session.
		if (!state.serverExists(serverId)) {
			state.serverConfigs.delete(serverId);
			state.tasks.delete(serverId);
			state.batches.delete(serverId);
			return false;
		}
		if (!known) seedServerSettings(state, serverId);
		return true;
	}
	// A standalone session without a runtime resolver only knows its seed.
	return known;
}

export function createDemoSettingsSessionState(
	serverIds: string[] = [DEFAULT_DEMO_SERVER_ID],
	serverExists?: DemoSettingsServerExists,
	applyRuntimePatch?: DemoRuntimePatchApplier,
	nodeMemoryCapacity?: DemoNodeMemoryCapacityLookup
): DemoSettingsSessionState {
	const state: DemoSettingsSessionState = {
		serverConfigs: new Map<string, ConfigCategory[]>(),
		globalSettings: createDefaultDemoGlobalSettings(),
		batches: new Map<string, DemoUpdateBatch>(),
		tasks: new Map<string, DemoTaskRecord[]>(),
		identity: createDemoIdentityState(serverIds),
		nextBatchSeq: 1,
		nextItemSeq: 1,
		nextTaskSeq: 1,
		nextExecutionSeq: 1,
		serverExists,
		applyRuntimePatch,
		nodeMemoryCapacity,
		lastBatchApplyError: undefined
	};
	for (const serverId of serverIds) {
		seedServerSettings(state, serverId);
	}
	return state;
}

export function batchToResponse(batch: DemoUpdateBatch | undefined): GetUpdateBatchResponse {
	if (!batch) {
		return create(GetUpdateBatchResponseSchema, {});
	}
	return create(GetUpdateBatchResponseSchema, {
		open: true,
		window: batch.window,
		applyAtUnix: batch.applyAtUnix,
		idleMinutes: batch.idleMinutes,
		items: batch.items.map((item) =>
			create(StagedUpdateItemSchema, {
				id: item.id,
				kind: item.kind,
				action: item.action,
				summary: item.summary
			})
		),
		revision: batch.revision,
		legacyCron: batch.legacyCron,
		batchId: batch.id
	});
}

export function cloneBatch(batch: DemoUpdateBatch): DemoUpdateBatch {
	return {
		...batch,
		items: batch.items.map((item) => ({ ...item }))
	};
}
