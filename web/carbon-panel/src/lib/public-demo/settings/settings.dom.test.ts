// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the public-demo Settings surfaces. Users, roles, auth,
// routing and logs must each render one honest read-only state instead of an
// empty tab, an un-saveable toggle or a repeating failure toast.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

const pageState = {
	url: new URL('http://localhost/settings'),
	params: {},
	data: {},
	state: {}
};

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
	resolve: (path: string, params?: Record<string, string>) =>
		path.replace(/\[(\w+)\]/g, (_, key: string) => params?.[key] ?? `:${key}`),
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({ page: pageState }));
mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: 'public-demo',
	isPublicDemoSession: () => true,
	preparePanelSession: async () => ({ loadedAdapters: [], guardInstalled: true })
}));

const errorToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: () => {},
		info: () => {}
	}
}));

const flush = async (ms = 60) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 15_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

const { create } = await import('@bufbuild/protobuf');
const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { PermissionSchema, UserSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { UserService } = await import('$lib/proto/carbonpanel/v1/user_pb');
const { RoleService } = await import('$lib/proto/carbonpanel/v1/role_pb');
const { SupportService } = await import('$lib/proto/carbonpanel/v1/support_pb');
const { ConfigService } = await import('$lib/proto/carbonpanel/v1/config_pb');
const { ModuleService } = await import('$lib/proto/carbonpanel/v1/module_pb');
const { NodeService } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { PublicDemoRuntime } = await import('../runtime');
const { registerPublicDemoFleet } = await import('../fleet/register');
const { registerPublicDemoSettings } = await import('./register');
const { registerPublicDemoContent } = await import('../content/register');

const runtime = new PublicDemoRuntime();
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

const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const replacements: Record<string, unknown> = {
	user: createClient(UserService, transport),
	role: createClient(RoleService, transport),
	support: createClient(SupportService, transport),
	config: createClient(ConfigService, transport),
	module: createClient(ModuleService, transport),
	node: createClient(NodeService, transport)
};
const originals: Record<string, unknown> = {};
for (const [key, client] of Object.entries(replacements)) {
	originals[key] = (rpcClient as unknown as Record<string, unknown>)[key];
	(rpcClient as unknown as Record<string, unknown>)[key] = client;
}

authStore.restoreState({
	user: create(UserSchema, {
		id: 'demo-operator',
		username: 'demo_operator',
		email: 'demo_operator@example.invalid',
		authProvider: 'demo',
		isActive: true,
		roles: ['admin'],
		localRoles: ['admin']
	}),
	token: 'demo-session-test',
	permissions: [create(PermissionSchema, { resource: '*', action: '*', objectId: '*' })],
	isAuthenticated: true,
	isLoading: false,
	localAuthEnabled: true,
	oidcEnabled: false,
	canLinkOidc: false,
	firstUserSetup: false,
	allowRegistration: false,
	anonymousAccessEnabled: false
});

const { mount, unmount } = await import('svelte');
let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	for (const [key, original] of Object.entries(originals)) {
		(rpcClient as unknown as Record<string, unknown>)[key] = original;
	}
	document.body.innerHTML = '';
});

async function mountUi(component: unknown, props: Record<string, unknown> = { demoMode: true }) {
	cleanup?.();
	document.body.innerHTML = '';
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(component as never, { target, props });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};
	await flush(80);
	return target;
}

function buttonByText(target: HTMLElement, text: string): HTMLButtonElement | undefined {
	return [...target.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
		(button.textContent ?? '').replace(/\s+/g, ' ').trim().includes(text)
	);
}

