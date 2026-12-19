// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for node dialog focus return. Closing a dialog must put
// keyboard focus back on the control that opened it.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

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
	page: { url: new URL('http://localhost/'), params: {}, data: {}, state: {} }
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

const { create } = await import('@bufbuild/protobuf');
const { NodeSchema, NodeStatus } = await import('$lib/proto/carbonpanel/v1/node_pb');
const node = create(NodeSchema, {
	id: 'node-1',
	name: 'node-1',
	host: 'unix:///var/run/docker.sock',
	status: NodeStatus.ONLINE,
	enabled: true
});

let resolveScan: ((value: unknown) => void) | undefined;
const scanResult = new Promise<unknown>((resolve) => {
	resolveScan = resolve;
});
const scanCandidates = [
	{ host: 'tcp://10.0.0.5:2376', port: 2376, reachable: true, latencyMs: 12n, source: 'tcp-scan' }
];

// Keep the real RPC singleton and replace only the methods this test drives,
// so no process-global module mock leaks into later test files.
const { rpcClient } = await import('$lib/api/rpc-client');
const nodeClient = rpcClient.node as unknown as Record<string, unknown>;
const realNodeMethods = {
	listNodes: rpcClient.node.listNodes.bind(rpcClient.node),
	scanNodes: rpcClient.node.scanNodes.bind(rpcClient.node),
	pingNode: rpcClient.node.pingNode.bind(rpcClient.node),
	createNode: rpcClient.node.createNode.bind(rpcClient.node),
	updateNode: rpcClient.node.updateNode.bind(rpcClient.node)
};
const createCalls: unknown[] = [];
const updateCalls: unknown[] = [];
Object.assign(nodeClient, {
	listNodes: async () => ({ nodes: [node] }),
	scanNodes: () => scanResult,
	pingNode: async () => ({}),
	createNode: async (request: unknown) => {
		createCalls.push(request);
		return {};
	},
	updateNode: async (request: unknown) => {
		updateCalls.push(request);
		return {};
	}
});
after(() => {
	Object.assign(nodeClient, realNodeMethods);
});

function resetRecordedCalls() {
	createCalls.length = 0;
	updateCalls.length = 0;
	toastMessages.error.length = 0;
	toastMessages.success.length = 0;
	toastMessages.info.length = 0;
}

const { mount, unmount } = await import('svelte');
const { default: NodeSettings } = await import('./node-settings.svelte');

const flush = async (ms = 120) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function mountUi() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(NodeSettings as never, { target });
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function buttonByText(target: HTMLElement, text: string): HTMLButtonElement {
	const button = Array.from(target.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.includes(text)
	);
	assert.ok(button, `expected a "${text}" button`);
	return button;
}

function dialogByTitle(title: string): HTMLElement | undefined {
	return Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"]')).find((dialog) =>
		dialog.textContent?.includes(title)
	);
}

async function setInputValue(selector: string, value: string) {
	const input = document.querySelector<HTMLInputElement>(selector);
	assert.ok(input, `expected the ${selector} input`);
	input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	await flush(20);
}

test('closing the auto-detect results dialog returns focus to the trigger', async () => {
	const ui = mountUi();
	try {
		await flush();
		const trigger = buttonByText(ui.target, 'Auto-detect');
		trigger.focus();
		assert.equal(document.activeElement, trigger, 'the trigger starts focused');

		trigger.click();
		await flush(20);
		assert.equal(trigger.disabled, true, 'scanning disables the trigger');
		// Browsers move focus off a control when it becomes disabled; Happy DOM
		// keeps focus on disabled controls, so model that focus move explicitly
		// before the async scan resolves.
		document.body.focus();
		assert.equal(document.activeElement, document.body);

		resolveScan?.({ candidates: scanCandidates });
		await flush(250);
		assert.ok(
			Array.from(document.querySelectorAll('[role="dialog"]')).some((dialog) =>
				dialog.textContent?.includes('Docker daemons detected')
			),
			'the detected-daemons dialog opens after the scan'
		);
		assert.equal(
			document.querySelector('[data-detected-meta]')?.textContent?.trim(),
			'responded in 12 ms · tcp-scan',
			'the latency, separator and source render with spaces'
		);

		buttonByText(document.body, 'Skip for now').click();
		await flush();
		assert.equal(
			document.activeElement,
			trigger,
			'focus must return to the Auto-detect trigger after close'
		);
	} finally {
		ui.unmount();
	}
});

test('closing the edit dialog returns focus to the edit trigger', async () => {
	const ui = mountUi();
	try {
		await flush();
		const trigger = ui.target.querySelector<HTMLButtonElement>('[aria-label="Edit node-1"]');
		assert.ok(trigger, 'the node exposes an edit control');
		trigger.focus();
		trigger.click();
		await flush();
		assert.ok(
			Array.from(document.querySelectorAll('[role="dialog"]')).some((dialog) =>
				dialog.textContent?.includes('Edit Docker Daemon Node')
			),
			'the edit dialog opens'
		);

		buttonByText(document.body, 'Cancel').click();
		await flush();
		assert.equal(
			document.activeElement,
			trigger,
			'focus must return to the Edit trigger after close'
		);
	} finally {
		ui.unmount();
	}
});

