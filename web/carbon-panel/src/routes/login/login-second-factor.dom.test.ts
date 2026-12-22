// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the two-factor step of the sign-in page: the code
// step replaces the password form, recovery codes can be used instead, a wrong
// code keeps the step, and an expired step returns to the password.

import test, { after, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

const navigations: string[] = [];
mock.module('$app/navigation', () => ({
	goto: (path: string) => {
		navigations.push(path);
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
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/login'), params: {}, data: {}, state: {} }
}));
mock.module('svelte-sonner', () => ({
	toast: { error: () => {}, success: () => {}, info: () => {} }
}));

const { Code, ConnectError } = await import('@connectrpc/connect');
const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const { mount, unmount } = await import('svelte');
const { default: LoginPage } = await import('./+page.svelte');

type VerifyRequest = { challenge: string; totpCode: string; recoveryCode: string };
const loginCalls: unknown[] = [];
const verifyCalls: VerifyRequest[] = [];
let verifyResult: () => Promise<unknown> = async () => ({ token: 'session-token', user });

const user = { id: 'user-1', username: 'alice' };
const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const realAuthMethods = Object.fromEntries(
	['getAuthStatus', 'login', 'logout', 'verifySecondFactor', 'getCurrentUser'].map((name) => [
		name,
		(authClient[name] as (...args: unknown[]) => unknown).bind(authClient)
	])
);
Object.assign(authClient, {
	getAuthStatus: async () => ({
		localAuthEnabled: true,
		oidcEnabled: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: false
	}),
	login: async (request: unknown) => {
		loginCalls.push(request);
		return { token: '', secondFactorRequired: true, secondFactorChallenge: 'challenge-1' };
	},
	verifySecondFactor: async (request: VerifyRequest) => {
		verifyCalls.push(request);
		return verifyResult();
	},
	logout: async () => ({}),
	getCurrentUser: async () => ({ user, permissions: [], canLinkOidc: false })
});

after(() => {
	Object.assign(authClient, realAuthMethods);
});

beforeEach(async () => {
	await authStore.logout();
	loginCalls.length = 0;
	verifyCalls.length = 0;
	navigations.length = 0;
	verifyResult = async () => ({ token: 'session-token', user });
});

const flush = async (ms = 60) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function mountPage() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(LoginPage as never, { target });
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function byTestId(root: ParentNode, id: string): HTMLInputElement {
	const el = root.querySelector<HTMLInputElement>(`[data-testid="${id}"]`);
	assert.ok(el, `missing [data-testid="${id}"]`);
	return el;
}

async function type(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	await flush(10);
}

function buttonNamed(root: ParentNode, name: string): HTMLButtonElement {
	const button = Array.from(root.querySelectorAll('button')).find(
		(b) => b.textContent?.trim() === name
	);
	assert.ok(button, `missing button "${name}"`);
	return button;
}

async function submitPassword(root: HTMLElement) {
	await flush();
	await type(byTestId(root, 'auth-login-username'), 'alice');
	await type(byTestId(root, 'auth-login-password'), 'correct horse');
	byTestId(root, 'auth-login-password').form!.requestSubmit();
	await flush();
}

test('a correct password for a two-factor account asks for the code', async () => {
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		assert.equal(loginCalls.length, 1);
		const step = ui.target.querySelector('[data-testid="auth-second-factor"]');
		assert.ok(step, 'the code step replaces the password form');
		assert.equal(ui.target.querySelector('[data-testid="auth-login-password"]'), null);
		assert.equal(document.activeElement, byTestId(ui.target, 'auth-second-factor-code'));
		assert.equal(
			byTestId(ui.target, 'auth-second-factor-code').getAttribute('autocomplete'),
			'one-time-code'
		);
		assert.ok(
			!ui.target.textContent?.includes('Use a recovery key'),
			'the panel recovery-key reset is hidden during the code step'
		);
		assert.equal(navigations.length, 0, 'no navigation before the code is verified');

		await type(byTestId(ui.target, 'auth-second-factor-code'), '123 456');
		(step as HTMLFormElement).requestSubmit();
		await flush(200);

		assert.deepEqual(
			verifyCalls.map((c) => [c.challenge, c.totpCode, c.recoveryCode]),
			[['challenge-1', '123 456', '']]
		);
		assert.ok(navigations.includes('/'), 'a verified code signs in');
	} finally {
		ui.unmount();
	}
});

test('a recovery code can replace the authenticator code', async () => {
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		buttonNamed(ui.target, 'Use a recovery code').click();
		await flush();
		const input = byTestId(ui.target, 'auth-second-factor-recovery-code');
		assert.equal(document.activeElement, input);
		await type(input, 'abcd-efgh-ijkl-mnop');
		input.form!.requestSubmit();
		await flush(200);
		assert.deepEqual(
			verifyCalls.map((c) => [c.totpCode, c.recoveryCode]),
			[['', 'abcd-efgh-ijkl-mnop']]
		);
	} finally {
		ui.unmount();
	}
});

