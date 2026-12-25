// SPDX-License-Identifier: MPL-2.0
// A direct `?tab=` deep link activates the panel but must bring it into view
// once; an ordinary tab click must keep the visitor's scroll position and must
// never move focus into the panel.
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
import { ListBackupsResponseSchema } from '$lib/proto/carbonpanel/v1/backup_pb';
import '../../../test/dom-setup.mjs';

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

let pageUrl = new URL('http://localhost/servers/srv-run?tab=backups');
mock.module('$app/state', () => ({
	page: {
		get url() {
			return pageUrl;
		},
		params: { id: 'srv-run' },
		data: {},
		state: {}
	}
}));
mock.module('svelte-sonner', () => ({
	toast: {
		success: () => {},
		error: () => {},
		info: () => {},
		warning: () => {},
		message: () => {},
		loading: () => {},
		dismiss: () => {},
		promise: () => {}
	}
}));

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
		perform: () => Promise.resolve({ kind: 'applied' })
	}
}));

const { mount, unmount } = await import('svelte');
const { rpcClient } = await import('$lib/api/rpc-client');
const { displayPreferences } = await import('$lib/display-preferences.svelte');
const { default: ServerDetailPage } = await import('./[id]/+page.svelte');

const originalProxyGetProxyStatus = rpcClient.proxy.getProxyStatus;
const originalNodeListNodes = rpcClient.node.listNodes;
const originalListBackups = rpcClient.backup.listBackups;
const originalMinecraft = {
	getMinecraftVersions: rpcClient.minecraft.getMinecraftVersions,
	getModLoaders: rpcClient.minecraft.getModLoaders,
	getDockerImages: rpcClient.minecraft.getDockerImages
};
rpcClient.proxy.getProxyStatus = async () =>
	create(GetProxyStatusResponseSchema, { enabled: false, baseUrl: '' });
rpcClient.node.listNodes = async () => create(ListNodesResponseSchema, { nodes: [] });
rpcClient.backup.listBackups = async () => create(ListBackupsResponseSchema, { backups: [] });
rpcClient.minecraft.getMinecraftVersions = async () =>
	create(GetMinecraftVersionsResponseSchema, { versions: [], latest: '1.21.1' });
rpcClient.minecraft.getModLoaders = async () =>
	create(GetModLoadersResponseSchema, { modloaders: [] });
rpcClient.minecraft.getDockerImages = async () =>
	create(GetDockerImagesResponseSchema, { images: [] });
displayPreferences.setMetricsExpanded(false);

const scrollCalls: HTMLElement[] = [];
const originalScrollIntoView = Element.prototype.scrollIntoView;
Element.prototype.scrollIntoView = function scrollIntoViewStub(this: Element) {
	scrollCalls.push(this as HTMLElement);
};

const flush = async (ms = 120) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

let mounted: ReturnType<typeof mount> | null = null;
let target: HTMLElement | null = null;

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
	scrollCalls.length = 0;
	document.documentElement.style.removeProperty('--carbon-control-md');
});

after(() => {
	mock.module('$lib/stores/servers', () => originalStoresModule);
	rpcClient.proxy.getProxyStatus = originalProxyGetProxyStatus;
	rpcClient.node.listNodes = originalNodeListNodes;
	rpcClient.backup.listBackups = originalListBackups;
	rpcClient.minecraft.getMinecraftVersions = originalMinecraft.getMinecraftVersions;
	rpcClient.minecraft.getModLoaders = originalMinecraft.getModLoaders;
	rpcClient.minecraft.getDockerImages = originalMinecraft.getDockerImages;
	if (originalScrollIntoView) Element.prototype.scrollIntoView = originalScrollIntoView;
	else Reflect.deleteProperty(Element.prototype, 'scrollIntoView');
});

test('a ?tab deep link scrolls the activated panel into view once', async () => {
	pageUrl = new URL('http://localhost/servers/srv-run?tab=backups');
	// Happy DOM has no layout engine, so the sticky bar's measured height is not
	// available here. Supply the design token the bar consumes and assert the
	// declared offset contract: one control row plus the bar's 1px border.
	document.documentElement.style.setProperty('--carbon-control-md', '2.5rem');
	const root = await mountPage();

	assert.ok(root.querySelector('[data-carbon-tabs]'), 'the sticky tab bar renders above the panel');
	const panel = root.querySelector<HTMLElement>('#server-detail-tabs-panel-backups');
	assert.ok(panel, 'the deep-linked panel renders');
	assert.equal(panel.hasAttribute('hidden'), false, 'the deep-linked panel is active');
	assert.equal(
		getComputedStyle(panel).scrollMarginTop,
		'calc(2.5rem + 1px)',
		'the panel reserves the sticky tab bar height so its header stays visible'
	);
	assert.deepEqual(
		scrollCalls.map((element) => element.id),
		['server-detail-tabs-panel-backups'],
		'the active panel is scrolled into view exactly once'
	);
	assert.notEqual(document.activeElement, panel, 'the deep link does not steal focus');

	await flush();
	assert.equal(scrollCalls.length, 1, 'no repeated scroll follows the first activation');
});

test('an ordinary tab click keeps the current scroll position and focus', async () => {
	pageUrl = new URL('http://localhost/servers/srv-run');
	const root = await mountPage();

	const tab = root.querySelector<HTMLButtonElement>('#server-detail-tabs-tab-backups');
	assert.ok(tab, 'the backups tab renders');
	tab.click();
	await flush();

	const panel = root.querySelector<HTMLElement>('#server-detail-tabs-panel-backups');
	assert.ok(panel, 'the clicked panel renders');
	assert.equal(panel.hasAttribute('hidden'), false, 'the clicked panel is active');
	assert.deepEqual(scrollCalls, [], 'an ordinary click must not change the scroll position');
	assert.notEqual(
		document.activeElement,
		panel,
		'an ordinary click never moves focus into the panel'
	);
});
