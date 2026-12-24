// SPDX-License-Identifier: MPL-2.0

import test from 'node:test';
import assert from 'node:assert/strict';
import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import {
	ConfigApplyWindow,
	GetServerConfigRequestSchema,
	GetUpdateBatchRequestSchema,
	UpdateServerConfigRequestSchema,
	DiscardUpdateBatchRequestSchema,
	GetGlobalSettingsRequestSchema,
	UpdateGlobalSettingsRequestSchema,
	SyncGlobalSettingsToServersRequestSchema,
	ValidateProviderKeyRequestSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import {
	CreateTaskRequestSchema,
	GetTaskRequestSchema,
	ListTasksRequestSchema,
	ToggleTaskRequestSchema,
	TriggerTaskRequestSchema,
	UpdateTaskRequestSchema,
	DeleteTaskRequestSchema,
	GetSchedulerStatusRequestSchema,
	TaskType,
	ScheduleType,
	TaskStatus
} from '$lib/proto/carbonpanel/v1/task_pb';
import { createDemoSettingsSession } from './index';

function asConnectError(error: unknown): ConnectError {
	assert.ok(error instanceof ConnectError);
	return error;
}

test('per-visitor sessions isolate settings reads and writes', async () => {
	const a = createDemoSettingsSession(['srv-1']);
	const b = createDemoSettingsSession(['srv-1']);

	const beforeA = await a.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	const beforeB = await b.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	assert.equal(
		beforeA.categories[0].properties[0].value,
		beforeB.categories[0].properties[0].value
	);

	await a.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId: 'srv-1',
			updates: { MOTD: 'Visitor A only' }
		})
	);

	const afterA = await a.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	const afterB = await b.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	assert.equal(afterA.categories[0].properties[0].value, 'Visitor A only');
	assert.equal(beforeB.categories[0].properties[0].value, 'A Carbon Panel demo server');
	assert.equal(afterB.categories[0].properties[0].value, 'A Carbon Panel demo server');
});

test('live settings writes update config and reject unknown keys predictably', async () => {
	const session = createDemoSettingsSession(['srv-1']);

	const updated = await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId: 'srv-1',
			updates: { MAX_PLAYERS: '30', PVP: 'false' }
		})
	);
	assert.equal(updated.staged, false);
	const maxPlayers = updated.categories
		.flatMap((c) => c.properties)
		.find((p) => p.key === 'MAX_PLAYERS');
	assert.equal(maxPlayers?.value, '30');

	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId: 'srv-1',
					updates: { NOT_A_REAL_KEY: 'nope' }
				})
			),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.InvalidArgument);
			assert.match(err.message, /unknown config key/);
			return true;
		}
	);
});

test('staged batch is guarded by expected batch id/revision and supports discard', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	const serverId = 'srv-1';

	const staged = await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: 'later' },
			stage: true,
			window: ConfigApplyWindow.NEXT_RESTART,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	assert.equal(staged.staged, true);

	const batch = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(batch.open, true);
	assert.equal(batch.window, ConfigApplyWindow.NEXT_RESTART);
	assert.equal(batch.revision, 1n);
	assert.equal(batch.items.length, 1);
	assert.match(batch.items[0].summary, /MOTD/);
	assert.equal(staged.batchId, batch.batchId, 'the stage response names the committed batch');
	assert.equal(
		staged.batchRevision,
		batch.revision,
		'the stage response carries the committed revision'
	);

	// Stale revision cannot retarget window.
	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId,
					updateBatchWindow: true,
					window: ConfigApplyWindow.IDLE,
					idleMinutes: 10,
					expectedBatchId: batch.batchId,
					expectedBatchRevision: 0n
				})
			),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.FailedPrecondition);
			return true;
		}
	);

	// Correct revision can retarget window.
	const retargeted = await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updateBatchWindow: true,
			window: ConfigApplyWindow.IDLE,
			idleMinutes: 10,
			expectedBatchId: batch.batchId,
			expectedBatchRevision: batch.revision
		})
	);
	const afterWindow = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(afterWindow.window, ConfigApplyWindow.IDLE);
	assert.equal(afterWindow.idleMinutes, 10);
	assert.equal(afterWindow.revision, 2n);
	assert.equal(retargeted.batchId, afterWindow.batchId);
	assert.equal(retargeted.batchRevision, afterWindow.revision);

	// Discard requires reviewed batch identity.
	await assert.rejects(
		() =>
			session.config.discardUpdateBatch(
				create(DiscardUpdateBatchRequestSchema, {
					serverId,
					expectedBatchId: 'wrong-batch',
					expectedBatchRevision: afterWindow.revision
				})
			),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.FailedPrecondition);
			return true;
		}
	);

	await session.config.discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId,
			expectedBatchId: afterWindow.batchId,
			expectedBatchRevision: afterWindow.revision
		})
	);
	const afterDiscard = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(afterDiscard.open, false);
	assert.equal(afterDiscard.batchId, '');
});

