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
let updateShouldFail = false;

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
	deleteUser: rpcClient.user.deleteUser.bind(rpcClient.user)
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
	listUsers: async () => ({ users: [currentUser, secondUser] }),
	createUser: async (request: unknown) => {
		createUserCalls.push(request);
		return {};
	},
	updateUser: async (request: unknown) => {
		updateUserCalls.push(request);
		if (updateShouldFail) throw new Error('email already in use');
		return {};
	},
	deleteUser: async () => ({})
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
	copiedText.length = 0;
	toastMessages.error.length = 0;
	toastMessages.success.length = 0;
	toastMessages.info.length = 0;
	updateShouldFail = false;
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
