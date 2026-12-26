// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';
import { create } from '@bufbuild/protobuf';
import { ServerSchema } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	ScheduledTaskSchema,
	ScheduleType,
	TaskStatus,
	TaskType
} from '$lib/proto/carbonpanel/v1/task_pb';

// What the editor sends when it saves. The fake keeps every request so a test
// can read the config that would have reached the server.
type SavedTask = { id?: string; name?: string; taskType?: TaskType; config?: string };

// Stored configs as a task created through the API can hold them: each has
// the keys the form shows and keys the scheduler reads that the form does not.
const backupConfig = {
	backup_name: 'nightly',
	paths: ['world'],
	compress: true,
	retention_days: 7,
	min_backups: 3,
	max_backups: 0,
	exclude: ['logs/**', '*.tmp'],
	stop_for_backup: true
};
const webhookConfig = {
	url: 'https://example.com/hook',
	secret: 'fixture-signing-key',
	payload_template: '{"text":"{{.Event}}"}',
	headers: { 'X-Environment': 'fixture' },
	max_retries: 2,
	retry_delay_ms: 500,
	timeout_ms: 4000
};
const modpackConfig = {
	git_url: 'https://example.com/pack.git',
	branch: 'release',
	target_subfolder: 'server',
	restart_immediately: false,
	stage_into_batch: false,
	auth_token: '',
	graceful_restart: true,
	graceful_countdown_seconds: 30,
	maintenance_window_cron: '0 4 * * *',
	stage_config_updates: true,
	pre_update_snapshot: true,
	auto_rollback_on_failure: true,
	boot_gate_timeout_secs: 120
};
const pregenConfig = {
	world: 'world_nether',
	radius: 1500,
	shape: 'square',
	center_x: 8,
	center_z: -8
};
const commandConfig = { command: 'save-all', note: 'set through the API' };
const scriptConfig = { script_path: '/data/cleanup.sh', args: ['--level', '2'], note: 'kept' };

const stored: Record<string, { taskType: TaskType; config: string }> = {
	backup: { taskType: TaskType.BACKUP, config: JSON.stringify(backupConfig) },
	webhook: { taskType: TaskType.WEBHOOK, config: JSON.stringify(webhookConfig) },
	modpack: { taskType: TaskType.MODPACK_UPDATE, config: JSON.stringify(modpackConfig) },
	pregen: { taskType: TaskType.CHUNKY_PREGEN, config: JSON.stringify(pregenConfig) },
	command: { taskType: TaskType.COMMAND, config: JSON.stringify(commandConfig) },
	script: { taskType: TaskType.SCRIPT, config: JSON.stringify(scriptConfig) },
	restart: { taskType: TaskType.RESTART, config: '' },
	// The scheduler refuses this config: it reads a list and a boolean here.
	'unreadable-backup': {
		taskType: TaskType.BACKUP,
		config: JSON.stringify({ ...backupConfig, exclude: 'logs/**', stop_for_backup: 'true' })
	},
	'broken-backup': { taskType: TaskType.BACKUP, config: '{"backup_name":"nightly","exclude":' }
};
const taskIds = Object.keys(stored);

const listTasks = mock(async (_request: { serverId: string }) => ({
	tasks: taskIds.map((id) =>
		create(ScheduledTaskSchema, {
			id,
			name: id,
			status: TaskStatus.ENABLED,
			schedule: ScheduleType.CRON,
			cronExpr: '0 3 * * *',
			...stored[id]
		})
	)
}));
const updateTask = mock(async (_request: SavedTask) => ({}));
const createTask = mock(async (_request: SavedTask) => ({}));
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
	rpcClient: { task: { listTasks, updateTask, createTask } }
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

function field(id: string) {
	return document.getElementById(id) as HTMLInputElement | null;
}

function typeInto(id: string, value: string) {
	const input = field(id);
	assert.ok(input, `the form has a #${id} field`);
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function clickButton(label: RegExp) {
	const found = [...document.querySelectorAll('button')].find((candidate) =>
		label.test(candidate.textContent ?? '')
	);
	assert.ok(found, `a ${label} button is shown`);
	found.click();
}

async function chooseTaskType(taskType: TaskType) {
	const triggers = document.querySelectorAll<HTMLButtonElement>('[data-slot="select-trigger"]');
	assert.equal(triggers.length, 1, 'the General section has one select, the task type');
	triggers[0].click();
	const option = () =>
		document.querySelector<HTMLElement>(`[role="option"][data-value="${taskType}"]`);
	await waitFor(() => option() !== null, 'the task type list opens');
	option()!.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, pointerType: 'mouse' }));
}

