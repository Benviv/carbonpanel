// SPDX-License-Identifier: MPL-2.0
// Focused proof that a server created in the demo fleet resolves settings,
// staged changes and scheduled tasks instead of NotFound, and that reset keeps
// the original seed while dropping created IDs.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { ModLoader } from '$lib/proto/carbonpanel/v1/common_pb';
import { CreateServerRequestSchema } from '$lib/proto/carbonpanel/v1/server_pb';
import {
	ConfigApplyWindow,
	DiscardUpdateBatchRequestSchema,
	GetServerConfigRequestSchema,
	GetUpdateBatchRequestSchema,
	UpdateServerConfigRequestSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import { ListTasksRequestSchema } from '$lib/proto/carbonpanel/v1/task_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoFleet } from '../fleet/register';
import { getDemoSettingsSession, registerPublicDemoSettings } from './register';

const SEED_SERVER_IDS = ['demo-server-modded', 'demo-server-paper', 'demo-server-vanilla'];

function isCode(code: Code) {
	return (error: unknown) => error instanceof ConnectError && error.code === code;
}

function implementation(runtime: PublicDemoRuntime, typeName: string) {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === typeName);
	assert.ok(registration, `${typeName} is registered`);
	return registration.implementation as Record<string, (...args: unknown[]) => Promise<unknown>>;
}

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	return runtime;
}

async function createServer(runtime: PublicDemoRuntime): Promise<string> {
	const server = implementation(runtime, 'carbonpanel.v1.ServerService');
	const created = (await server.createServer(
		create(CreateServerRequestSchema, {
			name: 'Settings Seam',
			mcVersion: '1.21.1',
			modLoader: ModLoader.VANILLA,
			port: 25_568,
			memory: 1024,
			maxPlayers: 4,
			nodeId: 'demo-node-local'
		})
	)) as { server: { id: string } };
	return created.server.id;
}

test('a created server resolves default config, tasks and an empty batch', async () => {
	const runtime = combinedRuntime();
	const serverId = await createServer(runtime);
	assert.equal(serverId, 'demo-server-created-1');

	const config = implementation(runtime, 'carbonpanel.v1.ConfigService');
	const task = implementation(runtime, 'carbonpanel.v1.TaskService');

	const read = (await config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId })
	)) as { categories: Array<{ name: string; properties: Array<{ key: string; value: string }> }> };
	assert.ok(read.categories.length > 0);
	assert.equal(read.categories[0]?.name, 'Server Settings');
	assert.equal(
		read.categories[0]?.properties.find((property) => property.key === 'MOTD')?.value,
		'A Carbon Panel demo server'
	);

	const tasks = (await task.listTasks(create(ListTasksRequestSchema, { serverId }))) as {
		tasks: Array<{ id: string; serverId: string }>;
	};
	assert.equal(tasks.tasks.length, 1);
	assert.equal(tasks.tasks[0]?.id, `task-demo-backup-${serverId}`);
	assert.equal(tasks.tasks[0]?.serverId, serverId);

	const empty = (await config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	)) as { open: boolean; batchId: string };
	assert.equal(empty.open, false);
	assert.equal(empty.batchId, '');
});

test('a created server stages, reports and discards a config batch honestly', async () => {
	const runtime = combinedRuntime();
	const serverId = await createServer(runtime);
	const config = implementation(runtime, 'carbonpanel.v1.ConfigService');

	const staged = (await config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: 'created later' },
			stage: true,
			window: ConfigApplyWindow.NEXT_RESTART,
			expectedBatchId: '',
			expectedBatchRevision: 0n
		})
	)) as { staged: boolean };
	assert.equal(staged.staged, true);

	const open = (await config.getUpdateBatch(create(GetUpdateBatchRequestSchema, { serverId }))) as {
		open: boolean;
		batchId: string;
		revision: bigint;
		window: ConfigApplyWindow;
		items: Array<{ kind: string; summary: string }>;
	};
	assert.equal(open.open, true);
	assert.match(open.batchId, /^batch-demo-/);
	assert.equal(open.revision, 1n);
	assert.equal(open.window, ConfigApplyWindow.NEXT_RESTART);
	assert.equal(open.items.length, 1);
	assert.equal(open.items[0]?.kind, 'config');
	assert.match(open.items[0]?.summary ?? '', /MOTD/);

	// A schedule-only edit retargets the reviewed batch without pretending to
	// change the server config; the unapplied value stays out of the read.
	const retargeted = (await config.updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updateBatchWindow: true,
			window: ConfigApplyWindow.IDLE,
			idleMinutes: 10,
			expectedBatchId: open.batchId,
			expectedBatchRevision: open.revision
		})
	)) as {
		staged: boolean;
		categories: Array<{ properties: Array<{ key: string; value: string }> }>;
	};
	assert.equal(retargeted.staged, true);
	assert.equal(
		retargeted.categories[0]?.properties.find((property) => property.key === 'MOTD')?.value,
		'A Carbon Panel demo server'
	);

	const retargetedBatch = (await config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	)) as { batchId: string; revision: bigint; window: ConfigApplyWindow; idleMinutes: number };
	assert.equal(retargetedBatch.batchId, open.batchId);
	assert.equal(retargetedBatch.revision, 2n);
	assert.equal(retargetedBatch.window, ConfigApplyWindow.IDLE);
	assert.equal(retargetedBatch.idleMinutes, 10);

	await config.discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId,
			expectedBatchId: retargetedBatch.batchId,
			expectedBatchRevision: retargetedBatch.revision
		})
	);
	const afterDiscard = (await config.getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	)) as { open: boolean; batchId: string };
	assert.equal(afterDiscard.open, false);
	assert.equal(afterDiscard.batchId, '');
});

test('unknown and stale created IDs stay NotFound, and reset restores the seed set', async () => {
	const runtime = combinedRuntime();
	const config = implementation(runtime, 'carbonpanel.v1.ConfigService');
	const serverId = await createServer(runtime);

	// The created server is live before reset.
	await config.getServerConfig(create(GetServerConfigRequestSchema, { serverId }));

	await assert.rejects(
		() =>
			config.getServerConfig(
				create(GetServerConfigRequestSchema, { serverId: 'demo-server-created-999' })
			),
		isCode(Code.NotFound)
	);
	await assert.rejects(
		() =>
			config.getUpdateBatch(
				create(GetUpdateBatchRequestSchema, { serverId: 'demo-server-created-999' })
			),
		isCode(Code.NotFound)
	);

	runtime.reset();

	const session = getDemoSettingsSession(runtime);
	assert.deepEqual([...session.state.serverConfigs.keys()].sort(), SEED_SERVER_IDS);

	await assert.rejects(
		() => config.getServerConfig(create(GetServerConfigRequestSchema, { serverId })),
		isCode(Code.NotFound)
	);
	await assert.rejects(
		() => config.getUpdateBatch(create(GetUpdateBatchRequestSchema, { serverId })),
		isCode(Code.NotFound)
	);

	// Seeded servers keep their default settings after reset.
	const seeded = (await config.getServerConfig(
		create(GetServerConfigRequestSchema, { serverId: 'demo-server-vanilla' })
	)) as { categories: unknown[] };
	assert.ok(seeded.categories.length > 0);
});
