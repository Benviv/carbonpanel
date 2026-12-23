// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the routing form: the Carbon field and actions keep
// the section's validation, save, copy and focus behavior, including the
// baseline rule that a save finishing for one server after the panel moved to
// another must not re-baseline the new server's hostname.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import { get } from 'svelte/store';
import '../../../test/dom-setup.mjs';

const toasts: string[] = [];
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
		error: (message: unknown) => toasts.push(String(message)),
		success: (message: unknown) => successToasts.push(String(message)),
		info: () => {}
	}
}));

const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');
const { rpcClient } = await import('$lib/api/rpc-client');
const { ServerSchema, ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { dirtySectionEntries } = await import('$lib/stores/dirty-sections.svelte');
const { loadScheduledBatch, resetScheduledBatch } = await import('$lib/stores/scheduled-batch');
const { default: ServerRouting } = await import('./server-routing.svelte');

const originalProxyClient = rpcClient.proxy;
const originalConfigClient = rpcClient.config;
afterEach(() => {
	(rpcClient as unknown as { proxy: typeof originalProxyClient }).proxy = originalProxyClient;
	(rpcClient as unknown as { config: typeof originalConfigClient }).config = originalConfigClient;
	resetScheduledBatch();
	toasts.length = 0;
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

const runningServer = create(ServerSchema, {
	id: 'srv-1',
	name: 'alpha',
	status: ServerStatus.RUNNING
});

function routingInfo(hostname: string, listenerId = 'primary') {
	return {
		proxyEnabled: true,
		proxyHostname: hostname,
		proxyListenerId: listenerId,
		suggestedHostname: hostname,
		listenPort: 25565
	};
}

type UpdateRequest = { serverId: string; proxyHostname: string; requireStopped?: boolean };

type StageRequest = {
	serverId: string;
	proxyHostname: string;
	proxyListenerId: string;
	expectedBatchId: string;
	expectedBatchRevision: bigint;
};

function installProxy(options: {
	hostname?: string;
	listenerId?: string;
	routes?: Array<{ hostname: string; serverId: string; active: boolean }>;
	update?: () => Promise<void>;
	stage?: (request: StageRequest) => Promise<void>;
}) {
	let current = options.hostname ?? '';
	const requests: UpdateRequest[] = [];
	const stageRequests: StageRequest[] = [];
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async () => routingInfo(current, options.listenerId),
		getProxyRoutes: async () => ({ routes: options.routes ?? [] }),
		updateServerRouting: async (request: UpdateRequest) => {
			requests.push({ ...request });
			await options.update?.();
			current = request.proxyHostname;
		},
		stageServerRouting: async (request: StageRequest) => {
			stageRequests.push({ ...request });
			await options.stage?.(request);
		}
	};
	return { requests, stageRequests };
}

type ScheduledBatchRead = {
	open: boolean;
	batchId: string;
	revision: bigint;
	window: unknown;
	applyAtUnix: bigint;
	idleMinutes: number;
	legacyCron: boolean;
	items: Array<{ id: string; kind: string; action: string; summary: string }>;
};

function installScheduledBatch(overrides: Partial<ScheduledBatchRead> = {}) {
	const reads: ScheduledBatchRead[] = [];
	const batch: ScheduledBatchRead = {
		open: true,
		batchId: 'batch-1',
		revision: 7n,
		window: undefined,
		applyAtUnix: 0n,
		idleMinutes: 0,
		legacyCron: false,
		items: [{ id: 'item-runtime', kind: 'runtime', action: 'update', summary: 'Runtime memory' }],
		...overrides
	};
	(rpcClient as unknown as { config: Record<string, unknown> }).config = {
		getUpdateBatch: async () => {
			reads.push(batch);
			return batch;
		}
	};
	return { reads };
}

function mountUi(serverProp = server) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerRouting as never,
		target,
		props: { server: serverProp, active: true }
	});
	return {
		target,
		destroy() {
			ui.$destroy();
			target.remove();
		}
	};
}

function hostnameInput(target: HTMLElement): HTMLInputElement {
	const input = target.querySelector<HTMLInputElement>('#hostname');
	assert.ok(input, 'the routing form exposes its hostname field');
	return input;
}

