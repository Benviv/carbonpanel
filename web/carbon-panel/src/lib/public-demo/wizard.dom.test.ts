// SPDX-License-Identifier: MPL-2.0
// Route-level proof for the public demo create-server wizard. These mount the
// real `/servers/new` page against the demo Connect transport (no network) and
// drive it like an operator: fill the name, advance the engine step, create,
// then read the server back from the inventory list.
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import { ServerStatus } from '../proto/carbonpanel/v1/common_pb';
import '../../../test/dom-setup.mjs';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

mock.module('$app/navigation', () => ({
	goto: async () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	invalidateAll: async () => {},
	onNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: async () => {}
}));
mock.module('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path.replace(/\[(\w+)\]/g, (_, key: string) => params?.[key] ?? `:${key}`),
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/servers/new'), params: {}, data: {} }
}));

const flush = async (ms = 60) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

async function waitFor(check: () => boolean, message: string, timeoutMs = 5_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

function buttonByText(text: string): HTMLButtonElement | undefined {
	return [...document.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
		(button.textContent ?? '').replace(/\s+/g, ' ').trim().includes(text)
	);
}

const { createClient } = await import('@connectrpc/connect');
const { createRouterTransport } = await import('@connectrpc/connect');
const { getPublicDemoRuntime } = await import('./runtime');
// Boot handler registration happens on import; the adapter registrars below
// then make the fleet, catalogs and settings available before the client builds.
await import('./boot');
const { registerPublicDemoFleet } = await import('./fleet/register');
const { registerPublicDemoSettings } = await import('./settings/register');
const { registerPublicDemoContent } = await import('./content/register');

const runtime = getPublicDemoRuntime();
registerPublicDemoFleet(runtime);
registerPublicDemoSettings(runtime);
registerPublicDemoContent(runtime);

const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});

// Point the shared client singleton at the local router. Other test files in
// the same worker may already have imported it with the real transport, so
// replace the service clients instead of mocking the transport module.
const { rpcClient } = await import('$lib/api/rpc-client');
const services = {
	activity: (await import('../proto/carbonpanel/v1/activity_pb')).ActivityService,
	auth: (await import('../proto/carbonpanel/v1/auth_pb')).AuthService,
	blueprint: (await import('../proto/carbonpanel/v1/blueprint_pb')).BlueprintService,
	config: (await import('../proto/carbonpanel/v1/config_pb')).ConfigService,
	datapack: (await import('../proto/carbonpanel/v1/datapack_pb')).DatapackService,
	file: (await import('../proto/carbonpanel/v1/file_pb')).FileService,
	minecraft: (await import('../proto/carbonpanel/v1/minecraft_pb')).MinecraftService,
	modBrowse: (await import('../proto/carbonpanel/v1/mod_browse_pb')).ModBrowseService,
	modpack: (await import('../proto/carbonpanel/v1/modpack_pb')).ModpackService,
	module: (await import('../proto/carbonpanel/v1/module_pb')).ModuleService,
	node: (await import('../proto/carbonpanel/v1/node_pb')).NodeService,
	proxy: (await import('../proto/carbonpanel/v1/proxy_pb')).ProxyService,
	server: (await import('../proto/carbonpanel/v1/server_pb')).ServerService,
	task: (await import('../proto/carbonpanel/v1/task_pb')).TaskService
};
const originals: Record<string, unknown> = {};
for (const [key, service] of Object.entries(services)) {
	originals[key] = (rpcClient as unknown as Record<string, unknown>)[key];
	(rpcClient as unknown as Record<string, unknown>)[key] = createClient(
		service as never,
		transport
	);
}
const { serverInventory } = await import('$lib/stores/servers');
const { mount, unmount } = await import('svelte');
const { default: CreateServerPage } = await import('../../routes/servers/new/+page.svelte');

let cleanup: (() => void) | null = null;

before(() => {
	// Each route test starts from the deterministic seed.
	runtime.reset();
});

after(() => {
	cleanup?.();
	for (const [key, original] of Object.entries(originals)) {
		(rpcClient as unknown as Record<string, unknown>)[key] = original;
	}
	document.body.innerHTML = '';
});

async function mountWizard() {
	cleanup?.();
	document.body.innerHTML = '';
	runtime.reset();
	serverInventory.reset();
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(CreateServerPage as never, { target, props: {} });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};
	await waitFor(
		() => document.querySelector('#name') instanceof HTMLInputElement,
		'wizard form renders'
	);
	await flush(150);
	return target;
}

function fillName(name: string) {
	const input = document.querySelector<HTMLInputElement>('#name');
	assert.ok(input, 'the name field is present');
	input.value = name;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	input.dispatchEvent(new Event('change', { bubbles: true }));
}