test(
	'users render seeded synthetic accounts with every mutation disabled',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const { default: UserSettings } = await import('$lib/features/settings/user-settings.svelte');
		const target = await mountUi(UserSettings);
		await waitFor(
			() => (target.textContent ?? '').includes('demo_ada'),
			'the seeded synthetic users render'
		);

		const text = target.textContent ?? '';
		assert.match(text, /seeded synthetic demo accounts/);
		assert.match(text, /Invite links and controlled registration are not available/);
		assert.doesNotMatch(text, /No users found|Failed to load users/);
		assert.equal(errorToasts.length, 0);

		const add = buttonByText(target, 'Add User');
		const invite = buttonByText(target, 'Create Invite');
		assert.ok(add, 'the Add User control remains visible');
		assert.equal(add.disabled, true, 'account creation is disabled in the demo');
		assert.ok(invite, 'the Create Invite control remains visible');
		assert.equal(invite.disabled, true, 'invite creation is disabled in the demo');

		const edit = target.querySelector<HTMLButtonElement>('button[aria-label="Edit demo_ada"]');
		assert.ok(edit, 'the seeded user exposes its edit affordance');
		assert.equal(edit.disabled, true, 'role changes are disabled in the demo');
	}
);

test(
	'roles render seeded records with create and permission editing disabled',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const { default: RoleSettings } = await import('$lib/features/settings/role-settings.svelte');
		const target = await mountUi(RoleSettings);
		await waitFor(
			() => (target.textContent ?? '').includes('moderator'),
			'the seeded synthetic roles render'
		);

		const text = target.textContent ?? '';
		assert.match(text, /seeded synthetic demo records/);
		assert.doesNotMatch(text, /Failed to load roles/);
		assert.equal(errorToasts.length, 0);

		const create = target.querySelector<HTMLButtonElement>('[data-role-create]');
		assert.ok(create);
		assert.equal(create.disabled, true, 'role creation is disabled in the demo');

		const edits = [...target.querySelectorAll<HTMLButtonElement>('[data-role-edit]')];
		assert.ok(edits.length >= 1);
		assert.ok(
			edits.every((button) => button.disabled),
			'permission editing is disabled in the demo'
		);
	}
);

test(
	'auth tab explains the synthetic session instead of rendering a live form',
	{ timeout: 20_000 },
	async () => {
		const { default: AuthSettings } = await import('$lib/features/settings/auth-settings.svelte');
		const target = await mountUi(AuthSettings);

		await waitFor(
			() => (target.textContent ?? '').includes('Authentication settings are not available'),
			'the honest auth explanation renders'
		);
		assert.match(target.textContent ?? '', /synthetic\s+signed-in session/);
		assert.equal(target.querySelector('#session-timeout-hours'), null);
		assert.equal(buttonByText(target, 'Save changes'), undefined);
	}
);

test(
	'routing is a settled read-only demo limitation, not an enable path',
	{ timeout: 20_000 },
	async () => {
		const { default: RoutingSettings } =
			await import('$lib/features/settings/routing-settings.svelte');
		const target = await mountUi(RoutingSettings);

		await waitFor(
			() => (target.textContent ?? '').includes('Routing is not available in the public demo'),
			'the routing limitation renders'
		);
		const toggle = target.querySelector<HTMLInputElement>('#proxy-enabled');
		assert.ok(toggle, 'the proxy control remains visible');
		assert.equal(toggle.disabled, true, 'the proxy toggle cannot be flipped in the demo');

		const save = buttonByText(target, 'Unavailable in demo');
		assert.ok(save, 'the save control states its demo state');
		assert.equal(save.disabled, true, 'routing cannot be saved in the demo');
		assert.doesNotMatch(target.textContent ?? '', /Enable the proxy to allow servers/);
	}
);

test(
	'logs show one bounded synthetic transcript without failure toasts',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const { default: LogsSettings } = await import('$lib/features/settings/logs-settings.svelte');
		const target = await mountUi(LogsSettings);

		await waitFor(
			() => (target.textContent ?? '').includes('public demo: synthetic session started'),
			'the seeded transcript renders'
		);
		assert.match(target.textContent ?? '', /Seeded sample logs for the public demo/);
		assert.match(target.textContent ?? '', /carbon-panel-demo\.log/);
		assert.doesNotMatch(target.textContent ?? '', /File logging may not be enabled/);

		// A later poll must not produce a repeating toast loop.
		await flush(120);
		assert.equal(errorToasts.length, 0);
	}
);

