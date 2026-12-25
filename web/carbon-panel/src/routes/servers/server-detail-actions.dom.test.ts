// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for OSS-468: while a lifecycle action is in flight the
// disabled three-dot menu must name the action in visible and announced text,
// and focus must move somewhere meaningful instead of falling to <body>.
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import { create } from '@bufbuild/protobuf';
import { derived, readable } from 'svelte/store';
import {
	GetDockerImagesResponseSchema,
	GetMinecraftVersionsResponseSchema,
	GetModLoadersResponseSchema
} from '$lib/proto/carbonpanel/v1/minecraft_pb';
import { ListNodesResponseSchema } from '$lib/proto/carbonpanel/v1/node_pb';
import { GetProxyStatusResponseSchema } from '$lib/proto/carbonpanel/v1/proxy_pb';
import '../../../test/dom-setup.mjs';

// The route statically imports every tab component, and the console tab pulls
// the resizable primitive. That package only advertises a `svelte` export
// condition, which the Bun test runner does not select, so stub its components;
// the console tab is not mounted in this test.
mock.module('paneforge', () => ({
	Pane: function Pane() {},
	PaneGroup: function PaneGroup() {},
	PaneResizer: function PaneResizer() {}
}));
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
	page: {
		url: new URL('http://localhost/servers/srv-run'),
		params: { id: 'srv-run' },
		data: {},
		state: {}
	}
}));
const toastMessages = {
	success: [] as string[],
	error: [] as string[]
};
mock.module('svelte-sonner', () => ({
	toast: {
		success: (message: unknown) => toastMessages.success.push(String(message)),
		error: (message: unknown) => toastMessages.error.push(String(message)),
		info: () => {},
		warning: () => {},
		message: () => {},
		loading: () => {},
		dismiss: () => {},
		promise: () => {}
	}
}));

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

const selectedActions: Array<{ id: string; action: string }> = [];
let inFlight: Deferred<unknown> | null = null;

const { ServerStatus, ModLoader } = await import('$lib/proto/carbonpanel/v1/common_pb');
const server = {
	id: 'srv-run',
	name: 'Survival',
	description: 'A running server',
	createdAt: { seconds: 1n, nanos: 0 },
	status: ServerStatus.RUNNING,
	modLoader: ModLoader.VANILLA,
	containerId: 'container-1',
	port: 25565,
	maxPlayers: 20,
	memory: 4096,
	playersOnline: 0,
	tps: 20,
	joinObservationKind: 'live',
	resourceEnforcement: undefined
};

const originalStoresModule = { ...(await import('$lib/stores/servers')) };
const serversStore = readable([server]);
mock.module('$lib/stores/servers', () => ({
	serversStore,
	runningServers: derived(serversStore, (entries) =>
		entries.filter((entry) => entry.status === ServerStatus.RUNNING)
	),
	stoppedServers: derived(serversStore, (entries) =>
		entries.filter((entry) => entry.status === ServerStatus.STOPPED)
	),
	pausedServers: derived(serversStore, (entries) =>
		entries.filter((entry) => entry.status === ServerStatus.PAUSED)
	),
	deepsleepServers: derived(serversStore, (entries) =>
		entries.filter((entry) => entry.status === ServerStatus.DEEPSLEEP)
	),
	activitySortedServers: serversStore,
	sortServersByActivity: (entries: unknown[]) => entries,
	serverInventory: {
		watch: () => () => {},
		load: async () => server,
		generation: () => 1
	},
	serverActions: {
		perform: (id: string, action: string) => {
			selectedActions.push({ id, action });
			inFlight = deferred<unknown>();
			return inFlight.promise;
		}
	}
}));

const { mount, unmount } = await import('svelte');
const { rpcClient } = await import('$lib/api/rpc-client');
const { displayPreferences } = await import('$lib/display-preferences.svelte');
const { default: ServerDetailPage } = await import('./[id]/+page.svelte');

// The overview settings panel loads options on mount; keep those calls local so
// the test does not depend on a document URL or print network errors.
const originalProxyGetProxyStatus = rpcClient.proxy.getProxyStatus;
const originalNodeListNodes = rpcClient.node.listNodes;
const originalMinecraft = {
	getMinecraftVersions: rpcClient.minecraft.getMinecraftVersions,
	getModLoaders: rpcClient.minecraft.getModLoaders,
	getDockerImages: rpcClient.minecraft.getDockerImages
};
rpcClient.proxy.getProxyStatus = async () =>
	create(GetProxyStatusResponseSchema, { enabled: false, baseUrl: '' });
rpcClient.node.listNodes = async () => create(ListNodesResponseSchema, { nodes: [] });
rpcClient.minecraft.getMinecraftVersions = async () =>
	create(GetMinecraftVersionsResponseSchema, { versions: [], latest: '1.21.1' });
rpcClient.minecraft.getModLoaders = async () =>
	create(GetModLoadersResponseSchema, { modloaders: [] });
rpcClient.minecraft.getDockerImages = async () =>
	create(GetDockerImagesResponseSchema, { images: [] });
displayPreferences.setMetricsExpanded(false);

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

let mounted: ReturnType<typeof mount> | null = null;
let target: HTMLElement | null = null;

const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
const originalExecCommand = Object.getOwnPropertyDescriptor(document, 'execCommand');

function installClipboard(writeText: (text: string) => Promise<void>) {
	Object.defineProperty(navigator, 'clipboard', {
		configurable: true,
		value: { writeText }
	});
	// The non-secure-context fallback must also fail so the failure case cannot
	// pass by accidentally reporting a successful execCommand copy.
	Object.defineProperty(document, 'execCommand', {
		configurable: true,
		value: () => false
	});
}

