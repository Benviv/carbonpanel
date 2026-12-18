// SPDX-License-Identifier: MPL-2.0
// Focused proof for OSS-519: a config stage returns the committed batch
// identity, a ServerRuntimePatch joins that one reviewed settings batch, the
// batch reports both items consistently, and the fleet start/restart/recreate
// seam applies the runtime allocation with the staged config. Scheduled memory
// is admitted only within the owning node's ListNodes capacity, staging the
// live allocation is a no-op, and timed/idle windows, stale identities,
// retargeted runtime batches and unsupported patches fail closed instead of
// being acknowledged as success.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { ModLoader } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	CreateServerRequestSchema,
	DeleteServerRequestSchema,
	GetServerRequestSchema,
	RecreateServerRequestSchema,
	RestartServerRequestSchema,
	ServerRuntimePatchSchema,
	StageServerRuntimeUpdateRequestSchema,
	StartServerRequestSchema
} from '$lib/proto/carbonpanel/v1/server_pb';
import { ListNodesRequestSchema } from '$lib/proto/carbonpanel/v1/node_pb';
import {
	ConfigApplyWindow,
	DiscardUpdateBatchRequestSchema,
	GetServerConfigRequestSchema,
	GetUpdateBatchRequestSchema,
	UpdateServerConfigRequestSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoFleet } from '../fleet/register';
import { getDemoSettingsSession, registerPublicDemoSettings } from './register';

const VANILLA = 'demo-server-vanilla';
const PAPER = 'demo-server-paper';
const MODDED = 'demo-server-modded';
const LOCAL_NODE = 'demo-node-local';
const EDGE_NODE = 'demo-node-edge';
const SEED_VANILLA_MEMORY = 2048;
const SEED_MODDED_MEMORY = 6144;
const SEED_MOTD = 'A Carbon Panel demo server';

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

function nodes(runtime: PublicDemoRuntime) {
	return implementation(runtime, 'carbonpanel.v1.NodeService');
}

interface BatchView {
	open: boolean;
	batchId: string;
	revision: bigint;
	window: ConfigApplyWindow;
	items: Array<{ id: string; kind: string; summary: string }>;
}

interface ServerStageView {
	staged: boolean;
	batch?: BatchView;
}

interface ConfigStageView {
	staged: boolean;
	batchId: string;
	batchRevision: bigint;
}

interface ServerView {
	memory: number;
	memoryUsage: bigint;
}

interface NodeView {
	id: string;
	name: string;
	totalMemoryMb: bigint;
	allocatedMemoryMb: bigint;
	availableMemoryMb: bigint;
}

async function batch(runtime: PublicDemoRuntime, serverId: string): Promise<BatchView> {
	return (await config(runtime).getUpdateBatch(
		create(GetUpdateBatchRequestSchema, { serverId })
	)) as BatchView;
}

async function serverView(runtime: PublicDemoRuntime, serverId: string): Promise<ServerView> {
	const response = (await servers(runtime).getServer(
		create(GetServerRequestSchema, { id: serverId })
	)) as { server: ServerView };
	return response.server;
}

async function nodeView(runtime: PublicDemoRuntime, nodeId: string): Promise<NodeView> {
	const response = (await nodes(runtime).listNodes(create(ListNodesRequestSchema, {}))) as {
		nodes: NodeView[];
	};
	const node = response.nodes.find((entry) => entry.id === nodeId);
	assert.ok(node, `node ${nodeId} is listed`);
	return node;
}

async function stageConfig(
	runtime: PublicDemoRuntime,
	serverId: string,
	value: string,
	window = ConfigApplyWindow.NEXT_RESTART,
	identity: { expectedBatchId: string; expectedBatchRevision: bigint } = {
		expectedBatchId: '',
		expectedBatchRevision: 0n
	}
): Promise<ConfigStageView> {
	return (await config(runtime).updateServerConfig(
		create(UpdateServerConfigRequestSchema, {
			serverId,
			updates: { MOTD: value },
			stage: true,
			window,
			applyAtUnix: window === ConfigApplyWindow.AT_TIME ? 1_800_000_000n : 0n,
			idleMinutes: window === ConfigApplyWindow.IDLE ? 10 : 0,
			expectedBatchId: identity.expectedBatchId,
			expectedBatchRevision: identity.expectedBatchRevision
		})
	)) as ConfigStageView;
}

