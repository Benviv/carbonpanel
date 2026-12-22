// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the Carbon user settings surface: labels, edits,
// secret fields, dialog lifecycle and focus return, switches and RPC payloads.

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

const toastMessages = {
	error: [] as string[],
	success: [] as string[],
	info: [] as string[]
};
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => toastMessages.error.push(String(message)),
		success: (message: unknown) => toastMessages.success.push(String(message)),
		info: (message: unknown) => toastMessages.info.push(String(message))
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

const { create } = await import('@bufbuild/protobuf');
const { TimestampSchema } = await import('@bufbuild/protobuf/wkt');
const { UserSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');

const createdAt = create(TimestampSchema, { seconds: 1_700_000_000n, nanos: 0 });
const currentUser = create(UserSchema, {
	id: 'user-1',
	username: 'alice',
	email: 'alice@example.com',
	authProvider: 'local',
	isActive: true,
	roles: ['admin'],
	localRoles: ['admin'],
	oidcRoles: [],
	twoFactorEnabled: true,
	createdAt
});
const secondUser = create(UserSchema, {
	id: 'user-2',
	username: 'bob',
	email: 'bob@example.com',
	authProvider: 'local',
	isActive: false,
	roles: ['viewer'],
	localRoles: ['viewer'],
	oidcRoles: [],
	createdAt
});
const roles = [
	{ id: 'role-admin', name: 'admin' },
	{ id: 'role-viewer', name: 'viewer' }
];
const existingInvite = {
	id: 'invite-1',
	code: 'abc123',
	description: 'Existing invite',
	roles: ['viewer'],
	hasPin: true,
	maxUses: 5,
	useCount: 0
};

const createUserCalls: unknown[] = [];
const updateUserCalls: unknown[] = [];
const createInviteCalls: unknown[] = [];
const resetTwoFactorCalls: unknown[] = [];
let updateShouldFail = false;
let resetTwoFactorShouldFail = false;
// When set, a reset waits for this before answering, to hold it in flight.
let resetTwoFactorGate: Promise<void> | null = null;
let listUsersShouldFail = false;
// When set, listing users waits for this, to hold a reload in flight.
let listUsersGate: Promise<void> | null = null;

// Keep the real RPC singleton and auth store, replacing only the methods this
// test drives so no process-global module mock leaks into later test files.
const { rpcClient } = await import('$lib/api/rpc-client');
const { authStore } = await import('$lib/stores/auth');
const userClient = rpcClient.user as unknown as Record<string, unknown>;
const roleClient = rpcClient.role as unknown as Record<string, unknown>;
const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const realUserMethods = {
	listUsers: rpcClient.user.listUsers.bind(rpcClient.user),
	createUser: rpcClient.user.createUser.bind(rpcClient.user),
	updateUser: rpcClient.user.updateUser.bind(rpcClient.user),
	deleteUser: rpcClient.user.deleteUser.bind(rpcClient.user),
	resetUserTwoFactor: rpcClient.user.resetUserTwoFactor.bind(rpcClient.user)
};
const realRoleMethods = {
	listRoles: rpcClient.role.listRoles.bind(rpcClient.role)
};
const realAuthMethods = {
	login: rpcClient.auth.login.bind(rpcClient.auth),
	logout: rpcClient.auth.logout.bind(rpcClient.auth),
	getCurrentUser: rpcClient.auth.getCurrentUser.bind(rpcClient.auth),
	listInvites: rpcClient.auth.listInvites.bind(rpcClient.auth),
	createInvite: rpcClient.auth.createInvite.bind(rpcClient.auth),
	deleteInvite: rpcClient.auth.deleteInvite.bind(rpcClient.auth)
};
Object.assign(userClient, {
	listUsers: async () => {
		if (listUsersGate) await listUsersGate;
		if (listUsersShouldFail) throw new Error('users unavailable');
		// Copies, like a real response, so later fixture changes stay server-side.
		return { users: [{ ...currentUser }, { ...secondUser }] };
	},
	createUser: async (request: unknown) => {
		createUserCalls.push(request);
		return {};
	},
	updateUser: async (request: unknown) => {
		updateUserCalls.push(request);
		if (updateShouldFail) throw new Error('email already in use');
		return {};
	},
	deleteUser: async () => ({}),
	resetUserTwoFactor: async (request: unknown) => {
		resetTwoFactorCalls.push(request);
		if (resetTwoFactorGate) await resetTwoFactorGate;
		if (resetTwoFactorShouldFail) throw new Error('two-factor authentication is not enabled');
		// Like the server, a reset removes the factor, so the next list shows Off.
		if ((request as { id: string }).id === secondUser.id) secondUser.twoFactorEnabled = false;
		return { message: 'Two-factor authentication reset' };
	}
});
Object.assign(roleClient, {
	listRoles: async () => ({ roles })
});
Object.assign(authClient, {
	login: async () => ({ token: 'test-token', user: currentUser }),
	logout: async () => ({}),
	getCurrentUser: async () => ({
		user: currentUser,
		permissions: [
			{ resource: 'users', action: 'read', objectId: '*' },
			{ resource: 'users', action: 'create', objectId: '*' },
			{ resource: 'users', action: 'update', objectId: '*' },
			{ resource: 'users', action: 'delete', objectId: '*' },
			{ resource: 'roles', action: 'read', objectId: '*' }
		],
		canLinkOidc: false
	}),
	listInvites: async () => ({ invites: [existingInvite] }),
	createInvite: async (request: unknown) => {
		createInviteCalls.push(request);
		return {
			invite: {
				id: 'invite-2',
				code: 'new-code',
				description: 'For admins',
				roles: ['viewer'],
				hasPin: true,
				maxUses: 3,
				useCount: 0
			}
		};
	},
	deleteInvite: async () => ({})
});

// Load permissions through the real store so the component's derived
// canCreate/canUpdate/canDelete flags exercise production behavior.
await authStore.login('alice', 'password');

after(async () => {
	try {
		await authStore.logout();
	} finally {
		Object.assign(userClient, realUserMethods);
		Object.assign(roleClient, realRoleMethods);
		Object.assign(authClient, realAuthMethods);
	}
});

const { mount, unmount } = await import('svelte');
const { default: UserSettings } = await import('./user-settings.svelte');

const flush = async (ms = 120) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function resetRecorded() {
	createUserCalls.length = 0;
	updateUserCalls.length = 0;
	createInviteCalls.length = 0;
	resetTwoFactorCalls.length = 0;
	copiedText.length = 0;
	toastMessages.error.length = 0;
	toastMessages.success.length = 0;
	toastMessages.info.length = 0;
	updateShouldFail = false;
	resetTwoFactorShouldFail = false;
	resetTwoFactorGate = null;
	listUsersShouldFail = false;
	listUsersGate = null;
	secondUser.twoFactorEnabled = false;
}

function mountUi() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(UserSettings as never, { target });
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function buttonByText(root: ParentNode, text: string): HTMLButtonElement {
	const button = Array.from(root.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.includes(text)
	);
	assert.ok(button, `expected a "${text}" button`);
	return button;
}

function dialogByTitle(title: string): HTMLElement | undefined {
	return Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"]')).find((dialog) =>
		dialog.textContent?.includes(title)
	);
}

