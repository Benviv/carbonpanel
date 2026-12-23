// SPDX-License-Identifier: MPL-2.0
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import { get } from 'svelte/store';
import { ConfigApplyWindow } from '$lib/proto/carbonpanel/v1/config_pb';

interface BatchRead {
	open: boolean;
	batchId: string;
	window: ConfigApplyWindow;
	applyAtUnix: bigint;
	idleMinutes: number;
	revision: bigint;
	legacyCron: boolean;
	items: Array<{ id: string; kind: string; action: string; summary: string }>;
}

type ReadBatch = (request: { serverId: string }) => Promise<BatchRead>;

let readBatch: ReadBatch = async () => batch('batch-default');

mock.module('$lib/api/rpc-client', () => ({
	rpcClient: {
		config: {
			getUpdateBatch: (request: { serverId: string }) => readBatch(request)
		}
	},
	silentCallOptions: {}
}));

const { loadScheduledBatch, refreshScheduledBatch, resetScheduledBatch, scheduledBatch } =
	await import('./scheduled-batch');

function batch(batchId: string): BatchRead {
	return {
		open: true,
		batchId,
		window: ConfigApplyWindow.AT_TIME,
		applyAtUnix: 1n,
		idleMinutes: 0,
		revision: 1n,
		legacyCron: false,
		items: []
	};
}

function deferred<T>() {
	let resolve!: (value: T) => void;
	let reject!: (error: Error) => void;
	const promise = new Promise<T>((yes, no) => {
		resolve = yes;
		reject = no;
	});
	return { promise, resolve, reject };
}

async function flushMicrotasks() {
	await Promise.resolve();
	await Promise.resolve();
}

afterEach(() => {
	resetScheduledBatch();
	readBatch = async () => batch('batch-default');
});

test('overlapping loads for the same current server share one request', async () => {
	resetScheduledBatch('srv-a');
	const gate = deferred<BatchRead>();
	let calls = 0;
	readBatch = async () => {
		calls += 1;
		return gate.promise;
	};

	const first = loadScheduledBatch('srv-a');
	const second = loadScheduledBatch('srv-a');
	const third = loadScheduledBatch('srv-a');
	await flushMicrotasks();

	assert.equal(first, second, 'the second caller joins the registered request');
	assert.equal(third, first, 'the third caller joins the registered request');
	assert.equal(calls, 1, 'the store issues one GetUpdateBatch request');

	gate.resolve(batch('batch-shared'));
	await Promise.all([first, second, third]);
	assert.equal(get(scheduledBatch).batchId, 'batch-shared');
});

test('a reset invalidates the pending read so the next load starts a new request', async () => {
	resetScheduledBatch('srv-a');
	const gates = [deferred<BatchRead>(), deferred<BatchRead>()];
	let calls = 0;
	readBatch = async () => gates[calls++].promise;

	const invalidated = loadScheduledBatch('srv-a');
	await flushMicrotasks();
	resetScheduledBatch('srv-a');
	const fresh = loadScheduledBatch('srv-a');
	await flushMicrotasks();

	assert.equal(calls, 2, 'the reset read is not reused');
	assert.notEqual(fresh, invalidated);

	gates[0].resolve(batch('reset-away'));
	await invalidated;
	assert.equal(get(scheduledBatch).loading, true, 'the invalidated response is ignored');
	assert.equal(get(scheduledBatch).batchId, '');

	gates[1].resolve(batch('after-reset'));
	await fresh;
	assert.equal(get(scheduledBatch).batchId, 'after-reset');
	assert.equal(get(scheduledBatch).loading, false);
});