async function stageRuntime(
	runtime: PublicDemoRuntime,
	serverId: string,
	memory: number,
	options: {
		window?: ConfigApplyWindow;
		expectedBatchId: string;
		expectedBatchRevision: bigint;
	} = { expectedBatchId: '', expectedBatchRevision: 0n }
): Promise<ServerStageView> {
	return (await servers(runtime).stageServerRuntimeUpdate(
		create(StageServerRuntimeUpdateRequestSchema, {
			serverId,
			patch: create(ServerRuntimePatchSchema, { memory }),
			window: options.window ?? ConfigApplyWindow.NEXT_RESTART,
			applyAtUnix: 0n,
			idleMinutes: 0,
			expectedBatchId: options.expectedBatchId,
			expectedBatchRevision: options.expectedBatchRevision
		})
	)) as ServerStageView;
}

async function restart(runtime: PublicDemoRuntime, serverId: string): Promise<void> {
	await servers(runtime).restartServer(
		create(RestartServerRequestSchema, { id: serverId, requestId: `restart-${serverId}` })
	);
}

async function start(runtime: PublicDemoRuntime, serverId: string): Promise<void> {
	await servers(runtime).startServer(
		create(StartServerRequestSchema, { id: serverId, requestId: `start-${serverId}` })
	);
}

async function recreate(runtime: PublicDemoRuntime, serverId: string): Promise<void> {
	await servers(runtime).recreateServer(create(RecreateServerRequestSchema, { id: serverId }));
}

async function motd(runtime: PublicDemoRuntime, serverId: string): Promise<string | undefined> {
	const read = (await config(runtime).getServerConfig(
		create(GetServerConfigRequestSchema, { serverId })
	)) as { categories: Array<{ properties: Array<{ key: string; value: string }> }> };
	return read.categories
		.flatMap((category) => category.properties)
		.find((property) => property.key === 'MOTD')?.value;
}

function isCode(code: Code) {
	return (error: unknown) => error instanceof ConnectError && error.code === code;
}

/**
 * Leave Paper with an open 8192 MiB batch that cannot publish after Vanilla
 * applies 10240 MiB. The refusal is recorded, the live allocation is unchanged
 * and the reviewed batch stays open for the next assertion.
 */
async function refusePaper(runtime: PublicDemoRuntime): Promise<BatchView> {
	await stageRuntime(runtime, VANILLA, 10240);
	await stageRuntime(runtime, PAPER, 8192);
	await restart(runtime, VANILLA);
	await start(runtime, PAPER);

	const refusal = getDemoSettingsSession(runtime).state.lastBatchApplyError;
	assert.equal(refusal?.serverId, PAPER);
	assert.match(refusal?.message ?? '', /memory capacity/);
	const refused = await batch(runtime, PAPER);
	assert.equal(refused.open, true, 'the refused batch stays open');
	return refused;
}

test('a config stage returns the batch identity the runtime patch joins', async () => {
	const runtime = combinedRuntime();

	// Configuration first: the response itself is the acknowledgment the UI
	// keeps, so the runtime stage must not depend on a separate batch read.
	const first = await stageConfig(runtime, VANILLA, 'config acknowledges batch');
	assert.equal(first.staged, true);
	assert.match(first.batchId, /^batch-demo-/);
	assert.equal(first.batchRevision, 1n);
	const read = await batch(runtime, VANILLA);
	assert.equal(read.batchId, first.batchId, 'the response names the committed batch');
	assert.equal(read.revision, first.batchRevision, 'the response revision matches GetUpdateBatch');

	const joined = await stageRuntime(runtime, VANILLA, 8192, {
		expectedBatchId: first.batchId,
		expectedBatchRevision: first.batchRevision
	});
	assert.equal(joined.staged, true);
	assert.equal(joined.batch?.batchId, first.batchId);
	assert.equal(joined.batch?.revision, first.batchRevision + 1n);
	const mixed = await batch(runtime, VANILLA);
	assert.equal(mixed.batchId, first.batchId);
	assert.deepEqual(
		mixed.items.map((item) => item.kind).sort(),
		['config', 'runtime'],
		'configuration-first staging leaves one batch with both items'
	);
});

