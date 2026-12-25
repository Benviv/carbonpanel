// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the shell-owned profile popup. The public-demo session
// must replace the credential form with the shared honest notice, while the
// ordinary product path keeps the password form and ChangePassword call.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

let demoSession = false;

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
	page: { url: new URL('http://localhost/'), params: {}, data: {}, state: {} }
}));

// The demo build aliases this module to the public-demo session adapter. Both
// the /profile route and the shell popup must read the same seam.
mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: 'test',
	isPublicDemoSession: () => demoSession,
	preparePanelSession: async () => {}
}));

const flush = async (ms = 60) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 5_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

const { create } = await import('@bufbuild/protobuf');
const { UserSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');

const user = create(UserSchema, {
	id: 'user-1',
	username: 'alice',
	email: 'alice@example.com',
	authProvider: 'local',
	isActive: true,
	roles: ['admin'],
	localRoles: ['admin'],
	oidcRoles: []
});

const nodeClient = rpcClient.node as unknown as Record<string, unknown>;
const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const originalListNodes = nodeClient.listNodes;
const originalChangePassword = authClient.changePassword;
let changePasswordCalls = 0;

nodeClient.listNodes = async () => ({ nodes: [] });
authClient.changePassword = async () => {
	changePasswordCalls += 1;
	return {};
};

function restoreUser() {
	authStore.restoreState({
		user,
		token: 'test-token',
		permissions: [],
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

const { mount, unmount } = await import('svelte');
const { default: CarbonShell } = await import('./CarbonShell.svelte');

let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	nodeClient.listNodes = originalListNodes;
	authClient.changePassword = originalChangePassword;
	document.body.innerHTML = '';
});

async function mountShell() {
	cleanup?.();
	document.body.innerHTML = '';
	restoreUser();
	const target = document.createElement('div');
	document.body.append(target);
	const instance = mount(CarbonShell as never, { target, props: {} });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};
	await flush(80);
	return target;
}

async function openProfileDialog(target: HTMLElement) {
	const trigger = target.querySelector<HTMLButtonElement>('button[aria-haspopup="menu"]');
	assert.ok(trigger, 'the shell renders the profile menu trigger');
	trigger.click();

	const findProfileItem = () =>
		[...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(button) => (button.textContent ?? '').replace(/\s+/g, ' ').trim() === 'Profile'
		);
	await waitFor(() => findProfileItem() !== undefined, 'the profile menu opens');
	findProfileItem()!.click();

	await waitFor(
		() => profileDialog() !== undefined,
		'the shell-owned profile dialog opens instead of the menu closing'
	);
	return profileDialog() as HTMLElement;
}

function profileDialog(): HTMLElement | undefined {
	return [...document.querySelectorAll<HTMLElement>('[role="dialog"]')].find((dialog) =>
		(dialog.textContent ?? '').includes('Profile')
	);
}

function buttonByText(root: ParentNode, text: string): HTMLButtonElement | undefined {
	return [...root.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
		(button.textContent ?? '').replace(/\s+/g, ' ').trim().includes(text)
	);
}

function setInput(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	input.dispatchEvent(new Event('change', { bubbles: true }));
}

test('demo profile popup shows the credential notice and no password controls', async () => {
	demoSession = true;
	changePasswordCalls = 0;

	const target = await mountShell();
	const dialog = await openProfileDialog(target);

	await waitFor(
		() => /Credential changes are not available in the public demo/.test(dialog.textContent ?? ''),
		'the shared credential-unavailable notice renders'
	);

	const text = (dialog.textContent ?? '').replace(/\s+/g, ' ');
	assert.match(text, /synthetic session, so no password, provider, or recovery key is accepted/);
	assert.equal(dialog.querySelector('input[type="password"]'), null, 'no password inputs render');
	assert.equal(
		dialog.querySelector('input[autocomplete="current-password"]'),
		null,
		'no current-password field renders'
	);
	assert.equal(buttonByText(dialog, 'Update password'), undefined, 'no dead update action renders');
	assert.doesNotMatch(text, /Change password/, 'the demo does not promise a password change');
	assert.match(text, /Manage profile and API tokens/, 'the link describes the demo scope');
	assert.doesNotMatch(text, /Manage profile, password and API tokens/);
	assert.match(text, /alice/, 'the read-only identity summary remains');
	assert.ok(dialog.querySelector('a[href="/profile"]'), 'the /profile link remains');
	assert.equal(changePasswordCalls, 0, 'the demo popup never calls ChangePassword');
});

test('production profile popup keeps the password form and ChangePassword path', async () => {
	demoSession = false;
	changePasswordCalls = 0;

	const target = await mountShell();
	const dialog = await openProfileDialog(target);

	await waitFor(
		() => dialog.querySelector('input[autocomplete="current-password"]') !== null,
		'the production password form renders'
	);

	const text = dialog.textContent ?? '';
	assert.equal(
		dialog.querySelectorAll('input[type="password"]').length,
		3,
		'current, new and confirm password inputs render'
	);
	assert.ok(buttonByText(dialog, 'Update password'), 'the update action renders');
	assert.match(text, /Change password/);
	assert.match(text, /Manage profile, password and API tokens/);
	assert.doesNotMatch(text, /Credential changes are not available in the public demo/);

	setInput(
		dialog.querySelector<HTMLInputElement>('input[autocomplete="current-password"]')!,
		'old-password'
	);
	const newPasswordInputs = dialog.querySelectorAll<HTMLInputElement>(
		'input[autocomplete="new-password"]'
	);
	assert.equal(newPasswordInputs.length, 2, 'new and confirm fields are present');
	setInput(newPasswordInputs[0], 'new-password-12345');
	setInput(newPasswordInputs[1], 'new-password-12345');
	await flush(20);

	buttonByText(dialog, 'Update password')!.click();
	await waitFor(() => changePasswordCalls === 1, 'the production form calls ChangePassword');
	await waitFor(
		() => /Password changed\./.test(dialog.textContent ?? ''),
		'the success state renders after the change'
	);
	assert.match(dialog.textContent ?? '', /Password changed\./);
});