function labelFor(root: ParentNode, id: string): string | undefined {
	return root.querySelector(`label[for="${id}"]`)?.textContent?.trim();
}

function inputFor(root: ParentNode, id: string): HTMLInputElement {
	const input = root.querySelector<HTMLInputElement>(`#${id}`);
	assert.ok(input, `expected the #${id} input`);
	return input;
}

async function setInputValue(root: ParentNode, id: string, value: string) {
	const input = inputFor(root, id);
	input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	await flush(20);
}

test('renders Carbon table labels and accessible dialog fields', async () => {
	const ui = mountUi();
	try {
		await flush(150);
		const headers = Array.from(ui.target.querySelectorAll('thead th')).map((header) =>
			header.textContent?.trim()
		);
		assert.deepEqual(headers, [
			'Username',
			'Email',
			'Provider',
			'Roles',
			'Status',
			'Two-factor',
			'Created',
			'Actions'
		]);
		const edit = ui.target.querySelector<HTMLButtonElement>('[aria-label="Edit alice"]');
		const selfDelete = ui.target.querySelector<HTMLButtonElement>('[aria-label="Delete alice"]');
		const otherDelete = ui.target.querySelector<HTMLButtonElement>('[aria-label="Delete bob"]');
		assert.ok(edit, 'the edit action has an accessible name');
		assert.equal(selfDelete?.disabled, true, 'the signed-in user cannot delete themselves');
		assert.equal(otherDelete?.disabled, false);

		const add = buttonByText(ui.target, 'Add User');
		add.focus();
		add.click();
		await flush(150);
		const createDialog = dialogByTitle('Create User');
		assert.ok(createDialog, 'the create-user dialog opens');
		const labelledBy = createDialog.getAttribute('aria-labelledby');
		assert.ok(labelledBy, 'the dialog is named');
		assert.equal(document.getElementById(labelledBy)?.textContent?.trim(), 'Create User');
		assert.equal(labelFor(createDialog, 'new-username'), 'Username');
		assert.equal(labelFor(createDialog, 'new-email'), 'Email (optional)');
		assert.equal(labelFor(createDialog, 'new-password'), 'Password');
		assert.equal(inputFor(createDialog, 'new-password').type, 'password');
		assert.equal(
			createDialog.querySelector('[aria-label="Show password"]'),
			null,
			'the migrated password field does not add a reveal control'
		);

		window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		await flush(150);
		assert.equal(dialogByTitle('Create User'), undefined, 'Escape closes the dialog');
		assert.equal(document.activeElement, add, 'focus returns to the Add User trigger');

		edit.focus();
		edit.click();
		await flush(150);
		const editDialog = dialogByTitle('Edit User');
		assert.ok(editDialog, 'the edit dialog opens');
		assert.equal(labelFor(editDialog, 'edit-username'), 'Username');
		assert.equal(inputFor(editDialog, 'edit-username').disabled, true);
		assert.equal(inputFor(editDialog, 'edit-username').value, 'alice');
		assert.equal(labelFor(editDialog, 'edit-email'), 'Email');
		assert.equal(labelFor(editDialog, 'edit-active'), 'Account active');
		assert.equal(inputFor(editDialog, 'edit-active').checked, true);

		buttonByText(editDialog, 'Cancel').click();
		await flush(150);
		assert.equal(dialogByTitle('Edit User'), undefined, 'Cancel closes the dialog');
		assert.equal(document.activeElement, edit, 'focus returns to the Edit trigger');
	} finally {
		ui.unmount();
	}
});