test('a server switch and rapid A-to-B-to-A ignore both stale completions', async () => {
	resetScheduledBatch('srv-a');
	const requests: Array<{
		serverId: string;
		gate: ReturnType<typeof deferred<BatchRead>>;
	}> = [];
	readBatch = async (request) => {
		const gate = deferred<BatchRead>();
		requests.push({ serverId: request.serverId, gate });
		return gate.promise;
	};

	const oldA = loadScheduledBatch('srv-a');
	await flushMicrotasks();
	resetScheduledBatch('srv-b');
	const oldB = loadScheduledBatch('srv-b');
	await flushMicrotasks();
	resetScheduledBatch('srv-a');
	const newA = loadScheduledBatch('srv-a');
	await flushMicrotasks();

	assert.deepEqual(
		requests.map((request) => request.serverId),
		['srv-a', 'srv-b', 'srv-a']
	);

	requests[0].gate.resolve(batch('stale-a'));
	await oldA;
	requests[1].gate.resolve(batch('stale-b'));
	await oldB;
	assert.equal(get(scheduledBatch).loading, true, 'stale responses do not finish the current read');
	assert.equal(get(scheduledBatch).batchId, '');

	requests[2].gate.resolve(batch('fresh-a'));
	await newA;
	assert.equal(get(scheduledBatch).serverId, 'srv-a');
	assert.equal(get(scheduledBatch).batchId, 'fresh-a');
	assert.equal(get(scheduledBatch).loading, false);
});

test('an explicit refresh supersedes a pending pre-mutation read', async () => {
	resetScheduledBatch('srv-a');
	const gates = [deferred<BatchRead>(), deferred<BatchRead>()];
	let calls = 0;
	readBatch = async () => gates[calls++].promise;

	const preMutation = loadScheduledBatch('srv-a');
	await flushMicrotasks();
	const authoritative = refreshScheduledBatch('srv-a');
	await flushMicrotasks();

	assert.equal(calls, 2, 'refresh starts a fresh authoritative request');
	assert.notEqual(authoritative, preMutation);

	gates[0].resolve(batch('pre-mutation'));
	await preMutation;
	assert.equal(get(scheduledBatch).loading, true, 'the pre-mutation response is ignored');
	assert.equal(get(scheduledBatch).batchId, '');

	gates[1].resolve(batch('post-mutation'));
	await authoritative;
	assert.equal(get(scheduledBatch).batchId, 'post-mutation');
	assert.equal(get(scheduledBatch).loading, false);
});

test('a normal retry after a failed read starts a new request', async () => {
	resetScheduledBatch('srv-a');
	let calls = 0;
	readBatch = async () => {
		calls += 1;
		if (calls === 1) throw new Error('batch read unavailable');
		return batch('batch-recovered');
	};

	const originalConsoleError = console.error;
	console.error = () => {};
	try {
		await loadScheduledBatch('srv-a');
		assert.equal(get(scheduledBatch).error, 'batch read unavailable');

		await loadScheduledBatch('srv-a');
		assert.equal(calls, 2, 'retry does not reuse the failed request');
		assert.equal(get(scheduledBatch).error, null);
		assert.equal(get(scheduledBatch).batchId, 'batch-recovered');
	} finally {
		console.error = originalConsoleError;
	}
});

test('a synchronous loading subscriber joins the registered request', async () => {
	resetScheduledBatch('srv-a');
	const gate = deferred<BatchRead>();
	let calls = 0;
	let reentrant: Promise<void> | undefined;
	readBatch = async () => {
		calls += 1;
		return gate.promise;
	};

	const unsubscribe = scheduledBatch.subscribe((current) => {
		if (current.loading && !reentrant) reentrant = loadScheduledBatch('srv-a');
	});
	try {
		const first = loadScheduledBatch('srv-a');
		await flushMicrotasks();

		assert.equal(reentrant, first, 'the subscriber receives the in-flight request');
		assert.equal(calls, 1, 'the reentrant load does not issue another request');

		gate.resolve(batch('batch-reentrant'));
		await first;
		assert.equal(get(scheduledBatch).batchId, 'batch-reentrant');
	} finally {
		unsubscribe();
	}
});