function typeInto(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function buttonsNamed(target: HTMLElement, label: string): HTMLButtonElement[] {
	return Array.from(target.querySelectorAll('button')).filter(
		(candidate) => candidate.textContent?.trim() === label
	);
}

function saveButtons(target: HTMLElement): HTMLButtonElement[] {
	const buttons = buttonsNamed(target, 'Save Changes');
	assert.equal(buttons.length, 2, 'the section exposes its header and card save actions');
	return buttons;
}

function saveButton(target: HTMLElement): HTMLButtonElement {
	const button = saveButtons(target)[0];
	assert.ok(button, 'the routing form exposes its Save action');
	return button;
}

function copyAction(target: HTMLElement): HTMLButtonElement {
	const button = target.querySelector<HTMLButtonElement>(
		'button[aria-label="Copy connection address to clipboard"]'
	);
	assert.ok(button, 'the routing form exposes its copy action');
	return button;
}

function enabledFocusOrder(target: HTMLElement): string[] {
	return Array.from(target.querySelectorAll<HTMLElement>('button, input'))
		.filter((element) => !(element as HTMLButtonElement).disabled && element.tabIndex >= 0)
		.map((element) =>
			element.id
				? `#${element.id}`
				: (element.getAttribute('aria-label') ?? element.textContent?.trim() ?? '')
		);
}

test('a routing save that resolves after a server switch does not move the new server baseline', async () => {
	const update = deferred<void>();
	const updateRequests: Array<{ serverId: string }> = [];
	const heldReads: Deferred<ReturnType<typeof routingInfo>>[] = [];
	// Once the operator is on B, hold B's post-save refresh so the test can
	// inspect the baseline before that read re-establishes it.
	let holdBReads = false;
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: (request: { serverId: string }) => {
			if (request.serverId === server.id) return Promise.resolve(routingInfo('a.example.com'));
			if (!holdBReads) return Promise.resolve(routingInfo('b.example.com'));
			const pending = deferred<ReturnType<typeof routingInfo>>();
			heldReads.push(pending);
			return pending.promise;
		},
		getProxyRoutes: async () => ({ routes: [] }),
		updateServerRouting: (request: { serverId: string }) => {
			updateRequests.push({ serverId: request.serverId });
			return update.promise;
		}
	};

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerRouting as never,
		target,
		props: { server, active: true }
	});

	try {
		await flush();
		const hostnameA = target.querySelector<HTMLInputElement>('#hostname');
		assert.ok(hostnameA, 'server A renders its hostname field');
		assert.equal(hostnameA.value, 'a.example.com');

		hostnameA.value = 'a-edited.example.com';
		hostnameA.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
		await flush(10);
		saveButton(target).click();
		await flush(10);
		assert.equal(updateRequests.length, 1, 'server A sent its own save');

		// The operator moves to server B while A's save is still in flight.
		ui.$set({ server: otherServer });
		await flush();
		const hostnameB = target.querySelector<HTMLInputElement>('#hostname');
		assert.ok(hostnameB, 'server B renders its hostname field');
		assert.equal(hostnameB.value, 'b.example.com');

		holdBReads = true;
		update.resolve();
		await flush();

		assert.equal(
			saveButton(target).disabled,
			true,
			"server A's stale baseline must not mark server B's routing dirty"
		);
	} finally {
		holdBReads = false;
		for (const pending of heldReads) pending.resolve(routingInfo('b.example.com'));
		update.resolve();
		await flush(0);
		ui.$destroy();
		target.remove();
	}
});

test('the routing form renders a labelled Carbon field, copy action and clean baseline', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		assert.equal(input.value, 'alpha.example.com');
		assert.equal(input.getAttribute('aria-invalid'), null);

		const label = view.target.querySelector('label[for="hostname"]');
		assert.equal(label?.textContent?.trim(), 'Custom Hostname');
		assert.match(
			view.target.textContent ?? '',
			/Players will connect using:/,
			'the field explains the resulting connection address'
		);

		const copy = copyAction(view.target);
		assert.equal(copy.disabled, false);
		assert.equal(copy.getAttribute('type'), 'button');

		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'a clean section disables save');
		}
		for (const button of buttonsNamed(view.target, 'Cancel')) {
			assert.equal(button.disabled, true, 'a clean section disables cancel');
		}
	} finally {
		view.destroy();
	}
});

test('an invalid hostname errors on the field, blocks both save paths and sends no RPC', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, 'bad host!');
		await flush(10);

		assert.equal(input.getAttribute('aria-invalid'), 'true');
		const describedBy = input.getAttribute('aria-describedby');
		assert.ok(describedBy, 'the error is associated with the field');
		assert.match(describedBy, /routing-save-reason/);
		const reason = view.target.querySelector(`#${describedBy}`);
		assert.equal(reason?.textContent?.trim(), 'Invalid hostname format');
		assert.ok(
			reason?.closest('.server-tab-header'),
			'the decisive reason stays in the header above the body and the floating bar'
		);
		const fieldError = view.target.querySelector('#hostname-desc');
		assert.equal(fieldError?.getAttribute('role'), 'alert');
		assert.equal(fieldError?.textContent?.trim(), 'Invalid hostname format');

		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		assert.equal(routing.saveReady?.(), false, 'an invalid hostname is not immediately savable');
		assert.deepEqual(routing.saveEligibility?.(), {
			canSave: false,
			partial: true,
			reason: 'Invalid hostname format'
		});

		const saves = saveButtons(view.target);
		for (const button of saves) {
			assert.equal(button.disabled, true, 'invalid input disables every save path');
			button.click();
		}
		await flush();
		assert.equal(proxy.requests.length, 0, 'invalid input never reaches the RPC');
	} finally {
		view.destroy();
	}
});

