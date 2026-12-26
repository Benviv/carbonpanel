import test from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: 'public-demo',
	isPublicDemoSession: () => true,
	preparePanelSession: async () => ({ loadedAdapters: [], guardInstalled: true })
}));

const pageState = {
	url: new URL('http://localhost/servers/demo-server-paper'),
	params: { id: 'demo-server-paper' } as Record<string, string>,
	data: {},
	state: {}
};
mock.module('paneforge', () => ({
	Pane: function Pane() {},
	PaneGroup: function PaneGroup() {},
	PaneResizer: function PaneResizer() {}
}));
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
mock.module('$app/state', () => ({ page: pageState }));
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

const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { getPublicDemoRuntime } = await import('$lib/public-demo/runtime');
await import('$lib/public-demo/boot');
const { registerPublicDemoFleet } = await import('$lib/public-demo/fleet/register');
const { registerPublicDemoSettings } = await import('$lib/public-demo/settings/register');
const { registerPublicDemoContent } = await import('$lib/public-demo/content/register');
const { registerPublicDemoProxy } = await import('$lib/public-demo/proxy/register');
const { registerPublicDemoPlayers } = await import('$lib/public-demo/players/register');
const runtime = getPublicDemoRuntime();
registerPublicDemoFleet(runtime);
registerPublicDemoSettings(runtime);
registerPublicDemoContent(runtime);
registerPublicDemoProxy(runtime);
registerPublicDemoPlayers(runtime);
const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});
const { rpcClient } = await import('$lib/api/rpc-client');
const { ServerService } = await import('$lib/proto/carbonpanel/v1/server_pb');
const { ConfigService } = await import('$lib/proto/carbonpanel/v1/config_pb');
const { NodeService } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { MinecraftService } = await import('$lib/proto/carbonpanel/v1/minecraft_pb');
const { ProxyService } = await import('$lib/proto/carbonpanel/v1/proxy_pb');
const { PlayerService } = await import('$lib/proto/carbonpanel/v1/player_pb');
const { ModService } = await import('$lib/proto/carbonpanel/v1/mod_pb');
const { ModuleService } = await import('$lib/proto/carbonpanel/v1/module_pb');
const { BackupService } = await import('$lib/proto/carbonpanel/v1/backup_pb');
const { ActivityService } = await import('$lib/proto/carbonpanel/v1/activity_pb');
const { FileService } = await import('$lib/proto/carbonpanel/v1/file_pb');
const { WorldService } = await import('$lib/proto/carbonpanel/v1/world_pb');
const { WorldViewService } = await import('$lib/proto/carbonpanel/v1/worldview_pb');
const { DatapackService } = await import('$lib/proto/carbonpanel/v1/datapack_pb');
const { ModBrowseService } = await import('$lib/proto/carbonpanel/v1/mod_browse_pb');
const { UploadService } = await import('$lib/proto/carbonpanel/v1/upload_pb');
const { TaskService } = await import('$lib/proto/carbonpanel/v1/task_pb');
const services = {
	server: ServerService,
	config: ConfigService,
	node: NodeService,
	minecraft: MinecraftService,
	proxy: ProxyService,
	player: PlayerService,
	mod: ModService,
	module: ModuleService,
	backup: BackupService,
	activity: ActivityService,
	file: FileService,
	world: WorldService,
	worldview: WorldViewService,
	datapack: DatapackService,
	modBrowse: ModBrowseService,
	upload: UploadService,
	task: TaskService
};
for (const [key, service] of Object.entries(services)) {
	(rpcClient as unknown as Record<string, unknown>)[key] = createClient(
		service as never,
		transport
	);
}
const { mount, unmount } = await import('svelte');
const { default: Page } = await import('./[id]/+page.svelte');

const flush = async (ms = 50) => new Promise((resolve) => setTimeout(resolve, ms));
async function waitFor(check: () => boolean, message = 'timeout', timeout = 8000) {
	const end = Date.now() + timeout;
	while (Date.now() < end) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

function setInputValue(input: HTMLInputElement, value: string): void {
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

test('an untouched demo server renders no dirty state', async () => {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const app = mount(Page, { target });
	try {
		await waitFor(() => (target.textContent ?? '').includes('Demo Paper'));
		await flush(500);
		const text = (target.textContent ?? '').replace(/\s+/g, ' ');
		assert.equal(target.querySelector('[data-carbon-floating-action-bar]'), null);
		assert.equal(text.includes('Unsaved changes'), false);
	} finally {
		await unmount(app);
		target.remove();
	}
});

test('editing a demo server still opens real dirty tracking', async () => {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const app = mount(Page, { target });
	try {
		await waitFor(() => (target.textContent ?? '').includes('Demo Paper'));
		await flush(800);
		const name = target.querySelector<HTMLInputElement>('#name');
		assert.ok(name, 'the server name field renders');
		setInputValue(name, 'Demo Paper Renamed');
		await waitFor(
			() => target.querySelector('[data-carbon-floating-action-bar]') !== null,
			'the dirty bar appears after an edit'
		);
		const text = (target.textContent ?? '').replace(/\s+/g, ' ');
		assert.match(text, /Unsaved changes/);
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(button) => (button.textContent ?? '').trim() === 'Save'
		);
		assert.ok(save, 'the dirty bar exposes Save');
		assert.equal(save.disabled, false, 'Save is enabled for a real edit');
	} finally {
		await unmount(app);
		target.remove();
	}
});