test('a runtime stage first returns the identity a later config stage joins', async () => {
	const runtime = combinedRuntime();

	const first = await stageRuntime(runtime, VANILLA, 8192);
	assert.equal(first.staged, true);
	assert.match(first.batch?.batchId ?? '', /^batch-demo-/);
	assert.equal(first.batch?.revision, 1n);

	const joined = await stageConfig(
		runtime,
		VANILLA,
		'config joins runtime',
		ConfigApplyWindow.NEXT_RESTART,
		{
			expectedBatchId: first.batch?.batchId ?? '',
			expectedBatchRevision: first.batch?.revision ?? 0n
		}
	);
	assert.equal(joined.staged, true);
	assert.equal(joined.batchId, first.batch?.batchId, 'config joins the acknowledged runtime batch');
	assert.equal(joined.batchRevision, (first.batch?.revision ?? 0n) + 1n);

	const mixed = await batch(runtime, VANILLA);
	assert.equal(mixed.batchId, first.batch?.batchId);
	assert.deepEqual(
		mixed.items.map((item) => item.kind).sort(),
		['config', 'runtime'],
		'runtime-first staging leaves one batch with both items'
	);
});

test('a memory patch joins the reviewed config batch and both apply on restart', async () => {
	const runtime = combinedRuntime();
	await stageConfig(runtime, VANILLA, 'mixed batch applied');
	const reviewed = await batch(runtime, VANILLA);
	assert.equal(reviewed.revision, 1n);
	assert.equal(reviewed.items.length, 1);

	const staged = await stageRuntime(runtime, VANILLA, 8192, {
		expectedBatchId: reviewed.batchId,
		expectedBatchRevision: reviewed.revision
	});
	assert.equal(staged.staged, true);
	assert.equal(staged.batch?.open, true);
	assert.equal(staged.batch?.batchId, reviewed.batchId);
	assert.equal(staged.batch?.revision, reviewed.revision + 1n);
	assert.deepEqual(
		staged.batch?.items.map((item) => item.kind).sort(),
		['config', 'runtime'],
		'a mixed batch lists the config and runtime items'
	);

	const open = await batch(runtime, VANILLA);
	assert.equal(open.batchId, reviewed.batchId);
	assert.equal(open.revision, staged.batch?.revision);
	assert.equal(open.items.length, 2);
	assert.ok(open.items.some((item) => item.kind === 'runtime' && /memory 8192/.test(item.summary)));

	// Nothing is applied before the fleet restart seam fires.
	assert.equal(await motd(runtime, VANILLA), SEED_MOTD);
	assert.equal((await serverView(runtime, VANILLA)).memory, SEED_VANILLA_MEMORY);

	await restart(runtime, VANILLA);

	assert.equal(await motd(runtime, VANILLA), 'mixed batch applied');
	const applied = await serverView(runtime, VANILLA);
	assert.equal(applied.memory, 8192);
	assert.equal(applied.memoryUsage, 5898n, 'the running usage follows the new allocation');
	const closed = await batch(runtime, VANILLA);
	assert.equal(closed.open, false);
	assert.equal(closed.batchId, '');
	assert.equal(closed.items.length, 0);
});

test('an unspecified window creates a runtime-only batch on the next restart', async () => {
	const runtime = combinedRuntime();
	const staged = await stageRuntime(runtime, VANILLA, 6144, {
		window: ConfigApplyWindow.UNSPECIFIED,
		expectedBatchId: '',
		expectedBatchRevision: 0n
	});
	assert.equal(staged.staged, true);
	assert.match(staged.batch?.batchId ?? '', /^batch-demo-/);
	assert.equal(staged.batch?.revision, 1n);
	assert.equal(staged.batch?.window, ConfigApplyWindow.NEXT_RESTART);
	assert.equal(staged.batch?.items.length, 1);
	assert.equal(staged.batch?.items[0]?.kind, 'runtime');

	assert.equal((await serverView(runtime, VANILLA)).memory, SEED_VANILLA_MEMORY);
	await restart(runtime, VANILLA);
	assert.equal((await serverView(runtime, VANILLA)).memory, 6144);
	assert.equal((await batch(runtime, VANILLA)).open, false);
});