test('edits values, toggles the active checkbox and saves the payload', async () => {
	resetRecorded();
	const ui = mountUi();
	try {
		await flush(150);
		const edit = ui.target.querySelector<HTMLButtonElement>('[aria-label="Edit alice"]');
		assert.ok(edit);
		edit.click();
		await flush(150);
		const dialog = dialogByTitle('Edit User');
		assert.ok(dialog);

		await setInputValue(dialog, 'edit-email', 'alice@example.org');
		const viewer = buttonByText(dialog, 'viewer');
		assert.equal(viewer.getAttribute('aria-pressed'), 'false');
		viewer.click();
		await flush(20);
		assert.equal(viewer.getAttribute('aria-pressed'), 'true', 'role selection toggles');

		const active = inputFor(dialog, 'edit-active');
		active.checked = false;
		active.dispatchEvent(new Event('change', { bubbles: true }));
		await flush(20);

		buttonByText(dialog, 'Save Changes').click();
		await flush(250);
		assert.equal(updateUserCalls.length, 1, 'save reaches UpdateUser once');
		const request = updateUserCalls[0] as {
			id: string;
			email?: string;
			localRolesUpdate?: { roles: string[] };
			isActive?: boolean;
		};
		assert.equal(request.id, 'user-1');
		assert.equal(request.email, 'alice@example.org');
		assert.deepEqual(request.localRolesUpdate?.roles, ['admin', 'viewer']);
		assert.equal(request.isActive, false);
		assert.deepEqual(toastMessages.success, ['User updated']);
		assert.equal(dialogByTitle('Edit User'), undefined);
	} finally {
		ui.unmount();
	}
});