test('the demo catalog fills step 1 and a fake create is listed by the inventory', async () => {
	const target = await mountWizard();
	fillName('Demo Created Manual');

	buttonByText('Next Step')?.click();
	await waitFor(() => document.querySelector('#mcVersion') !== null, 'step 1 (engine) renders');
	await flush(80);

	const versions = document.querySelector<HTMLSelectElement>('#mcVersion');
	assert.ok(versions, 'the Minecraft version select is present');
	assert.ok(
		versions.options.length >= 3,
		`the demo catalog supplies versions (got ${versions.options.length})`
	);
	const loaders = document.querySelector<HTMLSelectElement>('#modLoader');
	assert.ok(loaders, 'the mod loader select is present');
	assert.ok(
		loaders.options.length >= 4,
		`the demo catalog supplies mod loaders (got ${loaders.options.length})`
	);

	// Advance through engine, resources, placement, add-ons and create.
	for (let step = 1; step < 4; step++) {
		const before = document.querySelector('#mcVersion') !== null;
		assert.ok(before || step > 1);
		buttonByText('Next Step')?.click();
		await flush(80);
	}
	buttonByText('Create Server')?.click();

	await waitFor(
		() => /Server created/i.test(target.textContent ?? ''),
		'create completes and the result panel renders'
	);

	const listed = await rpcClient.server.listServers({});
	const created = listed.servers.find((server) => server.name === 'Demo Created Manual');
	assert.ok(created, 'the new server is returned by the Servers list read-back');
	assert.equal(created?.mcVersion, '1.21.4');
	assert.equal(
		created?.status,
		ServerStatus.STOPPED,
		'the created server is stopped before an explicit start'
	);

	await serverInventory.refresh(true, true);
	const inventory = await new Promise<{ servers: Array<{ name: string; id: string }> }>(
		(resolve) => {
			serverInventory.state.subscribe((state) => resolve(state))();
		}
	);
	assert.ok(
		inventory.servers.some((server) => server.id === created?.id),
		'the new server is in the Servers inventory state'
	);
});

test('the demo banner publishes a bottom inset the shell reserves', async () => {
	cleanup?.();
	document.body.innerHTML = '';
	const { default: DemoBanner } = await import('./DemoBanner.svelte');
	const { default: CarbonShell } = await import('../components/carbon/CarbonShell.svelte');

	const bannerTarget = document.createElement('div');
	document.body.appendChild(bannerTarget);
	const banner = mount(DemoBanner as never, { target: bannerTarget, props: {} });
	await flush(20);

	const bannerElement = document.querySelector('aside[aria-label="Public demo"]');
	assert.ok(bannerElement, 'the demo banner remains mounted and visible');
	const inset = document.documentElement.style.getPropertyValue('--carbon-bottom-inset');
	assert.match(inset, /^\d+px$/, 'the banner publishes a pixel inset');
	assert.ok(parseInt(inset, 10) > 0, 'the reserved band is non-zero');

	const shellTarget = document.createElement('div');
	document.body.appendChild(shellTarget);
	const shell = mount(CarbonShell as never, { target: shellTarget, props: {} });
	await flush(50);
	const main = document.querySelector<HTMLElement>('#carbon-main');
	assert.ok(main, 'the shell main column is present');
	const shellStyles = Array.from(document.querySelectorAll('style'))
		.map((style) => style.textContent ?? '')
		.join('\n');
	assert.match(shellStyles, /#carbon-main[^}]*margin-bottom:\s*var\(--carbon-bottom-inset, 0px\)/s);

	assert.ok(bannerElement.isConnected, 'the banner is not unmounted or hidden to make room');

	// The banner is fixed, so its box is painted over the scrollport. Mock the
	// measured box at a narrow viewport: the published band must be the banner
	// height (plus any gap below it), not the conservative initial guess. This
	// is the value the shell reserves and uses as scroll padding.
	bannerElement.getBoundingClientRect = () => new DOMRect(0, 795, 380, 49);
	Object.defineProperty(window, 'innerHeight', { configurable: true, value: 844 });
	window.dispatchEvent(new Event('resize'));
	await flush(20);
	assert.equal(
		document.documentElement.style.getPropertyValue('--carbon-bottom-inset'),
		'49px',
		'the reserved band equals the measured banner occupancy'
	);
	assert.equal(
		main.style.scrollPaddingBottom,
		'',
		'scroll padding stays in the stylesheet so the floating-bar rule can win'
	);
	const shellRule = Array.from(document.querySelectorAll('style'))
		.map((style) => style.textContent ?? '')
		.find((text) => /#carbon-main[^}]*scroll-padding-bottom/.test(text));
	assert.ok(shellRule, 'the shell injects a scroll-padding rule for #carbon-main');
	assert.match(
		shellRule,
		/#carbon-main[^}]*scroll-padding-bottom:\s*var\(--carbon-bottom-inset, 0px\)/s,
		'scroll padding tracks the shared banner band'
	);

	unmount(shell);
	shellTarget.remove();
	unmount(banner);
	bannerTarget.remove();
	assert.equal(
		document.documentElement.style.getPropertyValue('--carbon-bottom-inset'),
		'',
		'unmounting the banner releases the band'
	);
});

test('the modpack preset path selects demo content and creates from it', async () => {
	const target = await mountWizard();

	const tile = buttonByText('From Modpack Preset');
	assert.ok(tile, 'the modpack preset tile is present');
	tile?.click();
	await waitFor(
		() => /Atlas Expedition/.test(document.body.textContent ?? ''),
		'the demo modpack appears in the library dialog'
	);
	const pack = buttonByText('Atlas Expedition');
	assert.ok(pack, 'the demo preset is selectable');
	pack?.click();
	await flush(150);

	buttonByText('Next Step')?.click();
	await waitFor(
		() => document.querySelector('#mcVersion') !== null,
		'engine step renders for the preset'
	);
	const locked = document.querySelector<HTMLInputElement>('#mcVersion');
	assert.equal(locked?.readOnly, true, 'the preset pins the Minecraft version');
	assert.equal(locked?.value, '1.21.1');

	for (let step = 0; step < 3; step++) {
		buttonByText('Next Step')?.click();
		await flush(80);
	}
	buttonByText('Create Server')?.click();
	await waitFor(
		() => /Server created/i.test(target.textContent ?? ''),
		'the modpack create completes'
	);

	const listed = await rpcClient.server.listServers({});
	const created = listed.servers.find((server) => server.name === 'Atlas Expedition');
	assert.ok(
		created,
		`the preset-created server is returned by the Servers list read-back: ${listed.servers
			.map((server) => server.name)
			.join(', ')}`
	);
	assert.equal(created?.mcVersion, '1.21.1');
});