test('scheduled memory is admitted at node capacity and a decrease is always accepted', async () => {
	const runtime = combinedRuntime();

	// Edge holds only Demo Modded (6144 MiB) with an 8192 MiB limit, so 8192
	// is the highest allocation that still fits.
	const staged = await stageRuntime(runtime, MODDED, 8192);
	assert.equal(staged.staged, true);
	await restart(runtime, MODDED);
	assert.equal((await serverView(runtime, MODDED)).memory, 8192);
	const full = await nodeView(runtime, EDGE_NODE);
	assert.equal(full.allocatedMemoryMb, 8192n);
	assert.equal(full.availableMemoryMb, 0n);
	assert.ok(full.allocatedMemoryMb <= full.totalMemoryMb);

	// One more MiB cannot fit and leaves no batch behind.
	await assert.rejects(() => stageRuntime(runtime, MODDED, 8193), isCode(Code.ResourceExhausted));
	assert.equal((await batch(runtime, MODDED)).open, false);

	// A decrease needs no headroom.
	const decreased = await stageRuntime(runtime, MODDED, 4096);
	assert.equal(decreased.staged, true);
	await restart(runtime, MODDED);
	assert.equal((await serverView(runtime, MODDED)).memory, 4096);
	const afterDecrease = await nodeView(runtime, EDGE_NODE);
	assert.equal(afterDecrease.allocatedMemoryMb, 4096n);
});

test('a scheduled memory increase beyond node capacity is refused without touching the batch', async () => {
	const runtime = combinedRuntime();

	// A reviewed config batch must survive the refusal byte for byte.
	const stagedConfig = await stageConfig(runtime, MODDED, 'capacity checked config');
	await assert.rejects(
		() =>
			stageRuntime(runtime, MODDED, 999_999, {
				expectedBatchId: stagedConfig.batchId,
				expectedBatchRevision: stagedConfig.batchRevision
			}),
		(error: unknown) => {
			assert.ok(error instanceof ConnectError);
			assert.equal(error.code, Code.ResourceExhausted);
			assert.match(error.message, /Demo Edge/);
			assert.match(error.message, /memory capacity/);
			return true;
		}
	);
	const unchanged = await batch(runtime, MODDED);
	assert.equal(unchanged.open, true);
	assert.equal(unchanged.batchId, stagedConfig.batchId);
	assert.equal(unchanged.revision, stagedConfig.batchRevision);
	assert.equal(unchanged.items.length, 1);
	assert.equal(unchanged.items[0]?.kind, 'config');
	const edgeAfterRefusal = await nodeView(runtime, EDGE_NODE);
	assert.equal(edgeAfterRefusal.allocatedMemoryMb, BigInt(SEED_MODDED_MEMORY));
	assert.ok(edgeAfterRefusal.allocatedMemoryMb <= edgeAfterRefusal.totalMemoryMb);

	// With no open batch, an over-capacity stage must not create an empty one.
	await assert.rejects(
		() => stageRuntime(runtime, VANILLA, 999_999),
		isCode(Code.ResourceExhausted)
	);
	assert.equal((await batch(runtime, VANILLA)).open, false);

	// The reviewed config still applies normally; the refused memory did not.
	await restart(runtime, MODDED);
	assert.equal(await motd(runtime, MODDED), 'capacity checked config');
	assert.equal((await serverView(runtime, MODDED)).memory, SEED_MODDED_MEMORY);
	const edge = await nodeView(runtime, EDGE_NODE);
	assert.equal(edge.allocatedMemoryMb, BigInt(SEED_MODDED_MEMORY));
	assert.ok(edge.allocatedMemoryMb <= edge.totalMemoryMb);
});

