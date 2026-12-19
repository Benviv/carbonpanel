// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the auth settings session-timeout field: clearing the
// field must surface the existing validation state, not throw a page error.

import test, { after } from 'node:test';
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
	page: { url: new URL('http://localhost/'), params: {}, data: {}, state: {} }
}));

const errorToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: () => {},
		info: () => {}
	}
}));

const authConfig = {
	localAuthEnabled: true,
	allowRegistration: false,
	anonymousAccess: false,
	sessionTimeout: 86400,
	oidcEnabled: true
};

const updateRequests: Array<{ sessionTimeout?: number }> = [];

// Keep the real RPC singleton and auth store, replacing only the methods and
// state this test drives. Module-level mocks are process-global in Bun and
// would otherwise leak into later test files.
const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const authClient = rpcClient.auth as unknown as {
	getAuthConfig: () => Promise<typeof authConfig>;
	updateAuthSettings: (req: { sessionTimeout?: number }) => Promise<{ config: typeof authConfig }>;
	getAuthStatus: () => Promise<{
		localAuthEnabled: boolean;
		oidcEnabled: boolean;
		firstUserSetup: boolean;
		allowRegistration: boolean;
		anonymousAccessEnabled: boolean;
	}>;
	getCurrentUser: () => Promise<{
		user: null;
		permissions: Array<{ resource: string; action: string }>;
		canLinkOidc: boolean;
	}>;
};
const realAuthMethods = {
	getAuthConfig: authClient.getAuthConfig.bind(authClient),
	updateAuthSettings: authClient.updateAuthSettings.bind(authClient),
	getAuthStatus: authClient.getAuthStatus.bind(authClient),
	getCurrentUser: authClient.getCurrentUser.bind(authClient)
};
Object.assign(authClient, {
	getAuthConfig: async () => authConfig,
	updateAuthSettings: async (req: { sessionTimeout?: number }) => {
		updateRequests.push(req);
		return {
			config: {
				...authConfig,
				sessionTimeout: req.sessionTimeout ?? authConfig.sessionTimeout
			}
		};
	},
	getAuthStatus: async () => ({
		localAuthEnabled: false,
		oidcEnabled: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: true
	}),
	getCurrentUser: async () => ({
		user: null,
		permissions: [{ resource: 'settings', action: 'update' }],
		canLinkOidc: false
	})
});

// The component gates its editors on canUpdateSettings; load the real store
// with the settings-update permission instead of replacing the module.
await authStore.checkAuthStatus();

after(async () => {
	try {
		await authStore.logout();
	} finally {
		Object.assign(authClient, realAuthMethods);
	}
});

const { mount, unmount } = await import('svelte');
const { default: AuthSettings } = await import('./auth-settings.svelte');

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function mountUi() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(AuthSettings as never, { target });
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

test('clearing the session timeout shows validation instead of throwing', async () => {
	errorToasts.length = 0;
	const pageErrors: unknown[] = [];
	const onError = (event: ErrorEvent) => pageErrors.push(event.error ?? event.message);
	window.addEventListener('error', onError);
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		assert.equal(input.value, '24', 'the timeout loads as whole hours');

		input.value = '';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await flush();

		assert.deepEqual(pageErrors, [], 'clearing the field must not throw a page error');
		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc')?.textContent?.trim(),
			'Enter the timeout in hours',
			'the existing validation message must explain the empty field'
		);
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');
		assert.equal(save.disabled, true, 'an invalid timeout must keep saving disabled');
	} finally {
		window.removeEventListener('error', onError);
		ui.unmount();
	}
});

