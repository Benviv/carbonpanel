// SPDX-License-Identifier: MPL-2.0
// OSS-547: the server view mounts its tab panel only after the scheduled-batch
// read settles, so a `?tab=` deep link on a slow RPC must wait for that gate
// instead of burning the tracker's 1s mount retry before the panel exists.
// This test holds `config.getUpdateBatch` open past that cap and releases it
// afterwards: the panel appears and is scrolled exactly once only if the
// deep-link effect re-runs when the batch flips ready.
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
import {
	ConfigApplyWindow,
	GetUpdateBatchRequestSchema,
	GetUpdateBatchResponseSchema,
	type GetUpdateBatchResponse
} from '$lib/proto/carbonpanel/v1/config_pb';
import '../../../test/dom-setup.mjs';

const SERVER_ID = 'srv-late-batch';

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

let pageUrl = new URL(`http://localhost/servers/${SERVER_ID}?tab=backups`);
mock.module('$app/state', () => ({
	page: {
		get url() {
			return pageUrl;
		},
		params: { id: SERVER_ID },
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
	id: SERVER_ID,
	name: 'Late batch',
	description: 'A server whose batch read is slow',
	createdAt: { seconds: 1n, nanos: 0 },
	status: ServerStatus.RUNNING,
	modLoader: ModLoader.VANILLA,
	containerId: 'container-late',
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
const originalGetUpdateBatch = rpcClient.config.getUpdateBatch;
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

// Hold the batch read open until the test releases it, so the panel gate stays
// closed well past the deep-link tracker's 1s mount retry.
let resolveBatch!: (batch: GetUpdateBatchResponse) => void;
let batchCalls = 0;
const pendingBatch = new Promise<GetUpdateBatchResponse>((resolve) => {
	resolveBatch = resolve;
});
rpcClient.config.getUpdateBatch = (request) => {
	batchCalls += 1;
	assert.equal(
		create(GetUpdateBatchRequestSchema, request).serverId,
		SERVER_ID,
		'the page reads the current server batch'
	);
	return pendingBatch;
};

const closedBatch = () =>
	create(GetUpdateBatchResponseSchema, { open: false, window: ConfigApplyWindow.NEXT_RESTART });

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
	rpcClient.config.getUpdateBatch = originalGetUpdateBatch;
	rpcClient.minecraft.getMinecraftVersions = originalMinecraft.getMinecraftVersions;
	rpcClient.minecraft.getModLoaders = originalMinecraft.getModLoaders;
	rpcClient.minecraft.getDockerImages = originalMinecraft.getDockerImages;
	if (originalScrollIntoView) Element.prototype.scrollIntoView = originalScrollIntoView;
	else Reflect.deleteProperty(Element.prototype, 'scrollIntoView');
});

test('a deep link waits for a late scheduled batch before scrolling', async () => {
	pageUrl = new URL(`http://localhost/servers/${SERVER_ID}?tab=backups`);
	document.documentElement.style.setProperty('--carbon-control-md', '2.5rem');
	const root = await mountPage();

	assert.ok(batchCalls >= 1, 'the page started its scheduled-batch read');
	assert.equal(
		root.querySelector('#server-detail-tabs-panel-backups'),
		null,
		'the panel is gated while the batch read is pending'
	);
	assert.equal(scrollCalls.length, 0, 'nothing scrolls before the panel exists');

	// Stay past the tracker's 1s mount-retry cap with the read still pending.
	// Pre-fix, the effect had already given up and marked itself settled here.
	await flush(1200);
	assert.equal(
		root.querySelector('#server-detail-tabs-panel-backups'),
		null,
		'the panel is still gated by the unresolved batch read'
	);
	assert.equal(scrollCalls.length, 0, 'the deep link does not scroll at the loading skeleton');

	resolveBatch(closedBatch());
	await flush(250);

	const panel = root.querySelector<HTMLElement>('#server-detail-tabs-panel-backups');
	assert.ok(panel, 'the deep-linked panel renders once the batch read settles');
	assert.equal(panel.hasAttribute('hidden'), false, 'the deep-linked panel is active');
	assert.deepEqual(
		scrollCalls.map((element) => element.id),
		['server-detail-tabs-panel-backups'],
		'the panel is scrolled into view exactly once after the late batch resolves'
	);

	await flush(250);
	assert.equal(scrollCalls.length, 1, 'no second tracker or repeated scroll follows');
});