test('the card save shares the section path, sends the hostname and re-baselines the field', async () => {
	const update = deferred<void>();
	const proxy = installProxy({ hostname: 'alpha.example.com', update: () => update.promise });
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, 'renamed.example.com');
		await flush(10);

		const saves = saveButtons(view.target);
		for (const button of saves) {
			assert.equal(button.disabled, false, 'an edited section enables both saves');
		}

		// The card action is the second save in DOM order.
		saves[1].click();
		await flush(10);
		assert.deepEqual(proxy.requests, [
			{ serverId: 'srv-1', proxyHostname: 'renamed.example.com', requireStopped: true }
		]);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'an in-flight save disables both paths');
		}

		update.resolve();
		await flush();
		assert.deepEqual(successToasts, ['Routing configuration saved']);
		assert.equal(input.value, 'renamed.example.com');
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'the saved value becomes the clean baseline');
		}
	} finally {
		update.resolve();
		view.destroy();
	}
});

test('the floating-bar save path rejects invalid edits and saves valid ones', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing, 'the section registers with the floating action bar');
		assert.equal(routing.isDirty(), false);

		const input = hostnameInput(view.target);
		typeInto(input, 'bad host!');
		await flush(10);
		assert.equal(routing.isDirty(), true);
		await assert.rejects(routing.save(), /Invalid hostname format/);
		assert.equal(proxy.requests.length, 0);

		typeInto(input, 'gamma.example.com');
		await flush(10);
		await routing.save();
		assert.deepEqual(proxy.requests, [
			{ serverId: 'srv-1', proxyHostname: 'gamma.example.com', requireStopped: true }
		]);
		assert.equal(routing.isDirty(), false);
	} finally {
		view.destroy();
	}
});

test('a valid hostname-only rename stays immediately savable while the server runs', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		assert.equal(routing.saveReady?.(), false, 'a clean section has nothing to save');

		typeInto(hostnameInput(view.target), 'renamed.example.com');
		await flush(10);
		assert.equal(routing.isDirty(), true);
		assert.equal(routing.saveReady?.(), true, 'a rename with the existing listener may save live');
		assert.deepEqual(
			routing.saveEligibility?.(),
			{ canSave: true, partial: false, reason: '' },
			'the shared bar sees the whole draft as immediately writable'
		);

		await routing.save();
		assert.deepEqual(proxy.requests, [
			{ serverId: 'srv-1', proxyHostname: 'renamed.example.com', requireStopped: true }
		]);
		assert.equal(routing.isDirty(), false);
	} finally {
		view.destroy();
	}
});

test('a known hostname conflict is not immediately savable and sends no RPC', async () => {
	const proxy = installProxy({
		hostname: 'alpha.example.com',
		routes: [{ hostname: 'taken.example.com', serverId: 'srv-2', active: true }]
	});
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);

		typeInto(hostnameInput(view.target), 'taken.example.com');
		await flush(10);
		assert.equal(routing.isDirty(), true);
		assert.equal(routing.saveReady?.(), false, 'a known conflict is not immediately savable');
		assert.deepEqual(routing.saveEligibility?.(), {
			canSave: false,
			partial: true,
			reason: 'Hostname already in use by another server'
		});
		assert.match(view.target.textContent ?? '', /Hostname already in use by another server/);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true);
		}

		await assert.rejects(routing.save(), /Hostname already in use/);
		assert.equal(proxy.requests.length, 0);
	} finally {
		view.destroy();
	}
});

test('a proxy-mode switch stays a draft with a reason while the server runs', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);

		typeInto(hostnameInput(view.target), '');
		await flush(10);
		assert.equal(routing.isDirty(), true, 'the mode switch remains an unsaved draft');
		assert.equal(routing.saveReady?.(), false, 'an active server cannot recreate its container');
		assert.deepEqual(routing.saveEligibility?.(), {
			canSave: false,
			partial: true,
			reason:
				'Stop the server before saving: it recreates the container. Add another change to the scheduled batch to schedule this routing change instead.'
		});
		assert.match(view.target.textContent ?? '', /Stop the server before saving/);
		assert.equal(routing.schedule, undefined, 'routing offers no fictitious scheduling control');
		assert.equal(routing.scheduleReady, undefined);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'every save path is disabled while active');
		}

		await assert.rejects(routing.save(), /Stop the server before saving/);
		assert.equal(proxy.requests.length, 0, 'the refused draft never reaches the RPC');
	} finally {
		view.destroy();
	}
});