test('two staged increases cannot overcommit a node once the first publishes', async () => {
	const runtime = combinedRuntime();

	// Each increase fits the seed allocation on its own, so both stages are
	// admitted. Publishing the first changes what the second must be judged
	// against.
	const vanilla = await stageRuntime(runtime, VANILLA, 10240);
	const paper = await stageRuntime(runtime, PAPER, 8192);
	assert.equal(vanilla.staged, true);
	assert.equal(paper.staged, true);
	assert.equal((await nodeView(runtime, LOCAL_NODE)).allocatedMemoryMb, 6144n);

	await restart(runtime, VANILLA);
	assert.equal((await serverView(runtime, VANILLA)).memory, 10240);
	const afterFirst = await nodeView(runtime, LOCAL_NODE);
	assert.equal(afterFirst.allocatedMemoryMb, 14336n);
	assert.ok(afterFirst.allocatedMemoryMb <= afterFirst.totalMemoryMb);

	// Starting Paper tries to publish its 8192 MiB allocation against the
	// current 14336 MiB allocation. 4096 MiB more does not fit.
	await start(runtime, PAPER);

	assert.equal(
		(await serverView(runtime, PAPER)).memory,
		4096,
		'the refused allocation leaves the server memory unchanged'
	);
	const stillOpen = await batch(runtime, PAPER);
	assert.equal(stillOpen.open, true, 'the refused batch stays open for retry or discard');
	assert.ok(stillOpen.items.some((item) => item.kind === 'runtime'));
	const afterSecond = await nodeView(runtime, LOCAL_NODE);
	assert.equal(afterSecond.allocatedMemoryMb, 14336n);
	assert.ok(afterSecond.allocatedMemoryMb <= afterSecond.totalMemoryMb);

	const refusal = getDemoSettingsSession(runtime).state.lastBatchApplyError;
	assert.equal(refusal?.serverId, PAPER);
	assert.match(refusal?.message ?? '', /Demo Local/);
	assert.match(refusal?.message ?? '', /memory capacity/);
});

test('a successful publish clears the recorded capacity refusal', async () => {
	const runtime = combinedRuntime();
	await refusePaper(runtime);
	const session = getDemoSettingsSession(runtime);
	assert.equal(session.state.lastBatchApplyError?.serverId, PAPER);

	// The refusal remains a typed admission outcome while the operator retries.
	await assert.rejects(async () => session.applyOpenBatch(PAPER), isCode(Code.ResourceExhausted));
	assert.equal((await batch(runtime, PAPER)).open, true);
	assert.equal(session.state.lastBatchApplyError?.serverId, PAPER);

	// Freeing the earlier allocation lets the reviewed batch publish, which is
	// the only success path that clears the error.
	await stageRuntime(runtime, VANILLA, SEED_VANILLA_MEMORY);
	assert.equal(
		session.state.lastBatchApplyError?.serverId,
		PAPER,
		'staging another server keeps the refusal'
	);
	await restart(runtime, VANILLA);
	assert.equal(session.state.lastBatchApplyError?.serverId, PAPER);
	// The refused start already left Paper RUNNING; a restart is the retrying
	// lifecycle action that re-notifies settings.
	await restart(runtime, PAPER);

	assert.equal((await batch(runtime, PAPER)).open, false);
	assert.equal(session.state.lastBatchApplyError, undefined);
	assert.equal((await serverView(runtime, PAPER)).memory, 8192);
});

test('discarding the refused batch clears the refusal', async () => {
	const runtime = combinedRuntime();
	const refused = await refusePaper(runtime);
	const session = getDemoSettingsSession(runtime);

	await config(runtime).discardUpdateBatch(
		create(DiscardUpdateBatchRequestSchema, {
			serverId: PAPER,
			expectedBatchId: refused.batchId,
			expectedBatchRevision: refused.revision
		})
	);

	assert.equal(session.state.lastBatchApplyError, undefined);
	assert.equal((await batch(runtime, PAPER)).open, false);
});

test('staging another change for the refused server clears the refusal', async () => {
	const runtime = combinedRuntime();
	const refused = await refusePaper(runtime);
	const session = getDemoSettingsSession(runtime);

	await stageConfig(runtime, PAPER, 'retry with config', ConfigApplyWindow.NEXT_RESTART, {
		expectedBatchId: refused.batchId,
		expectedBatchRevision: refused.revision
	});

	assert.equal(session.state.lastBatchApplyError, undefined);
	const stillOpen = await batch(runtime, PAPER);
	assert.equal(stillOpen.open, true);
	assert.ok(stillOpen.items.some((item) => item.kind === 'runtime'));
	assert.ok(stillOpen.items.some((item) => item.kind === 'config'));
});