test('creates a user with a masked password and selected roles', async () => {
	resetRecorded();
	const ui = mountUi();
	try {
		await flush(150);
		const add = buttonByText(ui.target, 'Add User');
		add.focus();
		add.click();
		await flush(150);
		const dialog = dialogByTitle('Create User');
		assert.ok(dialog);
		const password = inputFor(dialog, 'new-password');

		await setInputValue(dialog, 'new-username', 'carol');
		await setInputValue(dialog, 'new-email', 'carol@example.org');
		await setInputValue(dialog, 'new-password', 'correct-horse');
		assert.equal(password.type, 'password', 'the password field stays masked');
		assert.equal(
			dialog.textContent?.includes('correct-horse'),
			false,
			'the secret is not rendered as text'
		);

		buttonByText(dialog, 'viewer').click();
		await flush(20);
		buttonByText(dialog, 'Create User').click();
		await flush(250);

		assert.equal(createUserCalls.length, 1);
		const createRequest = createUserCalls[0] as {
			username: string;
			email: string;
			password: string;
			roles: string[];
		};
		assert.equal(createRequest.username, 'carol');
		assert.equal(createRequest.email, 'carol@example.org');
		assert.equal(createRequest.password, 'correct-horse');
		assert.deepEqual(Array.from(createRequest.roles), ['viewer']);
		assert.deepEqual(toastMessages.success, ['User created']);
		assert.equal(dialogByTitle('Create User'), undefined, 'the dialog closes after creation');
		assert.equal(document.activeElement, add, 'focus returns to the Add User trigger');
	} finally {
		ui.unmount();
	}
});

test('creates an invite with its numeric select values and masked PIN', async () => {
	resetRecorded();
	const ui = mountUi();
	try {
		await flush(150);
		const trigger = buttonByText(ui.target, 'Create Invite');
		trigger.focus();
		trigger.click();
		await flush(150);
		const dialog = dialogByTitle('Create Invite');
		assert.ok(dialog);
		assert.equal(labelFor(dialog, 'invite-desc'), 'Description');
		assert.equal(labelFor(dialog, 'invite-max-uses'), 'Max Uses');
		assert.equal(labelFor(dialog, 'invite-expires-value'), 'Expiration');
		assert.equal(labelFor(dialog, 'invite-expires-unit'), 'Unit');
		assert.equal(labelFor(dialog, 'invite-pin'), 'PIN Protection');

		await setInputValue(dialog, 'invite-desc', 'For admins');
		await setInputValue(dialog, 'invite-max-uses', '3');
		await setInputValue(dialog, 'invite-expires-value', '2');
		const unit = dialog.querySelector<HTMLSelectElement>('#invite-expires-unit');
		assert.ok(unit);
		assert.equal(unit.disabled, false, 'a value enables the unit select');
		unit.value = 'days';
		unit.dispatchEvent(new Event('change', { bubbles: true }));
		await flush(20);
		const pin = inputFor(dialog, 'invite-pin');
		await setInputValue(dialog, 'invite-pin', '2468');
		assert.equal(pin.type, 'password', 'the optional PIN stays masked');
		assert.equal(dialog.textContent?.includes('2468'), false, 'the PIN is not rendered as text');

		buttonByText(dialog, 'viewer').click();
		await flush(20);
		buttonByText(dialog, 'Create and copy URL').click();
		await flush(250);

		assert.equal(createInviteCalls.length, 1);
		const inviteRequest = createInviteCalls[0] as {
			description: string;
			roles: string[];
			maxUses: number;
			pin?: string;
			expiresInHours?: number;
		};
		assert.equal(inviteRequest.description, 'For admins');
		assert.deepEqual(Array.from(inviteRequest.roles), ['viewer']);
		assert.equal(inviteRequest.maxUses, 3);
		assert.equal(inviteRequest.pin, '2468');
		assert.equal(inviteRequest.expiresInHours, 48);
		assert.deepEqual(toastMessages.success, ['Invite created and URL copied to clipboard']);
		assert.equal(copiedText.length, 1);
		assert.match(copiedText[0], /\/login\?invite=new-code$/);
		assert.equal(dialogByTitle('Create Invite'), undefined);
		assert.equal(document.activeElement, trigger, 'focus returns to the Create Invite trigger');
	} finally {
		ui.unmount();
	}
});