test('typing a session timeout parses as hours instead of throwing', async () => {
	errorToasts.length = 0;
	updateRequests.length = 0;
	const pageErrors: unknown[] = [];
	const onError = (event: ErrorEvent) => pageErrors.push(event.error ?? event.message);
	window.addEventListener('error', onError);
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		assert.equal(input.value, '24', 'the timeout loads as whole hours');

		input.value = '12';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await flush();

		assert.deepEqual(pageErrors, [], 'typing a number must not throw a page error');
		assert.equal(input.value, '12', 'the typed timeout must stay on screen');
		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'a valid timeout must clear the validation message'
		);
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');
		assert.equal(save.disabled, false, 'a changed, valid timeout must allow saving');

		save.click();
		await flush();
		assert.equal(updateRequests.length, 1, 'saving must send one update');
		assert.equal(
			updateRequests[0].sessionTimeout,
			12 * 3600,
			'the typed 12 hours must parse to 43200 seconds'
		);
	} finally {
		window.removeEventListener('error', onError);
		ui.unmount();
	}
});

test('an out-of-range session timeout is rejected before the RPC', async () => {
	errorToasts.length = 0;
	updateRequests.length = 0;
	const pageErrors: unknown[] = [];
	const onError = (event: ErrorEvent) => pageErrors.push(event.error ?? event.message);
	window.addEventListener('error', onError);
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');

		for (const value of ['-5', '0.01', '0.0832']) {
			input.value = value;
			input.dispatchEvent(new Event('input', { bubbles: true }));
			await flush();

			assert.deepEqual(pageErrors, [], `${value} must not throw a page error`);
			assert.equal(
				ui.target.querySelector('#session-timeout-hours-desc')?.textContent?.trim(),
				'Session timeout must be at least 5 minutes',
				`${value} must show the minimum-timeout error`
			);
			assert.equal(input.getAttribute('aria-invalid'), 'true', 'the input must be marked invalid');
			assert.equal(save.disabled, true, `${value} must keep saving disabled`);

			if (value === '0.0832') {
				// The displayed minimum and the native range check must agree.
				assert.equal(
					input.validity.rangeUnderflow,
					true,
					'a value below the displayed minimum must be rangeUnderflow'
				);
			}

			save.click();
			await flush();
			assert.equal(updateRequests.length, 0, `${value} must not send updateAuthSettings`);
		}
	} finally {
		window.removeEventListener('error', onError);
		ui.unmount();
	}
});

test('the five-minute boundary value still saves', async () => {
	errorToasts.length = 0;
	updateRequests.length = 0;
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');

		input.value = '0.084';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await flush();

		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'the five-minute boundary must be accepted'
		);
		assert.equal(save.disabled, false, 'the five-minute boundary must allow saving');

		save.click();
		await flush();
		assert.equal(updateRequests.length, 1, 'the boundary value must send one update');
		assert.equal(
			updateRequests[0].sessionTimeout,
			302,
			'0.084 hours must round to 302 seconds, above the 300-second minimum'
		);
	} finally {
		ui.unmount();
	}
});

test('the advertised minimum 0.0833 saves exactly 300 seconds', async () => {
	errorToasts.length = 0;
	updateRequests.length = 0;
	const previousTimeout = authConfig.sessionTimeout;
	authConfig.sessionTimeout = 86400;
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');

		input.value = '0.0833';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await flush();

		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'the advertised minimum must be accepted'
		);
		assert.equal(
			input.getAttribute('aria-invalid'),
			null,
			'the minimum must not be marked invalid'
		);
		if ('rangeUnderflow' in input.validity) {
			assert.equal(
				input.validity.rangeUnderflow,
				false,
				'the minimum must not underflow the range'
			);
		}
		assert.equal(save.disabled, false, 'the advertised minimum must allow saving');

		save.click();
		await flush();
		assert.equal(updateRequests.length, 1, 'the minimum value must send one update');
		assert.equal(updateRequests[0].sessionTimeout, 300, '0.0833 hours must save as 300 seconds');
		assert.equal(input.value, '0.0833', 'the returned 300-second config must render as 0.0833');
		assert.equal(save.disabled, true, 'the saved minimum must not look like an unsaved change');
	} finally {
		authConfig.sessionTimeout = previousTimeout;
		ui.unmount();
	}
});

