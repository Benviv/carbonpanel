// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for server settings: the migrated Carbon controls keep
// their labels, names, validation and disabled states, and edits reach the
// save payload. Also covers the dirty baseline: a save that finishes for one
// server after the panel moved to another must not re-baseline the new
// server's form (which would make it look dirty and gate its lifecycle).
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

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
const toastMessages = {
	error: [] as string[],
	success: [] as string[],
	info: [] as string[]
};
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => toastMessages.error.push(String(message)),
		success: (message: unknown) => toastMessages.success.push(String(message)),
		info: (message: unknown) => toastMessages.info.push(String(message))
	}
}));

const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');
const { rpcClient } = await import('$lib/api/rpc-client');
const { AdditionalPortSchema, DockerOverridesSchema, ServerSchema, ServerStatus, ModLoader } =
	await import('$lib/proto/carbonpanel/v1/common_pb');
const { NodeSchema, NodeStatus } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { default: ServerSettings } = await import('./server-settings.svelte');

const originalServerClient = rpcClient.server;
const originalNodeClient = rpcClient.node;
const originalMinecraftClient = rpcClient.minecraft;
afterEach(() => {
	(rpcClient as unknown as { server: typeof originalServerClient }).server = originalServerClient;
	(rpcClient as unknown as { node: typeof originalNodeClient }).node = originalNodeClient;
	(rpcClient as unknown as { minecraft: typeof originalMinecraftClient }).minecraft =
		originalMinecraftClient;
	toastMessages.error.length = 0;
	toastMessages.success.length = 0;
	toastMessages.info.length = 0;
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

const flush = async (ms = 60) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

const server = create(ServerSchema, {
	id: 'srv-1',
	name: 'alpha',
	status: ServerStatus.STOPPED
});

const otherServer = create(ServerSchema, {
	id: 'srv-2',
	name: 'bravo',
	status: ServerStatus.STOPPED
});

function saveButton(target: HTMLElement): HTMLButtonElement {
	const button = Array.from(target.querySelectorAll('button')).find(
		(candidate) => candidate.textContent?.trim() === 'Save Changes'
	);
	assert.ok(button, 'the settings form exposes its Save action');
	return button;
}

const editableServer = create(ServerSchema, {
	id: 'srv-edit',
	name: 'editable',
	description: 'original description',
	port: 25565,
	maxPlayers: 20,
	memory: 4096,
	modLoader: ModLoader.FABRIC,
	mcVersion: '1.21.1',
	loaderVersion: '',
	dockerImage: 'image:one',
	detached: false,
	autoStart: true,
	tpsCommand: '',
	autoHibernate: false,
	idleTimeoutMinutes: 0,
	autoDeepSleep: false,
	deepSleepTimeoutMinutes: 0,
	status: ServerStatus.STOPPED
});

function serverWithAdditionalPort(status = ServerStatus.STOPPED) {
	return create(ServerSchema, {
		id: 'srv-ports',
		name: 'ports',
		description: 'keeps its description',
		port: 25566,
		maxPlayers: 20,
		memory: 4096,
		modLoader: ModLoader.FABRIC,
		mcVersion: '1.21.1',
		loaderVersion: '',
		dockerImage: 'image:one',
		status,
		additionalPorts: [
			create(AdditionalPortSchema, {
				name: 'BlueMap',
				containerPort: 8100,
				hostPort: 28100,
				protocol: 'tcp',
				exposePublic: true
			})
		]
	});
}

function openAdditionalPorts(target: HTMLElement) {
	const accordion = Array.from(target.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.includes('Additional Ports')
	);
	assert.ok(accordion, 'the Additional Ports accordion renders');
	accordion.click();
}

function removeFirstAdditionalPort(target: HTMLElement) {
	const remove = target.querySelector<HTMLButtonElement>(
		'button[aria-label="Remove additional port 1"]'
	);
	assert.ok(remove, 'the first additional port exposes its remove action');
	remove.click();
}

const localNode = create(NodeSchema, {
	id: 'node-1',
	name: 'local-node',
	host: 'unix:///var/run/docker.sock',
	status: NodeStatus.ONLINE,
	enabled: true,
	isLocal: true,
	availableMemoryMb: BigInt(4096),
	maxMemoryMb: BigInt(8192),
	allocatedMemoryMb: BigInt(2048)
});

const targetNode = create(NodeSchema, {
	id: 'node-2',
	name: 'worker-node',
	host: 'tcp://10.0.0.2:2376',
	status: NodeStatus.ONLINE,
	enabled: true,
	availableMemoryMb: BigInt(6144),
	maxMemoryMb: BigInt(8192),
	allocatedMemoryMb: BigInt(2048)
});

function installOptions(loaderVersions: string[] = ['0.16.5', '0.16.4', 'latest']) {
	(rpcClient as unknown as { node: Record<string, unknown> }).node = {
		listNodes: async () => ({ nodes: [localNode, targetNode] })
	};
	(rpcClient as unknown as { minecraft: Record<string, unknown> }).minecraft = {
		getMinecraftVersions: async () => ({
			versions: [
				{ id: '1.21.1', type: 'release' },
				{ id: '1.20.6', type: 'release' }
			]
		}),
		getModLoaders: async () => ({
			modloaders: [
				{ name: 'fabric', displayName: 'Fabric' },
				{ name: 'forge', displayName: 'Forge' }
			]
		}),
		getDockerImages: async () => ({
			images: [
				{ tag: 'image:one', displayName: 'Image One' },
				{ tag: 'image:two', displayName: 'Image Two' }
			]
		}),
		getLoaderVersions: async () => ({ versions: loaderVersions })
	};
}

function mountUi(source = editableServer) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerSettings as never, { target, props: { server: source } });
	return {
		target,
		destroy() {
			unmount(instance);
			target.remove();
		}
	};
}

