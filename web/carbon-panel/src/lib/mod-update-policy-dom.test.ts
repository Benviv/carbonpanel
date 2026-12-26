// SPDX-License-Identifier: MPL-2.0

import test, { after, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import '../../test/dom-setup.mjs';
import { create } from '@bufbuild/protobuf';
import { ModLoader, ServerSchema } from './proto/carbonpanel/v1/common_pb';
import {
	ScheduledTaskSchema,
	TaskStatus,
	TaskType,
	type ScheduledTask
} from './proto/carbonpanel/v1/task_pb';

const { mock } = await import('bun:test' as string);
type TaskResponse = { task?: ScheduledTask };
const defaultTaskClient = {
	listTasks: async (_request: { serverId: string }): Promise<{ tasks: ScheduledTask[] }> => ({
		tasks: []
	}),
	listTaskExecutions: async () => ({ executions: [] }),
	updateTask: async (_request: { id: string; config: string }): Promise<TaskResponse> => ({}),
	createTask: async (_request: { serverId: string; config: string }): Promise<TaskResponse> => ({}),
	toggleTask: async (_request: { id: string; status: TaskStatus }): Promise<TaskResponse> => ({})
};
const taskClient = { ...defaultTaskClient };
beforeEach(() => {
	Object.assign(taskClient, defaultTaskClient);
});
// The mounted tab's child component graph imports the SvelteKit auth store.
// Bun's module mocks are process-wide, so a mock registered here is also what
// later test files' mounted components link against. Every named export those
// components import must exist or linking fails with a SyntaxError.
mock.module('$app/navigation', () => ({
	goto: async () => undefined,
	invalidateAll: async () => undefined,
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: async () => undefined
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/state', () => ({ page: {} }));
mock.module('$app/env', () => ({ browser: false, dev: false }));

const { mount, unmount, tick, flushSync } = await import('svelte');
const { fromStore, writable } = await import('svelte/store');
const { rpcClient } = await import('./api/rpc-client');
const originalTaskClient = { ...rpcClient.task };
const originalModClient = { ...rpcClient.mod };
Object.assign(rpcClient.task, {
	listTasks: (request: Parameters<typeof taskClient.listTasks>[0]) => taskClient.listTasks(request),
	listTaskExecutions: () => taskClient.listTaskExecutions(),
	updateTask: (request: Parameters<typeof taskClient.updateTask>[0]) =>
		taskClient.updateTask(request),
	createTask: (request: Parameters<typeof taskClient.createTask>[0]) =>
		taskClient.createTask(request),
	toggleTask: (request: Parameters<typeof taskClient.toggleTask>[0]) =>
		taskClient.toggleTask(request)
});
Object.assign(rpcClient.mod, { listMods: async () => ({ mods: [] }) });
after(() => {
	Object.assign(rpcClient.task, originalTaskClient);
	Object.assign(rpcClient.mod, originalModClient);
});
const { default: ServerMods } = await import('./components/server-mods.svelte');

function deferred<T>() {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>((settle) => {
		resolve = settle;
	});
	return { promise, resolve };
}

function policy(id: string, serverId: string, status: TaskStatus, enabled = true) {
	return create(ScheduledTaskSchema, {
		id,
		serverId,
		status,
		taskType: TaskType.MOD_UPDATE,
		config: JSON.stringify({ enabled })
	});
}

function renderPolicy(id: string, extraProps: Record<string, unknown> = {}) {
	const server = (id: string) => create(ServerSchema, { id, modLoader: ModLoader.FABRIC });
	const selection = writable(server(id));
	const selected = fromStore(selection);
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerMods, {
		target,
		props: {
			get server() {
				return selected.current;
			},
			active: true,
			...extraProps
		}
	});
	// The policy editor is a portaled dialog; open it the way a user would and
	// reopen it after a server change (which closes it and reloads the policy).
	function policyDialog(): HTMLElement {
		let dialog = document.querySelector<HTMLElement>('[role="dialog"]');
		if (!dialog) {
			const trigger = target.querySelector<HTMLButtonElement>(
				'button[aria-label="Automatic update policy"]'
			);
			assert.ok(trigger);
			flushSync(() => trigger.click());
			dialog = document.querySelector<HTMLElement>('[role="dialog"]');
		}
		assert.ok(dialog, 'policy dialog is not open');
		return dialog;
	}
	return {
		target,
		text() {
			return document.body.textContent ?? '';
		},
		navigate(id: string) {
			selection.set(server(id));
		},
		open() {
			return policyDialog();
		},
		close() {
			const button = Array.from(policyDialog().querySelectorAll('button')).find(
				(button) => button.textContent?.trim() === 'Close'
			);
			assert.ok(button, 'Close button is not in the policy dialog');
			flushSync(() => button.click());
		},
		save() {
			const button = Array.from(policyDialog().querySelectorAll('button')).find(
				(button) => button.textContent?.trim() === 'Save policy'
			);
			assert.ok(button);
			return button;
		},
		optIn() {
			const checkbox = policyDialog().querySelector<HTMLInputElement>('input[type="checkbox"]');
			assert.ok(checkbox);
			return checkbox;
		},
		skipWhileRunning() {
			const checkbox = Array.from(
				policyDialog().querySelectorAll<HTMLInputElement>('input[type="checkbox"]')
			).find((input) => input.closest('label')?.textContent?.includes('Skip while running'));
			assert.ok(checkbox, 'the skip-while-running checkbox is not in the policy dialog');
			return checkbox;
		},
		async destroy() {
			await unmount(instance);
			target.remove();
		}
	};
}

async function settle() {
	await new Promise((resolve) => setTimeout(resolve, 0));
	await tick();
}

test('the policy editor renders in a dialog, not inside the mods pane', async () => {
	const ui = renderPolicy('a');
	try {
		await settle();
		// Inline, the 555 px form consumed the fixed-height pane and collapsed
		// the installed-mod list to 0 px. The editor must stay out of the pane
		// until the dialog is opened.
		assert.equal(ui.target.querySelector('#mod-policy-cron'), null);
		ui.open();
		const dialog = document.querySelector('[role="dialog"]');
		assert.ok(dialog);
		for (const field of [
			'mod-policy-cron',
			'mod-policy-tz',
			'mod-policy-excluded',
			'mod-policy-max',
			'mod-policy-window'
		]) {
			assert.ok(dialog.querySelector(`#${field}`), `${field} is not in the policy dialog`);
		}
		assert.match(dialog.textContent ?? '', /Opt in to automatic updates/);
		assert.match(dialog.textContent ?? '', /Schedule:\s*Not scheduled/);
	} finally {
		await ui.destroy();
	}
});

test('mounted policy cannot create while loading and config saves preserve paused and disabled schedules', async () => {
	for (const status of [TaskStatus.PAUSED, TaskStatus.DISABLED]) {
		const existing = policy('existing', 'a', status);
		const initial = deferred<{ tasks: ScheduledTask[] }>();
		let listCalls = 0;
		let updates = 0;
		let creates = 0;
		let toggles = 0;
		taskClient.listTasks = () =>
			++listCalls === 1 ? initial.promise : Promise.resolve({ tasks: [existing] });
		taskClient.createTask = async () => {
			creates++;
			return {};
		};
		taskClient.updateTask = async ({ id }) => {
			assert.equal(id, existing.id);
			updates++;
			return { task: existing };
		};
		taskClient.toggleTask = async () => {
			toggles++;
			return {};
		};
		const ui = renderPolicy('a');
		try {
			await settle();
			assert.equal(ui.save().disabled, true);
			ui.save().click();
			assert.equal(creates, 0);
			initial.resolve({ tasks: [existing] });
			await settle();
			assert.equal(ui.save().disabled, false);
			assert.equal(ui.optIn().checked, true);
			assert.match(ui.text(), status === TaskStatus.PAUSED ? /Paused/ : /Disabled/);

			ui.save().click();
			await settle();
			assert.equal(updates, 1);
			assert.equal(toggles, 0);
			assert.equal(creates, 0);
		} finally {
			await ui.destroy();
		}
	}
});

test('mounted policy ignores an old response after navigating away and back', async () => {
	const oldA = deferred<{ tasks: ScheduledTask[] }>();
	const newA = policy('latest', 'a', TaskStatus.ENABLED);
	let aLoads = 0;
	taskClient.listTasks = ({ serverId }) => {
		if (serverId === 'a' && ++aLoads === 1) return oldA.promise;
		return Promise.resolve({ tasks: serverId === 'a' ? [newA] : [] });
	};
	const ui = renderPolicy('a');
	try {
		await settle();
		ui.navigate('b');
		await settle();
		ui.navigate('a');
		await settle();
		assert.equal(ui.optIn().checked, true);
		assert.equal(ui.save().disabled, false);
		oldA.resolve({ tasks: [policy('stale', 'a', TaskStatus.DISABLED, false)] });
		await settle();
		assert.equal(ui.optIn().checked, true);
		assert.match(ui.text(), /Schedule:\s*Enabled/);
	} finally {
		await ui.destroy();
	}
});

test('a save finishes the captured schedule change without altering the new view', async () => {
	const old = policy('old', 'a', TaskStatus.DISABLED, false);
	const pendingSave = deferred<TaskResponse>();
	let saves = 0;
	const toggles: { id: string; status: TaskStatus }[] = [];
	taskClient.listTasks = async ({ serverId }) => ({ tasks: serverId === 'a' ? [old] : [] });
	taskClient.updateTask = ({ id }) => {
		assert.equal(id, old.id);
		saves++;
		return pendingSave.promise;
	};
	taskClient.toggleTask = async (request) => {
		toggles.push(request);
		return { task: policy(old.id, 'a', TaskStatus.ENABLED) };
	};
	const ui = renderPolicy('a');
	try {
		await settle();
		ui.optIn().click();
		ui.save().click();
		await settle();
		assert.equal(saves, 1);
		ui.navigate('b');
		await settle();
		pendingSave.resolve({ task: old });
		await settle();
		assert.deepEqual(toggles, [{ id: old.id, status: TaskStatus.ENABLED }]);
		assert.equal(ui.save().disabled, false);
		assert.match(ui.text(), /Schedule:\s*Not scheduled/);
	} finally {
		await ui.destroy();
	}
});

test('an untouched omitted skip setting stays omitted and an operator choice is persisted', async () => {
	const persisted = policy('existing', 'a', TaskStatus.ENABLED);
	// The scheduler treats an absent skip_when_running as false: do not skip a
	// server that is running. Opening and saving the dialog must preserve that.
	const savedConfigs: Record<string, unknown>[] = [];
	taskClient.listTasks = async () => ({ tasks: [persisted] });
	taskClient.updateTask = async ({ config }) => {
		savedConfigs.push(JSON.parse(config));
		persisted.config = config;
		return { task: persisted };
	};
	const ui = renderPolicy('a');
	try {
		await settle();
		assert.equal(
			ui.skipWhileRunning().checked,
			false,
			'an absent setting renders as the scheduler zero value'
		);

		ui.save().click();
		await settle();
		assert.equal(savedConfigs.length, 1);
		assert.equal(
			Object.hasOwn(savedConfigs[0], 'skip_when_running'),
			false,
			'saving an untouched absent setting must not make it explicit'
		);
		assert.equal(ui.skipWhileRunning().checked, false, 'the reload keeps the absent meaning');

		ui.skipWhileRunning().click();
		ui.save().click();
		await settle();
		assert.equal(savedConfigs.length, 2);
		assert.equal(savedConfigs[1].skip_when_running, true, 'an explicit opt-in is persisted');
		assert.equal(ui.skipWhileRunning().checked, true);

		ui.skipWhileRunning().click();
		ui.save().click();
		await settle();
		assert.equal(savedConfigs.length, 3);
		assert.equal(savedConfigs[2].skip_when_running, false, 'an explicit opt-out is persisted');
		assert.equal(ui.skipWhileRunning().checked, false);
	} finally {
		await ui.destroy();
	}
});

test('mounted first opt-out saves disabled and explicit opt-in enables the schedule', async () => {
	let existing: ScheduledTask | undefined;
	let updates = 0;
	const toggled: TaskStatus[] = [];
	taskClient.listTasks = async () => ({ tasks: existing ? [existing] : [] });
	taskClient.createTask = async ({ serverId, config }) => {
		assert.equal(JSON.parse(config).enabled, false);
		existing = policy('new', serverId, TaskStatus.DISABLED, false);
		return { task: existing };
	};
	taskClient.updateTask = async ({ id, config }) => {
		assert.equal(id, existing?.id);
		assert.equal(JSON.parse(config).enabled, true);
		updates++;
		existing!.config = config;
		return { task: existing };
	};
	taskClient.toggleTask = async ({ status }) => {
		toggled.push(status);
		existing!.status = status;
		return { task: existing };
	};
	const ui = renderPolicy('a');
	try {
		await settle();
		ui.save().click();
		await settle();
		assert.equal(ui.optIn().checked, false);
		assert.match(ui.text(), /Schedule:\s*Disabled/);
		assert.deepEqual(toggled, []);

		ui.optIn().click();
		ui.save().click();
		await settle();
		assert.equal(updates, 1);
		assert.deepEqual(toggled, [TaskStatus.ENABLED]);
		assert.match(ui.text(), /Schedule:\s*Enabled/);
	} finally {
		await ui.destroy();
	}
});

test('closing the policy dialog without saving discards unsaved draft edits and validation errors across all close paths', async () => {
	for (const closePath of ['footer', 'x', 'escape', 'backdrop'] as const) {
		const persisted = create(ScheduledTaskSchema, {
			id: `existing-draft-${closePath}`,
			serverId: 'a',
			status: TaskStatus.ENABLED,
			taskType: TaskType.MOD_UPDATE,
			cronExpr: '0 4 * * *',
			timezone: 'UTC',
			config: JSON.stringify({
				enabled: true,
				excluded_projects: ['keep-me'],
				max_updates_per_run: 5,
				window: 'next_restart'
			})
		});
		const savedConfigs: Record<string, unknown>[] = [];
		taskClient.listTasks = async () => ({ tasks: [persisted] });
		taskClient.updateTask = async ({ config }) => {
			savedConfigs.push(JSON.parse(config));
			return { task: persisted };
		};
		const ui = renderPolicy('a');
		try {
			await settle();
			const dialog = ui.open();
			const cron = dialog.querySelector<HTMLInputElement>('#mod-policy-cron')!;
			const tz = dialog.querySelector<HTMLInputElement>('#mod-policy-tz')!;
			const excluded = dialog.querySelector<HTMLInputElement>('#mod-policy-excluded')!;
			const max = dialog.querySelector<HTMLInputElement>('#mod-policy-max')!;
			const win = dialog.querySelector<HTMLSelectElement>('#mod-policy-window')!;

			cron.value = '15 9 * * *';
			cron.dispatchEvent(new Event('input', { bubbles: true }));
			tz.value = 'America/New_York';
			tz.dispatchEvent(new Event('input', { bubbles: true }));
			excluded.value = 'drop-me';
			excluded.dispatchEvent(new Event('input', { bubbles: true }));
			win.value = 'idle';
			win.dispatchEvent(new Event('change', { bubbles: true }));
			max.value = '99';
			max.dispatchEvent(new Event('input', { bubbles: true }));
			ui.optIn().click();
			ui.skipWhileRunning().click();
			await settle();

			// Trigger validation error on the unsaved draft.
			ui.save().click();
			await settle();
			assert.ok(
				dialog.querySelector('#mod-policy-error[role="alert"]'),
				`${closePath}: validation message renders for invalid max`
			);
			assert.equal(max.getAttribute('aria-invalid'), 'true');
			assert.equal(max.getAttribute('aria-describedby'), 'mod-policy-error');
			assert.equal(savedConfigs.length, 0);

			// Dismiss via each supported close path without saving.
			if (closePath === 'footer') {
				ui.close();
			} else if (closePath === 'x') {
				const x = dialog.querySelector<HTMLButtonElement>('button[aria-label="Close modal"]');
				assert.ok(x, 'header close button is present');
				flushSync(() => x.click());
			} else if (closePath === 'escape') {
				flushSync(() => {
					window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
				});
			} else {
				const overlay = dialog.parentElement;
				assert.ok(overlay, 'backdrop overlay wraps the dialog');
				flushSync(() => {
					overlay.dispatchEvent(new MouseEvent('click', { bubbles: true }));
				});
			}
			await settle();

			const reopened = ui.open();
			assert.equal(reopened.querySelector('[role="alert"]'), null, `${closePath}: alert cleared`);
			assert.equal(
				reopened.querySelector<HTMLInputElement>('#mod-policy-cron')!.value,
				'0 4 * * *',
				`${closePath}: cron reverted`
			);
			assert.equal(reopened.querySelector<HTMLInputElement>('#mod-policy-tz')!.value, 'UTC');
			assert.equal(
				reopened.querySelector<HTMLInputElement>('#mod-policy-excluded')!.value,
				'keep-me'
			);
			assert.equal(reopened.querySelector<HTMLInputElement>('#mod-policy-max')!.value, '5');
			assert.equal(
				reopened.querySelector<HTMLSelectElement>('#mod-policy-window')!.value,
				'next_restart'
			);
			assert.equal(reopened.querySelector('#mod-policy-idle'), null);
			assert.equal(ui.optIn().checked, true);
			assert.equal(ui.skipWhileRunning().checked, false);

			// Saving the reverted form must still omit skip_when_running.
			ui.save().click();
			await settle();
			assert.equal(savedConfigs.length, 1);
			assert.equal(Object.hasOwn(savedConfigs[0], 'skip_when_running'), false);
		} finally {
			await ui.destroy();
		}
	}
});

test('savePolicy keeps committed state if follow-up reload or toggle fails', async () => {
	const initial = create(ScheduledTaskSchema, {
		id: 'partial-save',
		serverId: 'a',
		status: TaskStatus.DISABLED,
		taskType: TaskType.MOD_UPDATE,
		cronExpr: '0 3 * * *',
		timezone: 'UTC',
		config: JSON.stringify({ enabled: false, excluded_projects: ['old'], max_updates_per_run: 5 })
	});
	const committed = create(ScheduledTaskSchema, {
		id: 'partial-save',
		serverId: 'a',
		status: TaskStatus.DISABLED,
		taskType: TaskType.MOD_UPDATE,
		cronExpr: '0 6 * * *',
		timezone: 'UTC',
		config: JSON.stringify({ enabled: true, excluded_projects: ['new'], max_updates_per_run: 8 })
	});
	let listCalls = 0;
	taskClient.listTasks = async () => {
		if (++listCalls === 1) return { tasks: [initial] };
		throw new Error('reload failed');
	};
	taskClient.updateTask = async () => ({ task: committed });
	taskClient.toggleTask = async () => {
		throw new Error('toggle failed');
	};
	const ui = renderPolicy('a');
	try {
		await settle();
		const dialog = ui.open();
		const cron = dialog.querySelector<HTMLInputElement>('#mod-policy-cron')!;
		const excluded = dialog.querySelector<HTMLInputElement>('#mod-policy-excluded')!;
		const max = dialog.querySelector<HTMLInputElement>('#mod-policy-max')!;
		cron.value = '0 6 * * *';
		cron.dispatchEvent(new Event('input', { bubbles: true }));
		excluded.value = 'new';
		excluded.dispatchEvent(new Event('input', { bubbles: true }));
		max.value = '8';
		max.dispatchEvent(new Event('input', { bubbles: true }));
		ui.optIn().click();
		await settle();

		ui.save().click();
		await settle();
		ui.close();
		await settle();
		const reopened = ui.open();
		assert.equal(reopened.querySelector<HTMLInputElement>('#mod-policy-cron')!.value, '0 6 * * *');
		assert.equal(reopened.querySelector<HTMLInputElement>('#mod-policy-excluded')!.value, 'new');
		assert.equal(reopened.querySelector<HTMLInputElement>('#mod-policy-max')!.value, '8');

		// Reload failure after create/update+toggle still keeps committed state.
		taskClient.toggleTask = async () => ({
			task: create(ScheduledTaskSchema, { ...committed, status: TaskStatus.ENABLED })
		});
		ui.save().click();
		await settle();
		ui.close();
		await settle();
		const reopenedAfterReloadFail = ui.open();
		assert.equal(
			reopenedAfterReloadFail.querySelector<HTMLInputElement>('#mod-policy-cron')!.value,
			'0 6 * * *'
		);
		assert.equal(
			reopenedAfterReloadFail.querySelector<HTMLInputElement>('#mod-policy-excluded')!.value,
			'new'
		);
		assert.equal(ui.optIn().checked, true);
	} finally {
		await ui.destroy();
	}
});

test('malformed policy JSON on an enabled task shows unreadable copy and keeps opt-in off', async () => {
	const malformed = create(ScheduledTaskSchema, {
		id: 'malformed-enabled',
		serverId: 'a',
		status: TaskStatus.ENABLED,
		taskType: TaskType.MOD_UPDATE,
		config: '{not-json'
	});
	taskClient.listTasks = async () => ({ tasks: [malformed] });
	const ui = renderPolicy('a');
	try {
		await settle();
		assert.equal(ui.optIn().checked, false);
		assert.match(ui.text(), /Schedule:\s*Enabled \(policy unreadable; opt-in off\)/);
	} finally {
		await ui.destroy();
	}
});

test('readOnly mode hides the policy button, omits the dialog, and skips loading policies', async () => {
	let listCalls = 0;
	taskClient.listTasks = async () => {
		listCalls++;
		return { tasks: [] };
	};
	const ui = renderPolicy('a', { readOnly: true });
	try {
		await settle();
		assert.equal(
			ui.target.querySelector('button[aria-label="Automatic update policy"]'),
			null,
			'readOnly mode must hide the automatic update policy trigger'
		);
		assert.equal(document.querySelector('[role="dialog"]'), null, 'readOnly mode must omit modal');
		assert.equal(listCalls, 0, 'readOnly mode must not fetch scheduled tasks');
	} finally {
		await ui.destroy();
	}
});