test('staging the current live memory is a no-op that reports not staged', async () => {
	const runtime = combinedRuntime();

	// No batch is created just to stage the value already running.
	const lonely = await stageRuntime(runtime, VANILLA, SEED_VANILLA_MEMORY);
	assert.equal(lonely.staged, false);
	assert.equal(lonely.batch?.open, false);
	assert.equal((await batch(runtime, VANILLA)).open, false);

	// An open config batch keeps its item and revision.
	const stagedConfig = await stageConfig(runtime, VANILLA, 'noop keeps config batch');
	const noop = await stageRuntime(runtime, VANILLA, SEED_VANILLA_MEMORY, {
		expectedBatchId: stagedConfig.batchId,
		expectedBatchRevision: stagedConfig.batchRevision
	});
	assert.equal(noop.staged, false);
	assert.equal(noop.batch?.batchId, stagedConfig.batchId);
	assert.equal(noop.batch?.revision, stagedConfig.batchRevision);
	const unchanged = await batch(runtime, VANILLA);
	assert.equal(unchanged.revision, stagedConfig.batchRevision);
	assert.equal(unchanged.items.length, 1);
	assert.equal(unchanged.items[0]?.kind, 'config');
});

test('staging the live allocation over a different pending runtime is refused', async () => {
	const runtime = combinedRuntime();

	// No existing batch keeps the documented no-op behavior.
	const lonely = await stageRuntime(runtime, VANILLA, SEED_VANILLA_MEMORY);
	assert.equal(lonely.staged, false);
	assert.equal((await batch(runtime, VANILLA)).open, false);

	const staged = await stageRuntime(runtime, VANILLA, 8192);
	assert.equal(staged.staged, true);
	const reviewed = await batch(runtime, VANILLA);

	await assert.rejects(
		() =>
			stageRuntime(runtime, VANILLA, SEED_VANILLA_MEMORY, {
				expectedBatchId: reviewed.batchId,
				expectedBatchRevision: reviewed.revision
			}),
		(error: unknown) => {
			assert.ok(error instanceof ConnectError);
			assert.equal(error.code, Code.FailedPrecondition);
			assert.match(error.message, /different memory change is already staged/);
			assert.match(error.message, /discard it first/);
			return true;
		}
	);

	const unchanged = await batch(runtime, VANILLA);
	assert.equal(unchanged.batchId, reviewed.batchId);
	assert.equal(
		unchanged.revision,
		reviewed.revision,
		'the pending value stays exactly as reviewed'
	);
	assert.equal(unchanged.items.length, 1);
	assert.match(unchanged.items[0]?.summary ?? '', /memory 8192/);
});

test('a batch carrying a staged runtime patch cannot be retargeted', async () => {
	const runtime = combinedRuntime();
	const staged = await stageRuntime(runtime, VANILLA, 8192);
	const reviewed = await batch(runtime, VANILLA);

	for (const retarget of [
		{ window: ConfigApplyWindow.NEXT_RESTART, applyAtUnix: 0n, idleMinutes: 0 },
		{ window: ConfigApplyWindow.IDLE, applyAtUnix: 0n, idleMinutes: 10 },
		{ window: ConfigApplyWindow.AT_TIME, applyAtUnix: 1_800_000_000n, idleMinutes: 0 }
	]) {
		await assert.rejects(
			() =>
				config(runtime).updateServerConfig(
					create(UpdateServerConfigRequestSchema, {
						serverId: VANILLA,
						updateBatchWindow: true,
						window: retarget.window,
						applyAtUnix: retarget.applyAtUnix,
						idleMinutes: retarget.idleMinutes,
						expectedBatchId: reviewed.batchId,
						expectedBatchRevision: reviewed.revision
					})
				),
			isCode(Code.FailedPrecondition)
		);
	}

	const unchanged = await batch(runtime, VANILLA);
	assert.equal(unchanged.batchId, reviewed.batchId);
	assert.equal(unchanged.revision, staged.batch?.revision);
	assert.equal(unchanged.window, ConfigApplyWindow.NEXT_RESTART);
	assert.equal(unchanged.items.length, 1);
	assert.equal(unchanged.items[0]?.kind, 'runtime');
});

test('a next-restart runtime request rejects an apply time or idle minutes', async () => {
	const runtime = combinedRuntime();

	for (const fields of [
		{ applyAtUnix: 1_800_000_000n, idleMinutes: 0 },
		{ applyAtUnix: 0n, idleMinutes: 10 }
	]) {
		await assert.rejects(
			() =>
				servers(runtime).stageServerRuntimeUpdate(
					create(StageServerRuntimeUpdateRequestSchema, {
						serverId: VANILLA,
						patch: create(ServerRuntimePatchSchema, { memory: 8192 }),
						window: ConfigApplyWindow.NEXT_RESTART,
						applyAtUnix: fields.applyAtUnix,
						idleMinutes: fields.idleMinutes
					})
				),
			(error: unknown) => {
				assert.ok(error instanceof ConnectError);
				assert.equal(error.code, Code.InvalidArgument);
				assert.match(error.message, /apply time or idle minutes/);
				return true;
			}
		);
	}
	assert.equal((await batch(runtime, VANILLA)).open, false);
});