test('a proxy-mode switch keeps its stop reason in the tab header and describes the field', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi(runningServer);

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, '');
		await flush(10);

		assert.equal(
			input.getAttribute('aria-describedby'),
			'routing-save-reason',
			'the header reason is the input description'
		);
		const reason = view.target.querySelector('#routing-save-reason');
		assert.match(reason?.textContent ?? '', /Stop the server before saving/);
		assert.equal(reason?.getAttribute('role'), 'status');
		assert.ok(
			reason?.closest('.server-tab-header'),
			'the stop reason stays above the scrollable body where the bar floats'
		);
		assert.equal(
			view.target.querySelector('.server-tab-body #routing-save-reason'),
			null,
			'there is no second copy inside the covered form body'
		);
	} finally {
		view.destroy();
	}
});

test('the in-header stop reason is scrolled fully above the floating bar', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const bar = document.createElement('div');
	bar.setAttribute('data-carbon-floating-action-bar', 'true');
	bar.getBoundingClientRect = () =>
		({ top: 638, bottom: 718, left: 0, right: 390, width: 390, height: 80 }) as DOMRect;
	document.body.appendChild(bar);

	const originalRect = HTMLElement.prototype.getBoundingClientRect;
	HTMLElement.prototype.getBoundingClientRect = function getBoundingClientRect() {
		if (this instanceof HTMLElement && this.id === 'routing-save-reason') {
			return {
				top: 619,
				bottom: 659,
				left: 16,
				right: 374,
				width: 358,
				height: 40
			} as DOMRect;
		}
		return originalRect.call(this);
	};
	const scrollCalls: Array<[number, number]> = [];
	const originalScrollBy = window.scrollBy;
	window.scrollBy = ((x: number, y: number) => {
		scrollCalls.push([x, y]);
	}) as typeof window.scrollBy;

	const view = mountUi(runningServer);
	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, '');
		await flush();

		const reason = view.target.querySelector('#routing-save-reason');
		assert.ok(reason, 'the running-server refusal is in the tab header');
		assert.ok(
			scrollCalls.some(([x, y]) => x === 0 && y === 29),
			'the page scrolls the 21px-covered reason plus the 8px gap above the bar'
		);
	} finally {
		HTMLElement.prototype.getBoundingClientRect = originalRect;
		window.scrollBy = originalScrollBy;
		view.destroy();
		bar.remove();
	}
});

test('clearing a saved hostname shows the server-name default instead of echoing the saved value', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi(runningServer);

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, '');
		await flush(10);

		assert.equal(
			input.placeholder,
			'alpha.minecraft.local',
			'the emptied field must not look like the saved hostname'
		);
		assert.notEqual(input.placeholder, 'alpha.example.com');
		assert.match(
			view.target.textContent ?? '',
			/alpha\.minecraft\.local/,
			'the connection address preview matches the empty-hostname default'
		);
	} finally {
		view.destroy();
	}
});

test('a stale-stop refusal the interceptor already toasted is not repeated by the section', async () => {
	const staleRefusal = Object.assign(
		new Error(
			'server srv-1 is not confirmed stopped (container state "running"); routing changes that recreate the container require a confirmed stop'
		),
		{ __rpcToasted: true }
	);
	installProxy({
		hostname: 'alpha.example.com',
		update: async () => {
			throw staleRefusal;
		}
	});
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, '');
		await flush(10);
		saveButton(view.target).click();
		await flush();

		assert.deepEqual(toasts, [], 'the section does not repeat the interceptor toast');
		assert.equal(input.value, '', 'the refused draft stays live for a retry');
		assert.equal(saveButton(view.target).disabled, false, 'the operator can retry or undo');
	} finally {
		view.destroy();
	}
});

test('a proxy-mode switch saves when the server is confirmed stopped', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);

		typeInto(hostnameInput(view.target), '');
		await flush(10);
		assert.equal(routing.saveReady?.(), true);

		await routing.save();
		assert.deepEqual(proxy.requests, [
			{ serverId: 'srv-1', proxyHostname: '', requireStopped: true }
		]);
		assert.equal(routing.isDirty(), false);
	} finally {
		view.destroy();
	}
});

test('an unchanged hostname is clean and sends no RPC', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);

		typeInto(hostnameInput(view.target), 'alpha.example.com');
		await flush(10);
		assert.equal(routing.isDirty(), false);
		assert.equal(routing.saveReady?.(), false);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true);
		}
		assert.equal(proxy.requests.length, 0);
	} finally {
		view.destroy();
	}
});