test('a successful update returns focus to the refreshed node edit control', async () => {
	resetRecordedCalls();
	const ui = mountUi();
	try {
		await flush();
		const trigger = ui.target.querySelector<HTMLButtonElement>('[data-node-edit="node-1"]');
		assert.ok(trigger, 'the node exposes an edit control');
		trigger.focus();
		trigger.click();
		await flush();

		buttonByText(document.body, 'Save changes').click();
		await flush(250);

		assert.equal(updateCalls.length, 1, 'the update reaches the RPC once');
		const request = updateCalls[0] as Record<string, unknown>;
		assert.equal(request.id, 'node-1');
		assert.equal(request.name, 'node-1');
		assert.equal(request.host, 'unix:///var/run/docker.sock');
		assert.equal(request.maxMemoryMb, 0n);
		assert.equal(request.maxServers, 0);
		assert.equal(request.enabled, true);
		assert.equal('tlsCaCert' in request, false, 'unchanged credentials are omitted');
		assert.deepEqual(toastMessages.success, ['Node "node-1" updated']);

		const refreshed = ui.target.querySelector<HTMLButtonElement>('[data-node-edit="node-1"]');
		assert.ok(refreshed, 'the refreshed list still has the node edit control');
		assert.notEqual(refreshed, trigger, 'the refreshed list replaces the old tile');
		assert.equal(
			document.activeElement,
			refreshed,
			'focus must land on the same node after the list reloads'
		);
	} finally {
		ui.unmount();
	}
});

test('the add dialog refuses an empty name without closing', async () => {
	resetRecordedCalls();
	const ui = mountUi();
	try {
		await flush();
		const trigger = buttonByText(ui.target, 'Add Docker node');
		trigger.focus();
		trigger.click();
		await flush();
		assert.ok(dialogByTitle('Add Docker Daemon Node'), 'the add dialog opens');

		buttonByText(document.body, 'Add node').click();
		await flush();

		assert.equal(createCalls.length, 0, 'an invalid form never reaches the RPC');
		assert.ok(dialogByTitle('Add Docker Daemon Node'), 'the dialog stays open for correction');
		assert.deepEqual(toastMessages.error, ['Node name is required']);

		buttonByText(document.body, 'Cancel').click();
		await flush();
		assert.equal(dialogByTitle('Add Docker Daemon Node'), undefined);
		assert.equal(document.activeElement, trigger, 'focus returns to the add trigger');
	} finally {
		ui.unmount();
	}
});

test('the add dialog submits its fields and closes', async () => {
	resetRecordedCalls();
	const ui = mountUi();
	try {
		await flush();
		const trigger = buttonByText(ui.target, 'Add Docker node');
		trigger.focus();
		trigger.click();
		await flush();
		assert.ok(dialogByTitle('Add Docker Daemon Node'), 'the add dialog opens');

		await setInputValue('#node-name', 'worker-2');
		await setInputValue('#node-host', 'tcp://10.0.0.9:2376');
		await setInputValue('#node-adv-ip', '10.0.0.9');
		buttonByText(document.body, 'Add node').click();
		await flush(250);

		assert.equal(createCalls.length, 1, 'the add reaches the RPC once');
		assert.deepEqual(createCalls[0], {
			name: 'worker-2',
			host: 'tcp://10.0.0.9:2376',
			advertisedIp: '10.0.0.9',
			tlsEnabled: false,
			tlsSkipVerify: false,
			tlsCaCert: '',
			tlsCert: '',
			tlsKey: '',
			maxMemoryMb: 0n,
			maxServers: 0,
			enabled: true
		});
		assert.deepEqual(toastMessages.success, ['Node "worker-2" added']);
		assert.equal(dialogByTitle('Add Docker Daemon Node'), undefined, 'the dialog closes');
		assert.equal(document.activeElement, trigger, 'focus returns to the add trigger');
	} finally {
		ui.unmount();
	}
});

test('the edit dialog refuses an empty name without closing', async () => {
	resetRecordedCalls();
	const ui = mountUi();
	try {
		await flush();
		const trigger = ui.target.querySelector<HTMLButtonElement>('[data-node-edit="node-1"]');
		assert.ok(trigger, 'the node exposes an edit control');
		trigger.focus();
		trigger.click();
		await flush();
		assert.ok(dialogByTitle('Edit Docker Daemon Node'), 'the edit dialog opens');

		await setInputValue('#edit-node-name', '');
		buttonByText(document.body, 'Save changes').click();
		await flush();

		assert.equal(updateCalls.length, 0, 'an invalid edit never reaches the RPC');
		assert.ok(dialogByTitle('Edit Docker Daemon Node'), 'the dialog stays open for correction');
		assert.deepEqual(toastMessages.error, ['Node name is required']);

		buttonByText(document.body, 'Cancel').click();
		await flush();
		assert.equal(dialogByTitle('Edit Docker Daemon Node'), undefined);
		assert.equal(document.activeElement, trigger, 'focus returns to the edit trigger');
	} finally {
		ui.unmount();
	}
});
