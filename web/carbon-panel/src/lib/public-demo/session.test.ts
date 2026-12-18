// SPDX-License-Identifier: MPL-2.0
// Demo session persistence: the synthetic placeholder token never reaches
// cp_session/localStorage, and demo downloads stay local Blob URLs.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

mock.module('$app/env', () => ({ browser: false }));

const { Code, ConnectError } = await import('@connectrpc/connect');
const { persistBrowserSession, syncSessionCookie } = await import('$lib/api/auth-persistence');
const { demoDownloadPayload, resolveStreamDownloadUrl } = await import('./download-url');
const { clearDemoStorage, resetPublicDemo } = await import('./reset');
const { PERSIST_BROWSER_SESSION } = await import('./session-persistence');

function clearCredentialShapes(): void {
	localStorage.removeItem('auth_token');
	document.cookie = 'cp_session=; Path=/; SameSite=Strict; Max-Age=0';
}

afterEach(() => {
	clearCredentialShapes();
	localStorage.clear();
});

test('demo login refresh and token persistence never write browser credentials', () => {
	assert.equal(PERSIST_BROWSER_SESSION, false);
	clearCredentialShapes();

	// The post-login renewal and token-setter paths pass the build-selected
	// constant; with browser behaviour enabled these calls must still no-op.
	syncSessionCookie('demo-session-login', PERSIST_BROWSER_SESSION);
	persistBrowserSession('demo-session-login', {
		enabled: PERSIST_BROWSER_SESSION,
		isBrowser: true
	});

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

test('direct clear removes only demo credential state', () => {
	localStorage.setItem('auth_token', 'stale');
	localStorage.setItem('unrelated', 'keep');
	document.cookie = 'cp_session=stale; Path=/; SameSite=Strict';
	clearDemoStorage();
	assert.equal(localStorage.getItem('auth_token'), null);
	assert.equal(localStorage.getItem('unrelated'), 'keep');
	assert.equal(document.cookie.includes('cp_session='), false);
});