test('the copy action writes the connection address and keeps focus on the control', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const writes: string[] = [];
	const originalClipboard = navigator.clipboard;
	Object.defineProperty(navigator, 'clipboard', {
		configurable: true,
		value: {
			writeText: async (text: string) => {
				writes.push(text);
			}
		}
	});
	const view = mountUi();

	try {
		await flush();
		const copy = copyAction(view.target);
		copy.focus();
		assert.equal(document.activeElement, copy);

		copy.click();
		await flush();
		assert.deepEqual(writes, ['alpha.example.com']);
		assert.equal(document.activeElement, copy, 'the copy control keeps focus');
		assert.deepEqual(successToasts, ['Copied to clipboard']);
	} finally {
		view.destroy();
		if (originalClipboard === undefined) {
			delete (navigator as unknown as { clipboard?: unknown }).clipboard;
		} else {
			Object.defineProperty(navigator, 'clipboard', {
				configurable: true,
				value: originalClipboard
			});
		}
	}
});

test('the hostname field is focusable, error-described and ordered before the actions', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		input.focus();
		assert.equal(document.activeElement, input);

		typeInto(input, 'bad host!');
		await flush(10);
		assert.equal(document.activeElement, input, 'validation feedback keeps focus in the field');

		const describedBy = input.getAttribute('aria-describedby');
		assert.ok(describedBy);
		assert.match(describedBy, /routing-save-reason/);
		const description = view.target.querySelector(`#${describedBy}`);
		assert.equal(description?.textContent?.trim(), 'Invalid hostname format');
		assert.ok(description?.closest('.server-tab-header'));

		typeInto(input, 'beta.example.com');
		await flush(10);
		assert.equal(input.getAttribute('aria-invalid'), null);
		assert.deepEqual(enabledFocusOrder(view.target), [
			'Cancel',
			'Save Changes',
			'Copy connection address to clipboard',
			'#hostname',
			'Cancel',
			'Save Changes'
		]);
	} finally {
		view.destroy();
	}
});

test('a routing read that resolves after a server switch does not repaint the new server', async () => {
	const pendingA = deferred<ReturnType<typeof routingInfo>>();
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: (request: { serverId: string }) => {
			if (request.serverId === server.id) return pendingA.promise;
			return Promise.resolve(routingInfo('b.example.com'));
		},
		getProxyRoutes: async () => ({ routes: [] }),
		updateServerRouting: async () => {}
	};

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerRouting as never,
		target,
		props: { server, active: true }
	});

	try {
		await flush(0);

		// The operator moves to B while A's read is still in flight.
		ui.$set({ server: otherServer });
		await flush();
		assert.equal(hostnameInput(target).value, 'b.example.com');

		pendingA.resolve(routingInfo('a-stale.example.com'));
		await flush();

		assert.equal(
			hostnameInput(target).value,
			'b.example.com',
			"server A's stale read must not repaint server B's hostname"
		);
		assert.equal(
			saveButton(target).disabled,
			true,
			"server A's stale read must not mark server B dirty"
		);
	} finally {
		pendingA.resolve(routingInfo('a-stale.example.com'));
		await flush(0);
		ui.$destroy();
		target.remove();
	}
});

test('a stale routing save cannot clear a newer save or write its conflict onto the new server', async () => {
	const updates = new Map<string, Deferred<void>>();
	const hostnames: Record<string, string> = {
		'srv-1': 'a.example.com',
		'srv-2': 'b.example.com'
	};
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async (request: { serverId: string }) =>
			routingInfo(hostnames[request.serverId] ?? ''),
		getProxyRoutes: async () => ({ routes: [] }),
		updateServerRouting: (request: { serverId: string; proxyHostname: string }) => {
			const pending = deferred<void>();
			updates.set(request.serverId, pending);
			return pending.promise.then(() => {
				hostnames[request.serverId] = request.proxyHostname;
			});
		}
	};

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ServerRouting as never,
		target,
		props: { server, active: true }
	});

	try {
		await flush();
		typeInto(hostnameInput(target), 'a-edited.example.com');
		await flush(10);
		saveButton(target).click();
		await flush(10);
		assert.ok(updates.has(server.id), 'server A sent its own save');

		// The operator moves to B and starts a newer save while A is in flight.
		ui.$set({ server: otherServer });
		await flush();
		typeInto(hostnameInput(target), 'b-edited.example.com');
		await flush(10);
		saveButton(target).click();
		await flush(10);
		assert.ok(updates.has(otherServer.id), 'server B sent its own save');

		updates.get(server.id)?.reject(new Error('Conflict: hostname already used'));
		await flush();

		assert.equal(
			hostnameInput(target).value,
			'b-edited.example.com',
			"server A's failure must not replace server B's edited hostname"
		);
		assert.equal(
			hostnameInput(target).getAttribute('aria-invalid'),
			null,
			"server A's conflict must not mark server B's field invalid"
		);
		assert.doesNotMatch(
			target.textContent ?? '',
			/Hostname already in use by another server/,
			"server A's conflict must not surface as server B's error"
		);
		assert.equal(
			saveButton(target).disabled,
			true,
			"server A's stale completion must not clear server B's in-flight save"
		);

		updates.get(otherServer.id)?.resolve();
		await flush();
		assert.equal(hostnameInput(target).value, 'b-edited.example.com');
		assert.equal(saveButton(target).disabled, true, 'server B saved and is clean');
	} finally {
		updates.get(server.id)?.resolve();
		updates.get(otherServer.id)?.resolve();
		await flush(0);
		ui.$destroy();
		target.remove();
	}
});

