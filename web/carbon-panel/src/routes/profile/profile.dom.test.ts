// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the public-demo /profile route. The page must load its
// synthetic identity without rendering an app error, and API tokens must be an
// explicit empty demo surface rather than an Unimplemented request or a dead
// create control. The registered handler is read-only and stateless.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

const pageState = {
	url: new URL('http://localhost/profile'),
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
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({ page: pageState }));

// The demo build aliases this module to the public-demo session adapter. The
// route must take its honest token/password branch from that same seam.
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

async function waitFor(check: () => boolean, message: string, timeoutMs = 20_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { mount, unmount } = await import('svelte');
const { AuthService } = await import('$lib/proto/carbonpanel/v1/auth_pb');
// Register the real boot handlers on the shared test runtime, then dispatch the
// generated AuthService client through the same registered object the demo uses.
await import('$lib/public-demo/boot');
const { getPublicDemoRuntime } = await import('$lib/public-demo/runtime');
const runtime = getPublicDemoRuntime();
const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});
const authClient = createClient(AuthService, transport);

const calls: string[] = [];
const recordingAuth = new Proxy(authClient, {
	get(target, property, receiver) {
		const value = Reflect.get(target, property, receiver);
		if (typeof property === 'string' && typeof value === 'function') {
			return (...args: unknown[]) => {
				calls.push(property);
				return value.apply(target, args);
			};
		}
		return value;
	}
});

const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const rpc = rpcClient as unknown as { auth: unknown };
const originalAuth = rpc.auth;
rpc.auth = recordingAuth;

let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	rpc.auth = originalAuth;
	document.body.innerHTML = '';
});

function restoreDemoAuth() {
	const session = runtime.currentModel.session;
	authStore.restoreState({
		user: session.user,
		token: session.token,
		permissions: session.permissions,
		isAuthenticated: true,
		isLoading: false,
		localAuthEnabled: true,
		oidcEnabled: false,
		canLinkOidc: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: false
	});
}

async function mountUi(component: unknown) {
	cleanup?.();
	document.body.innerHTML = '';
	const target = document.createElement('div');
	document.body.append(target);
	const instance = mount(component as never, { target, props: {} });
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
	'/profile renders no app error and states the token seam is unavailable',
	{ timeout: 20_000 },
	async () => {
		runtime.reset();
		restoreDemoAuth();
		calls.length = 0;
		errorToasts.length = 0;

		const { default: ProfilePage } = await import('./+page.svelte');
		const target = await mountUi(ProfilePage);

		await waitFor(
			() => (target.textContent ?? '').includes('API tokens are not available in the public demo'),
			'the honest empty token state renders'
		);

		const text = target.textContent ?? '';
		assert.doesNotMatch(
			text,
			/Failed to load|\[unimplemented\]|unimplemented|HTTP\s*501|not implemented/i
		);
		assert.doesNotMatch(text, /Failed to load profile/);
		assert.match(text, /synthetic session cannot create, list, or store API tokens/);
		assert.match(text, /Credential changes are not available in the public demo/);
		assert.equal(target.querySelector('[role="alert"]'), null, 'no app-error alert is rendered');
		assert.equal(errorToasts.length, 0, 'the route does not toast a failure');

		assert.equal(
			buttonByText(target, 'Create token'),
			undefined,
			'the demo has no dead create control'
		);
		assert.equal(
			target.querySelector('button[title="Revoke token"]'),
			null,
			'the empty demo list exposes no revoke control'
		);
		assert.deepEqual(calls, ['listAPITokens'], 'the route makes only the modeled token read');
		assert.ok(!calls.includes('createAPIToken'));
		assert.ok(!calls.includes('deleteAPIToken'));

		const listed = await authClient.listAPITokens({});
		assert.deepEqual(listed.apiTokens, [], 'the registered handler returns a bounded empty list');
		assert.equal(errorToasts.length, 0);
	}
);

test(
	'the token seam stays empty and stateless across a demo reset',
	{ timeout: 20_000 },
	async () => {
		runtime.reset();
		restoreDemoAuth();

		const before = await authClient.listAPITokens({});
		assert.deepEqual(before.apiTokens, []);
		const generation = runtime.properties().generation;

		runtime.reset();
		restoreDemoAuth();

		const after = await authClient.listAPITokens({});
		assert.deepEqual(after.apiTokens, [], 'a reset cannot introduce a synthetic token');
		assert.equal(runtime.properties().generation, generation + 1);
	}
);
