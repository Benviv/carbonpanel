// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';
import { create } from '@bufbuild/protobuf';
import { ServerSchema } from '$lib/proto/carbonpanel/v1/common_pb';
import { ScheduledTaskSchema, TaskStatus, TaskType } from '$lib/proto/carbonpanel/v1/task_pb';

const listTasks = mock(async (_request: { serverId: string }) => ({
	tasks: [
		create(ScheduledTaskSchema, {
			id: 'task-backup',
			name: 'Nightly backup',
			taskType: TaskType.BACKUP,
			status: TaskStatus.ENABLED
		}),
		create(ScheduledTaskSchema, {
			id: 'task-stopped',
			name: 'Disabled command',
			taskType: TaskType.COMMAND,
			status: TaskStatus.DISABLED
		})
	]
}));
const triggerTask = mock(async (_request: { id: string }) => ({}));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/'), params: {}, data: {}, state: {} }
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/navigation', () => ({
	goto: async () => {},
	invalidateAll: async () => {},
	onNavigate() {},
	beforeNavigate() {},
	afterNavigate() {},
	pushState() {},
	replaceState() {},
	preloadData: async () => {}
}));
mock.module('$app/environment', () => ({ browser: true, dev: false, building: false }));
mock.module('$app/env', () => ({ browser: true }));
const rpcModule = await import('$lib/api/rpc-client');
mock.module('$lib/api/rpc-client', () => ({
	...rpcModule,
	rpcClient: { task: { listTasks, triggerTask } }
}));
mock.module('svelte-sonner', () => ({ toast: { success() {}, error() {} } }));

const { mount, unmount } = await import('svelte');
const { default: ServerTasks } = await import('./server-tasks.svelte');

async function waitFor(condition: () => boolean, description: string) {
	const deadline = Date.now() + 2000;
	while (!condition() && Date.now() < deadline)
		await new Promise((resolve) => setTimeout(resolve, 10));
	assert.ok(condition(), description);
}

test('Tasks retries a failed list, runs the enabled task and refreshes the selected server', async () => {
	listTasks.mockRejectedValueOnce(new Error('Fixture service unavailable'));
	const target = document.createElement('div');
	document.body.appendChild(target);
	const component = mount(ServerTasks, {
		target,
		props: { server: create(ServerSchema, { id: 'server-a' }), active: true }
	});
	try {
		await waitFor(
			() => (target.textContent ?? '').includes('Fixture service unavailable'),
			'load error is visible'
		);
		assert.ok(!(target.textContent ?? '').includes('No tasks yet'));
		const retry = [...target.querySelectorAll('button')].find((button) =>
			/retry/i.test(button.textContent ?? '')
		);
		assert.ok(retry, 'the failed list offers a retry');
		retry.click();
		await waitFor(
			() => (target.textContent ?? '').includes('Nightly backup'),
			'retry restores the task list'
		);
		const runButtons = [...target.querySelectorAll<HTMLButtonElement>('button[title="Run Now"]')];
		assert.equal(runButtons.length, 2);
		const disabled = runButtons.find((button) => button.disabled);
		const enabled = runButtons.find((button) => !button.disabled);
		assert.ok(disabled && enabled);
		disabled.click();
		assert.equal(triggerTask.mock.calls.length, 0);
		enabled.click();
		await waitFor(() => listTasks.mock.calls.length === 3, 'trigger refreshes the selected server');
		assert.deepEqual(
			triggerTask.mock.calls.map(([request]: [{ id: string }]) => request.id),
			['task-backup']
		);
		assert.deepEqual(
			listTasks.mock.calls.map(([request]: [{ serverId: string }]) => request.serverId),
			['server-a', 'server-a', 'server-a']
		);
	} finally {
		await unmount(component);
		target.remove();
	}
});
