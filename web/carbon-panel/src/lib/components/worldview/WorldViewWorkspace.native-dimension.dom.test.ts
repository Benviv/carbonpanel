// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the saved-map dimension handoff. The workspace owns
// the overlay refetch scope; the viewport owns marker projection and the
// inset filter. This mounts the real workspace (no substitute map) so the
// Nether selection is traced through the URL-backed request, the active
// dimension report, the overlay RPC and the rendered marker pins.
import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

const session = '/api/v1/worldview/map/session_test/';
let navigate = (_url: URL) => {};

mock.module('$app/navigation', () => ({
	goto: (url: URL) => {
		navigate(url);
		return Promise.resolve();
	},
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) => {
		let next = path;
		for (const [key, value] of Object.entries(params ?? {})) next = next.replace(`[${key}]`, value);
		return next;
	},
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('svelte-sonner', () => ({
	toast: { error: () => {}, success: () => {} }
}));

// `$app/state` uses a reactive page object; the fixture mirrors that so the
// selector's URL write feeds `dimension`/`nativeRequestedDimension` back.
const { pageState, navigate: navigateTo } =
	await import('../../../../test/fixtures/page-state.svelte.js');
navigate = navigateTo;
mock.module('$app/state', () => ({ page: pageState }));

const { mount, unmount } = await import('svelte');
const { create } = await import('@bufbuild/protobuf');
const {
	WorldRefSchema,
	WorldViewTargetSchema,
	MapOverlaySchema,
	RendererState,
	RendererType,
	WorldRef_Kind
} = await import('$lib/proto/carbonpanel/v1/worldview_pb');
const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const { get } = await import('svelte/store');
const { encodeWorldKey } = await import('$lib/features/worldview/world-ref');
const { default: Workspace } = await import('./WorldViewWorkspace.svelte');

// Bun shares the module registry across test files, so the RPC clients and
// stores this file replaces must be restored for whichever file runs next.
// Capture them before any fixture mutates the shared singletons.
const originalAuthClient = (rpcClient as unknown as Record<string, unknown>).auth;
const originalWorldViewClient = (rpcClient as unknown as Record<string, unknown>).worldView;
const originalAuthState = get(authStore);
const originalPageUrl = pageState.url;

const worldRef = create(WorldRefSchema, {
	kind: WorldRef_Kind.SERVER_LOCAL,
	serverId: 'native-server',
	levelName: 'overworld',
	bindingId: '',
	snapshotId: ''
});
const target = create(WorldViewTargetSchema, {
	serverId: 'native-server',
	name: 'Fixture native world',
	worldRef,
	dimension: 'overworld',
	rendererType: RendererType.NATIVE,
	rendererState: RendererState.NATIVE_AVAILABLE,
	error: ''
});
const worldKey = encodeWorldKey(worldRef);
// The shared link opens a camera away from the Overworld spawn. A manual
// dimension switch must keep it, so the Nether fixtures below cover both an
// in-view pin and an offscreen marker that stays list-only.
pageState.url = new URL('http://localhost/worlds/native-server/' + worldKey + '?x=-128&z=92');

const overlays = [
	{
		id: 'overworld-waypoint',
		kind: 'waypoint',
		label: 'Village gate',
		x: -140,
		z: 100,
		dimension: 'overworld'
	},
	{
		id: 'nether-in-view',
		kind: 'poi',
		label: 'Nether camp',
		x: -120,
		z: 80,
		dimension: 'nether'
	},
	{
		id: 'nether-offscreen',
		kind: 'poi',
		label: 'Nether location',
		x: 18.5,
		z: -29.25,
		dimension: 'nether'
	},
	{
		id: 'nether-sensitive',
		kind: 'marker',
		label: 'Private Nether position',
		x: -120,
		z: 80,
		dimension: 'nether',
		sensitive: true
	}
].map((overlay) => create(MapOverlaySchema, { serverId: 'native-server', worldRef, ...overlay }));

(rpcClient as unknown as Record<string, unknown>).auth = {
	getAuthStatus: async () => ({
		localAuthEnabled: false,
		oidcEnabled: false,
		anonymousAccessEnabled: false,
		firstUserSetup: false,
		allowRegistration: false
	}),
	getCurrentUser: async () => ({
		user: { id: 'fixture', username: 'Fixture', roles: [] },
		permissions: [{ resource: 'world_view', action: 'read', objectId: 'native-server' }]
	})
};
try {
	await authStore.checkAuthStatus();
} finally {
	// A later-discovered test captures `rpcClient.auth` at module evaluation and
	// binds its methods, so the two-method stub must not outlive this module.
	(rpcClient as unknown as Record<string, unknown>).auth = originalAuthClient;
}

const markerReads: string[] = [];
(rpcClient as unknown as Record<string, unknown>).worldView = {
	listWorldViewTargets: async () => ({ targets: [target] }),
	getWorldViewStatus: async () => ({ target }),
	getWorldViewSession: async () => ({
		state: RendererState.NATIVE_AVAILABLE,
		proxyPath: session
	}),
	listCapabilities: async () => ({
		rendererType: RendererType.NATIVE,
		capabilities: [{ name: 'map.2d', supported: true }]
	}),
	listMapOverlays: async (request: { dimension: string }) => {
		markerReads.push(request.dimension);
		return { overlays };
	}
};

const originalFetch = globalThis.fetch;
globalThis.fetch = (async (input: RequestInfo | URL) => {
	const url = String(input);
	if (url === session + 'native/manifest.json')
		return new Response(
			JSON.stringify({
				tileBlocks: 128,
				dimension: 'overworld',
				spawn: { x: 12, z: -34 },
				dimensions: ['overworld', 'nether']
			}),
			{ headers: { 'content-type': 'application/json' } }
		);
	return new Response(null, { status: 404 });
}) as typeof fetch;

// Happy DOM has no layout. The viewport reads clientWidth/clientHeight to
// project markers, so give only the map surface a deterministic size.
const layout = new Map<string, PropertyDescriptor | undefined>();
for (const [name, value] of [
	['clientWidth', 1280],
	['clientHeight', 500]
] as const) {
	layout.set(name, Object.getOwnPropertyDescriptor(HTMLElement.prototype, name));
	Object.defineProperty(HTMLElement.prototype, name, {
		configurable: true,
		get() {
			return this.classList?.contains('map-viewport') ? value : 0;
		}
	});
}

after(() => {
	(rpcClient as unknown as Record<string, unknown>).worldView = originalWorldViewClient;
	authStore.restoreState(originalAuthState);
	pageState.url = originalPageUrl;
	globalThis.fetch = originalFetch;
	for (const [name, descriptor] of layout) {
		if (descriptor) Object.defineProperty(HTMLElement.prototype, name, descriptor);
		else delete (HTMLElement.prototype as unknown as Record<string, unknown>)[name];
	}
});

const flush = async (ms = 60) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

async function waitFor(predicate: () => boolean, message: string, timeout = 8_000) {
	const deadline = Date.now() + timeout;
	while (Date.now() < deadline) {
		if (predicate()) return;
		await flush(25);
	}
	assert.fail(message);
}

function labelledButtons(targetElement: HTMLElement): string[] {
	return [...targetElement.querySelectorAll('button')]
		.map((button) => button.getAttribute('aria-label') ?? '')
		.filter(Boolean);
}

function dimensionSelect(targetElement: HTMLElement): HTMLSelectElement {
	const select = [...targetElement.querySelectorAll('select')].find((element) =>
		[...element.options].some((option) => option.value === 'nether')
	);
	assert.ok(select, 'the map dimension selector renders');
	return select;
}

function coordinates(targetElement: HTMLElement): string {
	const code = targetElement.querySelector('[data-testid="native-map-coordinates"]');
	assert.ok(code, 'the map coordinates render');
	return code.textContent?.trim() ?? '';
}

function liveToggle(targetElement: HTMLElement): HTMLInputElement {
	const input = targetElement.querySelector('[data-testid="native-map-live"]');
	assert.ok(input instanceof HTMLInputElement, 'the Live updates toggle renders');
	return input;
}

test('selecting Nether refetches scoped overlays and hands its markers to the viewport', async () => {
	const host = document.createElement('div');
	document.body.appendChild(host);
	const instance = mount(Workspace as never, {
		target: host,
		props: { serverId: 'native-server', worldKey }
	});
	try {
		await waitFor(
			() => labelledButtons(host).includes('Waypoint: Village gate'),
			'the Overworld pin renders after the manifest settles'
		);
		assert.equal(liveToggle(host).checked, true, 'Live defaults on without a server-state prop');
		assert.equal(coordinates(host), 'X: -128 · Z: 92');
		assert.ok(markerReads.includes('overworld'));
		assert.ok(!markerReads.includes('nether'));

		const select = dimensionSelect(host);
		select.value = 'nether';
		select.dispatchEvent(new Event('change', { bubbles: true }));

		await waitFor(
			() => markerReads.includes('nether'),
			'the overlay list refetches for the selected Nether dimension'
		);
		await waitFor(
			() => labelledButtons(host).includes('Point of interest: Nether camp'),
			'the in-view Nether marker becomes a map pin'
		);

		assert.equal(coordinates(host), 'X: -128 · Z: 92', 'the dimension switch preserves the camera');
		assert.equal(select.value, 'nether');
		assert.equal(pageState.url.searchParams.get('dimension'), 'nether');
		assert.equal(pageState.url.searchParams.get('x'), null);
		assert.equal(pageState.url.searchParams.get('z'), null);
		assert.equal(
			labelledButtons(host).filter((label) => label === 'Waypoint: Village gate').length,
			0,
			'an Overworld marker is not shown under Nether terrain'
		);
		const buttons = labelledButtons(host);
		assert.equal(
			buttons.filter((label) => label === 'Point of interest: Nether location').length,
			0,
			'a Nether marker outside the viewport stays off the map'
		);
		assert.ok(
			buttons.includes('Center map on Point of interest: Nether location'),
			'the offscreen Nether marker is still available in the marker list'
		);
		assert.ok(
			!buttons.some((label) => label.includes('Private Nether position')),
			'a sensitive Nether marker never reaches the viewport or the marker list'
		);
		assert.ok(
			!buttons.some((label) => label.includes('Village gate')),
			'no marker remains from the previously active dimension'
		);
	} finally {
		unmount(instance);
		host.remove();
	}
});

test('a stopped server hands serverRunning=false to the native viewport', async () => {
	pageState.url = new URL('http://localhost/worlds/native-server/' + worldKey + '?x=-128&z=92');
	const host = document.createElement('div');
	document.body.appendChild(host);
	const instance = mount(Workspace as never, {
		target: host,
		props: { serverId: 'native-server', worldKey, serverRunning: false }
	});
	try {
		await waitFor(
			() => labelledButtons(host).includes('Waypoint: Village gate'),
			'the Overworld pin renders after the manifest settles'
		);
		assert.equal(liveToggle(host).checked, false, 'a stopped server starts with Live updates off');
	} finally {
		unmount(instance);
		host.remove();
	}
});

test('a stopped World View offers renewed consent only for a scoped unfinished setup', async () => {
	const { PermissionSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
	const { ModuleSchema } = await import('$lib/proto/carbonpanel/v1/module_pb');
	const { NodeSchema } = await import('$lib/proto/carbonpanel/v1/node_pb');
	const clients = rpcClient as unknown as Record<string, unknown>;
	const existing = { module: clients.module, node: clients.node, worldView: clients.worldView };
	const initialAuth = get(authStore);
	const stopped = create(WorldViewTargetSchema, {
		...target,
		nodeId: 'default',
		rendererState: RendererState.STOPPED
	});
	let requests = 0;
	let phase = '';
	let createCalls = 0;
	clients.worldView = {
		...(clients.worldView as object),
		getWorldViewStatus: async () => ({ target: stopped })
	};
	clients.module = {
		listModules: async (request: { serverId: string; templateId: string }) => {
			assert.equal(request.serverId, 'native-server');
			assert.equal(request.templateId, 'builtin-bluemap');
			requests++;
			return {
				modules: [
					create(ModuleSchema, {
						id: 'first-blue',
						serverId: 'native-server',
						templateId: 'builtin-bluemap',
						metadata: { bluemap_webapp: phase }
					})
				]
			};
		},
		createModule: async () => {
			createCalls++;
		}
	};
	clients.node = {
		listNodes: async () => ({ nodes: [create(NodeSchema, { id: 'default', isLocal: true })] })
	};
	authStore.restoreState({
		...initialAuth,
		permissions: [
			...initialAuth.permissions,
			...['read', 'create', 'start'].map((action) =>
				create(PermissionSchema, { resource: 'modules', action, objectId: 'native-server' })
			)
		]
	});
	try {
		for (const setup of ['', 'start-pending-v5.29-jit']) {
			phase = setup;
			const host = document.createElement('div');
			document.body.appendChild(host);
			const instance = mount(Workspace as never, {
				target: host,
				props: { serverId: 'native-server', worldKey }
			});
			const finish = () =>
				[...host.querySelectorAll('button')].find(
					(button) =>
						button.textContent?.trim() === 'Finish BlueMap setup' && !button.closest('[hidden]')
				);
			try {
				await waitFor(
					() => host.textContent?.includes('Renderer stopped') === true,
					'the stopped renderer state is shown'
				);
				if (setup) {
					await waitFor(() => !!finish(), 'the scoped first-start recovery action is visible');
					finish()?.click();
					await waitFor(
						() => host.textContent?.includes('Before installing BlueMap') === true,
						'recovery opens the existing consent form'
					);
					const submit = [...host.querySelectorAll('button')].find(
						(button) => button.textContent?.trim() === 'Accept and install'
					);
					assert.ok(submit?.disabled, 'consent must be renewed before retrying setup');
				} else {
					await waitFor(() => requests > 0, 'the scoped module state was checked');
					assert.equal(finish(), undefined);
				}
			} finally {
				unmount(instance);
				host.remove();
			}
		}
		assert.equal(createCalls, 0);
	} finally {
		Object.assign(clients, existing);
		authStore.restoreState(initialAuth);
	}
});