test('a wrong code keeps the code step and clears the field', async () => {
	verifyResult = async () => {
		throw new ConnectError('invalid two-factor code', Code.Unauthenticated);
	};
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		const input = byTestId(ui.target, 'auth-second-factor-code');
		await type(input, '000000');
		input.form!.requestSubmit();
		await flush();
		assert.ok(ui.target.querySelector('[data-testid="auth-second-factor"]'), 'still on the step');
		assert.equal(byTestId(ui.target, 'auth-second-factor-code').value, '');
		assert.match(ui.target.querySelector('[role="alert"]')?.textContent ?? '', /not valid/);
		assert.equal(navigations.length, 0);
	} finally {
		ui.unmount();
	}
});

test('a server failure keeps the code step and does not call the code wrong', async () => {
	verifyResult = async () => {
		throw new ConnectError('unavailable', Code.Unavailable);
	};
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		const input = byTestId(ui.target, 'auth-second-factor-code');
		await type(input, '123456');
		input.form!.requestSubmit();
		await flush();
		assert.ok(ui.target.querySelector('[data-testid="auth-second-factor"]'), 'still on the step');
		assert.equal(byTestId(ui.target, 'auth-second-factor-code').value, '123456');
		const alert = ui.target.querySelector('[role="alert"]')?.textContent ?? '';
		assert.match(alert, /could not reach the server/);
		assert.doesNotMatch(alert, /not valid/);
		assert.equal(navigations.length, 0);

		// The challenge is kept, so the same step can be retried.
		verifyResult = async () => ({ token: 'session-token', user });
		byTestId(ui.target, 'auth-second-factor-code').form!.requestSubmit();
		await flush(200);
		assert.deepEqual(
			verifyCalls.map((call) => call.challenge),
			['challenge-1', 'challenge-1']
		);
	} finally {
		ui.unmount();
	}
});

test('an expired step returns to the password form', async () => {
	verifyResult = async () => {
		throw new ConnectError(
			'sign-in challenge expired or invalid; sign in again',
			Code.FailedPrecondition
		);
	};
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		const input = byTestId(ui.target, 'auth-second-factor-code');
		await type(input, '123456');
		input.form!.requestSubmit();
		await flush();
		assert.equal(ui.target.querySelector('[data-testid="auth-second-factor"]'), null);
		assert.ok(ui.target.querySelector('[data-testid="auth-login-password"]'));
		assert.match(ui.target.querySelector('[role="alert"]')?.textContent ?? '', /sign in again/);
	} finally {
		ui.unmount();
	}
});

test('back to sign in leaves the code step without a session', async () => {
	const ui = mountPage();
	try {
		await submitPassword(ui.target);
		buttonNamed(ui.target, 'Back to sign in').click();
		await flush();
		assert.equal(ui.target.querySelector('[data-testid="auth-second-factor"]'), null);
		assert.equal(byTestId(ui.target, 'auth-login-password').value, '', 'password is not kept');
		assert.equal(verifyCalls.length, 0);
	} finally {
		ui.unmount();
	}
});