function control<T extends HTMLElement = HTMLInputElement>(target: HTMLElement, id: string): T {
	const element = target.querySelector<T>(`#${id}`);
	assert.ok(element, `the settings form renders #${id}`);
	return element;
}

function labelFor(target: HTMLElement, id: string): string {
	const label = target.querySelector(`label[for="${id}"]`);
	assert.ok(label, `#${id} has an associated label`);
	return label.textContent?.trim() ?? '';
}

function type(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function change(select: HTMLSelectElement, value: string) {
	select.value = value;
	select.dispatchEvent(new Event('change', { bubbles: true }));
}

function toggle(checkbox: HTMLInputElement, checked: boolean) {
	checkbox.checked = checked;
	checkbox.dispatchEvent(new Event('change', { bubbles: true }));
}

for (const status of [ServerStatus.RUNNING, ServerStatus.STOPPED, ServerStatus.ERROR]) {
	test(`migration confirmation explains both outcomes for displayed status ${ServerStatus[status]}`, async () => {
		installOptions();
		const source = create(ServerSchema, { ...editableServer, nodeId: localNode.id, status });
		const ui = mountUi(source);
		try {
			await flush();
			change(control<HTMLSelectElement>(ui.target, 'target_node'), targetNode.id);
			await flush();
			const migrate = Array.from(ui.target.querySelectorAll('button')).find(
				(button) => button.textContent?.trim() === 'Migrate Node'
			);
			assert.ok(migrate && !migrate.disabled, 'the configured destination enables migration');
			migrate.click();
			await flush();
			const dialog = document.querySelector('[role="dialog"]');
			assert.ok(dialog, 'the migration confirmation opens before sending the request');
			assert.match(dialog.textContent ?? '', /if the server is running, players will disconnect/i);
			assert.match(dialog.textContent ?? '', /world.*copied and verified/i);
			assert.match(dialog.textContent ?? '', /a stopped server stays stopped/i);
			assert.match(
				ui.target.textContent ?? '',
				/if the server is running, players will disconnect/i
			);
			assert.match(ui.target.textContent ?? '', /a stopped server stays stopped/i);
		} finally {
			ui.destroy();
		}
	});
}

test('the migrated controls keep labels, accessible names and read-only states', async () => {
	installOptions();
	const runningProxyServer = create(ServerSchema, {
		id: editableServer.id,
		name: editableServer.name,
		description: editableServer.description,
		port: editableServer.port,
		maxPlayers: editableServer.maxPlayers,
		memory: editableServer.memory,
		modLoader: editableServer.modLoader,
		mcVersion: editableServer.mcVersion,
		loaderVersion: editableServer.loaderVersion,
		dockerImage: editableServer.dockerImage,
		detached: editableServer.detached,
		autoStart: editableServer.autoStart,
		tpsCommand: editableServer.tpsCommand,
		autoHibernate: editableServer.autoHibernate,
		idleTimeoutMinutes: editableServer.idleTimeoutMinutes,
		autoDeepSleep: editableServer.autoDeepSleep,
		deepSleepTimeoutMinutes: editableServer.deepSleepTimeoutMinutes,
		status: ServerStatus.RUNNING,
		proxyHostname: 'editable.example.com',
		nodeId: localNode.id
	});

	const ui = mountUi(runningProxyServer);
	try {
		await flush();

		assert.match(
			ui.target.querySelector('[role="alert"]')?.textContent ?? '',
			/not stopped; the panel re-checks/,
			'a running server shows the split immediate/scheduled notice'
		);
		assert.match(
			ui.target.querySelector('[role="alert"]')?.textContent ?? '',
			/Name and description save immediately/,
			'the notice no longer claims every setting needs a stop'
		);

		assert.equal(labelFor(ui.target, 'name'), 'Server Name');
		assert.equal(labelFor(ui.target, 'description'), 'Description');
		assert.equal(labelFor(ui.target, 'memory'), 'Memory (MB)');
		assert.equal(labelFor(ui.target, 'max_players'), 'Max Players');
		assert.equal(labelFor(ui.target, 'mc_version'), 'Minecraft Version');
		assert.equal(labelFor(ui.target, 'mod_loader'), 'Mod Loader');
		assert.equal(labelFor(ui.target, 'loader_version'), 'Loader Version');
		assert.equal(labelFor(ui.target, 'docker_image'), 'Docker Image (Advanced)');
		assert.equal(labelFor(ui.target, 'tps_command'), 'TPS Command (Optional)');

		const port = control(ui.target, 'port');
		assert.equal(port.disabled, true, 'proxy-managed ports are read-only');
		assert.equal(port.getAttribute('aria-describedby'), 'port-desc');
		assert.equal(
			ui.target.querySelector('#port-desc')?.textContent?.trim(),
			'Port cannot be changed for proxy-enabled servers'
		);

		// The stop-only runtime inputs, including memory, stay editable while
		// active so their draft can be scheduled instead of being applied now.
		assert.equal(control<HTMLSelectElement>(ui.target, 'mc_version').disabled, false);
		assert.equal(control<HTMLSelectElement>(ui.target, 'mod_loader').disabled, false);
		assert.equal(control<HTMLSelectElement>(ui.target, 'loader_version').disabled, false);
		assert.equal(control<HTMLSelectElement>(ui.target, 'docker_image').disabled, false);
		assert.equal(control<HTMLInputElement>(ui.target, 'memory').disabled, false);

		const detached = control(ui.target, 'detached');
		assert.equal(detached.type, 'checkbox', 'the former switch is a Carbon-native checkbox');
		assert.equal(detached.checked, false);
		assert.equal(detached.disabled, true, 'proxied servers cannot be detached');
		assert.equal(labelFor(ui.target, 'detached'), 'Detached Mode');
		assert.equal(labelFor(ui.target, 'auto_start'), 'Auto Start');
		assert.equal(labelFor(ui.target, 'auto_hibernate'), 'Freeze on Idle');
		assert.equal(labelFor(ui.target, 'auto_deep_sleep'), 'Deep Sleep on Idle');
		assert.equal(labelFor(ui.target, 'force_migrate'), 'Bypass capacity checks');

		assert.ok(
			Array.from(ui.target.querySelectorAll('span')).some(
				(element) => element.textContent?.trim() === 'Local'
			),
			'the current local node keeps its status tag'
		);
		assert.equal(saveButton(ui.target).disabled, true, 'a clean form cannot be saved');
	} finally {
		ui.destroy();
	}
});

test('value edits, select changes and checkbox toggles reach the save payload', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi();
	try {
		await flush();

		type(control(ui.target, 'name'), 'renamed');
		type(control(ui.target, 'description'), 'edited description');
		type(control(ui.target, 'port'), '25570');
		type(control(ui.target, 'memory'), '-1');
		await flush(10);
		assert.equal(control(ui.target, 'memory').value, '512', 'negative memory is clamped');

		type(control(ui.target, 'max_players'), '0');
		await flush(10);
		assert.equal(control(ui.target, 'max_players').value, '1', 'zero max players is clamped');

		change(control<HTMLSelectElement>(ui.target, 'mc_version'), '1.20.6');
		await flush(80);
		change(control<HTMLSelectElement>(ui.target, 'mod_loader'), 'forge');
		await flush(80);
		change(control<HTMLSelectElement>(ui.target, 'loader_version'), '0.16.4');
		change(control<HTMLSelectElement>(ui.target, 'docker_image'), 'image:two');
		type(control(ui.target, 'tps_command'), 'forge tps ?? tps');

		const detached = control(ui.target, 'detached');
		toggle(detached, true);
		await flush(10);
		assert.equal(detached.checked, true, 'post-save detached mode follows the toggle');
		const autoStart = control(ui.target, 'auto_start');
		assert.equal(autoStart.checked, false, 'detaching clears auto-start');
		assert.equal(autoStart.disabled, true, 'detached servers cannot auto-start');

		toggle(control(ui.target, 'auto_hibernate'), true);
		await flush(10);
		type(control(ui.target, 'idle_timeout_minutes'), '-5');
		await flush(10);
		assert.equal(
			control(ui.target, 'idle_timeout_minutes').value,
			'0',
			'negative idle minutes are clamped'
		);

		toggle(control(ui.target, 'auto_deep_sleep'), true);
		await flush(10);
		type(control(ui.target, 'deep_sleep_timeout_minutes'), '15');

		const forceMigrate = control(ui.target, 'force_migrate');
		toggle(forceMigrate, true);
		assert.equal(forceMigrate.checked, true, 'the force-migration checkbox toggles');

		await flush(10);
		assert.equal(saveButton(ui.target).disabled, false, 'an edited form can be saved');
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		const request = updates[0];
		assert.equal(request.id, 'srv-edit');
		assert.equal(request.name, 'renamed');
		assert.equal(request.description, 'edited description');
		assert.equal(request.port, 25570);
		assert.equal(request.memory, 512);
		assert.equal(request.maxPlayers, 1);
		assert.equal(request.mcVersion, '1.20.6');
		assert.equal(request.modLoader, 'forge');
		assert.equal(request.loaderVersion, '0.16.4');
		assert.equal(request.dockerImage, 'image:two');
		assert.equal(request.tpsCommand, 'forge tps ?? tps');
		assert.equal(request.detached, true);
		assert.equal(request.autoStart, false);
		assert.equal(request.autoHibernate, true);
		assert.equal(
			request.idleTimeoutMinutes,
			undefined,
			'a value clamped back to the baseline is not resent'
		);
		assert.equal(request.autoDeepSleep, true);
		assert.equal(request.deepSleepTimeoutMinutes, 15);
		assert.equal(
			saveButton(ui.target).disabled,
			true,
			'a successful save makes the sent values the clean baseline'
		);
	} finally {
		ui.destroy();
	}
});