/** Mounts the Tasks tab, runs `act` in it, and returns the one save it sent. */
async function saveFromEditor(
	saved: typeof updateTask,
	open: (target: HTMLElement) => void,
	act: () => void | Promise<void>
): Promise<SavedTask> {
	saved.mockClear();
	const target = document.createElement('div');
	document.body.appendChild(target);
	const component = mount(ServerTasks, {
		target,
		props: { server: create(ServerSchema, { id: 'server-a' }), active: true }
	});
	try {
		await waitFor(
			() => target.querySelectorAll('button[title="Edit"]').length === taskIds.length,
			'the task list is shown'
		);
		open(target);
		await waitFor(() => field('taskName') !== null, 'the editor opens');
		await act();
		clickButton(/save changes|create task/i);
		await waitFor(() => saved.mock.calls.length === 1, 'the editor sends one save');
		return saved.mock.calls[0][0] as SavedTask;
	} finally {
		await unmount(component);
		target.remove();
	}
}

/** Opens the stored task `id` in the editor, runs `act`, and saves. */
async function editAndSave(id: string, act: () => void | Promise<void>): Promise<SavedTask> {
	const request = await saveFromEditor(
		updateTask,
		(target) => {
			target
				.querySelectorAll<HTMLButtonElement>('button[title="Edit"]')
				[taskIds.indexOf(id)].click();
		},
		async () => {
			await waitFor(() => field('taskName')?.value === id, `the editor shows the ${id} task`);
			await act();
		}
	);
	assert.equal(request.id, id);
	return request;
}

function sentConfig(request: SavedTask): unknown {
	return request.config ? JSON.parse(request.config) : request.config;
}

test('editing a backup task keeps its stop_for_backup and exclude settings', async () => {
	const request = await editAndSave('backup', () => typeInto('backupName', 'weekly'));
	assert.equal(request.taskType, TaskType.BACKUP);
	assert.deepEqual(sentConfig(request), { ...backupConfig, backup_name: 'weekly' });
});

test('clearing a field the backup form shows still clears it', async () => {
	const request = await editAndSave('backup', () => typeInto('backupPaths', ''));
	assert.deepEqual(sentConfig(request), { ...backupConfig, paths: [] });
});

test('changing the task type sends only the settings of the new type', async () => {
	const request = await editAndSave('backup', async () => {
		await chooseTaskType(TaskType.COMMAND);
		await waitFor(() => field('command') !== null, 'the command field replaces the backup fields');
		typeInto('command', 'say hi');
	});
	assert.equal(request.taskType, TaskType.COMMAND);
	assert.deepEqual(sentConfig(request), { command: 'say hi' });
});

test('editing a webhook task keeps its headers', async () => {
	const request = await editAndSave('webhook', () => typeInto('taskName', 'renamed'));
	assert.equal(request.name, 'renamed');
	assert.deepEqual(sentConfig(request), webhookConfig);
});

test('editing a modpack update task keeps the restart, snapshot and rollback settings', async () => {
	const request = await editAndSave('modpack', () => typeInto('gitBranch', 'main'));
	assert.deepEqual(sentConfig(request), { ...modpackConfig, branch: 'main' });
});

test('editing a task type the form has no fields for keeps its whole config', async () => {
	const request = await editAndSave('pregen', () => typeInto('taskName', 'renamed'));
	assert.equal(request.taskType, TaskType.CHUNKY_PREGEN);
	assert.deepEqual(sentConfig(request), pregenConfig);
});

test('editing a command or script task keeps keys the form does not write', async () => {
	const command = await editAndSave('command', () => typeInto('command', 'save-all flush'));
	assert.deepEqual(sentConfig(command), { ...commandConfig, command: 'save-all flush' });
	const script = await editAndSave('script', () => typeInto('scriptArgs', ''));
	assert.deepEqual(sentConfig(script), { ...scriptConfig, args: [] });
});

test('a task with no stored config and a config that is not JSON save as before', async () => {
	const restart = await editAndSave('restart', () => typeInto('taskName', 'renamed'));
	assert.equal(restart.config, '');
	const broken = await editAndSave('broken-backup', () => typeInto('backupName', 'weekly'));
	assert.deepEqual(sentConfig(broken), {
		backup_name: 'weekly',
		paths: [],
		compress: true,
		retention_days: 0,
		min_backups: 0,
		max_backups: 0
	});
});

test('a stored value the scheduler cannot read is dropped, as a save did before', async () => {
	const request = await editAndSave('unreadable-backup', () => typeInto('backupName', 'weekly'));
	assert.deepEqual(sentConfig(request), {
		backup_name: 'weekly',
		paths: ['world'],
		compress: true,
		retention_days: 7,
		min_backups: 3,
		max_backups: 0
	});
});

test('a new task sends only what the form holds', async () => {
	const request = await saveFromEditor(
		createTask,
		() => clickButton(/new task/i),
		async () => {
			typeInto('taskName', 'announce');
			typeInto('command', 'say hi');
			clickButton(/^\s*schedule\s*$/i);
			await waitFor(() => field('cronExpr') !== null, 'the schedule section opens');
			typeInto('cronExpr', '0 3 * * *');
		}
	);
	assert.equal(request.taskType, TaskType.COMMAND);
	assert.deepEqual(sentConfig(request), { command: 'say hi' });
});