test('a duplicate route list that arrives after typing blocks save and shows the reason', async () => {
	const routes = deferred<{
		routes: Array<{ hostname: string; serverId: string; active: boolean }>;
	}>();
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async () => routingInfo('alpha.example.com'),
		getProxyRoutes: () => routes.promise,
		updateServerRouting: async () => {}
	};
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		const input = hostnameInput(view.target);
		typeInto(input, 'taken.example.com');
		await flush(10);
		assert.equal(
			routing.saveReady?.(),
			true,
			'the duplicate is not known until the route read resolves'
		);

		// The route list arrives after the operator typed a conflicting value.
		routes.resolve({
			routes: [{ hostname: 'taken.example.com', serverId: 'srv-2', active: true }]
		});
		await flush();

		assert.equal(
			routing.saveReady?.(),
			false,
			'the late route list makes the current input unsavable'
		);
		assert.deepEqual(routing.saveEligibility?.(), {
			canSave: false,
			partial: true,
			reason: 'Hostname already in use by another server'
		});
		assert.match(
			view.target.textContent ?? '',
			/Hostname already in use by another server/,
			'the visible reason comes from the same current input/routes decision'
		);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'the late conflict disables every save path');
		}
	} finally {
		routes.resolve({ routes: [] });
		view.destroy();
	}
});

test('an active hostname-only rename stays savable when the route list arrives late', async () => {
	const requests: UpdateRequest[] = [];
	let current = 'alpha.example.com';
	const routes = deferred<{
		routes: Array<{ hostname: string; serverId: string; active: boolean }>;
	}>();
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async () => routingInfo(current),
		getProxyRoutes: () => routes.promise,
		updateServerRouting: async (request: UpdateRequest) => {
			requests.push({ ...request });
			current = request.proxyHostname;
		}
	};
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		typeInto(hostnameInput(view.target), 'renamed.example.com');
		await flush(10);
		assert.equal(routing.saveReady?.(), true, 'the existing listener keeps the rename live');

		// The route list contains this server's old route and another server, but
		// no duplicate of the new name. Own-server routes never conflict.
		routes.resolve({
			routes: [
				{ hostname: 'alpha.example.com', serverId: 'srv-1', active: true },
				{ hostname: 'other.example.com', serverId: 'srv-2', active: true }
			]
		});
		await flush();

		assert.equal(
			routing.saveReady?.(),
			true,
			'the late list does not turn a valid active rename into a blocked mode change'
		);
		assert.deepEqual(
			routing.saveEligibility?.(),
			{ canSave: true, partial: false, reason: '' },
			'the shared bar still sees the whole rename as immediately writable'
		);
		assert.doesNotMatch(view.target.textContent ?? '', /Stop the server before saving/);

		await routing.save();
		assert.deepEqual(requests, [
			{ serverId: 'srv-1', proxyHostname: 'renamed.example.com', requireStopped: true }
		]);
		assert.equal(
			hostnameInput(view.target).value,
			'renamed.example.com',
			'the saved hostname survives the post-save refresh'
		);
		assert.equal(routing.isDirty(), false);
	} finally {
		routes.resolve({ routes: [] });
		view.destroy();
	}
});