test('a staged runtime patch applies when a stopped server starts', async () => {
	const runtime = combinedRuntime();
	const staged = await stageRuntime(runtime, PAPER, 8192);
	assert.equal(staged.staged, true);
	assert.equal((await serverView(runtime, PAPER)).memory, 4096);

	await start(runtime, PAPER);

	assert.equal((await serverView(runtime, PAPER)).memory, 8192);
	assert.equal((await batch(runtime, PAPER)).open, false);
});

test('a staged runtime patch applies on recreate', async () => {
	const runtime = combinedRuntime();
	const staged = await stageRuntime(runtime, VANILLA, 6144);
	assert.equal(staged.staged, true);
	assert.equal((await serverView(runtime, VANILLA)).memory, SEED_VANILLA_MEMORY);

	await recreate(runtime, VANILLA);

	const applied = await serverView(runtime, VANILLA);
	assert.equal(applied.memory, 6144);
	assert.equal(applied.memoryUsage, 4423n, 'the recreated usage follows the new allocation');
	assert.equal((await batch(runtime, VANILLA)).open, false);
});

test('stale or missing reviewed identity is refused without retargeting', async () => {
	const runtime = combinedRuntime();
	await stageConfig(runtime, VANILLA, 'reviewed config');
	const reviewed = await batch(runtime, VANILLA);

	await assert.rejects(
		() =>
			stageRuntime(runtime, VANILLA, 8192, {
				expectedBatchId: reviewed.batchId,
				expectedBatchRevision: 0n
			}),
		isCode(Code.FailedPrecondition)
	);
	await assert.rejects(
		() =>
			stageRuntime(runtime, VANILLA, 8192, {
				expectedBatchId: '',
				expectedBatchRevision: 0n
			}),
		isCode(Code.FailedPrecondition)
	);
	await assert.rejects(
		() =>
			stageRuntime(runtime, VANILLA, 8192, {
				expectedBatchId: 'batch-demo-999',
				expectedBatchRevision: reviewed.revision
			}),
		isCode(Code.FailedPrecondition)
	);

	const unchanged = await batch(runtime, VANILLA);
	assert.equal(unchanged.revision, reviewed.revision);
	assert.equal(unchanged.items.length, 1);
	assert.equal(unchanged.items[0]?.kind, 'config');
});

test('timed and idle windows are refused instead of retargeted', async () => {
	const runtime = combinedRuntime();

	for (const [label, window] of [
		['AT_TIME', ConfigApplyWindow.AT_TIME],
		['IDLE', ConfigApplyWindow.IDLE]
	] as const) {
		await assert.rejects(
			() =>
				stageRuntime(runtime, VANILLA, 8192, {
					window,
					expectedBatchId: '',
					expectedBatchRevision: 0n
				}),
			(error: unknown) => {
				assert.ok(error instanceof ConnectError);
				assert.equal(error.code, Code.InvalidArgument);
				assert.match(error.message, /next restart/i, `${label} refusal names the supported window`);
				return true;
			}
		);
	}
	assert.equal((await batch(runtime, VANILLA)).open, false);

	// Joining an existing timed/idle config batch is refused too; the window
	// stays as reviewed.
	await stageConfig(runtime, VANILLA, 'idle config', ConfigApplyWindow.IDLE);
	const idle = await batch(runtime, VANILLA);
	await assert.rejects(
		() =>
			stageRuntime(runtime, VANILLA, 8192, {
				expectedBatchId: idle.batchId,
				expectedBatchRevision: idle.revision
			}),
		isCode(Code.FailedPrecondition)
	);
	const stillIdle = await batch(runtime, VANILLA);
	assert.equal(stillIdle.window, ConfigApplyWindow.IDLE);
	assert.equal(stillIdle.revision, idle.revision);
	assert.equal(stillIdle.items.length, 1);
});

