// SPDX-License-Identifier: MPL-2.0
// Focused proof that the synthetic fleet's start/restart path honors a
// NEXT_RESTART batch through the same registered ConfigService and ServerService
// handlers the demo mounts. AT_TIME and IDLE stay staged, and each server keeps
// its own batch.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { ModLoader, ServerStatus } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	CreateServerRequestSchema,
	DeleteServerRequestSchema,
	GetServerRequestSchema,
	RecreateServerRequestSchema,
	RestartServerRequestSchema,
	StartServerRequestSchema,
	StopServerRequestSchema
} from '$lib/proto/carbonpanel/v1/server_pb';
import {
	ConfigApplyWindow,
	DiscardUpdateBatchRequestSchema,
	GetServerConfigRequestSchema,
	GetUpdateBatchRequestSchema,
	UpdateServerConfigRequestSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import {
	CancelExecutionRequestSchema,
	DeleteTaskRequestSchema,
	GetSchedulerStatusRequestSchema,
	GetTaskExecutionRequestSchema,
	GetTaskRequestSchema,
	ListTaskExecutionsRequestSchema,
	ListTasksRequestSchema,
	TaskStatus,
	ToggleTaskRequestSchema,
	TriggerTaskRequestSchema,
	UpdateTaskRequestSchema
} from '$lib/proto/carbonpanel/v1/task_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoFleet } from '../fleet/register';
import { registerPublicDemoSettings } from './register';

const OLD_MOTD = 'A Carbon Panel demo server';

type Handler = (...args: unknown[]) => Promise<unknown>;

function implementation(runtime: PublicDemoRuntime, typeName: string): Record<string, Handler> {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === typeName);
	assert.ok(registration, `${typeName} is registered`);
	return registration.implementation as Record<string, Handler>;
}

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	return runtime;
}

function config(runtime: PublicDemoRuntime) {
	return implementation(runtime, 'carbonpanel.v1.ConfigService');
}

function servers(runtime: PublicDemoRuntime) {
	return implementation(runtime, 'carbonpanel.v1.ServerService');
}

function tasks(runtime: PublicDemoRuntime) {
	return implementation(runtime, 'carbonpanel.v1.TaskService');
}

interface ServerView {
	status: ServerStatus;
	containerId: string;
	memory: number;
}

async function serverView(runtime: PublicDemoRuntime, serverId: string): Promise<ServerView> {
	const response = (await servers(runtime).getServer(
		create(GetServerRequestSchema, { id: serverId })
	)) as { server: ServerView };
	return response.server;
}

async function motd(runtime: PublicDemoRuntime, serverId: string): Promise<string | undefined> {
	const read = (await config(runtime).getServerConfig(
		create(GetServerConfigRequestSchema, { serverId })
	)) as { categories: Array<{ properties: Array<{ key: string; value: string }> }> };
	return read.categories
		.flatMap((category) => category.properties)
		.find((property) => property.key === 'MOTD')?.value;
}

interface BatchView {
	open: boolean;
	batchId: string;
	revision: bigint;
	window: ConfigApplyWindow;
	items: Array<{ id: string; summary: string }>;
}

async function batch(runtime: PublicDemoRuntime, serverId: string): Promise<BatchView> {
	return (await config(runtime).getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	)) as BatchView;
}

async function stage(
	runtime: PublicDemoRuntime,
	serverId: string,
	value: string,
	window: ConfigApplyWindow
): Promise<void> {
	await config(runtime).updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: value },
			stage: true,
			window,
			applyAtUnix: window === ConfigApplyWindow.AT_TIME ? 1_800_000_000n : 0n,
			idleMinutes: window === ConfigApplyWindow.IDLE ? 10 : 0,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	);
}

async function restart(runtime: PublicDemoRuntime, serverId: string): Promise<void> {
	await servers(runtime).restartServer(
		create(RestartServerRequestSchema, { id: serverId, requestId: `restart-${serverId}` })
	);
}

function isCode(code: Code) {
	return (error: unknown) => error instanceof ConnectError && error.code === code;
}

test('restart applies and closes a NEXT_RESTART batch', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-vanilla';
	await stage(runtime, serverId, 'restart applied', ConfigApplyWindow.NEXT_RESTART);

	assert.equal(await motd(runtime, serverId), OLD_MOTD);
	const staged = await batch(runtime, serverId);
	assert.equal(staged.open, true);
	assert.equal(staged.items.length, 1);

	await restart(runtime, serverId);

	assert.equal(await motd(runtime, serverId), 'restart applied');
	const closed = await batch(runtime, serverId);
	assert.equal(closed.open, false);
	assert.equal(closed.batchId, '');
	assert.equal(closed.items.length, 0);
});

