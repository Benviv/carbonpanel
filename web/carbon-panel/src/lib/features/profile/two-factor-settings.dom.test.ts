// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the profile two-factor section's status.

import test, { after, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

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
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/profile'), params: {}, data: {}, state: {} }
}));

const { create } = await import('@bufbuild/protobuf');
const { TimestampSchema } = await import('@bufbuild/protobuf/wkt');

type Status = {
	enabled: boolean;
	enabledAt?: ReturnType<typeof create<typeof TimestampSchema>>;
	recoveryCodesRemaining: number;
	canManage: boolean;
};
let status: Status;
let statusCalls = 0;

const { rpcClient } = await import('$lib/api/rpc-client');
const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const realGetTwoFactorStatus = rpcClient.auth.getTwoFactorStatus.bind(rpcClient.auth);
authClient.getTwoFactorStatus = async () => {
	statusCalls++;
	return { ...status };
};

after(() => {
	authClient.getTwoFactorStatus = realGetTwoFactorStatus;
});

beforeEach(() => {
	status = { enabled: false, recoveryCodesRemaining: 0, canManage: true };
	statusCalls = 0;
});

const { mount, unmount } = await import('svelte');
const { default: TwoFactorSettings } = await import('./two-factor-settings.svelte');

const flush = (ms = 80) => new Promise((resolve) => setTimeout(resolve, ms));

async function mountUi(authProvider = 'local') {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(TwoFactorSettings as never, { target, props: { authProvider } });
	await flush();
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

test('an SSO account is told its identity provider owns two-factor', async () => {
	const ui = await mountUi('oidc');
	try {
		assert.ok(ui.target.querySelector('[data-testid="two-factor-sso"]'));
		assert.equal(statusCalls, 0, 'no status request for an account without a password');
		assert.equal(ui.target.querySelectorAll('button').length, 0);
	} finally {
		ui.unmount();
	}
});

test('a session that cannot manage two-factor sees why and no actions', async () => {
	status = { enabled: true, recoveryCodesRemaining: 8, canManage: false };
	const ui = await mountUi();
	try {
		assert.ok(ui.target.querySelector('[data-testid="two-factor-needs-password-session"]'));
		assert.match(ui.target.textContent ?? '', /On/);
		assert.equal(ui.target.querySelectorAll('button').length, 0);
	} finally {
		ui.unmount();
	}
});

test('status shows whether it is on, since when, and the recovery codes left', async () => {
	let ui = await mountUi();
	try {
		assert.match(ui.target.textContent ?? '', /Off/);
		assert.doesNotMatch(ui.target.textContent ?? '', /Recovery codes left/);
	} finally {
		ui.unmount();
	}
	status = {
		enabled: true,
		enabledAt: create(TimestampSchema, { seconds: 1_700_000_000n, nanos: 0 }),
		recoveryCodesRemaining: 9,
		canManage: true
	};
	ui = await mountUi();
	try {
		assert.match(ui.target.textContent ?? '', /On/);
		assert.match(ui.target.textContent ?? '', /Turned on/);
		assert.match(ui.target.textContent ?? '', /Recovery codes left\s*9/);
		assert.equal(ui.target.querySelector('[data-testid="two-factor-low-codes"]'), null);
	} finally {
		ui.unmount();
	}
});

test('the low-codes warning starts at three', async () => {
	status = { enabled: true, recoveryCodesRemaining: 4, canManage: true };
	let ui = await mountUi();
	try {
		assert.equal(ui.target.querySelector('[data-testid="two-factor-low-codes"]'), null);
	} finally {
		ui.unmount();
	}
	status = { enabled: true, recoveryCodesRemaining: 3, canManage: true };
	ui = await mountUi();
	try {
		assert.ok(ui.target.querySelector('[data-testid="two-factor-low-codes"]'));
	} finally {
		ui.unmount();
	}
});