test('empty, non-positive and unsupported patches are not acknowledged', async () => {
	const runtime = combinedRuntime();

	await assert.rejects(
		() =>
			servers(runtime).stageServerRuntimeUpdate(
				create(StageServerRuntimeUpdateRequestSchema, {
					serverId: VANILLA,
					patch: create(ServerRuntimePatchSchema, {}),
					window: ConfigApplyWindow.NEXT_RESTART
				})
			),
		isCode(Code.InvalidArgument)
	);
	for (const memory of [0, -1]) {
		await assert.rejects(
			() => stageRuntime(runtime, VANILLA, memory),
			isCode(Code.InvalidArgument)
		);
	}
	await assert.rejects(
		() =>
			servers(runtime).stageServerRuntimeUpdate(
				create(StageServerRuntimeUpdateRequestSchema, {
					serverId: VANILLA,
					patch: create(ServerRuntimePatchSchema, { name: 'Renamed' }),
					window: ConfigApplyWindow.NEXT_RESTART
				})
			),
		isCode(Code.Unimplemented)
	);
	assert.equal((await batch(runtime, VANILLA)).open, false);
});

test('fractional memory is a typed invalid argument, not a RangeError', async () => {
	const runtime = combinedRuntime();
	await assert.rejects(
		() => stageRuntime(runtime, VANILLA, 2048.5),
		(error: unknown) => {
			assert.ok(error instanceof ConnectError, 'a direct caller gets a typed Connect error');
			assert.equal(error.code, Code.InvalidArgument);
			assert.match(error.message, /positive whole number/);
			return true;
		}
	);
	assert.equal((await batch(runtime, VANILLA)).open, false);
});

test('unknown and deleted servers fail with NotFound', async () => {
	const runtime = combinedRuntime();
	await assert.rejects(
		() => stageRuntime(runtime, 'demo-server-unknown', 4096),
		isCode(Code.NotFound)
	);

	const created = (await servers(runtime).createServer(
		create(CreateServerRequestSchema, {
			name: 'Runtime Deleted',
			mcVersion: '1.21.1',
			modLoader: ModLoader.VANILLA,
			port: 25_568,
			memory: 1024,
			maxPlayers: 4,
			nodeId: 'demo-node-local'
		})
	)) as { server: { id: string } };
	await stageRuntime(runtime, created.server.id, 2048);
	await servers(runtime).deleteServer(create(DeleteServerRequestSchema, { id: created.server.id }));
	await assert.rejects(() => stageRuntime(runtime, created.server.id, 2048), isCode(Code.NotFound));
});

test('reset clears the batch and restores the seed runtime allocation', async () => {
	const runtime = combinedRuntime();
	await stageRuntime(runtime, VANILLA, 8192);
	await restart(runtime, VANILLA);
	assert.equal((await serverView(runtime, VANILLA)).memory, 8192);

	// Leave a second staged batch so reset has to clear both the applied value
	// and any pending runtime change.
	await stageRuntime(runtime, VANILLA, 12_288);
	assert.equal((await batch(runtime, VANILLA)).open, true);

	runtime.reset();

	const restored = await serverView(runtime, VANILLA);
	assert.equal(restored.memory, SEED_VANILLA_MEMORY);
	assert.equal(await motd(runtime, VANILLA), SEED_MOTD);
	const cleared = await batch(runtime, VANILLA);
	assert.equal(cleared.open, false);
	assert.equal(cleared.batchId, '');
	const local = await nodeView(runtime, LOCAL_NODE);
	assert.equal(local.allocatedMemoryMb, 6144n, 'reset restores the seed node allocation');
	assert.ok(local.allocatedMemoryMb <= local.totalMemoryMb);
});

test('two runtimes stage runtime patches independently', async () => {
	const a = combinedRuntime();
	const b = combinedRuntime();

	const stagedA = await stageRuntime(a, VANILLA, 8192);
	assert.equal(stagedA.batch?.open, true);
	assert.equal((await batch(a, VANILLA)).open, true);
	assert.equal((await batch(b, VANILLA)).open, false);

	await restart(a, VANILLA);
	assert.equal((await serverView(a, VANILLA)).memory, 8192);
	assert.equal((await serverView(b, VANILLA)).memory, SEED_VANILLA_MEMORY);
});