test('a rename-only save leaves unchanged ports, overrides and max players out of the request', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const renameServer = create(ServerSchema, {
		id: 'srv-rename',
		name: 'before',
		description: 'same description',
		port: 25565,
		maxPlayers: 20,
		memory: 4096,
		modLoader: ModLoader.FABRIC,
		mcVersion: '1.21.1',
		dockerImage: 'image:one',
		status: ServerStatus.RUNNING,
		additionalPorts: [
			create(AdditionalPortSchema, {
				name: 'BlueMap',
				containerPort: 8100,
				hostPort: 28100,
				protocol: 'tcp',
				exposePublic: true
			})
		],
		dockerOverrides: create(DockerOverridesSchema, {
			environment: { VIEW_DISTANCE: '12' }
		})
	});

	const ui = mountUi(renameServer);
	try {
		await flush();
		type(control(ui.target, 'name'), 'after');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		const request = updates[0];
		assert.equal(request.id, 'srv-rename');
		assert.equal(request.name, 'after');
		assert.equal(request.maxPlayers, 0, 'unchanged max players is omitted');
		assert.deepEqual(request.additionalPorts, [], 'unchanged additional ports are omitted');
		assert.equal(request.dockerOverrides, undefined, 'unchanged Docker overrides are omitted');
		assert.equal(request.description, '', 'unchanged description is omitted');
	} finally {
		ui.destroy();
	}
});

