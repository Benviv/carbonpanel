// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for a public-demo player refusal. The production transport
// interceptor toasts the failed RPC and tags it; PlayerActions must surface the
// specific demo sentence inline without adding a second toast over the row.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

const pageState = {
	url: new URL('http://localhost/servers/demo-server-vanilla/players'),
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
const successToasts: string[] = [];
const infoToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: (message: unknown) => successToasts.push(String(message)),
		warning: (message: unknown) => successToasts.push(String(message)),
		info: (message: unknown) => infoToasts.push(String(message))
	}
}));

const flush = async (ms = 40) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 15_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

function textOf(element: Element | null): string {
	return (element?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

const { create } = await import('@bufbuild/protobuf');
const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { PermissionSchema, UserSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { PlayerService } = await import('$lib/proto/carbonpanel/v1/player_pb');
const { PublicDemoRuntime } = await import('$lib/public-demo/runtime');
const { registerPublicDemoPlayers } = await import('$lib/public-demo/players/register');
const { rpcClient, authInterceptor } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const { mount, unmount } = await import('svelte');
const { default: PlayerActions } = await import('./PlayerActions.svelte');

const KICK_REFUSAL = 'Kicking players is unavailable in the public demo; no player was changed.';

const runtime = new PublicDemoRuntime();
registerPublicDemoPlayers(runtime);
const transport = createRouterTransport(
	(router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	},
	{ transport: { interceptors: [authInterceptor] } }
);
const originalPlayer = rpcClient.player;
(rpcClient as unknown as Record<string, unknown>).player = createClient(PlayerService, transport);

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

let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	(rpcClient as unknown as Record<string, unknown>).player = originalPlayer;
	document.body.innerHTML = '';
});

function buttonByExactText(
	text: string,
	root: ParentNode = document
): HTMLButtonElement | undefined {
	return [...root.querySelectorAll<HTMLButtonElement>('button')].find(
		(button) => textOf(button) === text
	);
}

test(
	'a demo kick refusal shows the specific sentence inline and exactly one toast',
	{ timeout: 20_000 },
	async () => {
		errorToasts.length = 0;
		successToasts.length = 0;
		infoToasts.length = 0;
		document.body.innerHTML = '';
		const target = document.createElement('div');
		document.body.appendChild(target);
		let doneCalls = 0;
		const instance = mount(PlayerActions as never, {
			target,
			props: {
				serverId: 'demo-server-vanilla',
				targets: [{ identityKey: 'demo_alex', name: 'Alex' }],
				action: 'kick',
				onDone: () => {
					doneCalls += 1;
				}
			}
		});
		cleanup = () => {
			unmount(instance);
			target.remove();
			cleanup = null;
		};
		await flush(120);

		buttonByExactText('Kick')?.click();
		await waitFor(
			() => document.querySelector('[role="dialog"]') !== null,
			'the kick confirmation opens'
		);
		const dialog = document.querySelector('[role="dialog"]');
		assert.ok(dialog);
		const confirm = buttonByExactText('Kick', dialog);
		assert.ok(confirm, 'the dialog confirm button renders');
		confirm.click();

		await waitFor(() => errorToasts.length > 0, 'the refusal toast renders');
		await waitFor(
			() => document.querySelector('[role="alert"]') !== null,
			'the inline refusal renders'
		);
		await flush(80);

		assert.equal(errorToasts.length, 1, 'the interceptor toast is not duplicated');
		assert.equal(errorToasts[0], KICK_REFUSAL);
		const inline = textOf(document.querySelector('[role="alert"]'));
		assert.equal(inline, KICK_REFUSAL, 'the inline error is the specific demo sentence');
		assert.doesNotMatch(
			inline,
			/not supported by the connected server|unimplemented/i,
			'the generic Unimplemented sentence never reaches the row'
		);
		assert.equal(successToasts.length, 0, 'a refusal never reports success');
		assert.equal(doneCalls, 0, 'a refusal never refreshes as if it succeeded');
		assert.ok(
			!(document.body.textContent ?? '').includes('Action results'),
			'the refusal does not fabricate a result row'
		);
	}
);