test('a delayed conflict for a submitted hostname does not block a newer draft', async () => {
	const updates = [deferred<void>(), deferred<void>()];
	const requests: UpdateRequest[] = [];
	let current = 'alpha.example.com';
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async () => routingInfo(current),
		getProxyRoutes: async () => ({ routes: [] }),
		updateServerRouting: async (request: UpdateRequest) => {
			requests.push({ ...request });
			await updates[requests.length - 1].promise;
			current = request.proxyHostname;
		}
	};
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		const input = hostnameInput(view.target);

		typeInto(input, 'first.example.com');
		await flush(10);
		saveButton(view.target).click();
		await flush(10);
		assert.equal(requests.length, 1, 'the first draft was submitted');
		assert.equal(requests[0].proxyHostname, 'first.example.com');

		// A different, newer draft replaces the one that is still in flight.
		typeInto(input, 'second.example.com');
		await flush(10);
		assert.equal(routing.saveReady?.(), true, 'the newer draft is locally valid');

		// The server refuses only the already-submitted first draft.
		updates[0].reject(
			Object.assign(new Error('[already_exists] hostname "first.example.com" is already in use'), {
				__rpcToasted: true
			})
		);
		await flush();

		assert.equal(input.value, 'second.example.com', 'the newer draft stays visible');
		assert.equal(
			input.getAttribute('aria-invalid'),
			null,
			'the stale conflict does not invalidate the newer draft'
		);
		assert.doesNotMatch(
			view.target.textContent ?? '',
			/Hostname already in use by another server/,
			'the stale conflict does not surface against the newer draft'
		);
		assert.equal(routing.saveReady?.(), true, 'the newer draft is still savable');
		assert.deepEqual(
			routing.saveEligibility?.(),
			{ canSave: true, partial: false, reason: '' },
			'the shared bar sees the newer draft as wholly writable'
		);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, false, 'the stale conflict does not disable save');
		}

		saveButton(view.target).click();
		await flush(10);
		assert.equal(requests.length, 2, 'the newer draft reaches the RPC');
		assert.equal(requests[1].proxyHostname, 'second.example.com');

		updates[1].resolve();
		await flush();
		assert.equal(routing.isDirty(), false, 'the newer draft saves cleanly');
		assert.equal(
			hostnameInput(view.target).value,
			'second.example.com',
			'the saved hostname survives the post-save refresh'
		);
		assert.deepEqual(successToasts, ['Routing configuration saved']);
	} finally {
		updates[0].resolve();
		updates[1].resolve();
		view.destroy();
	}
});

test('a conflict refusal for the current draft stays on the field with focus', async () => {
	const update = deferred<void>();
	(rpcClient as unknown as { proxy: Record<string, unknown> }).proxy = {
		getServerRouting: async () => routingInfo('alpha.example.com'),
		getProxyRoutes: async () => ({ routes: [] }),
		updateServerRouting: () => update.promise
	};
	const view = mountUi(runningServer);

	try {
		await flush();
		const routing = get(dirtySectionEntries).find((entry) => entry.id === 'routing');
		assert.ok(routing);
		const input = hostnameInput(view.target);

		typeInto(input, 'taken.example.com');
		await flush(10);
		input.focus();
		assert.equal(document.activeElement, input, 'the operator is still in the field');
		saveButton(view.target).click();
		await flush(10);

		update.reject(new Error('[already_exists] hostname "taken.example.com" is already in use'));
		await flush();

		assert.equal(
			input.value,
			'taken.example.com',
			'the refused draft stays live for a retry or undo'
		);
		assert.equal(input.getAttribute('aria-invalid'), 'true');
		assert.equal(
			input.getAttribute('aria-describedby'),
			'routing-save-reason',
			'the field is described by the conflict reason'
		);
		const reason = view.target.querySelector('#routing-save-reason');
		assert.equal(reason?.textContent?.trim(), 'Hostname already in use by another server');
		assert.ok(reason?.closest('.server-tab-header'), 'the reason stays in the header');
		assert.equal(document.activeElement, input, 'the refusal does not move focus out of the field');
		assert.equal(routing.saveReady?.(), false, 'the refused current draft is not savable');
		assert.deepEqual(
			routing.saveEligibility?.(),
			{
				canSave: false,
				partial: true,
				reason: 'Hostname already in use by another server'
			},
			'the shared bar labels the current draft as partially blocked'
		);
		for (const button of saveButtons(view.target)) {
			assert.equal(button.disabled, true, 'the current conflict disables every save path');
		}
	} finally {
		update.resolve();
		view.destroy();
	}
});