test('a failed save reports the error and keeps the edit dialog open', async () => {
	resetRecorded();
	updateShouldFail = true;
	const ui = mountUi();
	try {
		await flush(150);
		const edit = ui.target.querySelector<HTMLButtonElement>('[aria-label="Edit alice"]');
		assert.ok(edit);
		edit.focus();
		edit.click();
		await flush(150);
		const dialog = dialogByTitle('Edit User');
		assert.ok(dialog);

		await setInputValue(dialog, 'edit-email', 'taken@example.org');
		buttonByText(dialog, 'Save Changes').click();
		await flush(250);

		assert.equal(updateUserCalls.length, 1, 'the failed save still reaches UpdateUser once');
		assert.deepEqual(toastMessages.error, ['email already in use']);
		assert.deepEqual(toastMessages.success, []);
		assert.ok(dialogByTitle('Edit User'), 'the dialog stays open for correction');
		assert.equal(inputFor(dialog, 'edit-email').value, 'taken@example.org');

		buttonByText(dialog, 'Cancel').click();
		await flush(150);
		assert.equal(dialogByTitle('Edit User'), undefined);
		assert.equal(document.activeElement, edit, 'cancelling after a failure restores focus');
	} finally {
		ui.unmount();
	}
});

function twoFactorCell(root: ParentNode, username: string): string | undefined {
	const row = Array.from(root.querySelectorAll('tbody tr')).find(
		(candidate) => candidate.querySelector('td')?.textContent?.trim() === username
	);
	// Username, Email, Provider, Roles, Status, Two-factor
	return row?.querySelectorAll('td')[5]?.textContent?.trim();
}

test('shows two-factor state and offers a reset only for other enrolled users', async () => {
	resetRecorded();
	const ui = mountUi();
	try {
		await flush(150);
		assert.equal(twoFactorCell(ui.target, 'alice'), 'On');
		assert.equal(twoFactorCell(ui.target, 'bob'), 'Off');
		assert.equal(
			ui.target.querySelector('[aria-label="Reset two-factor authentication for alice"]'),
			null,
			'the signed-in user resets their own factor from the profile, not here'
		);
		assert.equal(
			ui.target.querySelector('[aria-label="Reset two-factor authentication for bob"]'),
			null,
			'there is nothing to reset for a user without two-factor authentication'
		);
	} finally {
		ui.unmount();
	}
});

