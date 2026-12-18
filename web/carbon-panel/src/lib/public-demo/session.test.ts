// SPDX-License-Identifier: MPL-2.0
// Demo session persistence: the synthetic placeholder token never reaches
// cp_session/localStorage, and demo downloads stay local Blob URLs.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/navigation', () => ({ goto: async () => {} }));
mock.module('$app/paths', () => ({ resolve: (path: string) => path }));
mock.module('$lib/api/rpc-client', () => ({ rpcClient: {} }));
const demoPersistence = await import('./session-persistence');
mock.module('$lib/api/session-persistence', () => demoPersistence);

const { Code, ConnectError } = await import('@connectrpc/connect');
const { persistBrowserSession, syncSessionCookie } = await import('$lib/api/auth-persistence');
const { demoDownloadPayload, resolveStreamDownloadUrl } = await import('./download-url');
const { clearDemoStorage, resetPublicDemo } = await import('./reset');
const { PERSIST_BROWSER_SESSION } = demoPersistence;

function clearCredentialShapes(): void {
	localStorage.removeItem('auth_token');
	document.cookie = 'cp_session=; Path=/; SameSite=Strict; Max-Age=0';
}

afterEach(() => {
	clearCredentialShapes();
	localStorage.clear();
	sessionStorage.clear();
});

test('demo never reads inherited browser credentials at startup or from auth fallbacks', async () => {
	const reads: string[] = [];
	const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
	assert.ok(original);
	Object.defineProperty(globalThis, 'localStorage', {
		configurable: true,
		value: {
			getItem(key: string) {
				reads.push(key);
				return null;
			}
		}
	});
	try {
		const { authStore } = await import('$lib/stores/auth');
		assert.deepEqual(authStore.getHeaders(), {});
		assert.equal(authStore.getToken(), null);
		assert.deepEqual(reads, []);
	} finally {
		Object.defineProperty(globalThis, 'localStorage', original);
	}
});

test('demo login refresh and token persistence never write browser credentials', () => {
	assert.equal(PERSIST_BROWSER_SESSION, false);
	clearCredentialShapes();

	// Use the same build-selected defaults as the auth store.
	syncSessionCookie('demo-session-login');
	persistBrowserSession('demo-session-login');

	assert.equal(localStorage.getItem('auth_token'), null);
	assert.equal(document.cookie.includes('cp_session='), false);
});

test('demo downloads return a local Blob and reserve /api for refusal', () => {
	const url = resolveStreamDownloadUrl('/api/v1/download/session-1');
	assert.match(url, /^blob:/);
	const body = demoDownloadPayload('session-1');
	assert.match(body, /Carbon Panel public demo download/);
	assert.match(body, /session: session-1/);
	URL.revokeObjectURL(url);

	assert.throws(
		() => resolveStreamDownloadUrl('/api/v1/servers'),
		(error: unknown) => error instanceof ConnectError && error.code === Code.Unimplemented
	);
	assert.equal(localStorage.getItem('auth_token'), null);
	assert.equal(document.cookie.includes('cp_session='), false);
});

test('demo reset clears a leftover credential cookie', () => {
	localStorage.setItem('auth_token', 'stale');
	document.cookie = 'cp_session=stale; Path=/; SameSite=Strict';
	assert.equal(localStorage.getItem('auth_token'), 'stale');

	// Reset performs a hard navigation; the storage part is what this test owns.
	try {
		resetPublicDemo();
	} catch {
		// A navigation-capable test DOM may refuse the document change.
	}
	assert.equal(localStorage.getItem('auth_token'), null);
	assert.equal(document.cookie.includes('cp_session='), false);
});

test('cleanup removes credential and demo keys but preserves unrelated browser state', () => {
	for (const storage of [localStorage, sessionStorage]) {
		storage.setItem('auth_token', '');
		storage.setItem('unrelated', 'keep');
		storage.setItem('carbon-public-demo:state', 'drop');
		storage.setItem('carbon-public-demo:second', 'drop');
	}
	document.cookie = 'cp_session=stale; Path=/; SameSite=Strict';
	clearDemoStorage();
	for (const storage of [localStorage, sessionStorage]) {
		assert.equal(storage.getItem('auth_token'), null);
		assert.equal(storage.getItem('unrelated'), 'keep');
		assert.equal(storage.getItem('carbon-public-demo:state'), null);
		assert.equal(storage.getItem('carbon-public-demo:second'), null);
	}
	assert.equal(document.cookie.includes('cp_session='), false);
});