test('schedule edit cannot carry config updates and missing batch is refused', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId: 'srv-1',
					updates: { MOTD: 'smuggle' },
					updateBatchWindow: true,
					window: ConfigApplyWindow.NEXT_RESTART,
					expectedBatchId: 'batch-x',
					expectedBatchRevision: 0n
				})
			),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.InvalidArgument);
			return true;
		}
	);

	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId: 'srv-1',
					updateBatchWindow: true,
					window: ConfigApplyWindow.NEXT_RESTART,
					expectedBatchId: 'batch-missing',
					expectedBatchRevision: 0n
				})
			),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.FailedPrecondition);
			return true;
		}
	);
});

test('applying open batch commits staged config and clears batch', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	const serverId = 'srv-1';
	await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: 'applied later' },
			stage: true,
			window: ConfigApplyWindow.NEXT_RESTART,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);

	const beforeApply = await session.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId })
	);
	assert.equal(beforeApply.categories[0].properties[0].value, 'A Carbon Panel demo server');

	const applied = session.applyOpenBatch(serverId);
	assert.equal(applied, true);

	const afterApply = await session.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId })
	);
	assert.equal(afterApply.categories[0].properties[0].value, 'applied later');
	const batch = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(batch.open, false);
});

test('global settings read/write are per-visitor and predictable', async () => {
	const a = createDemoSettingsSession(['srv-1']);
	const b = createDemoSettingsSession(['srv-1']);
	await a.config.updateGlobalSettings(
		create(UpdateGlobalSettingsRequestSchema, { updates: { TZ: 'UTC+10' } })
	);
	const ga = await a.config.getGlobalSettings(create(GetGlobalSettingsRequestSchema, {}));
	const gb = await b.config.getGlobalSettings(create(GetGlobalSettingsRequestSchema, {}));
	const tzA = ga.categories.flatMap((c) => c.properties).find((p) => p.key === 'TZ')?.value;
	const tzB = gb.categories.flatMap((c) => c.properties).find((p) => p.key === 'TZ')?.value;
	assert.equal(tzA, 'UTC+10');
	assert.equal(tzB, 'UTC');
});

test('task scheduling handlers support CRUD, toggle, trigger and predictable errors', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	const listed = await session.tasks.listTasks(
		create(ListTasksRequestSchema, { serverId: 'srv-1' })
	);
	assert.ok(listed.tasks.length >= 1);

	const created = await session.tasks.createTask(
		create(CreateTaskRequestSchema, {
			serverId: 'srv-1',
			name: 'Restart at dawn',
			description: 'Daily restart',
			taskType: TaskType.RESTART,
			schedule: ScheduleType.CRON,
			cronExpr: '0 4 * * *',
			timezone: 'UTC'
		})
	);
	assert.equal(created.task?.name, 'Restart at dawn');

	const toggled = await session.tasks.toggleTask(
		create(ToggleTaskRequestSchema, { id: created.task!.id, status: TaskStatus.DISABLED })
	);
	assert.equal(toggled.task?.status, TaskStatus.DISABLED);

	const triggered = await session.tasks.triggerTask(
		create(TriggerTaskRequestSchema, { id: created.task!.id })
	);
	assert.equal(triggered.execution?.trigger, 'manual');

	await session.tasks.updateTask(
		create(UpdateTaskRequestSchema, { id: created.task!.id, name: 'Restart later' })
	);
	const afterUpdate = await session.tasks.listTasks(
		create(ListTasksRequestSchema, { serverId: 'srv-1' })
	);
	assert.ok(afterUpdate.tasks.some((t) => t.name === 'Restart later'));

	await session.tasks.deleteTask(create(DeleteTaskRequestSchema, { id: created.task!.id }));
	await assert.rejects(
		() => session.tasks.getTask(create(GetTaskRequestSchema, { id: created.task!.id })),
		(error: unknown) => {
			const err = asConnectError(error);
			assert.equal(err.code, Code.NotFound);
			return true;
		}
	);

	const status = await session.tasks.getSchedulerStatus(
		create(GetSchedulerStatusRequestSchema, {})
	);
	assert.equal(status.running, true);
});