test("resets another user's two-factor authentication after confirmation", async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	const ui = mountUi();
	try {
		await flush(150);
		const reset = ui.target.querySelector<HTMLButtonElement>(
			'[aria-label="Reset two-factor authentication for bob"]'
		);
		assert.ok(reset, 'an enrolled user other than the admin can be reset');
		reset.click();
		await flush(150);
		const confirm = dialogByTitle('Reset two-factor authentication?');
		assert.ok(confirm, 'the reset asks for confirmation');
		assert.match(confirm.textContent ?? '', /bob/);
		assert.match(confirm.textContent ?? '', /sessions end/);
		assert.equal(resetTwoFactorCalls.length, 0, 'nothing is sent before confirming');

		buttonByText(confirm, 'Reset two-factor').click();
		await flush(150);
		assert.equal(resetTwoFactorCalls.length, 1);
		assert.equal((resetTwoFactorCalls[0] as { id: string }).id, 'user-2');
		assert.deepEqual(toastMessages.success, ['Two-factor authentication reset for bob']);
		assert.equal(dialogByTitle('Reset two-factor authentication?'), undefined);
		assert.match(twoFactorCell(ui.target, 'bob') ?? '', /Off/);
		assert.equal(
			ui.target.querySelector('[aria-label="Reset two-factor authentication for bob"]'),
			null,
			'the reset account is no longer offered a reset'
		);
		assert.equal(
			document.activeElement?.getAttribute('aria-label'),
			'Edit bob',
			"focus moves to the account's Edit button, since the table was reloaded"
		);
	} finally {
		ui.unmount();
	}
});

test('a reset that succeeds shows Off even if the reload fails', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	const ui = mountUi();
	try {
		await flush(150);
		ui.target
			.querySelector<HTMLButtonElement>('[aria-label="Reset two-factor authentication for bob"]')!
			.click();
		await flush(150);
		listUsersShouldFail = true;
		buttonByText(dialogByTitle('Reset two-factor authentication?')!, 'Reset two-factor').click();
		await flush(200);
		assert.deepEqual(toastMessages.success, ['Two-factor authentication reset for bob']);
		assert.match(twoFactorCell(ui.target, 'bob') ?? '', /Off/);
		assert.equal(
			ui.target.querySelector('[aria-label="Reset two-factor authentication for bob"]'),
			null,
			'no Reset is offered for an account that is already reset'
		);
	} finally {
		ui.unmount();
	}
});

test('focus the admin moves during the reload after a reset is left alone', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	let release!: () => void;
	const ui = mountUi();
	try {
		await flush(150);
		const reset = ui.target.querySelector<HTMLButtonElement>(
			'[aria-label="Reset two-factor authentication for bob"]'
		)!;
		reset.focus();
		reset.click();
		await flush(150);
		const confirm = buttonByText(
			dialogByTitle('Reset two-factor authentication?')!,
			'Reset two-factor'
		);
		confirm.focus();
		listUsersGate = new Promise((resolve) => (release = resolve));
		confirm.click();
		await flush(50);
		const addUser = buttonByText(ui.target, 'Add User');
		addUser.focus();
		release();
		await flush(200);
		assert.equal(document.activeElement, addUser);
	} finally {
		release?.();
		ui.unmount();
	}
});

test('focus on an invite control is not moved to a same-named control after a reset', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	let releaseReset!: () => void;
	let releaseReload!: () => void;
	resetTwoFactorGate = new Promise((resolve) => (releaseReset = resolve));
	const ui = mountUi();
	try {
		await flush(150);
		ui.target
			.querySelector<HTMLButtonElement>('[aria-label="Reset two-factor authentication for bob"]')!
			.click();
		await flush(150);
		buttonByText(dialogByTitle('Reset two-factor authentication?')!, 'Reset two-factor').click();
		await flush(50);
		window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		await flush(150);
		// The admin is on an invite when the reset answers. Invite labels repeat,
		// and the reload keeps those controls, so they are not a restore target.
		const copy = ui.target.querySelector<HTMLButtonElement>('[aria-label="Copy invite URL"]')!;
		copy.focus();
		listUsersGate = new Promise((resolve) => (releaseReload = resolve));
		releaseReset();
		await flush(50);
		// The invite goes away during the reload (revoked), so focus falls to the page.
		copy.blur();
		releaseReload();
		await flush(200);
		assert.equal(document.activeElement, document.body, 'no invite control is focused for them');
	} finally {
		releaseReset();
		releaseReload?.();
		ui.unmount();
	}
});