test('a 302-second timeout loads without a range error or phantom change', async () => {
	const previousTimeout = authConfig.sessionTimeout;
	authConfig.sessionTimeout = 302;
	errorToasts.length = 0;
	updateRequests.length = 0;
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		assert.equal(input.value, '0.0839', '302 seconds must render at four-decimal precision');
		assert.ok(
			Number(input.value) >= Number(input.min),
			'the loaded value must satisfy the field min'
		);
		if ('stepMismatch' in input.validity) {
			assert.equal(
				input.validity.stepMismatch,
				false,
				'the four-decimal 302-second value must not be a native step mismatch'
			);
		}
		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'a server-accepted timeout must not show a range error'
		);
		assert.equal(input.getAttribute('aria-invalid'), null, 'the loaded field must not be invalid');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');
		assert.equal(save.disabled, true, 'an unchanged 302-second timeout must keep saving disabled');
	} finally {
		authConfig.sessionTimeout = previousTimeout;
		ui.unmount();
	}
});

test('the 300-second boundary loads without a range error or phantom change', async () => {
	const previousTimeout = authConfig.sessionTimeout;
	authConfig.sessionTimeout = 300;
	errorToasts.length = 0;
	updateRequests.length = 0;
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		assert.equal(input.value, '0.0833', '300 seconds must render at four-decimal precision');
		assert.ok(
			Number(input.value) >= Number(input.min),
			'the smallest accepted value must satisfy the field min'
		);
		if ('stepMismatch' in input.validity) {
			assert.equal(
				input.validity.stepMismatch,
				false,
				'the four-decimal 300-second value must not be a native step mismatch'
			);
		}
		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'the minimum accepted timeout must not show a range error'
		);
		assert.equal(input.getAttribute('aria-invalid'), null, 'the loaded field must not be invalid');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');
		assert.equal(save.disabled, true, 'an unchanged 300-second timeout must keep saving disabled');
	} finally {
		authConfig.sessionTimeout = previousTimeout;
		ui.unmount();
	}
});

test('saving 0.084 returns a 302-second config that round-trips cleanly', async () => {
	const previousTimeout = authConfig.sessionTimeout;
	authConfig.sessionTimeout = 86400;
	errorToasts.length = 0;
	updateRequests.length = 0;
	const ui = mountUi();
	try {
		await flush();
		const input = ui.target.querySelector<HTMLInputElement>('#session-timeout-hours');
		assert.ok(input, 'the editable session timeout field must render for settings editors');
		const save = Array.from(ui.target.querySelectorAll('button')).find((button) =>
			button.textContent?.includes('Save changes')
		);
		assert.ok(save, 'the save button must stay rendered');

		input.value = '0.084';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await flush();
		save.click();
		await flush();

		assert.equal(updateRequests.length, 1, 'the boundary value must send one update');
		assert.equal(updateRequests[0].sessionTimeout, 302, '0.084 hours must save as 302 seconds');
		assert.equal(
			input.value,
			'0.0839',
			'the returned 302-second config must render at four-decimal precision'
		);
		assert.ok(
			Number(input.value) >= Number(input.min),
			'the saved value must satisfy the field min'
		);
		if ('stepMismatch' in input.validity) {
			assert.equal(
				input.validity.stepMismatch,
				false,
				'the saved four-decimal value must not be a native step mismatch'
			);
		}
		assert.equal(
			ui.target.querySelector('#session-timeout-hours-desc'),
			null,
			'the saved value must not show a range error'
		);
		assert.equal(input.getAttribute('aria-invalid'), null, 'the saved field must not be invalid');
		assert.equal(save.disabled, true, 'the saved value must not look like an unsaved change');

		save.click();
		await flush();
		assert.equal(updateRequests.length, 1, 'a disabled save must not send another update');
	} finally {
		authConfig.sessionTimeout = previousTimeout;
		ui.unmount();
	}
});