test('removing the last additional port sends an explicit clear and re-baselines', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi(serverWithAdditionalPort());
	try {
		await flush();
		openAdditionalPorts(ui.target);
		await flush(10);
		removeFirstAdditionalPort(ui.target);
		await flush(10);

		assert.equal(saveButton(ui.target).disabled, false, 'the last-port removal is saveable');
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		assert.deepEqual(updates[0].additionalPorts, []);
		assert.equal(
			updates[0].clearAdditionalPorts,
			true,
			'the removed last port is an explicit clear, not an omitted list'
		);
		assert.equal(updates[0].description, '', 'an unchanged description is not sent');
		assert.equal(
			saveButton(ui.target).disabled,
			true,
			'a successful clear makes the empty list the clean baseline'
		);
		assert.equal(
			ui.target.querySelector('button[aria-label="Remove additional port 1"]'),
			null,
			'the removed row does not come back'
		);
	} finally {
		ui.destroy();
	}
});

test('an active last-port removal stays a stopped-only draft', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi(serverWithAdditionalPort(ServerStatus.RUNNING));
	try {
		await flush();
		openAdditionalPorts(ui.target);
		await flush(10);
		removeFirstAdditionalPort(ui.target);
		await flush(10);

		const save = saveButton(ui.target);
		assert.equal(save.disabled, true, 'an active server cannot apply the port removal');
		assert.match(save.title, /Stop the server to apply Additional Ports/);
		save.click();
		await flush();

		assert.equal(updates.length, 0, 'the stopped-only draft never reaches the live endpoint');
	} finally {
		ui.destroy();
	}
});

