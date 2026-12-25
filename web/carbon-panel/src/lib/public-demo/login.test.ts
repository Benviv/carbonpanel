// SPDX-License-Identifier: MPL-2.0
// Mount the child before the layout has had any opportunity to install its guard.
import test from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

const { get, writable } = await import('svelte/store');
const { mount, unmount } = await import('svelte');
const auth = writable({ isAuthenticated: false, isLoading: false });
let demo = true;
let adapterLoads = 0;
const calls: string[] = [];
mock.module('$app/navigation', () => ({
	goto: async (path: string, options: { replaceState?: boolean }) => {
		calls.push(`goto ${path} replace=${options?.replaceState}`);
	}
}));
mock.module('$app/paths', () => ({ resolve: (path: string) => path, asset: () => '' }));
mock.module('$app/env', () => ({ browser: true }));
mock.module('@lucide/svelte', () => ({
	Loader2: () => {},
	AlertCircle: () => {},
	TicketCheck: () => {},
	KeyRound: () => {},
	Shield: () => {}
}));
mock.module('$lib/components/carbon', () => ({
	CarbonButton: () => {},
	CarbonTextInput: () => {},
	CarbonTabs: () => {}
}));
mock.module('$lib/stores/auth', () => ({
	authStore: {
		subscribe: auth.subscribe,
		restoreState: auth.set,
		checkAuthStatus: () => {
			calls.push('auth status');
			return new Promise(() => {});
		}
	}
}));
mock.module('$lib/api/rpc-client', () => ({ rpcClient: {}, silentCallOptions: {} }));
mock.module('./guard', () => ({ installPublicDemoNetworkGuard: () => true }));
mock.module('./fleet-loader', () => ({
	loadOptionalFleetAdapters: () => {
		adapterLoads++;
		return [];
	}
}));
const session = await import('./session');
mock.module('$lib/api/panel-session', () => ({
	isPublicDemoSession: () => demo,
	preparePanelSession: session.preparePanelSession
}));
const { default: Login } = await import('../../routes/login/+page.svelte');

async function mountCallback() {
	calls.length = 0;
	auth.set({ isAuthenticated: false, isLoading: false });
	const dom = window as typeof window & { happyDOM: { setURL(url: string): void } };
	dom.happyDOM.setURL('http://localhost/login?code=fixture');
	assert.equal(window.location.search, '?code=fixture');
	const original = globalThis.fetch;
	globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
		calls.push(`${init?.method} ${input}`);
		return new Response(null, { status: 400 });
	}) as typeof fetch;
	const target = document.createElement('div');
	document.body.append(target);
	try {
		const page = mount(Login, { target });
		await new Promise((resolve) => setTimeout(resolve, 0));
		await unmount(page);
	} finally {
		globalThis.fetch = original;
		target.remove();
	}
}

test('demo callback bootstraps locally before any login request, including after sign-out', async () => {
	demo = true;
	await mountCallback();
	assert.deepEqual(calls, ['goto / replace=true']);
	assert.equal(get(auth).isAuthenticated, true);
	await mountCallback();
	assert.deepEqual(calls, ['goto / replace=true']);
	assert.equal(get(auth).isAuthenticated, true);
	assert.equal(get(auth).isLoading, false);
	assert.equal(adapterLoads, 1);
});

test('ordinary callback still posts the exchange before checking sign-in state', async () => {
	demo = false;
	await mountCallback();
	assert.deepEqual(calls, ['POST /api/v1/auth/oidc/exchange', 'auth status']);
	assert.equal(window.location.search, '');
});