test('starting a stopped server applies a NEXT_RESTART batch', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-paper';
	await stage(runtime, serverId, 'start applied', ConfigApplyWindow.NEXT_RESTART);

	assert.equal(await motd(runtime, serverId), OLD_MOTD);
	await servers(runtime).startServer(
		create(StartServerRequestSchema, { id: serverId, requestId: 'start-paper' })
	);

	assert.equal(await motd(runtime, serverId), 'start applied');
	assert.equal((await batch(runtime, serverId)).open, false);
});

for (const [label, window] of [
	['AT_TIME', ConfigApplyWindow.AT_TIME],
	['IDLE', ConfigApplyWindow.IDLE]
] as const) {
	test(`restart leaves an ${label} batch staged and the live config unchanged`, async () => {
		const runtime = combinedRuntime();
		const serverId = 'demo-server-vanilla';
		await stage(runtime, serverId, `${label} stays staged`, window);

		await restart(runtime, serverId);

		assert.equal(await motd(runtime, serverId), OLD_MOTD);
		const stillOpen = await batch(runtime, serverId);
		assert.equal(stillOpen.open, true);
		assert.equal(stillOpen.window, window);
		assert.equal(stillOpen.items.length, 1);
	});
}

test('discard leaves the live config unchanged, closes the batch and does not apply later', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-vanilla';
	await stage(runtime, serverId, 'discarded value', ConfigApplyWindow.NEXT_RESTART);
	const reviewed = await batch(runtime, serverId);

	await config(runtime).discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId,
			expectedBatchId: reviewed.batchId,
			expectedBatchRevision: reviewed.revision
		})
	);

	assert.equal(await motd(runtime, serverId), OLD_MOTD);
	assert.equal((await batch(runtime, serverId)).open, false);

	await restart(runtime, serverId);
	assert.equal(await motd(runtime, serverId), OLD_MOTD);
	assert.equal((await batch(runtime, serverId)).open, false);
});

test('two servers keep independent NEXT_RESTART batches', async () => {
	const runtime = combinedRuntime();
	const paper = 'demo-server-paper';
	const vanilla = 'demo-server-vanilla';
	await stage(runtime, paper, 'paper applied', ConfigApplyWindow.NEXT_RESTART);
	await stage(runtime, vanilla, 'vanilla stays staged', ConfigApplyWindow.NEXT_RESTART);

	await servers(runtime).startServer(
		create(StartServerRequestSchema, { id: paper, requestId: 'start-paper-independent' })
	);

	assert.equal(await motd(runtime, paper), 'paper applied');
	assert.equal((await batch(runtime, paper)).open, false);
	assert.equal(await motd(runtime, vanilla), OLD_MOTD);
	const vanillaBatch = await batch(runtime, vanilla);
	assert.equal(vanillaBatch.open, true);
	assert.equal(vanillaBatch.items.length, 1);

	await restart(runtime, vanilla);
	assert.equal(await motd(runtime, vanilla), 'vanilla stays staged');
	assert.equal((await batch(runtime, vanilla)).open, false);
});

test('after an apply a second NEXT_RESTART stage is accepted and applies', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-vanilla';
	await stage(runtime, serverId, 'first applied', ConfigApplyWindow.NEXT_RESTART);
	await restart(runtime, serverId);
	assert.equal(await motd(runtime, serverId), 'first applied');

	await stage(runtime, serverId, 'second applied', ConfigApplyWindow.NEXT_RESTART);
	const second = await batch(runtime, serverId);
	assert.equal(second.open, true);
	assert.equal(second.items.length, 1);

	await restart(runtime, serverId);
	assert.equal(await motd(runtime, serverId), 'second applied');
	assert.equal((await batch(runtime, serverId)).open, false);
});

test('lifecycle status transitions and duplicate start stay idempotent', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-paper';
	await stage(runtime, serverId, 'started once', ConfigApplyWindow.NEXT_RESTART);

	assert.equal((await serverView(runtime, serverId)).status, ServerStatus.STOPPED);

	const started = (await servers(runtime).startServer(
		create(StartServerRequestSchema, { id: serverId, requestId: 'start-once' })
	)) as { status: string };
	assert.equal(started.status, 'starting');
	assert.equal((await serverView(runtime, serverId)).status, ServerStatus.RUNNING);
	assert.equal(await motd(runtime, serverId), 'started once');
	assert.equal((await batch(runtime, serverId)).open, false);

	// A duplicate start is a no-op: it must not re-run the closed batch or
	// pretend the server restarted.
	const duplicate = (await servers(runtime).startServer(
		create(StartServerRequestSchema, { id: serverId, requestId: 'start-twice' })
	)) as { status: string };
	assert.equal(duplicate.status, 'running');
	assert.equal(await motd(runtime, serverId), 'started once');
	assert.equal((await batch(runtime, serverId)).open, false);

	await servers(runtime).stopServer(
		create(StopServerRequestSchema, { id: serverId, requestId: 'stop-once' })
	);
	assert.equal((await serverView(runtime, serverId)).status, ServerStatus.STOPPED);

	await restart(runtime, serverId);
	assert.equal((await serverView(runtime, serverId)).status, ServerStatus.RUNNING);
});

