// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the server Modules tab: RPC failures the interceptor
// already toasted must not add a second component toast, while unmarked
// failures still produce exactly one. The same guard covers listing loads,
// template loads and module actions.
import test, { afterEach } from 'node:test';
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
	page: { url: new URL('http://localhost/servers/srv-1'), params: { id: 'srv-1' }, data: {} }
}));

const errorToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: () => {}
	}
}));

const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');

// The edit/log/template dialogs have their own seams; this test exercises the
// tab's list and action call sites without mounting them.
mock.module('./ModuleDialog.svelte', () => ({ default: () => null }));
mock.module('./ModuleLogsDialog.svelte', () => ({ default: () => null }));
mock.module('./ModuleTemplateCreateDialog.svelte', () => ({ default: () => null }));

const { rpcClient } = await import('$lib/api/rpc-client');
const originalModuleClient = rpcClient.module;
afterEach(() => {
	errorToasts.length = 0;
	(rpcClient as unknown as { module: typeof originalModuleClient }).module = originalModuleClient;
});
const { ModuleSchema, ModuleStatus } = await import('$lib/proto/carbonpanel/v1/module_pb');
const { ServerSchema, ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ServerModules } = await import('./ServerModules.svelte');

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function taggedError(message: string): Error {
	return Object.assign(new Error(message), { __rpcToasted: true });
}

type ModuleClient = {
	listModules: (
		request?: { serverId: string },
		options?: unknown
	) => Promise<{ modules: unknown[] }>;
	listModuleTemplates: () => Promise<{ templates: unknown[] }>;
	getResolvedAliases: () => Promise<{ aliases: Record<string, string> }>;
	startModule: () => Promise<unknown>;
	stopModule: () => Promise<unknown>;
	restartModule: () => Promise<unknown>;
	deleteModule: () => Promise<unknown>;
};

const runningModule = create(ModuleSchema, {
	id: 'mod-1',
	name: 'Map renderer',
	serverId: 'srv-1',
	serverName: 'survival',
	templateName: 'bluemap',
	status: ModuleStatus.RUNNING
});

function stubModuleClient(overrides: Partial<ModuleClient> = {}): ModuleClient {
	const stub: ModuleClient = {
		listModules: async () => ({ modules: [runningModule] }),
		listModuleTemplates: async () => ({ templates: [] }),
		getResolvedAliases: async () => ({ aliases: {} }),
		startModule: async () => ({}),
		stopModule: async () => ({}),
		restartModule: async () => ({}),
		deleteModule: async () => ({}),
		...overrides
	};
	(rpcClient as unknown as { module: ModuleClient }).module = stub;
	return stub;
}

const server = create(ServerSchema, {
	id: 'srv-1',
	name: 'survival',
	containerId: 'container-1',
	status: ServerStatus.RUNNING
});

function mountUi() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerModules as never, { target, props: { server, active: true } });
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function clickByLabel(target: HTMLElement, label: string): void {
	const button = target.querySelector(`[aria-label="${label}"]`) as HTMLButtonElement | null;
	assert.ok(button, `the tab exposes the ${label} action`);
	button.click();
}

function serverWith(id: string, name: string) {
	return create(ServerSchema, {
		id,
		name,
		containerId: `container-${id}`,
		status: ServerStatus.RUNNING
	});
}

function deferred<T>() {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
}

function mountModules(initialServer: ReturnType<typeof serverWith>) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = createClassComponent({
		component: ServerModules as never,
		target,
		props: { server: initialServer, active: true }
	}) as unknown as {
		$set: (props: Record<string, unknown>) => void;
		$destroy: () => void;
	};
	let destroyed = false;
	return {
		target,
		setServer(next: ReturnType<typeof serverWith>) {
			instance.$set({ server: next });
		},
		unmount() {
			if (destroyed) return;
			destroyed = true;
			instance.$destroy();
			target.remove();
		}
	};
}

function moduleWith(id: string, name: string, serverId: string) {
	return create(ModuleSchema, {
		id,
		name,
		serverId,
		serverName: serverId,
		templateName: 'demo',
		status: ModuleStatus.RUNNING
	});
}

