// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the profile two-factor section: status, the enrollment
// dialog's three steps, turning it off, new recovery codes, and refusals.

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

const toastMessages = { error: [] as string[], success: [] as string[] };
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => toastMessages.error.push(String(message)),
		success: (message: unknown) => toastMessages.success.push(String(message)),
		info: () => {}
	}
}));

const copiedText: string[] = [];
Object.defineProperty(navigator, 'clipboard', {
	configurable: true,
	value: {
		writeText: async (text: string) => {
			copiedText.push(text);
		}
	}
});

const downloads: { name: string; text: Promise<string> }[] = [];
const blobs = new Map<string, Blob>();
URL.createObjectURL = (blob: Blob) => {
	const url = `blob:test/${blobs.size}`;
	blobs.set(url, blob);
	return url;
};
URL.revokeObjectURL = () => {};
const realAnchorClick = HTMLAnchorElement.prototype.click;
HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
	const blob = blobs.get(this.href);
	if (blob) downloads.push({ name: this.download, text: blob.text() });
};

const { Code, ConnectError } = await import('@connectrpc/connect');
const { create } = await import('@bufbuild/protobuf');
const { TimestampSchema } = await import('@bufbuild/protobuf/wkt');

const SECRET = 'JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP';
const OTPAUTH = `otpauth://totp/Carbon%20Panel:alice?secret=${SECRET}&issuer=Carbon+Panel`;
const CODES = Array.from({ length: 10 }, (_, i) => `AAAA-BBBB-CCCC-${String(i).padStart(4, '0')}`);

type Status = {
	enabled: boolean;
	enabledAt?: ReturnType<typeof create<typeof TimestampSchema>>;
	recoveryCodesRemaining: number;
	canManage: boolean;
};
let status: Status;
let statusCalls = 0;
const calls: Record<string, unknown[]> = {
	begin: [],
	confirm: [],
	disable: [],
	regenerate: []
};
// Each dialog shows its own error, so its calls must skip the global error toast.
const callOptions: { method: string; options?: { headers?: Headers } }[] = [];
function assertDialogCallsSilent() {
	assert.ok(callOptions.length > 0);
	for (const { method, options } of callOptions) {
		assert.equal(options?.headers?.get('X-Silent-Request'), 'true', `${method} is silent`);
	}
}
let beginError: Error | null = null;
let confirmError: Error | null = null;
let disableError: Error | null = null;

const { rpcClient } = await import('$lib/api/rpc-client');
const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const realAuthMethods = {
	getTwoFactorStatus: rpcClient.auth.getTwoFactorStatus.bind(rpcClient.auth),
	beginTwoFactorEnrollment: rpcClient.auth.beginTwoFactorEnrollment.bind(rpcClient.auth),
	confirmTwoFactorEnrollment: rpcClient.auth.confirmTwoFactorEnrollment.bind(rpcClient.auth),
	disableTwoFactor: rpcClient.auth.disableTwoFactor.bind(rpcClient.auth),
	regenerateRecoveryCodes: rpcClient.auth.regenerateRecoveryCodes.bind(rpcClient.auth)
};
Object.assign(authClient, {
	getTwoFactorStatus: async () => {
		statusCalls++;
		return { ...status };
	},
	beginTwoFactorEnrollment: async (request: unknown, options?: { headers?: Headers }) => {
		calls.begin.push(request);
		callOptions.push({ method: 'beginTwoFactorEnrollment', options });
		if (beginError) throw beginError;
		return {
			secret: SECRET,
			otpauthUri: OTPAUTH,
			issuer: 'Carbon Panel',
			accountName: 'alice'
		};
	},
	confirmTwoFactorEnrollment: async (request: unknown, options?: { headers?: Headers }) => {
		calls.confirm.push(request);
		callOptions.push({ method: 'confirmTwoFactorEnrollment', options });
		if (confirmError) throw confirmError;
		status = { ...status, enabled: true, recoveryCodesRemaining: 10 };
		return { recoveryCodes: CODES };
	},
	disableTwoFactor: async (request: unknown, options?: { headers?: Headers }) => {
		calls.disable.push(request);
		callOptions.push({ method: 'disableTwoFactor', options });
		if (disableError) throw disableError;
		status = { ...status, enabled: false, recoveryCodesRemaining: 0 };
		return {};
	},
	regenerateRecoveryCodes: async (request: unknown, options?: { headers?: Headers }) => {
		calls.regenerate.push(request);
		callOptions.push({ method: 'regenerateRecoveryCodes', options });
		status = { ...status, recoveryCodesRemaining: 10 };
		return { recoveryCodes: CODES };
	}
});

after(() => {
	Object.assign(authClient, realAuthMethods);
	HTMLAnchorElement.prototype.click = realAnchorClick;
});

beforeEach(() => {
	status = { enabled: false, recoveryCodesRemaining: 0, canManage: true };
	statusCalls = 0;
	for (const list of Object.values(calls)) list.length = 0;
	callOptions.length = 0;
	beginError = null;
	confirmError = null;
	disableError = null;
	toastMessages.error.length = 0;
	toastMessages.success.length = 0;
	copiedText.length = 0;
	downloads.length = 0;
});