test(
	'adding a Docker node is refused at entry and never submits raw API text',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const { default: NodeSettings } = await import('$lib/features/settings/node-settings.svelte');
		const target = await mountUi(NodeSettings);
		await waitFor(
			() => (target.textContent ?? '').includes('Adding Docker nodes is not available'),
			'the add-node refusal renders'
		);

		const text = (target.textContent ?? '').replace(/\s+/g, ' ');
		assert.equal(buttonByText(target, 'Add Docker node'), undefined);
		assert.equal(target.querySelector('[data-node-add]'), null);
		assert.doesNotMatch(text, /unimplemented|unknown config key|\[[a-z0-9_]+\]/i);
		assert.equal(errorToasts.length, 0);
	}
);

test(
	'the ordinary node settings still offer the add-node dialog',
	{ timeout: 20_000 },
	async () => {
		const { default: NodeSettings } = await import('$lib/features/settings/node-settings.svelte');
		const target = await mountUi(NodeSettings, { demoMode: false });
		await waitFor(
			() => buttonByText(target, 'Add Docker node') !== undefined,
			'add control renders'
		);

		const add = buttonByText(target, 'Add Docker node');
		assert.ok(add);
		add.click();
		await waitFor(
			() => (document.body.textContent ?? '').includes('Add Docker Daemon Node'),
			'the add-node dialog opens outside the demo'
		);
	}
);

test(
	'editing or deleting a seeded demo node is refused before any dialog or RPC',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const { default: NodeSettings } = await import('$lib/features/settings/node-settings.svelte');
		const target = await mountUi(NodeSettings);
		await waitFor(
			() => target.querySelector('button[aria-label="Edit Demo Edge"]') !== null,
			'the seeded demo node renders'
		);

		const nodeClient = rpcClient.node as unknown as Record<string, unknown>;
		const originalUpdateNode = nodeClient.updateNode;
		const originalDeleteNode = nodeClient.deleteNode;
		let updateCalls = 0;
		let deleteCalls = 0;
		nodeClient.updateNode = async () => {
			updateCalls += 1;
			throw new Error('updateNode must not run in the public demo');
		};
		nodeClient.deleteNode = async () => {
			deleteCalls += 1;
			throw new Error('deleteNode must not run in the public demo');
		};

		try {
			const edit = target.querySelector<HTMLButtonElement>('button[aria-label="Edit Demo Edge"]');
			assert.ok(edit, 'the seeded node exposes an edit control');
			edit.click();
			await waitFor(() => errorToasts.length === 1, 'the edit refusal renders');

			assert.equal(errorToasts[0], 'Editing Docker nodes is not available in the public demo.');
			assert.equal(document.querySelector('[role="dialog"]'), null, 'no edit dialog opens');
			assert.equal(
				document.querySelector('input[type="password"]'),
				null,
				'no TLS credential field renders'
			);
			assert.equal(updateCalls, 0, 'no update RPC runs');
			assert.doesNotMatch(errorToasts.join(' '), /This operation is not supported|unimplemented/i);

			const remove = target.querySelector<HTMLButtonElement>(
				'button[aria-label="Delete Demo Edge"]'
			);
			assert.ok(remove, 'the seeded remote node exposes a delete control');
			remove.click();
			await waitFor(() => errorToasts.length === 2, 'the delete refusal renders');

			assert.equal(errorToasts[1], 'Deleting Docker nodes is not available in the public demo.');
			assert.equal(document.querySelector('[role="dialog"]'), null, 'no delete dialog opens');
			assert.equal(deleteCalls, 0, 'no delete RPC runs');
			assert.doesNotMatch(errorToasts.join(' '), /This operation is not supported|unimplemented/i);
		} finally {
			nodeClient.updateNode = originalUpdateNode;
			nodeClient.deleteNode = originalDeleteNode;
		}
	}
);