test('a failed last-port removal keeps the draft and reports the error', async () => {
	installOptions();
	let fail = true;
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			if (fail) {
				fail = false;
				throw new Error('recreation failed');
			}
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi(serverWithAdditionalPort());
	try {
		await flush();
		openAdditionalPorts(ui.target);
		await flush(10);
		removeFirstAdditionalPort(ui.target);
		await flush(10);

		saveButton(ui.target).click();
		await flush();
		assert.equal(updates.length, 0);
		assert.deepEqual(toastMessages.error, ['Failed to update server settings']);
		assert.equal(
			ui.target.querySelector('button[aria-label="Remove additional port 1"]'),
			null,
			'the removed row stays removed in the restored draft'
		);
		assert.equal(
			saveButton(ui.target).disabled,
			false,
			'the failed clear stays available for retry'
		);

		saveButton(ui.target).click();
		await flush();
		assert.equal(updates.length, 1);
		assert.equal(updates[0].clearAdditionalPorts, true);
	} finally {
		ui.destroy();
	}
});

test('a pinned Loader Version stays visible and is not cleared by an unrelated save', async () => {
	installOptions(['0.17.0', '0.16.5', 'latest']);
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const pinnedServer = create(ServerSchema, {
		id: 'srv-pinned',
		name: 'pinned',
		status: ServerStatus.STOPPED,
		modLoader: ModLoader.FABRIC,
		mcVersion: '1.21.1',
		loaderVersion: '0.16.4',
		dockerImage: 'image:one'
	});

	const ui = mountUi(pinnedServer);
	try {
		await flush(80);

		const loaderVersion = control<HTMLSelectElement>(ui.target, 'loader_version');
		assert.equal(loaderVersion.value, '0.16.4', 'the configured pin stays selected');
		assert.equal(
			loaderVersion.selectedOptions[0]?.textContent?.trim(),
			'0.16.4',
			'the absent pin keeps its own visible option'
		);
		assert.ok(
			Array.from(loaderVersion.options).some((option) => option.value === '0.17.0'),
			'the returned versions still render'
		);

		type(control(ui.target, 'name'), 'pinned-renamed');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		assert.equal(updates[0].name, 'pinned-renamed');
		assert.equal(
			updates[0].loaderVersion,
			undefined,
			'an unrelated save does not resend or clear the configured pin'
		);
	} finally {
		ui.destroy();
	}
});