function restoreClipboard() {
	if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
	else Reflect.deleteProperty(navigator, 'clipboard');
	if (originalExecCommand) Object.defineProperty(document, 'execCommand', originalExecCommand);
	else Reflect.deleteProperty(document, 'execCommand');
}

async function mountPage() {
	target = document.createElement('div');
	document.body.appendChild(target);
	mounted = mount(ServerDetailPage, { target });
	await flush();
	return target;
}

afterEach(async () => {
	if (mounted) {
		await unmount(mounted);
		mounted = null;
	}
	target?.remove();
	target = null;
	inFlight = null;
	selectedActions.length = 0;
	toastMessages.success.length = 0;
	toastMessages.error.length = 0;
	restoreClipboard();
});

after(() => {
	mock.module('$lib/stores/servers', () => originalStoresModule);
	rpcClient.proxy.getProxyStatus = originalProxyGetProxyStatus;
	rpcClient.node.listNodes = originalNodeListNodes;
	rpcClient.minecraft.getMinecraftVersions = originalMinecraft.getMinecraftVersions;
	rpcClient.minecraft.getModLoaders = originalMinecraft.getModLoaders;
	rpcClient.minecraft.getDockerImages = originalMinecraft.getDockerImages;
});

async function openMenu(root: HTMLElement): Promise<void> {
	const trigger = root.querySelector<HTMLButtonElement>('button[aria-label="More server actions"]');
	assert.ok(trigger, 'the three-dot trigger must render');
	trigger.click();
	await flush();
}

function menuItem(name: string): HTMLElement {
	const item = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find(
		(element) => element.textContent?.trim() === name
	);
	assert.ok(item, `${name} menu item must render`);
	return item;
}

async function startAction(name: string): Promise<HTMLElement> {
	const root = await mountPage();
	await openMenu(root);
	menuItem(name).click();
	await flush();
	return root;
}

for (const [menuLabel, expectedCopy, expectedStatusTitle, expectedAction] of [
	['Freeze Server', /Freezing server…/, 'Freezing server in progress', 'pause'],
	['Deep Sleep', /Deep sleep…/, 'Deep sleep in progress', 'deepsleep']
] as const) {
	test(`${menuLabel} exposes an in-flight status and moves focus to it`, async () => {
		const root = await startAction(menuLabel);
		const trigger = root.querySelector<HTMLButtonElement>(
			'button[aria-label="More server actions"]'
		);
		assert.ok(trigger, 'the trigger must stay mounted while the action runs');
		const status = root.querySelector<HTMLElement>('[data-testid="server-action-status"]');
		assert.ok(status, 'an in-flight status region must render');

		// The request itself is unchanged and only issued once.
		assert.deepEqual(selectedActions, [{ id: 'srv-run', action: expectedAction }]);
		assert.equal(trigger.disabled, true, 'the trigger is disabled while in flight');
		assert.equal(status.getAttribute('role'), 'status');
		assert.equal(status.getAttribute('aria-live'), 'polite');
		assert.match(status.textContent?.trim() ?? '', expectedCopy);
		assert.equal(status.classList.contains('sr-only'), false, 'the status must be visible');
		assert.equal(status.getAttribute('tabindex'), '-1', 'the status can receive focus');
		assert.equal(
			trigger.getAttribute('aria-describedby'),
			status.id,
			'the disabled trigger must reference the in-flight description'
		);
		assert.equal(trigger.getAttribute('title'), expectedStatusTitle);
		assert.equal(
			document.activeElement,
			status,
			'focus must move to the in-flight status, not <body>'
		);
	});
}

test('completing the action clears the status and returns focus to the trigger', async () => {
	const root = await startAction('Freeze Server');
	const status = root.querySelector<HTMLElement>('[data-testid="server-action-status"]');
	assert.ok(status, 'the in-flight status region must render');
	assert.equal(document.activeElement, status);

	inFlight?.resolve({ kind: 'applied' });
	await flush();

	assert.equal(status.textContent?.trim(), '');
	assert.equal(
		document.activeElement,
		root.querySelector('button[aria-label="More server actions"]'),
		'the trigger takes focus back once it is enabled again'
	);
});

test('Copy Address claims success only after the clipboard write resolves', async () => {
	const writes: string[] = [];
	let release!: () => void;
	installClipboard(
		(text) =>
			new Promise<void>((resolve) => {
				writes.push(text);
				release = resolve;
			})
	);

	const root = await mountPage();
	await openMenu(root);
	menuItem('Copy Address').click();
	await flush();

	assert.deepEqual(writes, ['localhost:25565'], 'the connection address is copied');
	assert.deepEqual(
		toastMessages.success,
		[],
		'no success toast may appear while the clipboard write is still pending'
	);
	assert.deepEqual(toastMessages.error, []);

	release();
	await flush();
	assert.deepEqual(toastMessages.success, ['Address copied to clipboard']);
	assert.deepEqual(toastMessages.error, []);
});

test('Copy Address reports failure and never claims success when access is denied', async () => {
	installClipboard(async () => {
		throw new DOMException('clipboard access denied', 'NotAllowedError');
	});

	const root = await mountPage();
	await openMenu(root);
	menuItem('Copy Address').click();
	await flush();

	assert.deepEqual(toastMessages.success, [], 'a denied copy must not claim success');
	assert.equal(toastMessages.error.length, 1, 'the refusal is reported once');
	assert.match(toastMessages.error[0] ?? '', /copy/i);
});