test('cancelling a two-factor reset sends nothing, and a refusal is reported', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	const ui = mountUi();
	try {
		await flush(150);
		const reset = () =>
			ui.target.querySelector<HTMLButtonElement>(
				'[aria-label="Reset two-factor authentication for bob"]'
			);
		reset()?.focus();
		reset()?.click();
		await flush(150);
		buttonByText(dialogByTitle('Reset two-factor authentication?')!, 'Cancel').click();
		await flush(150);
		assert.equal(resetTwoFactorCalls.length, 0, 'cancel sends nothing');
		assert.equal(document.activeElement, reset(), 'cancel returns focus to the Reset button');

		resetTwoFactorShouldFail = true;
		reset()?.click();
		await flush(150);
		buttonByText(dialogByTitle('Reset two-factor authentication?')!, 'Reset two-factor').click();
		await flush(150);
		assert.equal(resetTwoFactorCalls.length, 1);
		assert.deepEqual(toastMessages.error, ['two-factor authentication is not enabled']);
		assert.equal(reset()?.disabled, false, 'a refused reset can be tried again');
	} finally {
		ui.unmount();
	}
});

test('a reset in flight cannot be sent twice or reopened', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	let release!: () => void;
	resetTwoFactorGate = new Promise((resolve) => (release = resolve));
	const ui = mountUi();
	try {
		await flush(150);
		const reset = () =>
			ui.target.querySelector<HTMLButtonElement>(
				'[aria-label="Reset two-factor authentication for bob"]'
			)!;
		reset().click();
		await flush(150);
		const confirm = buttonByText(
			dialogByTitle('Reset two-factor authentication?')!,
			'Reset two-factor'
		);
		confirm.click();
		await flush(50);
		assert.ok(confirm.disabled, 'the confirmation is disabled while the reset runs');
		confirm.click();
		await flush(50);
		assert.equal(resetTwoFactorCalls.length, 1, 'a second click sends nothing');

		window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		await flush(150);
		assert.ok(reset().disabled, 'no reset can open while one runs');
		reset().click();
		await flush(150);
		assert.equal(dialogByTitle('Reset two-factor authentication?'), undefined);

		// The admin moves to another row; the reload replaces that button too.
		ui.target.querySelector<HTMLButtonElement>('[aria-label="Edit alice"]')!.focus();
		release();
		await flush(200);
		assert.equal(
			document.activeElement?.getAttribute('aria-label'),
			'Edit alice',
			'focus stays on the row the admin chose, not the reset account'
		);
		assert.equal(resetTwoFactorCalls.length, 1);
		assert.deepEqual(toastMessages.success, ['Two-factor authentication reset for bob']);
		assert.deepEqual(toastMessages.error, []);
		assert.match(twoFactorCell(ui.target, 'bob') ?? '', /Off/);
	} finally {
		release();
		ui.unmount();
	}
});

test('an administrator without users:update is not offered a two-factor reset', async () => {
	resetRecorded();
	secondUser.twoFactorEnabled = true;
	const adminGetCurrentUser = authClient.getCurrentUser;
	authClient.getCurrentUser = async () => ({
		user: currentUser,
		permissions: [{ resource: 'users', action: 'read', objectId: '*' }],
		canLinkOidc: false
	});
	await authStore.login('alice', 'password');
	const ui = mountUi();
	try {
		await flush(150);
		assert.equal(twoFactorCell(ui.target, 'bob'), 'On', 'the state is still visible');
		assert.equal(
			ui.target.querySelector('[aria-label="Reset two-factor authentication for bob"]'),
			null
		);
	} finally {
		ui.unmount();
		authClient.getCurrentUser = adminGetCurrentUser;
		await authStore.login('alice', 'password');
	}
});