test('changing the loader family clears the pin and does not restore it when switching back', async () => {
	installOptions(['0.17.0', '0.16.5', 'latest']);
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const pinnedServer = create(ServerSchema, {
		id: 'srv-pinned-family',
		name: 'pinned-family',
		status: ServerStatus.STOPPED,
		modLoader: ModLoader.FABRIC,
		mcVersion: '1.21.1',
		loaderVersion: '0.16.4',
		dockerImage: 'image:one'
	});

	const ui = mountUi(pinnedServer);
	try {
		await flush(120);
		const loader = control<HTMLSelectElement>(ui.target, 'mod_loader');
		const pin = control<HTMLSelectElement>(ui.target, 'loader_version');
		assert.equal(pin.value, '0.16.4', 'the loaded Fabric pin starts selected');

		change(loader, 'forge');
		await flush(120);
		assert.equal(pin.value, '__latest__', 'a destination-family switch drops the Fabric pin');

		change(loader, 'fabric');
		await flush(120);
		assert.equal(pin.value, '__latest__', 'switching back does not silently restore the old pin');
		assert.equal(pin.selectedOptions[0]?.textContent?.trim(), 'Latest (recommended)');

		change(loader, 'forge');
		await flush(120);
		type(control(ui.target, 'name'), 'pinned-family-renamed');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		assert.equal(updates[0].modLoader, 'forge');
		assert.equal(
			updates[0].loaderVersion,
			'',
			'the family change carries an explicit pin clear rather than omitting it'
		);
	} finally {
		ui.destroy();
	}
});

test('a configured Mod Loader stays visible and is preserved by an unrelated save', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const fabricServer = create(ServerSchema, {
		id: 'srv-fabric',
		name: 'fabric',
		status: ServerStatus.STOPPED,
		modLoader: ModLoader.FABRIC,
		mcVersion: '',
		loaderVersion: '',
		dockerImage: 'image:one'
	});

	const ui = mountUi(fabricServer);
	try {
		await flush();

		const modLoader = control<HTMLSelectElement>(ui.target, 'mod_loader');
		assert.equal(modLoader.value, 'fabric', 'the configured loader stays selected');
		assert.equal(
			modLoader.selectedOptions[0]?.textContent?.trim(),
			'Fabric',
			'the configured loader keeps its visible option instead of the placeholder'
		);

		type(control(ui.target, 'name'), 'fabric-renamed');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the form sends exactly one update');
		assert.equal(
			updates[0].modLoader,
			'',
			'an unrelated save does not resend the configured loader'
		);
		assert.equal(
			updates[0].mcVersion,
			'',
			'an unrelated save does not resend the empty Minecraft Version'
		);
	} finally {
		ui.destroy();
	}
});

test('a cached STOPPED keeps the whole-form save without claiming authoritative confirmation', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	// editableServer is cached STOPPED. The UI does not call that authoritative;
	// it keeps the historical whole-form path and the backend re-checks the node.
	const ui = mountUi();
	try {
		await flush();
		assert.equal(
			ui.target.querySelector('[role="alert"]'),
			null,
			'a cached stopped server shows no active-only notice'
		);
		type(control(ui.target, 'name'), 'renamed');
		type(control(ui.target, 'memory'), '8192');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1);
		assert.equal(updates[0].name, 'renamed');
		assert.equal(
			updates[0].memory,
			8192,
			'the cached stopped path still carries stop-only fields to backend admission'
		);
	} finally {
		ui.destroy();
	}
});

test('a failed save keeps the edit and reports the error', async () => {
	installOptions();
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async () => {
			throw new Error('backend unavailable');
		}
	};

	const ui = mountUi();
	try {
		await flush();
		type(control(ui.target, 'name'), 'still dirty');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.deepEqual(toastMessages.error, ['Failed to update server settings']);
		assert.equal(control(ui.target, 'name').value, 'still dirty', 'the failed edit is preserved');
		assert.equal(saveButton(ui.target).disabled, false, 'the failed form stays saveable');
	} finally {
		ui.destroy();
	}
});