function spinnerCount(target: HTMLElement): number {
	return target.querySelectorAll('.animate-spin').length;
}

// Capture the tab's polling timer so a test can run the 5s silent poll on
// demand instead of waiting for it.
function capturePolling() {
	const callbacks: Array<() => void> = [];
	const originalSetInterval = globalThis.setInterval;
	const originalClearInterval = globalThis.clearInterval;
	globalThis.setInterval = ((callback: TimerHandler) => {
		if (typeof callback === 'function') callbacks.push(callback as () => void);
		return 1 as unknown as ReturnType<typeof setInterval>;
	}) as unknown as typeof setInterval;
	globalThis.clearInterval = (() => {}) as unknown as typeof clearInterval;
	return {
		fire() {
			for (const callback of callbacks) callback();
		},
		restore() {
			globalThis.setInterval = originalSetInterval;
			globalThis.clearInterval = originalClearInterval;
		}
	};
}

test('a tagged module action failure adds no component toast', async () => {
	stubModuleClient({
		stopModule: async () => {
			throw taggedError('Stop rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickByLabel(ui.target, 'Stop module');
		await flush();
		assert.deepEqual(errorToasts, [], 'the interceptor toast is the only one');
	} finally {
		ui.unmount();
	}
});

test('an unmarked module action failure produces exactly one component toast', async () => {
	stubModuleClient({
		stopModule: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickByLabel(ui.target, 'Stop module');
		await flush();
		assert.deepEqual(errorToasts, ['Failed to stop module: plain failure']);
	} finally {
		ui.unmount();
	}
});

test('a stale module failure for the previous server cannot set the new error state', async () => {
	const pending = new Map<string, ReturnType<typeof deferred<{ modules: unknown[] }>>>();
	stubModuleClient({
		listModules: (request) => {
			const next = deferred<{ modules: unknown[] }>();
			pending.set(request?.serverId ?? '', next);
			return next.promise;
		}
	});

	const ui = mountModules(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		assert.equal(pending.has('server-a'), true, "A's listing is in flight");

		ui.setServer(serverWith('server-b', 'Beta'));
		await flush();
		assert.equal(pending.has('server-b'), true, "B's listing starts after the switch");
		pending.get('server-b')?.resolve({ modules: [] });
		await flush();

		pending.get('server-a')?.reject(new Error('server A module listing failed'));
		await flush();

		assert.deepEqual(errorToasts, [], 'the obsolete failure must not toast');
		assert.doesNotMatch(
			ui.target.textContent ?? '',
			/Couldn't load modules/,
			'the obsolete failure must not set the new server error state'
		);
		assert.match(
			ui.target.textContent ?? '',
			/No modules attached to this server/,
			"B's empty result stays rendered"
		);
	} finally {
		ui.unmount();
	}
});

test('a stale module success for the previous server cannot overwrite the new list', async () => {
	const pending = new Map<string, ReturnType<typeof deferred<{ modules: unknown[] }>>>();
	stubModuleClient({
		listModules: (request) => {
			const next = deferred<{ modules: unknown[] }>();
			pending.set(request?.serverId ?? '', next);
			return next.promise;
		}
	});

	const ui = mountModules(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		assert.equal(pending.has('server-a'), true, "A's listing is in flight");

		ui.setServer(serverWith('server-b', 'Beta'));
		await flush();
		assert.equal(pending.has('server-b'), true, "B's listing starts after the switch");
		pending.get('server-b')?.resolve({ modules: [moduleWith('mod-b', 'Beta Module', 'server-b')] });
		await flush();
		assert.match(ui.target.textContent ?? '', /Beta Module/, "B's listing renders");

		pending
			.get('server-a')
			?.resolve({ modules: [moduleWith('mod-a', 'Alpha Module', 'server-a')] });
		await flush();

		assert.match(ui.target.textContent ?? '', /Beta Module/, "B's rows stay put");
		assert.doesNotMatch(
			ui.target.textContent ?? '',
			/Alpha Module/,
			"the obsolete success must not replace B's rows"
		);
		assert.equal(spinnerCount(ui.target), 0, 'loading is driven by the current listing');
	} finally {
		ui.unmount();
	}
});

test('a silent poll that resolves before the in-flight load releases the spinner', async () => {
	const calls: Array<{
		silent: boolean;
		deferred: ReturnType<typeof deferred<{ modules: unknown[] }>>;
	}> = [];
	stubModuleClient({
		listModules: (_request, options) => {
			const next = deferred<{ modules: unknown[] }>();
			calls.push({ silent: options !== undefined, deferred: next });
			return next.promise;
		}
	});
	const polling = capturePolling();
	const ui = mountModules(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		assert.equal(calls.length, 1, 'the initial non-silent load is in flight');
		assert.equal(calls[0]?.silent, false);

		polling.fire();
		await flush(10);
		assert.equal(calls.length, 2, 'the interval starts a silent poll');
		assert.equal(calls[1]?.silent, true);

		// The poll is newest, so it renders its rows while the original load is
		// still pending. Its success must not leave the spinner on top of them.
		calls[1]?.deferred.resolve({ modules: [moduleWith('mod-poll', 'Polled Module', 'server-a')] });
		await flush();
		assert.match(ui.target.textContent ?? '', /Polled Module/, 'the polled rows render');
		assert.equal(spinnerCount(ui.target), 0, 'a current silent success ends the spinner');

		// The superseded non-silent response is ignored for rows, but must still
		// release the loading flag it originally set.
		calls[0]?.deferred.resolve({
			modules: [moduleWith('mod-original', 'Original Module', 'server-a')]
		});
		await flush();
		assert.match(ui.target.textContent ?? '', /Polled Module/, 'the fresher polled rows stay');
		assert.doesNotMatch(ui.target.textContent ?? '', /Original Module/);
		assert.equal(spinnerCount(ui.target), 0, 'the stale non-silent finally cannot strand loading');
	} finally {
		ui.unmount();
		polling.restore();
	}
});

test('a silent poll that resolves after the in-flight load keeps the polled rows visible', async () => {
	const calls: Array<{
		silent: boolean;
		deferred: ReturnType<typeof deferred<{ modules: unknown[] }>>;
	}> = [];
	stubModuleClient({
		listModules: (_request, options) => {
			const next = deferred<{ modules: unknown[] }>();
			calls.push({ silent: options !== undefined, deferred: next });
			return next.promise;
		}
	});
	const polling = capturePolling();
	const ui = mountModules(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		polling.fire();
		await flush(10);
		assert.equal(calls.length, 2);
		assert.equal(calls[0]?.silent, false);
		assert.equal(calls[1]?.silent, true);

		// The non-silent response has already been superseded by the poll token;
		// finishing it first must not render stale rows or leave loading on.
		calls[0]?.deferred.resolve({
			modules: [moduleWith('mod-original', 'Original Module', 'server-a')]
		});
		await flush();
		assert.equal(spinnerCount(ui.target), 0, 'the owning non-silent load ends loading');

		calls[1]?.deferred.resolve({ modules: [moduleWith('mod-poll', 'Polled Module', 'server-a')] });
		await flush();
		assert.match(ui.target.textContent ?? '', /Polled Module/, 'the latest poll renders');
		assert.doesNotMatch(ui.target.textContent ?? '', /Original Module/);
		assert.equal(spinnerCount(ui.target), 0, 'a silent success never turns loading back on');
	} finally {
		ui.unmount();
		polling.restore();
	}
});

test('tagged listing and template failures add no component toast', async () => {
	stubModuleClient({
		listModules: async () => {
			throw taggedError('List rejected.');
		},
		listModuleTemplates: async () => {
			throw taggedError('Templates rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, []);
	} finally {
		ui.unmount();
	}
});

test('unmarked listing and template failures each toast once', async () => {
	stubModuleClient({
		listModules: async () => {
			throw new Error('list failure');
		},
		listModuleTemplates: async () => {
			throw new Error('template failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, ['Failed to load modules', 'Failed to load module templates']);
	} finally {
		ui.unmount();
	}
});