test('a restart-only routing change schedules into the open batch without claiming a live save', async () => {
	const proxy = installProxy({ hostname: 'alpha.example.com', listenerId: '' });
	const scheduled = installScheduledBatch();
	await loadScheduledBatch('srv-1');
	const view = mountUi(runningServer);

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, 'beta.example.com');
		await flush(10);
		const scheduleButtons = buttonsNamed(view.target, 'Schedule for Next Restart');
		assert.equal(
			scheduleButtons.length,
			2,
			'both the header and card actions offer the scheduled path'
		);
		assert.equal(
			buttonsNamed(view.target, 'Save Changes').length,
			0,
			'the live save is not offered before the listener exists'
		);

		scheduleButtons[0].click();
		await flush();

		assert.equal(proxy.requests.length, 0, 'no live update is attempted');
		assert.equal(proxy.stageRequests.length, 1, 'the change is staged once');
		assert.equal(proxy.stageRequests[0].serverId, 'srv-1');
		assert.equal(proxy.stageRequests[0].proxyHostname, 'beta.example.com');
		assert.equal(proxy.stageRequests[0].proxyListenerId, '');
		assert.equal(proxy.stageRequests[0].expectedBatchId, 'batch-1', 'the reviewed batch is pinned');
		assert.equal(proxy.stageRequests[0].expectedBatchRevision, 7n, 'the revision is pinned');
		assert.ok(scheduled.reads.length >= 2, 'the batch is reloaded after staging');
		assert.ok(
			successToasts.some((message) => message.includes('live route is unchanged')),
			'the confirmation says the live route did not change'
		);
		assert.equal(
			input.value,
			'alpha.example.com',
			'the field returns to the live baseline until the restart applies'
		);
	} finally {
		view.destroy();
	}
});

test('a staging conflict refusal stays on the hostname field and reports failure', async () => {
	const proxy = installProxy({
		hostname: 'alpha.example.com',
		listenerId: '',
		stage: async () => {
			throw new Error('[already_exists] hostname "taken.example.com" is already in use');
		}
	});
	installScheduledBatch();
	await loadScheduledBatch('srv-1');
	const view = mountUi(runningServer);

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, 'taken.example.com');
		await flush(10);
		buttonsNamed(view.target, 'Schedule for Next Restart')[0].click();
		await flush();

		assert.equal(proxy.stageRequests.length, 1);
		assert.equal(proxy.requests.length, 0, 'a refused schedule never becomes a live save');
		assert.equal(input.getAttribute('aria-invalid'), 'true');
		assert.equal(
			view.target.querySelector('#routing-save-reason')?.textContent?.trim(),
			'Hostname already in use by another server'
		);
		assert.equal(
			input.value,
			'taken.example.com',
			'the refused draft stays in the field for correction'
		);
		assert.equal(successToasts.length, 0, 'a refusal is never reported as success');
	} finally {
		view.destroy();
	}
});

test('a live save whose listener did not change reports that failure instead of success', async () => {
	const listenerFailure = new Error(
		'proxy listener did not report a route for "beta.example.com" on listener primary'
	);
	installProxy({
		hostname: 'alpha.example.com',
		update: async () => {
			throw listenerFailure;
		}
	});
	const view = mountUi();

	try {
		await flush();
		const input = hostnameInput(view.target);
		typeInto(input, 'beta.example.com');
		await flush(10);
		saveButton(view.target).click();
		await flush();

		assert.ok(
			toasts.some((message) => message === listenerFailure.message),
			'the listener refusal is shown verbatim'
		);
		assert.equal(successToasts.length, 0, 'the route change is not claimed as saved');
		assert.equal(input.value, 'beta.example.com', 'the unapplied draft remains for retry');
	} finally {
		view.destroy();
	}
});

test('changing the hostname shows the inline dirty indicator with the correct count', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		assert.equal(
			view.target.querySelector('.server-tab-title-row span'),
			null,
			'a clean section shows no dirty indicator'
		);

		typeInto(hostnameInput(view.target), 'beta.example.com');
		await flush(10);

		const chip = view.target.querySelector('.server-tab-title-row span');
		assert.ok(chip, 'a changed hostname shows the dirty indicator');
		assert.equal(chip.textContent?.trim(), '1 unsaved change');
		assert.match(view.target.textContent ?? '', /1 unsaved change/);
	} finally {
		view.destroy();
	}
});

test('reverting the hostname clears the inline dirty indicator', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		typeInto(hostnameInput(view.target), 'beta.example.com');
		await flush(10);
		assert.ok(view.target.querySelector('.server-tab-title-row span'));

		typeInto(hostnameInput(view.target), 'alpha.example.com');
		await flush(10);
		assert.equal(
			view.target.querySelector('.server-tab-title-row span'),
			null,
			'reverting the edit clears the dirty indicator'
		);
	} finally {
		view.destroy();
	}
});

test('saving clears the inline dirty indicator', async () => {
	installProxy({ hostname: 'alpha.example.com' });
	const view = mountUi();

	try {
		await flush();
		typeInto(hostnameInput(view.target), 'beta.example.com');
		await flush(10);
		assert.ok(view.target.querySelector('.server-tab-title-row span'));

		saveButton(view.target).click();
		await flush();
		assert.equal(
			view.target.querySelector('.server-tab-title-row span'),
			null,
			'saving clears the dirty indicator'
		);
	} finally {
		view.destroy();
	}
});