test('out-of-int32 numeric drafts keep their text and a valid peer save still succeeds', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi();
	try {
		await flush();
		type(control(ui.target, 'max_players'), '2147483648');
		toggle(control(ui.target, 'auto_hibernate'), true);
		await flush(10);
		type(control(ui.target, 'idle_timeout_minutes'), '2147483648');
		type(control(ui.target, 'description'), 'valid peer edit');
		await flush(10);

		assert.equal(control(ui.target, 'max_players').value, '2147483648', 'raw text is retained');
		assert.equal(
			control(ui.target, 'idle_timeout_minutes').value,
			'2147483648',
			'raw timeout text is retained'
		);
		const save = Array.from(ui.target.querySelectorAll('button')).find((candidate) =>
			candidate.textContent?.includes('Save available changes')
		);
		assert.ok(save, 'the valid peer subset is still offered');
		assert.doesNotThrow(
			() => save.click(),
			'an unencodable numeric draft does not break the save path'
		);
		await flush();

		assert.equal(updates.length, 1, 'the valid peer still saves');
		assert.equal(updates[0].description, 'valid peer edit');
		assert.equal(updates[0].maxPlayers, 0, 'the out-of-range max players is not sent');
		assert.equal(updates[0].autoHibernate, true, 'the valid toggle is still sent');
		assert.equal(
			updates[0].idleTimeoutMinutes,
			undefined,
			'the out-of-range timeout is not sent as a real value'
		);
		assert.equal(
			control(ui.target, 'max_players').value,
			'2147483648',
			'the invalid draft survives the partial save'
		);
	} finally {
		ui.destroy();
	}
});

test('a stopped server keeps an out-of-int32 Memory draft while saving a valid Description', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi();
	try {
		await flush();
		type(control(ui.target, 'memory'), '2147483648');
		type(control(ui.target, 'description'), 'valid description edit');
		await flush(10);

		assert.equal(
			control(ui.target, 'memory').value,
			'2147483648',
			'the raw Memory draft is retained'
		);
		assert.match(
			ui.target.textContent ?? '',
			/whole-number Memory/,
			'the Memory range feedback stays visible'
		);
		const save = Array.from(ui.target.querySelectorAll('button')).find((candidate) =>
			candidate.textContent?.includes('Save available changes')
		);
		assert.ok(save, 'the valid Description is still offered for a partial save');
		assert.doesNotThrow(
			() => save.click(),
			'an unencodable Memory draft does not break the save path'
		);
		await flush();

		assert.equal(updates.length, 1, 'the valid Description still saves');
		assert.equal(updates[0].description, 'valid description edit');
		assert.equal(updates[0].memory, 0, 'the out-of-range Memory is not sent as a real value');
		assert.equal(
			control(ui.target, 'memory').value,
			'2147483648',
			'the Memory draft survives the partial save'
		);
		assert.match(
			ui.target.textContent ?? '',
			/whole-number Memory/,
			'the Memory feedback survives the partial save'
		);
	} finally {
		ui.destroy();
	}
});

test('a stopped server still saves a valid Memory value', async () => {
	installOptions();
	const updates: Array<Record<string, unknown>> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: async (request: Record<string, unknown>) => {
			updates.push(request);
			return {};
		}
	};

	const ui = mountUi();
	try {
		await flush();
		type(control(ui.target, 'memory'), '8192');
		await flush(10);
		saveButton(ui.target).click();
		await flush();

		assert.equal(updates.length, 1, 'the valid Memory still saves');
		assert.equal(updates[0].memory, 8192);
		assert.equal(control(ui.target, 'memory').value, '8192');
		assert.equal(
			saveButton(ui.target).disabled,
			true,
			'the valid Memory save becomes the clean baseline'
		);
	} finally {
		ui.destroy();
	}
});

/** The Save action while it also renders the in-flight spinner label. */
function saveAction(target: HTMLElement): HTMLButtonElement {
	const button = Array.from(target.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.includes('Save Changes')
	);
	assert.ok(button, 'the settings form exposes its Save action');
	return button;
}