test('stale stage is refused when batch window changed and discard item is guarded', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	const serverId = 'srv-1';
	await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: 'first' },
			stage: true,
			window: ConfigApplyWindow.NEXT_RESTART,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
	const first = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updateBatchWindow: true,
			window: ConfigApplyWindow.IDLE,
			idleMinutes: 15,
			expectedBatchId: first.batchId,
			expectedBatchRevision: first.revision
		})
	);
	const retargeted = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);

	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId,
					updates: { MAX_PLAYERS: '30' },
					stage: true,
					window: ConfigApplyWindow.NEXT_RESTART,
					expectedBatchId: first.batchId,
					expectedBatchRevision: first.revision
				})
			),
		(error: unknown) => asConnectError(error).code === Code.FailedPrecondition
	);

	// Joining with current revision but stale window is refused.
	await assert.rejects(
		() =>
			session.config.updateServerConfig(
				create(UpdateServerConfigRequestSchema, {
					serverId,
					updates: { MAX_PLAYERS: '30' },
					stage: true,
					window: ConfigApplyWindow.NEXT_RESTART,
					expectedBatchId: retargeted.batchId,
					expectedBatchRevision: retargeted.revision
				})
			),
		(error: unknown) => asConnectError(error).code === Code.FailedPrecondition
	);

	await session.config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MAX_PLAYERS: '30' },
			stage: true,
			window: ConfigApplyWindow.IDLE,
			idleMinutes: 15,
			expectedBatchId: retargeted.batchId,
			expectedBatchRevision: retargeted.revision
		})
	);
	const joined = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(joined.items.length, 1);
	assert.match(joined.items[0].summary, /MAX_PLAYERS|MOTD/);

	await assert.rejects(
		() =>
			session.config.discardUpdateBatch(
				create(DiscardUpdateBatchRequestSchema, {
					serverId,
					itemId: 'missing-item',
					expectedBatchId: joined.batchId,
					expectedBatchRevision: joined.revision
				})
			),
		(error: unknown) => asConnectError(error).code === Code.NotFound
	);

	await session.config.discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId,
			itemId: joined.items[0].id,
			expectedBatchId: joined.batchId,
			expectedBatchRevision: joined.revision
		})
	);
	const after = await session.config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	);
	assert.equal(after.open, false);
});

test('two servers keep task IDs and mutations isolated', async () => {
	const servers = ['demo-server-vanilla', 'demo-server-paper'];
	const session = createDemoSettingsSession(servers);
	const vanilla = await session.tasks.listTasks(
		create(ListTasksRequestSchema, { serverId: servers[0] })
	);
	const paper = await session.tasks.listTasks(
		create(ListTasksRequestSchema, { serverId: servers[1] })
	);
	const vanillaTask = vanilla.tasks[0]!;
	const paperTask = paper.tasks[0]!;
	assert.notEqual(vanillaTask.id, paperTask.id);
	assert.equal(vanillaTask.serverId, servers[0]);
	assert.equal(paperTask.serverId, servers[1]);

	await session.tasks.updateTask(
		create(UpdateTaskRequestSchema, { id: vanillaTask.id, name: 'Vanilla only' })
	);
	assert.equal(
		(await session.tasks.getTask(create(GetTaskRequestSchema, { id: vanillaTask.id }))).task?.name,
		'Vanilla only'
	);
	assert.equal(
		(await session.tasks.getTask(create(GetTaskRequestSchema, { id: paperTask.id }))).task?.name,
		'Nightly backup'
	);

	await session.tasks.toggleTask(
		create(ToggleTaskRequestSchema, { id: paperTask.id, status: TaskStatus.DISABLED })
	);
	assert.equal(
		(await session.tasks.getTask(create(GetTaskRequestSchema, { id: vanillaTask.id }))).task
			?.status,
		TaskStatus.ENABLED
	);

	const triggered = await session.tasks.triggerTask(
		create(TriggerTaskRequestSchema, { id: paperTask.id })
	);
	assert.equal(triggered.execution?.serverId, servers[1]);

	await session.tasks.deleteTask(create(DeleteTaskRequestSchema, { id: vanillaTask.id }));
	await assert.rejects(
		() => session.tasks.getTask(create(GetTaskRequestSchema, { id: vanillaTask.id })),
		(error: unknown) => asConnectError(error).code === Code.NotFound
	);
	assert.ok((await session.tasks.getTask(create(GetTaskRequestSchema, { id: paperTask.id }))).task);
});

test('global settings sync mutates server configs, and provider validation refuses', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	await session.config.updateGlobalSettings(
		create(UpdateGlobalSettingsRequestSchema, { updates: { OPS: 'ops-team' } })
	);
	const before = await session.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	assert.notEqual(
		before.categories.flatMap((c) => c.properties).find((p) => p.key === 'OPS')?.value,
		'ops-team'
	);

	const synced = await session.config.syncGlobalSettingsToServers(
		create(SyncGlobalSettingsToServersRequestSchema, { opsAndWhitelistOnly: true })
	);
	assert.equal(synced.updatedServersCount, 1);
	const after = await session.config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'srv-1' })
	);
	assert.equal(
		after.categories.flatMap((c) => c.properties).find((p) => p.key === 'OPS')?.value,
		'ops-team'
	);

	const validation = await session.config.validateProviderKey(
		create(ValidateProviderKeyRequestSchema, { provider: 'modrinth', apiKey: 'demo-key' })
	);
	assert.equal(validation.valid, false);
	assert.match(validation.message, /unavailable in the public demo/);
});

test('unknown server gives predictable not found errors', async () => {
	const session = createDemoSettingsSession(['srv-1']);
	await assert.rejects(
		() =>
			session.config.getServerConfig(create(GetServerConfigRequestSchema, { serverId: 'nope' })),
		(error: unknown) => asConnectError(error).code === Code.NotFound
	);
	await assert.rejects(
		() => session.tasks.listTasks(create(ListTasksRequestSchema, { serverId: 'nope' })),
		(error: unknown) => asConnectError(error).code === Code.NotFound
	);
});
