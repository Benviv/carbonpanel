// SPDX-License-Identifier: MPL-2.0
// Route-level placement proof for the compact scheduled-update dashboard card:
// it sits at the top of the server view outside the runtime metrics grid and
// tab panels, survives tab switches, and with no batch stays hidden without an
// empty placeholder. Resource telemetry returns to the runtime grid beside
// Engine specs, and the runtime disclosure is the always-visible focus anchor.
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import { create } from '@bufbuild/protobuf';
import { derived, writable } from 'svelte/store';
import {
	GetDockerImagesResponseSchema,
	GetLoaderVersionsResponseSchema,
	GetMinecraftVersionsResponseSchema,
	GetModLoadersResponseSchema
} from '$lib/proto/carbonpanel/v1/minecraft_pb';
import { ListNodesResponseSchema } from '$lib/proto/carbonpanel/v1/node_pb';
import { GetProxyStatusResponseSchema } from '$lib/proto/carbonpanel/v1/proxy_pb';
import { ConfigApplyWindow } from '$lib/proto/carbonpanel/v1/config_pb';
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
mock.module('$app/state', () => ({
	page: {
		url: new URL('http://localhost/servers/srv-dash'),
		params: { id: 'srv-dash' },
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
	id: 'srv-dash',
	name: 'Dashboard',
	description: 'Scheduled card placement',
	createdAt: { seconds: 1n, nanos: 0 },
	status: ServerStatus.STOPPED,
	modLoader: ModLoader.VANILLA,
	containerId: 'container-1',
	port: 25565,
	maxPlayers: 20,
	memory: 4096,
	playersOnline: 0,
	tps: 0,
	joinObservationKind: 'live',
	resourceEnforcement: undefined
};

const originalStoresModule = { ...(await import('$lib/stores/servers')) };
const serversStore = writable([server]);
mock.module('$lib/stores/servers', () => ({
	serversStore,
	runningServers: derived(serversStore, () => []),
	stoppedServers: derived(serversStore, (entries) => entries),
	pausedServers: derived(serversStore, () => []),
	deepsleepServers: derived(serversStore, () => []),
	activitySortedServers: serversStore,
	sortServersByActivity: (entries: unknown[]) => entries,
	serverInventory: {
		watch: () => () => {},
		load: async () => server,
		generation: () => 1
	},
	serverActions: { perform: async () => ({ kind: 'applied' }) }
}));

const { mount, unmount } = await import('svelte');
const { rpcClient } = await import('$lib/api/rpc-client');
const { displayPreferences } = await import('$lib/display-preferences.svelte');
const { loadScheduledBatch, resetScheduledBatch } = await import('$lib/stores/scheduled-batch');
const { default: ServerDetailPage } = await import('./[id]/+page.svelte');

let batchMode: 'open' | 'closed' | 'error' = 'open';
const originalConfig = rpcClient.config;
const originalProxyGetProxyStatus = rpcClient.proxy.getProxyStatus;
const originalNodeListNodes = rpcClient.node.listNodes;
const originalMinecraft = {
	getMinecraftVersions: rpcClient.minecraft.getMinecraftVersions,
	getModLoaders: rpcClient.minecraft.getModLoaders,
	getDockerImages: rpcClient.minecraft.getDockerImages,
	getLoaderVersions: rpcClient.minecraft.getLoaderVersions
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
rpcClient.minecraft.getLoaderVersions = async () =>
	create(GetLoaderVersionsResponseSchema, { versions: [] });
(rpcClient as unknown as { config: Record<string, unknown> }).config = {
	getServerConfig: async () => ({ categories: [] }),
	getUpdateBatch: async () => {
		if (batchMode === 'error') throw new Error('batch read unavailable');
		if (batchMode === 'closed') {
			return {
				open: false,
				batchId: '',
				window: ConfigApplyWindow.UNSPECIFIED,
				applyAtUnix: 0n,
				idleMinutes: 0,
				revision: 0n,
				items: []
			};
		}
		const applyAt = BigInt(Math.floor(Date.now() / 1000) + 86_400);
		return {
			open: true,
			batchId: 'batch-1',
			window: ConfigApplyWindow.AT_TIME,
			applyAtUnix: applyAt,
			idleMinutes: 0,
			revision: 1n,
			items: [{ id: 'item-1', kind: 'config', action: 'update', summary: 'config: motd' }]
		};
	},
	updateServerConfig: async () => ({ categories: [] }),
	discardUpdateBatch: async () => {
		batchMode = 'closed';
		return {};
	}
};
displayPreferences.setMetricsExpanded(false);

const flush = async (ms = 100) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

let mounted: ReturnType<typeof mount> | null = null;
let target: HTMLElement | null = null;

async function mountPage() {
	target = document.createElement('div');
	document.body.appendChild(target);
	mounted = mount(ServerDetailPage, { target });
	await flush(160);
	assert.ok(
		target.querySelector('[data-testid="showcase-server-detail"]'),
		'the server route renders'
	);
	return target;
}

afterEach(async () => {
	if (mounted) {
		await unmount(mounted);
		mounted = null;
	}
	target?.remove();
	target = null;
	serversStore.set([server]);
	batchMode = 'open';
	resetScheduledBatch();
});

after(() => {
	mock.module('$lib/stores/servers', () => originalStoresModule);
	(rpcClient as unknown as { config: typeof originalConfig }).config = originalConfig;
	rpcClient.proxy.getProxyStatus = originalProxyGetProxyStatus;
	rpcClient.node.listNodes = originalNodeListNodes;
	rpcClient.minecraft.getMinecraftVersions = originalMinecraft.getMinecraftVersions;
	rpcClient.minecraft.getModLoaders = originalMinecraft.getModLoaders;
	rpcClient.minecraft.getDockerImages = originalMinecraft.getDockerImages;
	rpcClient.minecraft.getLoaderVersions = originalMinecraft.getLoaderVersions;
});

test('the card sits at the top of the server view outside the runtime grid', async () => {
	const root = await mountPage();
	const slot = root.querySelector<HTMLElement>('[data-testid="scheduled-card-slot"]');
	const runtimeGrid = root.querySelector<HTMLElement>('[data-testid="showcase-runtime-tiles"]');
	const toggle = root.querySelector<HTMLElement>('[data-testid="runtime-metrics-toggle"]');
	const card = slot?.querySelector<HTMLElement>('[data-schedule-card]');
	assert.ok(slot, 'the card slot renders');
	assert.ok(runtimeGrid, 'the runtime grid renders');
	assert.ok(toggle, 'the runtime disclosure renders');
	assert.ok(card, 'the scheduled card is in the top slot');
	assert.equal(slot.hidden, false, 'the slot is visible with an open batch');
	assert.match(slot.className, /max-w-xl/, 'the card keeps a compact responsive width');
	assert.equal(runtimeGrid.contains(card), false, 'the card is outside the collapsible grid');
	assert.ok(
		slot.compareDocumentPosition(toggle) & Node.DOCUMENT_POSITION_FOLLOWING,
		'the card precedes the runtime disclosure'
	);
	assert.ok(
		toggle.compareDocumentPosition(runtimeGrid) & Node.DOCUMENT_POSITION_FOLLOWING,
		'the disclosure precedes the grid'
	);
	assert.equal(root.querySelector('[data-testid="scheduled-dashboard-split"]'), null);

	const engineHeading = Array.from(runtimeGrid.querySelectorAll('h2')).find(
		(candidate) => candidate.textContent?.trim() === 'Engine specs'
	);
	const telemetryHeading = runtimeGrid.querySelector<HTMLElement>(
		'[data-testid="resource-telemetry-heading"]'
	);
	assert.ok(engineHeading, 'Engine specs is in the runtime grid');
	assert.ok(telemetryHeading, 'resource telemetry is back in the runtime grid');
	const engineTile = engineHeading.closest<HTMLElement>('div.border');
	const telemetryTile = telemetryHeading.closest<HTMLElement>('div.border');
	assert.ok(engineTile && telemetryTile);
	assert.equal(engineTile.parentElement, runtimeGrid);
	assert.equal(telemetryTile.parentElement, runtimeGrid);
	assert.equal(
		telemetryTile.previousElementSibling,
		engineTile,
		'telemetry sits beside Engine specs in the second row'
	);
	assert.ok(
		engineTile.compareDocumentPosition(telemetryTile) & Node.DOCUMENT_POSITION_FOLLOWING,
		'telemetry follows Engine specs'
	);
	assert.match(card.textContent ?? '', /Scheduled update/);
	assert.match(card.textContent ?? '', /1\s+change waiting/);
	assert.ok(card.textContent?.includes('Apply window'));
	// The dated-at-time fact carries a local timezone with it.
	assert.notEqual(
		card.querySelector('[data-testid="scheduled-window"]')?.textContent?.trim(),
		'Next restart'
	);
	assert.ok(root.querySelector('[data-testid="scheduled-changes"]'));
	assert.equal(
		root.querySelector('[role="tabpanel"] [data-testid="scheduled-changes"]'),
		null,
		'the card is not inside a tab panel'
	);
	assert.equal(
		Array.from(root.querySelectorAll('button')).some(
			(candidate) => candidate.textContent?.trim() === 'Add unsaved changes'
		),
		false,
		'the old Overview add action is gone'
	);
});

test('the card survives tab switches because it is dashboard chrome', async () => {
	const root = await mountPage();
	const configuration = Array.from(root.querySelectorAll<HTMLButtonElement>('[role="tab"]')).find(
		(candidate) => candidate.textContent?.trim() === 'Configuration'
	);
	assert.ok(configuration, 'the configuration tab renders');
	configuration.focus();
	configuration.click();
	await flush(120);
	assert.equal(
		root.querySelector('[role="tab"][aria-selected="true"]')?.textContent?.trim(),
		'Configuration'
	);
	assert.ok(
		root.querySelector('[data-testid="scheduled-changes"]'),
		'the card stays on other tabs'
	);

	const overview = Array.from(root.querySelectorAll<HTMLButtonElement>('[role="tab"]')).find(
		(candidate) => candidate.textContent?.trim() === 'Overview'
	);
	assert.ok(overview);
	overview.click();
	await flush(120);
	assert.ok(
		root.querySelector('[data-testid="scheduled-changes"]'),
		'the card returns with Overview'
	);
	assert.ok(root.querySelector('[data-testid="resource-telemetry-heading"]'));
});

test('no pending batch hides the card without leaving an empty placeholder', async () => {
	batchMode = 'closed';
	const root = await mountPage();
	await loadScheduledBatch(server.id);
	await flush(120);
	const slot = root.querySelector<HTMLElement>('[data-testid="scheduled-card-slot"]');
	const runtimeGrid = root.querySelector<HTMLElement>('[data-testid="showcase-runtime-tiles"]');
	assert.ok(slot, 'the slot stays mounted so the review dialog can survive');
	assert.equal(slot.hidden, true, 'the slot is hidden with no batch');
	assert.equal(slot.querySelector('[data-schedule-card]'), null, 'no card without a batch');
	assert.ok(runtimeGrid);
	assert.ok(
		runtimeGrid.querySelector('[data-testid="resource-telemetry-heading"]'),
		'telemetry keeps its runtime-grid position'
	);
});

test('a read error renders a retry card instead of a stale schedule', async () => {
	batchMode = 'error';
	const root = await mountPage();
	await loadScheduledBatch(server.id);
	await flush(120);
	const slot = root.querySelector<HTMLElement>('[data-testid="scheduled-card-slot"]');
	const card = root.querySelector<HTMLElement>('[data-schedule-card]');
	assert.ok(slot);
	assert.equal(slot.hidden, false, 'a read error keeps the card slot visible');
	assert.ok(card, 'the error keeps a card slot');
	assert.match(card.textContent ?? '', /Could not read the scheduled changes/);
	assert.ok(
		Array.from(card.querySelectorAll('button')).some(
			(candidate) => candidate.textContent?.trim() === 'Retry'
		)
	);
	assert.equal(
		card.querySelector('[data-testid="scheduled-window"]'),
		null,
		'no stale window is shown'
	);
	assert.equal(root.querySelector('[data-testid="scheduled-changes"]'), null);
});

test('the pending card keeps a neutral surface with a subtle warning border', async () => {
	const root = await mountPage();
	const card = root.querySelector<HTMLElement>('[data-testid="scheduled-changes"]');
	assert.ok(card);
	assert.match(card.className, /\bbg-card\b/, 'the card keeps its neutral surface');
	assert.match(
		card.className,
		/\bborder-warning\/50\b/,
		'the pending card uses the Carbon warning border token'
	);
	assert.match(card.textContent ?? '', /1\s+change waiting/, 'status text is unchanged');
});

test('closing the review after deleting the last change focuses the visible disclosure', async () => {
	displayPreferences.setMetricsExpanded(false);
	const root = await mountPage();
	const grid = root.querySelector<HTMLElement>('[data-testid="showcase-runtime-tiles"]');
	const telemetry = root.querySelector<HTMLElement>('[data-testid="resource-telemetry-heading"]');
	assert.equal(grid?.hasAttribute('hidden'), true, 'Runtime metrics is collapsed');
	assert.ok(telemetry?.closest('[hidden]'), 'the old telemetry fallback is not visible');

	const reviewButton = Array.from(
		root.querySelectorAll<HTMLButtonElement>('[data-testid="scheduled-card-slot"] button')
	).find((candidate) => candidate.textContent?.trim() === 'Review schedule');
	assert.ok(reviewButton, 'the Review trigger renders');
	reviewButton.click();
	await flush(160);

	const dialog = document.querySelector<HTMLElement>('[role="dialog"]');
	assert.ok(dialog, 'the review dialog opens');
	const deleteBatch = Array.from(dialog.querySelectorAll<HTMLButtonElement>('button')).find(
		(candidate) => candidate.textContent?.trim() === 'Delete scheduled batch'
	);
	assert.ok(deleteBatch);
	deleteBatch.click();
	await flush(20);
	const confirm = dialog.querySelector<HTMLElement>(
		'[role="group"][aria-label="Delete the scheduled batch?"]'
	);
	assert.ok(confirm, 'deleting the batch asks for confirmation');
	const confirmDelete = Array.from(confirm.querySelectorAll<HTMLButtonElement>('button')).find(
		(candidate) => candidate.textContent?.trim() === 'Delete batch'
	);
	assert.ok(confirmDelete);
	confirmDelete.click();
	await flush(160);

	assert.match(dialog.textContent ?? '', /No scheduled changes remain/);
	const close = Array.from(dialog.querySelectorAll<HTMLButtonElement>('button')).find(
		(candidate) => candidate.textContent?.trim() === 'Close'
	);
	assert.ok(close);
	close.click();
	await flush(160);

	const toggle = root.querySelector<HTMLButtonElement>('[data-testid="runtime-metrics-toggle"]');
	assert.ok(toggle, 'the runtime disclosure renders');
	assert.equal(document.activeElement, toggle, 'focus lands on the always-visible disclosure');
	assert.equal(toggle.closest('[hidden]'), null, 'the disclosure remains visible');
	assert.equal(
		root.querySelector('[data-testid="scheduled-card-slot"]')?.hasAttribute('hidden'),
		true,
		'the empty card stays hidden'
	);
});

test('the dashboard waits for the scheduled read so the slot never mounts at zero height', async () => {
	let release!: () => void;
	const readGate = new Promise<void>((resolve) => {
		release = resolve;
	});
	const originalGetUpdateBatch = rpcClient.config.getUpdateBatch;
	rpcClient.config.getUpdateBatch = async (request) => {
		await readGate;
		return originalGetUpdateBatch(request);
	};

	try {
		target = document.createElement('div');
		document.body.appendChild(target);
		mounted = mount(ServerDetailPage, { target });
		await flush(160);

		assert.equal(
			target.querySelector('[data-testid="showcase-server-detail"]'),
			null,
			'the loaded dashboard does not paint while the scheduled read is pending'
		);
		assert.equal(
			target.querySelector('[data-testid="scheduled-card-slot"]'),
			null,
			'the card slot never mounts at zero height before its batch is known'
		);

		release();
		await flush(160);

		const loaded = target.querySelector('[data-testid="showcase-server-detail"]');
		assert.ok(loaded, 'the dashboard paints once the scheduled read settles');
		const slot = target.querySelector<HTMLElement>('[data-testid="scheduled-card-slot"]');
		assert.ok(slot, 'the slot arrives with the dashboard');
		assert.equal(slot.hidden, false);
		assert.ok(
			slot.querySelector('[data-schedule-card]'),
			'the card is already in the slot on its first frame'
		);
	} finally {
		rpcClient.config.getUpdateBatch = originalGetUpdateBatch;
	}
});

test('one server overview mount shares the overlapping scheduled-batch reads', async () => {
	const originalGetUpdateBatch = rpcClient.config.getUpdateBatch;
	let reads = 0;
	const serverIds: string[] = [];
	rpcClient.config.getUpdateBatch = async (request) => {
		reads += 1;
		serverIds.push(request.serverId ?? '');
		return originalGetUpdateBatch(request);
	};

	try {
		target = document.createElement('div');
		document.body.appendChild(target);
		mounted = mount(ServerDetailPage, { target });
		await flush(300);

		assert.ok(reads >= 1, 'the overview reads the scheduled batch');
		assert.ok(
			reads <= 3,
			`the overview issues at most 3 GetUpdateBatch reads for one server, got ${reads}`
		);
		assert.deepEqual(
			[...new Set(serverIds)],
			[server.id],
			'every scheduled-batch read targets the current server'
		);
		assert.ok(
			target.querySelector('[data-schedule-card]'),
			'the scheduled card renders from the shared read'
		);
	} finally {
		rpcClient.config.getUpdateBatch = originalGetUpdateBatch;
	}
});

test('stale player telemetry shows Unavailable without an explanatory sentence', async () => {
	serversStore.set([
		{
			...server,
			status: ServerStatus.RUNNING,
			joinObservationKind: 'stale',
			playersOnline: 27
		}
	]);
	const root = await mountPage();
	const card = root.querySelector<HTMLElement>('[data-testid="resource-telemetry-heading"]')
		?.parentElement?.parentElement;
	assert.ok(card, 'the telemetry card renders');
	const playersLabel = Array.from(card.querySelectorAll('dt')).find(
		(candidate) => candidate.textContent?.trim() === 'Players'
	);
	assert.ok(playersLabel, 'the Players row renders');
	assert.equal(
		playersLabel.nextElementSibling?.textContent?.trim(),
		'Unavailable',
		'a stale reading has no current count'
	);
	assert.doesNotMatch(
		card.textContent ?? '',
		/last server reading is too old/i,
		'the row value carries the state without a second explanation'
	);
});