test('a save that resolves after a server switch does not move the new server baseline', async () => {
	const pending = deferred<void>();
	const updates: Array<{ id: string; name: string }> = [];
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: (request: { id: string; name: string }) => {
			updates.push({ id: request.id, name: request.name });
			return pending.promise;
		}
	};
	(rpcClient as unknown as { node: Record<string, unknown> }).node = {
		listNodes: async () => ({ nodes: [] })
	};
	(rpcClient as unknown as { minecraft: Record<string, unknown> }).minecraft = {
		getMinecraftVersions: async () => ({ versions: [] }),
		getModLoaders: async () => ({ modloaders: [] }),
		getDockerImages: async () => ({ images: [] }),
		getLoaderVersions: async () => ({ versions: [] })
	};

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerSettings as never,
		target,
		props: { server }
	});

	try {
		await flush();
		const nameA = target.querySelector<HTMLInputElement>('#name');
		assert.ok(nameA, 'server A renders its name field');
		assert.equal(nameA.value, 'alpha');

		nameA.value = 'alpha-edited';
		nameA.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
		await flush(10);
		assert.equal(saveButton(target).disabled, false, 'server A is dirty after the edit');

		saveButton(target).click();
		await flush(10);
		assert.equal(updates.length, 1, 'server A sent its own save');
		assert.equal(updates[0].id, server.id);

		// The operator moves to server B while A's save is still in flight.
		ui.$set({ server: otherServer });
		await flush();
		const nameB = target.querySelector<HTMLInputElement>('#name');
		assert.ok(nameB, 'server B renders its name field');
		assert.equal(nameB.value, 'bravo');
		assert.equal(saveButton(target).disabled, true, 'server B starts clean');

		pending.resolve();
		await flush();

		assert.equal(
			target.querySelector<HTMLInputElement>('#name')?.value,
			'bravo',
			"server A's stale completion must not replace server B's form"
		);
		assert.equal(
			saveButton(target).disabled,
			true,
			"server A's stale baseline must not mark server B dirty"
		);
	} finally {
		pending.resolve();
		await flush(0);
		ui.$destroy();
		target.remove();
	}
});

test('a stale settings save cannot clear a newer save in flight', async () => {
	const pending = new Map<string, Deferred<void>>();
	(rpcClient as unknown as { server: Record<string, unknown> }).server = {
		updateServer: (request: { id: string }) => {
			const save = deferred<void>();
			pending.set(request.id, save);
			return save.promise;
		}
	};
	(rpcClient as unknown as { node: Record<string, unknown> }).node = {
		listNodes: async () => ({ nodes: [] })
	};
	(rpcClient as unknown as { minecraft: Record<string, unknown> }).minecraft = {
		getMinecraftVersions: async () => ({ versions: [] }),
		getModLoaders: async () => ({ modloaders: [] }),
		getDockerImages: async () => ({ images: [] }),
		getLoaderVersions: async () => ({ versions: [] })
	};

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerSettings as never,
		target,
		props: { server }
	});

	try {
		await flush();
		const nameA = target.querySelector<HTMLInputElement>('#name');
		assert.ok(nameA, 'server A renders its name field');
		nameA.value = 'alpha-edited';
		nameA.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
		await flush(10);
		saveButton(target).click();
		await flush(10);
		assert.ok(pending.has(server.id), 'server A sent its own save');

		// The operator moves to B and starts a newer save while A is in flight.
		ui.$set({ server: otherServer });
		await flush();
		const nameB = target.querySelector<HTMLInputElement>('#name');
		assert.ok(nameB, 'server B renders its name field');
		nameB.value = 'bravo-edited';
		nameB.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
		await flush(10);
		saveAction(target).click();
		await flush(10);
		assert.ok(pending.has(otherServer.id), 'server B sent its own save');

		pending.get(server.id)?.resolve();
		await flush();
		assert.equal(
			saveAction(target).disabled,
			true,
			"server A's stale completion must not re-enable server B's Save while B is saving"
		);

		pending.get(otherServer.id)?.resolve();
		await flush();
		assert.equal(target.querySelector<HTMLInputElement>('#name')?.value, 'bravo-edited');
		assert.equal(saveAction(target).disabled, true, 'server B saved and is clean');
	} finally {
		pending.get(server.id)?.resolve();
		pending.get(otherServer.id)?.resolve();
		await flush(0);
		ui.$destroy();
		target.remove();
	}
});