test('recreate applies a NEXT_RESTART config batch and stays running', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-vanilla';
	const before = await serverView(runtime, serverId);
	await stage(runtime, serverId, 'recreated with config', ConfigApplyWindow.NEXT_RESTART);

	await servers(runtime).recreateServer(create(RecreateServerRequestSchema, { id: serverId }));

	const after = await serverView(runtime, serverId);
	assert.equal(after.status, ServerStatus.RUNNING);
	assert.notEqual(after.containerId, before.containerId, 'recreate replaces the container');
	assert.equal(await motd(runtime, serverId), 'recreated with config');
	assert.equal((await batch(runtime, serverId)).open, false);
});

test('reset while a NEXT_RESTART batch is staged closes it and restores the seed', async () => {
	const runtime = combinedRuntime();
	const serverId = 'demo-server-vanilla';
	await stage(runtime, serverId, 'never applies', ConfigApplyWindow.NEXT_RESTART);
	assert.equal((await batch(runtime, serverId)).open, true);

	runtime.reset();

	assert.equal(await motd(runtime, serverId), OLD_MOTD);
	const cleared = await batch(runtime, serverId);
	assert.equal(cleared.open, false);
	assert.equal(cleared.batchId, '');
	assert.equal((await serverView(runtime, serverId)).status, ServerStatus.RUNNING);
});

test('deleting a created server makes its settings, tasks and batch fail closed', async () => {
	const runtime = combinedRuntime();
	const created = (await servers(runtime).createServer(
		create(CreateServerRequestSchema, {
			name: 'Deleted Server',
			mcVersion: '1.21.1',
			modLoader: ModLoader.VANILLA,
			port: 25_568,
			memory: 1024,
			maxPlayers: 4,
			nodeId: 'demo-node-local'
		})
	)) as { server: { id: string } };
	const serverId = created.server.id;

	await stage(runtime, serverId, 'never applies', ConfigApplyWindow.NEXT_RESTART);
	assert.equal((await batch(runtime, serverId)).open, true);

	const listed = (await tasks(runtime).listTasks(create(ListTasksRequestSchema, { serverId }))) as {
		tasks: Array<{ id: string }>;
	};
	const taskId = listed.tasks[0]?.id;
	assert.ok(taskId, 'the created server has its seeded task');
	const executions = (await tasks(runtime).listTaskExecutions(
		create(ListTaskExecutionsRequestSchema, { taskId })
	)) as { executions: Array<{ id: string }> };
	const executionId = executions.executions[0]?.id;
	assert.ok(executionId, 'the seeded task has an execution');
	const activeBefore = (await tasks(runtime).getSchedulerStatus(
		create(GetSchedulerStatusRequestSchema, {})
	)) as { activeTasks: number };

	await servers(runtime).deleteServer(create(DeleteServerRequestSchema, { id: serverId }));

	await assert.rejects(
		() => config(runtime).getServerConfig(create(GetServerConfigRequestSchema, { serverId })),
		isCode(Code.NotFound)
	);
	await assert.rejects(
		() => config(runtime).getUpdateBatch(create(GetUpdateBatchRequestSchema, { serverId })),
		isCode(Code.NotFound)
	);
	await assert.rejects(
		() => tasks(runtime).listTasks(create(ListTasksRequestSchema, { serverId })),
		isCode(Code.NotFound)
	);

	// By-id reads do not name the server, so they must re-check the fleet too.
	for (const call of [
		() => tasks(runtime).getTask(create(GetTaskRequestSchema, { id: taskId })),
		() => tasks(runtime).updateTask(create(UpdateTaskRequestSchema, { id: taskId, name: 'x' })),
		() =>
			tasks(runtime).toggleTask(
				create(ToggleTaskRequestSchema, { id: taskId, status: TaskStatus.DISABLED })
			),
		() => tasks(runtime).triggerTask(create(TriggerTaskRequestSchema, { id: taskId })),
		() => tasks(runtime).deleteTask(create(DeleteTaskRequestSchema, { id: taskId })),
		() => tasks(runtime).listTaskExecutions(create(ListTaskExecutionsRequestSchema, { taskId })),
		() =>
			tasks(runtime).getTaskExecution(create(GetTaskExecutionRequestSchema, { id: executionId })),
		() => tasks(runtime).cancelExecution(create(CancelExecutionRequestSchema, { id: executionId }))
	]) {
		await assert.rejects(call, isCode(Code.NotFound));
	}

	// The scheduler must stop counting a deleted server's task or next run.
	const activeAfter = (await tasks(runtime).getSchedulerStatus(
		create(GetSchedulerStatusRequestSchema, {})
	)) as { activeTasks: number };
	assert.equal(activeAfter.activeTasks, activeBefore.activeTasks - 1);
});
