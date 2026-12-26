// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the configuration screen after scheduling moved into
// the floating bar dialog and Overview. A confirmed-stopped server keeps the
// immediate apply. An active server is schedule-only: the section refuses the
// direct save and either delegates its schedule action to the shared bar
// (OSS-511) or points at that bar until the integration lands.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

const successToasts: string[] = [];

mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/'), params: {}, data: {} }
}));
mock.module('svelte-sonner', () => ({
	toast: {
		error: () => {},
		success: (message: unknown) => successToasts.push(String(message)),
		info: () => {}
	}
}));

const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');
const { rpcClient } = await import('$lib/api/rpc-client');
const { dirtySectionEntries } = await import('$lib/stores/dirty-sections.svelte');
const { notifyScheduledBatchChanged } = await import('$lib/stores/scheduled-batch-events');

type RegisteredEntry = import('$lib/stores/dirty-sections.svelte').DirtySectionEntry & {
	saveReady?: () => boolean;
};
const { ServerSchema, ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { ConfigApplyWindow, ConfigCategorySchema, ConfigPropertySchema } =
	await import('$lib/proto/carbonpanel/v1/config_pb');
const { default: ServerConfiguration } = await import('./server-configuration.svelte');

const originalConfigClient = rpcClient.config;
afterEach(() => {
	(rpcClient as unknown as { config: typeof originalConfigClient }).config = originalConfigClient;
	successToasts.length = 0;
});

type Deferred<T> = {
	promise: Promise<T>;
	resolve: (value: T) => void;
	reject: (error: unknown) => void;
};
function deferred<T>(): Deferred<T> {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((yes, no) => {
		resolve = yes;
		reject = no;
	});
	return { promise, resolve, reject };
}

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

const server = create(ServerSchema, {
	id: 'srv-1',
	name: 'survival',
	status: ServerStatus.STOPPED
});

const otherServer = create(ServerSchema, {
	id: 'srv-2',
	name: 'creative',
	status: ServerStatus.STOPPED
});

function config(value: string) {
	return [
		create(ConfigCategorySchema, {
			name: 'Gameplay',
			properties: [
				create(ConfigPropertySchema, {
					key: 'motd',
					label: 'MOTD',
					value,
					type: 'text',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'MOTD',
					options: []
				})
			]
		})
	];
}

// A representative settings group: editable text/checkbox/number, a managed
// (system) field, a password field and an override-able default field.
function richConfig(values: { motd?: string; pvp?: string; maxPlayers?: string } = {}) {
	return [
		create(ConfigCategorySchema, {
			name: 'Gameplay',
			properties: [
				create(ConfigPropertySchema, {
					key: 'motd',
					label: 'MOTD',
					value: values.motd ?? 'hello',
					type: 'text',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'MOTD',
					options: [],
					defaultValue: 'A Minecraft Server'
				}),
				create(ConfigPropertySchema, {
					key: 'pvp',
					label: 'PvP',
					value: values.pvp ?? 'true',
					type: 'checkbox',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'PVP',
					options: []
				}),
				create(ConfigPropertySchema, {
					key: 'maxPlayers',
					label: 'Max players',
					value: values.maxPlayers ?? '20',
					type: 'number',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'MAX_PLAYERS',
					options: []
				}),
				create(ConfigPropertySchema, {
					key: 'seed',
					label: 'World seed',
					value: 'fixed',
					type: 'text',
					required: false,
					system: true,
					ephemeral: false,
					envVar: 'SEED',
					options: []
				}),
				create(ConfigPropertySchema, {
					key: 'rconPassword',
					label: 'RCON password',
					value: 'hunter2',
					type: 'password',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'RCON_PASSWORD',
					options: [],
					defaultValue: 'generate-one'
				}),
				create(ConfigPropertySchema, {
					key: 'resourcePack',
					label: 'Resource pack',
					value: 'pack.zip',
					type: 'text',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'RESOURCE_PACK',
					options: [],
					defaultValue: 'vanilla'
				}),
				create(ConfigPropertySchema, {
					key: 'levelName',
					label: 'Level name',
					value: '',
					type: 'text',
					required: false,
					system: false,
					ephemeral: false,
					envVar: 'LEVEL_NAME',
					options: [],
					defaultValue: 'world'
				})
			]
		})
	];
}

function control(target: HTMLElement, key: string): HTMLInputElement {
	const input = target.querySelector(`input[id$="-${key}"]`) as HTMLInputElement | null;
	assert.ok(input, `the ${key} control renders`);
	return input;
}

function type(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function closedBatch() {
	return {
		open: false,
		window: ConfigApplyWindow.UNSPECIFIED,
		applyAtUnix: 0n,
		idleMinutes: 0,
		revision: 0n,
		items: []
	};
}

function editMotd(target: HTMLElement, value: string) {
	const motd = target.querySelector('input[id$="-motd"]') as HTMLInputElement | null;
	assert.ok(motd, 'the configuration field renders');
	motd.value = value;
	motd.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function button(target: ParentNode, label: string): HTMLButtonElement | undefined {
	return Array.from(target.querySelectorAll('button')).find(
		(candidate) => candidate.textContent?.trim() === label
	) as HTMLButtonElement | undefined;
}

test('the Configuration form has no separate scheduling entry point', async () => {
	const requests: Array<Record<string, unknown>> = [];
	const configClient = {
		getServerConfig: async () => ({ categories: config('old') }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async (request: Record<string, unknown>) => {
			requests.push(request);
			return { categories: config('new') };
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerConfiguration as never,
		target,
		props: { server }
	});

	try {
		await flush();
		editMotd(target, 'scheduled');
		await flush(10);

		assert.equal(
			button(target, 'Schedule changes'),
			undefined,
			'scheduling lives only in the Unsaved changes dialog'
		);
		assert.equal(
			document.querySelector('[role="dialog"]'),
			null,
			'the form no longer opens its own schedule dialog'
		);
		assert.ok(button(target, 'Apply now'), 'immediate apply remains on the form');
		assert.equal(requests.length, 0, 'no request is sent just by editing');
	} finally {
		ui.$destroy();
		target.remove();
	}
});

test('a published batch refreshes the live configuration without a remount', async () => {
	let live = 'before restart';
	let reads = 0;
	const configClient = {
		getServerConfig: async () => {
			reads += 1;
			return { categories: config(live) };
		},
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async () => ({ categories: config(live) })
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerConfiguration as never,
		target,
		props: { server }
	});

	try {
		await flush();
		assert.equal(control(target, 'motd').value, 'before restart');
		const initialReads = reads;

		live = 'applied by restart';
		notifyScheduledBatchChanged('srv-1');
		await flush(120);
		assert.equal(
			control(target, 'motd').value,
			'applied by restart',
			'the form re-reads the applied live value'
		);
		assert.equal(reads, initialReads + 1);

		const afterOtherServer = reads;
		notifyScheduledBatchChanged('srv-2');
		await flush(80);
		assert.equal(reads, afterOtherServer, 'another server does not reload this form');
	} finally {
		ui.$destroy();
		target.remove();
	}
});

function configurationEntry(): RegisteredEntry {
	let entries: RegisteredEntry[] = [];
	dirtySectionEntries.subscribe((value) => {
		entries = value as unknown as RegisteredEntry[];
	})();
	const entry = entries.find((candidate) => candidate.id === 'configuration');
	assert.ok(entry, 'the Configuration section registers with the shared bar');
	return entry;
}

for (const status of [ServerStatus.RUNNING, ServerStatus.PAUSED, ServerStatus.DEEPSLEEP]) {
	test(`an active (${ServerStatus[status]}) server exposes scheduling but no immediate apply`, async () => {
		const requests: Array<Record<string, unknown>> = [];
		const configClient = {
			getServerConfig: async () => ({ categories: config('live') }),
			getUpdateBatch: async () => closedBatch(),
			updateServerConfig: async (request: Record<string, unknown>) => {
				requests.push(request);
				return { categories: config('live') };
			}
		};
		(rpcClient as unknown as { config: typeof configClient }).config = configClient;

		const activeServer = create(ServerSchema, {
			id: `srv-active-${status}`,
			name: 'active',
			status
		});
		const target = document.createElement('div');
		document.body.appendChild(target);
		const ui = createClassComponent({
			component: ServerConfiguration as never,
			target,
			props: { server: activeServer }
		});

		try {
			await flush();
			editMotd(target, 'scheduled-only');
			await flush(10);

			assert.equal(button(target, 'Apply now'), undefined, 'no immediate apply path is offered');
			assert.ok(
				button(target, 'Schedule changes'),
				'the form stages through the one bar-owned dialog'
			);
			assert.match(
				target.textContent ?? '',
				/changes can only be scheduled/,
				'the section explains the schedule-only state'
			);

			const entry = configurationEntry();
			assert.equal(entry.isDirty(), true);
			assert.equal(entry.saveReady?.(), false, 'the bar must not offer an immediate save');
			assert.deepEqual(entry.saveEligibility?.(), {
				canSave: false,
				partial: true,
				reason:
					'The server is not confirmed stopped. Schedule these configuration changes instead of applying them now.'
			});
			assert.equal(entry.scheduleReady?.(), true, 'the bar can still stage this section');

			await assert.rejects(entry.save(), /not confirmed stopped/);
			assert.equal(requests.length, 0, 'the direct save refusal never reaches the RPC');

			await entry.schedule!({ choice: 'next_restart', applyAtUnix: 0, idleMinutes: 0 }, 0, '', {
				silent: true
			});
			assert.equal(requests.length, 1);
			assert.equal(requests[0].stage, true);
			assert.equal(requests[0].window, ConfigApplyWindow.NEXT_RESTART);
			assert.equal(requests[0].serverId, activeServer.id);
		} finally {
			ui.$destroy();
			target.remove();
		}
	});
}

test('Apply now is an immediate save and never stages a window', async () => {
	const requests: Array<Record<string, unknown>> = [];
	const configClient = {
		getServerConfig: async () => ({ categories: config('old') }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async (request: Record<string, unknown>) => {
			requests.push(request);
			return { categories: config('new') };
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerConfiguration as never,
		target,
		props: { server }
	});

	try {
		await flush();
		editMotd(target, 'now');
		await flush(10);
		const applyNow = button(target, 'Apply now');
		assert.ok(applyNow, 'the section exposes immediate apply');
		const entry = configurationEntry();
		assert.deepEqual(entry.saveEligibility?.(), {
			canSave: true,
			partial: false,
			reason: ''
		});
		applyNow.click();
		await flush();

		assert.equal(requests.length, 1);
		assert.equal(requests[0].stage, false);
		assert.equal(requests[0].window, ConfigApplyWindow.UNSPECIFIED);
		assert.equal(requests[0].applyAtUnix, 0n);
		assert.equal(requests[0].idleMinutes, 0);
		assert.equal(target.textContent?.includes('scheduled batch'), false);
	} finally {
		ui.$destroy();
		target.remove();
	}
});

test('a save that resolves after a server switch does not apply the previous server response', async () => {
	const update = deferred<{ categories: ReturnType<typeof config> }>();
	const updateRequests: Array<{ serverId: string; updates: Record<string, string> }> = [];
	const configClient = {
		getServerConfig: async (request: { serverId: string }) => ({
			categories: config(request.serverId === server.id ? 'a-value' : 'b-value')
		}),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: (request: { serverId: string; updates: Record<string, string> }) => {
			updateRequests.push({ serverId: request.serverId, updates: request.updates });
			return update.promise;
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerConfiguration as never,
		target,
		props: { server }
	});

	try {
		await flush();
		editMotd(target, 'a-edited');
		await flush(10);

		const applyNow = button(target, 'Apply now');
		assert.ok(applyNow, 'server A can save its configuration');
		applyNow.click();
		await flush(10);
		assert.equal(updateRequests.length, 1, 'server A sent its own save');
		assert.equal(updateRequests[0].serverId, server.id);

		// The operator moves to server B while A's save is still in flight.
		ui.$set({ server: otherServer });
		await flush();
		const motdB = target.querySelector('input[id$="-motd"]') as HTMLInputElement | null;
		assert.ok(motdB, 'server B renders its own configuration');
		assert.equal(motdB.value, 'b-value');

		update.resolve({ categories: config('a-saved') });
		await flush();

		const reset = button(target, 'Reset');
		assert.ok(reset, 'the configuration toolbar exposes Reset');
		assert.equal(
			(target.querySelector('input[id$="-motd"]') as HTMLInputElement).value,
			'b-value',
			"server A's response must not replace the configuration shown for server B"
		);
		assert.equal(
			reset.disabled,
			true,
			"server A's stale baseline must not mark server B's configuration dirty"
		);
		assert.deepEqual(
			successToasts,
			[],
			"server A's stale completion must not report a save for server B"
		);
	} finally {
		ui.$destroy();
		target.remove();
	}
});

test('migrated Carbon controls keep row labels, names and native field semantics', async () => {
	const configClient = {
		getServerConfig: async () => ({ categories: richConfig() }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async () => ({ categories: richConfig() })
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerConfiguration, { target, props: { server } });

	try {
		await flush();

		const motd = control(target, 'motd');
		assert.equal(motd.type, 'text');
		assert.equal(motd.value, 'hello');
		assert.equal(motd.disabled, false);
		const motdLabel = target.querySelector(`label[for="${motd.id}"]`);
		assert.ok(motdLabel, 'the row label targets the Carbon text input');
		assert.equal(motdLabel.textContent?.trim(), 'MOTD');

		const pvp = control(target, 'pvp');
		assert.equal(pvp.type, 'checkbox', 'the switch is a Carbon-native checkbox');
		assert.equal(pvp.checked, true);
		assert.equal(
			target.querySelector(`[id="${pvp.getAttribute('aria-labelledby')}"]`)?.textContent?.trim(),
			'PvP',
			'the checkbox keeps the row label as its accessible name'
		);

		const maxPlayers = control(target, 'maxPlayers');
		assert.equal(maxPlayers.type, 'number');
		assert.equal(maxPlayers.value, '20');

		const password = control(target, 'rconPassword');
		assert.equal(password.type, 'password');
		assert.equal(password.value, 'hunter2');
		assert.equal(password.placeholder, '', 'password values never leak into a placeholder');

		const seed = control(target, 'seed');
		assert.equal(seed.disabled, true, 'managed fields stay read-only');
		assert.equal(
			target.querySelector('button[aria-label="Override World seed"]'),
			null,
			'managed fields cannot be overridden'
		);

		const levelName = control(target, 'levelName');
		assert.equal(levelName.disabled, true, 'an unset optional field starts on its default');
		assert.equal(levelName.value, 'world');
		assert.equal(button(target, 'Apply now')?.disabled, true, 'an untouched form cannot be saved');
	} finally {
		unmount(instance);
		target.remove();
	}
});

test('setting details keep defaults and toggle without a per-field copy link', async () => {
	const configClient = {
		getServerConfig: async () => ({ categories: richConfig() }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async () => ({ categories: richConfig() })
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerConfiguration, { target, props: { server } });

	try {
		await flush();

		const details = target.querySelector(
			'button[aria-label="Details for MOTD"]'
		) as HTMLButtonElement | null;
		assert.ok(details, 'the Details toggle renders');
		assert.equal(details.getAttribute('aria-expanded'), 'false');
		const help = document.getElementById(details.getAttribute('aria-controls') ?? '');
		assert.ok(help, 'the toggle controls the row help');

		details.click();
		await flush(10);
		assert.equal(details.getAttribute('aria-expanded'), 'true');
		assert.equal(help.hidden, false);
		assert.match(help.textContent ?? '', /Default:\s*A Minecraft Server/);
		assert.equal(button(target, 'Copy link'), undefined, 'no per-field copy-link action remains');

		details.click();
		await flush(10);
		assert.equal(details.getAttribute('aria-expanded'), 'false');
		assert.equal(help.hidden, true);
	} finally {
		unmount(instance);
		target.remove();
	}
});

test('edited values, checkbox toggles and numeric text reach the save payload', async () => {
	const requests: Array<{ serverId: string; updates: Record<string, string> }> = [];
	const configClient = {
		getServerConfig: async () => ({ categories: richConfig() }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async (request: { serverId: string; updates: Record<string, string> }) => {
			requests.push(request);
			return { categories: richConfig({ motd: 'edited', pvp: 'false', maxPlayers: '30' }) };
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerConfiguration, { target, props: { server } });

	try {
		await flush();

		type(control(target, 'motd'), 'edited');
		const pvp = control(target, 'pvp');
		pvp.checked = false;
		pvp.dispatchEvent(new Event('change', { bubbles: true }));
		type(control(target, 'maxPlayers'), '30');
		await flush(10);

		const applyNow = button(target, 'Apply now');
		assert.ok(applyNow, 'the save action is available');
		assert.equal(applyNow.disabled, false, 'an edited form can be saved');
		applyNow.click();
		await flush();

		assert.equal(requests.length, 1);
		assert.equal(requests[0].serverId, server.id);
		assert.deepEqual(requests[0].updates, {
			motd: 'edited',
			pvp: 'false',
			maxPlayers: '30'
		});
		assert.equal(
			typeof requests[0].updates.maxPlayers,
			'string',
			'numeric fields stay raw text through the payload'
		);
		assert.equal(control(target, 'motd').value, 'edited');
		assert.equal(
			button(target, 'Reset')?.disabled,
			true,
			'the saved values become the new clean baseline'
		);
	} finally {
		unmount(instance);
		target.remove();
	}
});

test('override and default toggles keep enable/disable save semantics', async () => {
	const requests: Array<{ serverId: string; updates: Record<string, string> }> = [];
	const configClient = {
		getServerConfig: async () => ({ categories: richConfig() }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async (request: { serverId: string; updates: Record<string, string> }) => {
			requests.push(request);
			return { categories: richConfig() };
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerConfiguration, { target, props: { server } });

	try {
		await flush();

		// Enabling a field that showed its default adopts that default as the value.
		const levelName = control(target, 'levelName');
		assert.equal(levelName.disabled, true);
		const overrideLevelName = target.querySelector(
			'button[aria-label="Override Level name"]'
		) as HTMLButtonElement | null;
		assert.ok(overrideLevelName);
		overrideLevelName.click();
		await flush(10);
		assert.equal(levelName.disabled, false, 'Override enables the field');
		assert.equal(levelName.value, 'world', 'Override adopts the shown default');
		type(levelName, 'custom');

		// Disabling a field clears it in the payload rather than saving its value.
		const overrideResourcePack = target.querySelector(
			'button[aria-label="Override Resource pack"]'
		) as HTMLButtonElement | null;
		assert.ok(overrideResourcePack);
		overrideResourcePack.click();
		await flush(10);
		assert.equal(control(target, 'resourcePack').disabled, true);
		assert.equal(overrideResourcePack.getAttribute('aria-pressed'), 'false');

		button(target, 'Apply now')!.click();
		await flush();

		assert.equal(requests.length, 1);
		assert.deepEqual(requests[0].updates, { resourcePack: '', levelName: 'custom' });
	} finally {
		unmount(instance);
		target.remove();
	}
});

test('a failed save keeps the edit and the dirty baseline', async () => {
	const requests: Array<{ serverId: string; updates: Record<string, string> }> = [];
	const configClient = {
		getServerConfig: async () => ({ categories: richConfig() }),
		getUpdateBatch: async () => closedBatch(),
		updateServerConfig: async (request: { serverId: string; updates: Record<string, string> }) => {
			requests.push(request);
			throw new Error('backend unavailable');
		}
	};
	(rpcClient as unknown as { config: typeof configClient }).config = configClient;

	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerConfiguration, { target, props: { server } });

	const originalConsoleError = console.error;
	// The component deliberately logs the failure it reports through a toast.
	console.error = () => {};

	try {
		await flush();
		type(control(target, 'motd'), 'edited');
		await flush(10);

		button(target, 'Apply now')!.click();
		await flush();

		assert.equal(requests.length, 1);
		assert.deepEqual(requests[0].updates, { motd: 'edited' });
		assert.equal(control(target, 'motd').value, 'edited', 'the failed edit is not discarded');
		const row = control(target, 'motd').closest('[data-field]');
		assert.ok(row?.classList.contains('modified'), 'the row stays marked as modified');
		assert.equal(
			button(target, 'Reset')?.disabled,
			false,
			'the loaded baseline still differs from the edited form'
		);
		assert.equal(
			button(target, 'Apply now')?.disabled,
			false,
			'a failed save leaves the form saveable'
		);
	} finally {
		console.error = originalConsoleError;
		unmount(instance);
		target.remove();
	}
});