test(
	'the demo empty node state explains that node management is unavailable',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		const nodeClient = rpcClient.node as unknown as Record<string, unknown>;
		const originalListNodes = nodeClient.listNodes;
		nodeClient.listNodes = async () => ({ nodes: [] });

		try {
			const { default: NodeSettings } = await import('$lib/features/settings/node-settings.svelte');
			const target = await mountUi(NodeSettings);
			await waitFor(
				() => (target.textContent ?? '').includes('No Docker nodes found'),
				'the empty node state renders'
			);

			assert.match(
				target.textContent ?? '',
				/Docker node management is not available in the public demo\./
			);
			assert.ok(target.querySelector('[data-demo-node-management-refusal]'));
			assert.equal(
				buttonByText(target, 'Add Docker node'),
				undefined,
				'the demo empty state still omits the Add control'
			);
			assert.equal(errorToasts.length, 0);
		} finally {
			nodeClient.listNodes = originalListNodes;
		}
	}
);

test('module template creation is not offered in the demo', { timeout: 20_000 }, async () => {
	errorToasts.length = 0;
	const { default: TemplateManagement } =
		await import('../../../routes/modules/TemplateManagement.svelte');
	const target = await mountUi(TemplateManagement);
	await waitFor(
		() => (target.textContent ?? '').includes('Creating module templates is not available'),
		'the template refusal renders'
	);

	assert.equal(buttonByText(target, 'Create Template'), undefined);
	assert.ok(target.querySelector('[data-demo-create-template-refusal]'));
	assert.equal(errorToasts.length, 0);
});

test(
	'the ordinary template manager still offers Create Template',
	{ timeout: 20_000 },
	async () => {
		const { default: TemplateManagement } =
			await import('../../../routes/modules/TemplateManagement.svelte');
		const target = await mountUi(TemplateManagement, { demoMode: false });
		const create = buttonByText(target, 'Create Template');
		assert.ok(create, 'the product build keeps its create affordance');
		assert.equal(create.disabled, false);
	}
);

test('credential fields that cannot work are absent in the demo', { timeout: 20_000 }, async () => {
	errorToasts.length = 0;
	const { default: ApiKeysSettings } =
		await import('$lib/features/settings/api-keys-settings.svelte');
	const target = await mountUi(ApiKeysSettings);
	await waitFor(
		() => (target.textContent ?? '').includes('credentials is unavailable'),
		'the credential refusal renders'
	);

	assert.equal(target.querySelector('#cf-api-key'), null);
	assert.equal(target.querySelector('#modrinth-token'), null);
	assert.equal(target.querySelector('#modrinth-ua'), null);
	assert.equal(buttonByText(target, 'Save API keys'), undefined);
	assert.doesNotMatch(target.textContent ?? '', /unimplemented|unknown config key/i);
	assert.equal(errorToasts.length, 0);
});

test('the ordinary API-key form keeps its credential inputs', { timeout: 20_000 }, async () => {
	const { default: ApiKeysSettings } =
		await import('$lib/features/settings/api-keys-settings.svelte');
	const target = await mountUi(ApiKeysSettings, { demoMode: false });
	await waitFor(() => target.querySelector('#cf-api-key') !== null, 'credential input renders');
	assert.ok(target.querySelector('#modrinth-token'));
	assert.ok(buttonByText(target, 'Save API keys'));
});

test(
	'the settings tab bar stays stable while the auth panel renders',
	{ timeout: 20_000 },
	async () => {
		pageState.url = new URL('http://localhost/settings?tab=auth');
		const { default: SettingsPage } = await import('../../../routes/settings/+page.svelte');
		const target = await mountUi(SettingsPage, {});

		await waitFor(
			() => (target.textContent ?? '').includes('Authentication settings are not available'),
			'the auth tab renders its demo panel'
		);
		for (const label of ['Routing', 'Auth', 'Logs', 'Users', 'Roles']) {
			assert.ok(
				[...target.querySelectorAll('button')].some(
					(button) => (button.textContent ?? '').trim() === label
				),
				`the ${label} tab remains in the settings navigation`
			);
		}
		assert.doesNotMatch(target.textContent ?? '', /Settings unavailable/);
		pageState.url = new URL('http://localhost/settings');
	}
);