const { mount, unmount } = await import('svelte');
const { otpauthQrDataUrl } = await import('$lib/utils/otpauth-qr');
const { default: TwoFactorSettings } = await import('./two-factor-settings.svelte');

const flush = (ms = 80) => new Promise((resolve) => setTimeout(resolve, ms));

async function mountUi(authProvider = 'local') {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(TwoFactorSettings as never, {
		target,
		props: { authProvider, username: 'alice' }
	});
	await flush();
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function buttonByText(root: ParentNode, text: string): HTMLButtonElement {
	const button = Array.from(root.querySelectorAll('button')).find(
		(candidate) => candidate.textContent?.trim() === text
	);
	assert.ok(button, `expected a "${text}" button`);
	return button;
}

function dialog(): HTMLElement | null {
	return document.querySelector<HTMLElement>('[data-testid="two-factor-dialog"]');
}

function field(testId: string): HTMLInputElement {
	const input = document.querySelector<HTMLInputElement>(`[data-testid="${testId}"]`);
	assert.ok(input, `expected the ${testId} field`);
	return input;
}

async function type(testId: string, value: string) {
	const input = field(testId);
	input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	await flush(10);
}

async function submit(testId: string) {
	field(testId).form?.requestSubmit();
	await flush();
}

async function pressEscape() {
	window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
	await flush();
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

test('turning on walks through password, setup key, code and recovery codes', async () => {
	const ui = await mountUi();
	try {
		assert.match(ui.target.textContent ?? '', /Off/);
		buttonByText(ui.target, 'Turn on two-factor authentication').click();
		await flush();

		await type('two-factor-password', 'correct horse battery');
		await submit('two-factor-password');
		assert.deepEqual(
			calls.begin.map((r) => (r as { password: string }).password),
			['correct horse battery']
		);

		assert.equal(
			field('two-factor-secret').textContent?.trim(),
			'JBSW Y3DP EHPK 3PXP JBSW Y3DP EHPK 3PXP',
			'the setup key is grouped for reading'
		);
		const link = document.querySelector<HTMLAnchorElement>(
			'[data-testid="two-factor-otpauth-link"]'
		);
		assert.equal(link?.getAttribute('href'), OTPAUTH);
		const qr = document.querySelector<HTMLImageElement>('[data-testid="two-factor-qr"]');
		assert.equal(
			qr?.getAttribute('src'),
			otpauthQrDataUrl(OTPAUTH),
			'the QR code carries the link'
		);
		assert.ok(qr?.getAttribute('alt'), 'the QR code has a text alternative');
		document.querySelector<HTMLButtonElement>('[aria-label="Copy setup key"]')?.click();
		await flush(10);
		assert.deepEqual(copiedText, [SECRET], 'the copied key has no spaces');

		await type('two-factor-code', '123 456');
		await submit('two-factor-code');
		assert.deepEqual(
			calls.confirm.map((r) => (r as { totpCode: string }).totpCode),
			['123 456']
		);

		const codes = document.querySelector('[data-testid="two-factor-recovery-codes"]');
		assert.deepEqual(
			Array.from(codes?.querySelectorAll('li') ?? []).map((li) => li.textContent?.trim()),
			CODES
		);
		assert.match(dialog()?.textContent ?? '', /other sessions were signed out/);

		const done = buttonByText(dialog()!, 'Done');
		assert.equal(done.disabled, true, 'Done waits until the codes are saved');
		await pressEscape();
		assert.ok(dialog(), 'Escape cannot dismiss codes that are shown once');

		buttonByText(dialog()!, 'Download').click();
		await flush(10);
		assert.equal(downloads.length, 1);
		assert.equal(downloads[0].name, 'carbon-panel-recovery-codes.txt');
		const text = await downloads[0].text;
		for (const recoveryCode of CODES) assert.ok(text.includes(recoveryCode));

		const saved = field('two-factor-codes-saved');
		saved.click();
		await flush(10);
		assert.equal(done.disabled, false);
		const before = statusCalls;
		done.click();
		await flush();
		assert.equal(dialog(), null);
		assert.equal(statusCalls, before + 1, 'status reloads after the change');
		assert.match(ui.target.textContent ?? '', /On/);
		assert.match(ui.target.textContent ?? '', /Recovery codes left\s*10/);
		assert.equal(
			document.activeElement?.id,
			'two-factor-heading',
			'focus returns to the section, since the button that opened the dialog is gone'
		);
		assertDialogCallsSilent();
	} finally {
		ui.unmount();
	}
});

test('a wrong password keeps the first step and says why', async () => {
	beginError = new ConnectError('incorrect current password', Code.PermissionDenied);
	const ui = await mountUi();
	try {
		buttonByText(ui.target, 'Turn on two-factor authentication').click();
		await flush();
		await type('two-factor-password', 'wrong');
		await submit('two-factor-password');
		assert.match(dialog()?.textContent ?? '', /Incorrect current password/);
		assert.ok(document.querySelector('[data-testid="two-factor-password"]'));
		assert.equal(document.querySelector('[data-testid="two-factor-secret"]'), null);
	} finally {
		ui.unmount();
	}
});

test('a wrong first code stays on the setup step with the field cleared', async () => {
	confirmError = new ConnectError('invalid two-factor code', Code.PermissionDenied);
	const ui = await mountUi();
	try {
		buttonByText(ui.target, 'Turn on two-factor authentication').click();
		await flush();
		await type('two-factor-password', 'correct horse battery');
		await submit('two-factor-password');
		await type('two-factor-code', '000000');
		await submit('two-factor-code');
		assert.match(dialog()?.textContent ?? '', /Invalid two-factor code/);
		assert.ok(document.querySelector('[data-testid="two-factor-secret"]'));
		assert.equal(field('two-factor-code').value, '');
	} finally {
		ui.unmount();
	}
});

test('an expired setup returns to the password step', async () => {
	confirmError = new ConnectError(
		'no two-factor enrollment is in progress; start again',
		Code.FailedPrecondition
	);
	const ui = await mountUi();
	try {
		buttonByText(ui.target, 'Turn on two-factor authentication').click();
		await flush();
		await type('two-factor-password', 'correct horse battery');
		await submit('two-factor-password');
		await type('two-factor-code', '123456');
		await submit('two-factor-code');
		assert.match(dialog()?.textContent ?? '', /start again/);
		assert.ok(document.querySelector('[data-testid="two-factor-password"]'));
		assert.equal(document.querySelector('[data-testid="two-factor-secret"]'), null);
		assert.equal(document.querySelector('[data-testid="two-factor-qr"]'), null, 'no stale QR code');
	} finally {
		ui.unmount();
	}
});

test('turning off with a recovery code sends it as a recovery code', async () => {
	status = {
		enabled: true,
		enabledAt: create(TimestampSchema, { seconds: 1_700_000_000n, nanos: 0 }),
		recoveryCodesRemaining: 9,
		canManage: true
	};
	const ui = await mountUi();
	try {
		assert.match(ui.target.textContent ?? '', /Turned on/);
		buttonByText(ui.target, 'Turn off').click();
		await flush();
		await type('two-factor-password', 'correct horse battery');
		buttonByText(dialog()!, 'Use a recovery code').click();
		await flush(10);
		await type('two-factor-recovery-code', 'aaaa-bbbb-cccc-0001');
		await submit('two-factor-recovery-code');
		assert.deepEqual(calls.disable, [
			{ password: 'correct horse battery', totpCode: '', recoveryCode: 'aaaa-bbbb-cccc-0001' }
		]);
		assert.equal(dialog(), null, 'the dialog closes once it is off');
		assert.match(ui.target.textContent ?? '', /Off/);
		assert.deepEqual(toastMessages.success, ['Two-factor authentication is off']);
		await flush();
		assert.equal(document.activeElement?.id, 'two-factor-heading', 'focus returns to the section');
		assertDialogCallsSilent();
	} finally {
		ui.unmount();
	}
});

test('a refused turn-off keeps the dialog open and clears the code', async () => {
	status = { enabled: true, recoveryCodesRemaining: 9, canManage: true };
	disableError = new ConnectError('invalid two-factor code', Code.PermissionDenied);
	const ui = await mountUi();
	try {
		buttonByText(ui.target, 'Turn off').click();
		await flush();
		await type('two-factor-password', 'correct horse battery');
		await type('two-factor-code', '000000');
		await submit('two-factor-code');
		assert.ok(dialog());
		assert.match(dialog()?.textContent ?? '', /Invalid two-factor code/);
		assert.equal(field('two-factor-code').value, '');
		assert.match(ui.target.textContent ?? '', /On/);
	} finally {
		ui.unmount();
	}
});

test('new recovery codes need the password and a code, and are shown once', async () => {
	status = { enabled: true, recoveryCodesRemaining: 2, canManage: true };
	const ui = await mountUi();
	try {
		assert.match(
			ui.target.querySelector('[data-testid="two-factor-low-codes"]')?.textContent ?? '',
			/Only 2 recovery codes left/
		);
		buttonByText(ui.target, 'New recovery codes').click();
		await flush();
		assert.equal(
			document.querySelector('[data-testid="two-factor-recovery-code"]'),
			null,
			'a recovery code cannot be used to make new ones'
		);
		await type('two-factor-password', 'correct horse battery');
		await type('two-factor-code', '654321');
		await submit('two-factor-code');
		assert.deepEqual(calls.regenerate, [{ password: 'correct horse battery', totpCode: '654321' }]);
		buttonByText(dialog()!, 'Copy codes').click();
		await flush(10);
		assert.deepEqual(copiedText, [CODES.join('\n')]);
		field('two-factor-codes-saved').click();
		await flush(10);
		buttonByText(dialog()!, 'Done').click();
		await flush();
		assert.equal(dialog(), null);
		assert.equal(ui.target.querySelector('[data-testid="two-factor-low-codes"]'), null);
		assertDialogCallsSilent();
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
