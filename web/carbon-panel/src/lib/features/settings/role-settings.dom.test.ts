// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the Carbon role settings form: labelled fields,
// dialog focus lifecycle, tab semantics, permission toggles and the existing
// create/update/delete RPC behavior.

import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';

const errorToasts: string[] = [];
const successToasts: string[] = [];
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
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: (message: unknown) => successToasts.push(String(message)),
		info: () => {}
	}
}));

const { create } = await import('@bufbuild/protobuf');
const { rpcClient } = await import('$lib/api/rpc-client');
const { PermissionSchema, RoleSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { authStore } = await import('$lib/stores/auth');

const customRole = create(RoleSchema, {
	id: 'role-mod',
	name: 'moderator',
	description: 'Community moderation',
	permissions: [create(PermissionSchema, { resource: 'servers', action: 'start', objectId: '*' })]
});
const systemRole = create(RoleSchema, {
	id: 'role-admin',
	name: 'admin',
	description: 'Full access',
	isSystem: true,
	isDefault: true,
	permissions: [create(PermissionSchema, { resource: '*', action: '*', objectId: '*' })]
});

const createRequests: Array<{
	name?: string;
	description?: string;
	isDefault?: boolean;
}> = [];
const updateRequests: Array<{
	roleName?: string;
	permissions?: Array<{ resource?: string; action?: string; objectId?: string }>;
}> = [];
const deleteRequests: Array<{ id?: string }> = [];

const roleClient = rpcClient.role as unknown as Record<string, unknown>;
const realRoleMethods = {
	listRoles: rpcClient.role.listRoles.bind(rpcClient.role),
	getPermissionMatrix: rpcClient.role.getPermissionMatrix.bind(rpcClient.role),
	createRole: rpcClient.role.createRole.bind(rpcClient.role),
	updatePermissions: rpcClient.role.updatePermissions.bind(rpcClient.role),
	deleteRole: rpcClient.role.deleteRole.bind(rpcClient.role)
};
Object.assign(roleClient, {
	listRoles: async () => ({ roles: [systemRole, customRole] }),
	getPermissionMatrix: async () => ({
		resourceActions: [
			{ resource: 'servers', actions: ['start', 'stop'] },
			{ resource: 'files', actions: ['read', 'write'] }
		],
		rolePermissions: {
			moderator: {
				permissions: [
					create(PermissionSchema, { resource: 'servers', action: 'start', objectId: '*' })
				]
			}
		},
		availableObjects: [
			{ id: 'srv-1', name: 'Survival', resource: 'servers' },
			{ id: 'srv-2', name: 'Creative', resource: 'servers' }
		]
	}),
	createRole: async (request: (typeof createRequests)[number]) => {
		createRequests.push(request);
		return {};
	},
	updatePermissions: async (request: (typeof updateRequests)[number]) => {
		updateRequests.push(request);
		return {};
	},
	deleteRole: async (request: (typeof deleteRequests)[number]) => {
		deleteRequests.push(request);
		return {};
	}
});

const authClient = rpcClient.auth as unknown as Record<string, unknown>;
const realAuthMethods = {
	getAuthStatus: rpcClient.auth.getAuthStatus.bind(rpcClient.auth),
	getCurrentUser: rpcClient.auth.getCurrentUser.bind(rpcClient.auth)
};
Object.assign(authClient, {
	getAuthStatus: async () => ({
		localAuthEnabled: false,
		oidcEnabled: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: true
	}),
	getCurrentUser: async () => ({
		user: null,
		permissions: [
			{ resource: 'roles', action: 'read', objectId: '*' },
			{ resource: 'roles', action: 'create', objectId: '*' },
			{ resource: 'roles', action: 'update', objectId: '*' },
			{ resource: 'roles', action: 'delete', objectId: '*' }
		],
		canLinkOidc: false
	})
});
// Load the real auth store with the role permissions the UI gates on.
await authStore.checkAuthStatus();

afterEach(() => {
	errorToasts.length = 0;
	successToasts.length = 0;
	createRequests.length = 0;
	updateRequests.length = 0;
	deleteRequests.length = 0;
});

after(async () => {
	try {
		await authStore.logout();
	} finally {
		Object.assign(roleClient, realRoleMethods);
		Object.assign(authClient, realAuthMethods);
	}
});

const { mount, unmount } = await import('svelte');
const { default: RoleSettings } = await import('./role-settings.svelte');

const flush = async (ms = 100) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function mountUi() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(RoleSettings as never, { target });
	return {
		target,
		destroy() {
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

function buttonContainingText(root: ParentNode, text: string): HTMLButtonElement {
	const button = Array.from(root.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.replace(/\s+/g, ' ').includes(text)
	);
	assert.ok(button, `expected a button containing "${text}"`);
	return button;
}

function rowByText(root: ParentNode, text: string): HTMLTableRowElement {
	const row = Array.from(root.querySelectorAll('tr')).find((candidate) =>
		candidate.textContent?.includes(text)
	);
	assert.ok(row, `expected a row containing "${text}"`);
	return row;
}

function dialogContent(): HTMLElement {
	const dialogs = document.querySelectorAll<HTMLElement>('[role="dialog"]');
	const dialog = dialogs[dialogs.length - 1];
	assert.ok(dialog, 'expected an open dialog');
	return dialog;
}

function dialogName(dialog: HTMLElement): string {
	const labelledBy = dialog.getAttribute('aria-labelledby');
	assert.ok(labelledBy, 'the dialog is named by a heading');
	return document.getElementById(labelledBy)?.textContent?.trim() ?? '';
}

function typeInto(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
}

function pressKey(target: HTMLElement, key: string) {
	target.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, composed: true }));
}

async function openCreateDialog(view: ReturnType<typeof mountUi>) {
	const trigger = buttonByText(view.target, 'Create Role');
	trigger.focus();
	trigger.click();
	await flush();
	return { content: dialogContent(), trigger };
}

async function openPermissionsDialog(view: ReturnType<typeof mountUi>) {
	const trigger = buttonByText(rowByText(view.target, 'moderator'), 'Edit (1)');
	trigger.focus();
	trigger.click();
	await flush();
	return { content: dialogContent(), trigger };
}

test('the create dialog exposes labelled Carbon fields and reports an empty name on the field', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openCreateDialog(view);
		assert.equal(dialogName(content), 'Create New Role');
		const name = content.querySelector<HTMLInputElement>('#role-name');
		const description = content.querySelector<HTMLInputElement>('#role-desc');
		assert.ok(name, 'the role name field renders');
		assert.ok(description, 'the description field renders');
		assert.equal(content.querySelector('label[for="role-name"]')?.textContent?.trim(), 'Role Name');
		assert.equal(
			content.querySelector('label[for="role-desc"]')?.textContent?.trim(),
			'Description'
		);

		buttonByText(content, 'Create role').click();
		await flush();

		assert.equal(createRequests.length, 0, 'an empty name never reaches the RPC');
		assert.equal(name.getAttribute('aria-invalid'), 'true');
		const describedBy = name.getAttribute('aria-describedby');
		assert.equal(describedBy, 'role-name-desc', 'the error is associated with the field');
		const error = content.querySelector(`#${describedBy}`);
		assert.equal(error?.getAttribute('role'), 'alert');
		assert.equal(error?.textContent?.trim(), 'Role name is required');
		assert.deepEqual(errorToasts, ['Role name is required']);

		typeInto(name, 'moderator');
		await flush(10);
		assert.equal(name.getAttribute('aria-invalid'), null, 'typing clears the field error');
	} finally {
		view.destroy();
	}
});

test('creating a role sends the description and the default checkbox', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openCreateDialog(view);
		const name = content.querySelector<HTMLInputElement>('#role-name');
		const description = content.querySelector<HTMLInputElement>('#role-desc');
		const toggle = content.querySelector<HTMLInputElement>('#role-default');
		assert.ok(name);
		assert.ok(description);
		assert.ok(toggle, 'the default-role checkbox renders');
		assert.equal(
			content.querySelector('label[for="role-default"]')?.textContent?.trim(),
			'Assign to new users by default'
		);

		typeInto(name, 'moderator');
		typeInto(description, 'Community moderation');
		await flush(10);
		assert.equal(toggle.checked, false);
		toggle.click();
		await flush(10);
		assert.equal(toggle.checked, true);

		buttonByText(content, 'Create role').click();
		await flush();

		assert.equal(createRequests.length, 1);
		assert.equal(createRequests[0].name, 'moderator');
		assert.equal(createRequests[0].description, 'Community moderation');
		assert.equal(createRequests[0].isDefault, true);
		assert.deepEqual(successToasts, ['Role created']);
	} finally {
		view.destroy();
	}
});

test('the permission editor exposes named tabs, panels and roving keyboard selection', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openPermissionsDialog(view);
		assert.equal(dialogName(content), 'Permissions for moderator');

		const tablist = content.querySelector<HTMLElement>('[role="tablist"]');
		assert.ok(tablist, 'the sidebar is a tablist');
		assert.equal(tablist.getAttribute('aria-label'), 'Permission sections');
		const tabs = Array.from(tablist.querySelectorAll<HTMLButtonElement>('[role="tab"]'));
		assert.equal(tabs.length, 2, 'both permission sections are tabs');
		assert.match(tabs[0].textContent ?? '', /Global Permissions\s*1/);
		assert.match(tabs[1].textContent ?? '', /Scoped Permissions\s*0/);
		assert.equal(tabs[0].getAttribute('aria-selected'), 'true');
		assert.equal(tabs[0].getAttribute('aria-controls'), 'role-perm-panel-global');
		assert.equal(tabs[0].tabIndex, 0);
		assert.equal(tabs[1].getAttribute('aria-selected'), 'false');
		assert.equal(tabs[1].getAttribute('aria-controls'), 'role-perm-panel-scoped');
		assert.equal(tabs[1].tabIndex, -1);

		const globalPanel = content.querySelector<HTMLElement>('#role-perm-panel-global');
		const scopedPanel = content.querySelector<HTMLElement>('#role-perm-panel-scoped');
		assert.ok(globalPanel && scopedPanel);
		assert.equal(globalPanel.getAttribute('role'), 'tabpanel');
		assert.equal(globalPanel.getAttribute('aria-labelledby'), 'role-perm-tab-global');
		assert.equal(globalPanel.hidden, false);
		assert.equal(scopedPanel.getAttribute('role'), 'tabpanel');
		assert.equal(scopedPanel.getAttribute('aria-labelledby'), 'role-perm-tab-scoped');
		assert.equal(scopedPanel.hidden, true);

		tabs[0].focus();
		pressKey(tabs[0], 'ArrowRight');
		await flush(10);
		assert.equal(tabs[1].getAttribute('aria-selected'), 'true');
		assert.equal(tabs[1].tabIndex, 0);
		assert.equal(tabs[0].tabIndex, -1);
		assert.equal(document.activeElement, tabs[1], 'ArrowRight moves focus with selection');
		assert.equal(globalPanel.hidden, true);
		assert.equal(scopedPanel.hidden, false);
		assert.match(content.textContent ?? '', /Scoped Permissions/);

		pressKey(tabs[1], 'Home');
		await flush(10);
		assert.equal(tabs[0].getAttribute('aria-selected'), 'true');
		assert.equal(document.activeElement, tabs[0]);
		assert.equal(globalPanel.hidden, false);

		pressKey(tabs[0], 'End');
		await flush(10);
		assert.equal(tabs[1].getAttribute('aria-selected'), 'true');
		assert.equal(document.activeElement, tabs[1]);

		pressKey(tabs[1], 'ArrowLeft');
		await flush(10);
		assert.equal(tabs[0].getAttribute('aria-selected'), 'true');
		assert.equal(document.activeElement, tabs[0]);

		pressKey(tabs[0], 'ArrowDown');
		await flush(10);
		assert.equal(tabs[1].getAttribute('aria-selected'), 'true');
		assert.equal(document.activeElement, tabs[1], 'ArrowDown also moves down the tablist');
		pressKey(tabs[1], 'ArrowUp');
		await flush(10);
		assert.equal(tabs[0].getAttribute('aria-selected'), 'true');
		assert.equal(document.activeElement, tabs[0], 'ArrowUp also moves up the tablist');
	} finally {
		view.destroy();
	}
});

test('the permission dialog focus trap skips the inactive tab when Scoped is selected', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openPermissionsDialog(view);
		const globalTab = content.querySelector<HTMLButtonElement>('#role-perm-tab-global');
		const scopedTab = content.querySelector<HTMLButtonElement>('#role-perm-tab-scoped');
		assert.ok(globalTab && scopedTab);

		scopedTab.focus();
		scopedTab.click();
		await flush(10);
		assert.equal(scopedTab.tabIndex, 0);
		assert.equal(globalTab.tabIndex, -1, 'the inactive tab leaves the sequential order');
		assert.equal(document.activeElement, scopedTab);

		// Shift+Tab from the active Scoped tab used to fall through to native
		// reverse traversal, which skipped the tabindex="-1" Global tab and left
		// the dialog. It must wrap to the last real tabbable control instead.
		const back = new KeyboardEvent('keydown', {
			key: 'Tab',
			shiftKey: true,
			bubbles: true,
			cancelable: true
		});
		window.dispatchEvent(back);
		assert.equal(back.defaultPrevented, true, 'the reverse wrap is consumed by the trap');
		assert.equal(
			document.activeElement,
			buttonByText(content, 'Save permissions'),
			'Shift+Tab wraps to the last sequentially focusable control'
		);
		assert.ok(content.contains(document.activeElement), 'focus stays inside the dialog');

		// Forward Tab from the last control wraps onto the active Scoped tab, not
		// the inactive Global tab that still carries tabindex="-1".
		const forward = new KeyboardEvent('keydown', {
			key: 'Tab',
			bubbles: true,
			cancelable: true
		});
		window.dispatchEvent(forward);
		assert.equal(forward.defaultPrevented, true, 'the forward wrap is consumed by the trap');
		assert.equal(document.activeElement, scopedTab, 'Tab wraps onto the active tab');
		assert.notEqual(document.activeElement, globalTab, 'focus never lands on the inactive tab');
		assert.equal((document.activeElement as HTMLElement).tabIndex, 0);
		assert.ok(content.contains(document.activeElement), 'focus stays inside the dialog');
	} finally {
		view.destroy();
	}
});

test('the permission matrix toggles native checkboxes and saves the edited role payload', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openPermissionsDialog(view);
		assert.match(content.textContent ?? '', /Global Permissions/);

		const servers = rowByText(content, 'servers');
		const selectAll = servers.querySelector<HTMLInputElement>(
			'input[type="checkbox"][aria-label="Select all servers permissions"]'
		);
		assert.ok(selectAll, 'the resource row exposes its select-all checkbox');
		assert.equal(selectAll.indeterminate, true, 'one of two actions is selected');
		assert.equal(selectAll.checked, false);
		selectAll.click();
		await flush(10);
		assert.equal(selectAll.checked, true);
		assert.equal(selectAll.indeterminate, false);

		const stop = servers.querySelector<HTMLInputElement>(
			'input[type="checkbox"][aria-label="stop servers permission"]'
		);
		assert.ok(stop);
		assert.equal(stop.checked, true);
		stop.click();
		await flush(10);
		assert.equal(stop.checked, false);

		buttonByText(content, 'Save permissions').click();
		await flush();

		assert.equal(updateRequests.length, 1);
		assert.equal(updateRequests[0].roleName, 'moderator');
		const permissions = (updateRequests[0].permissions ?? [])
			.map((permission) => `${permission.resource}:${permission.action}:${permission.objectId}`)
			.sort();
		assert.deepEqual(permissions, ['servers:start:*']);
		assert.deepEqual(successToasts, ['Permissions updated']);
	} finally {
		view.destroy();
	}
});

test('scoped permission checkboxes send the object id and respect global coverage', async () => {
	const view = mountUi();
	try {
		await flush();
		const { content } = await openPermissionsDialog(view);
		const scopedTab = content.querySelector<HTMLButtonElement>('#role-perm-tab-scoped');
		assert.ok(scopedTab);
		scopedTab.click();
		await flush(10);
		assert.match(content.textContent ?? '', /Scoped Permissions/);

		buttonContainingText(content, 'servers').click();
		await flush(10);
		const survival = rowByText(content, 'Survival');
		const start = survival.querySelector<HTMLInputElement>(
			'input[type="checkbox"][aria-label="start Survival permission"]'
		);
		const stop = survival.querySelector<HTMLInputElement>(
			'input[type="checkbox"][aria-label="stop Survival permission"]'
		);
		assert.ok(start && stop, 'scoped actions render as named checkboxes');
		assert.equal(start.disabled, true, 'a global action covers the scoped checkbox');
		assert.equal(start.checked, true, 'the covered checkbox reflects the global grant');
		assert.equal(stop.disabled, false);

		stop.click();
		await flush(10);
		buttonByText(content, 'Save permissions').click();
		await flush();

		assert.equal(updateRequests.length, 1);
		const permissions = (updateRequests[0].permissions ?? [])
			.map((permission) => `${permission.resource}:${permission.action}:${permission.objectId}`)
			.sort();
		assert.deepEqual(permissions, ['servers:start:*', 'servers:stop:srv-1']);
	} finally {
		view.destroy();
	}
});

test('cancelling and saving the permissions editor return focus to the role trigger', async () => {
	const view = mountUi();
	try {
		await flush();
		const opened = await openPermissionsDialog(view);
		assert.ok(
			opened.content.contains(document.activeElement),
			'the dialog takes focus when it opens'
		);
		buttonByText(opened.content, 'Cancel').click();
		await flush();
		assert.equal(
			document.activeElement,
			opened.trigger,
			'a cancelled permissions editor restores the opening trigger'
		);

		const reopened = await openPermissionsDialog(view);
		const servers = rowByText(reopened.content, 'servers');
		servers
			.querySelector<HTMLInputElement>(
				'input[type="checkbox"][aria-label="Select all servers permissions"]'
			)
			?.click();
		await flush(10);
		buttonByText(reopened.content, 'Save permissions').click();
		await flush();
		const refreshedTrigger = view.target.querySelector<HTMLElement>('[data-role-edit="role-mod"]');
		assert.ok(refreshedTrigger, 'the refreshed table still exposes the edit trigger');
		assert.equal(
			document.activeElement,
			refreshedTrigger,
			'a saved permissions editor returns focus to the equivalent role action'
		);
	} finally {
		view.destroy();
	}
});

test('the create dialog restores focus and clears the draft before it is reopened', async () => {
	const view = mountUi();
	try {
		await flush();
		let opened = await openCreateDialog(view);
		let content = opened.content;
		const name = content.querySelector<HTMLInputElement>('#role-name');
		const description = content.querySelector<HTMLInputElement>('#role-desc');
		const toggle = content.querySelector<HTMLInputElement>('#role-default');
		assert.ok(name && description && toggle);

		typeInto(name, 'draft-cancel');
		typeInto(description, 'draft description');
		await flush(10);
		toggle.click();
		await flush(10);
		assert.equal(toggle.checked, true);

		// Leave the field error visible at cancel time so the reset covers it too.
		typeInto(name, '');
		await flush(10);
		buttonByText(content, 'Create role').click();
		await flush(10);
		assert.equal(name.getAttribute('aria-invalid'), 'true');
		assert.equal(createRequests.length, 0, 'the empty draft never reaches the RPC');

		buttonByText(content, 'Cancel').click();
		await flush();
		assert.equal(
			document.activeElement,
			opened.trigger,
			'a cancelled create dialog restores the opening trigger'
		);

		opened = await openCreateDialog(view);
		content = opened.content;
		const reopenedName = content.querySelector<HTMLInputElement>('#role-name');
		const reopenedDescription = content.querySelector<HTMLInputElement>('#role-desc');
		const reopenedToggle = content.querySelector<HTMLInputElement>('#role-default');
		assert.ok(reopenedName && reopenedDescription && reopenedToggle);
		assert.equal(reopenedName.value, '', 'a cancelled name does not survive reopen');
		assert.equal(reopenedDescription.value, '', 'a cancelled description does not survive reopen');
		assert.equal(reopenedToggle.checked, false, 'the default checkbox resets');
		assert.equal(reopenedName.getAttribute('aria-invalid'), null, 'the field error resets');
		assert.equal(
			content.querySelector('#role-name-desc'),
			null,
			'the cancelled error message is gone'
		);
		assert.equal(createRequests.length, 0);
	} finally {
		view.destroy();
	}
});

test('the permission dialog can be closed with Escape and keeps its named close control', async () => {
	const view = mountUi();
	try {
		await flush();
		const opened = await openPermissionsDialog(view);
		const close = opened.content.querySelector<HTMLButtonElement>(
			'button[aria-label="Close permissions editor"]'
		);
		assert.ok(close, 'the permissions editor close control is named');
		assert.equal(close.getAttribute('title'), 'Close');
		assert.equal(close.textContent?.trim(), '', 'the close control stays icon-only');

		const event = new KeyboardEvent('keydown', {
			key: 'Escape',
			bubbles: true,
			composed: true
		});
		window.dispatchEvent(event);
		await flush();
		assert.equal(document.querySelector('[role="dialog"]'), null, 'Escape closes the dialog');
		assert.equal(
			document.activeElement,
			opened.trigger,
			'Escape restores focus to the opening trigger'
		);
	} finally {
		view.destroy();
	}
});

test('deleting a custom role waits for the Carbon confirm before the RPC', async () => {
	const view = mountUi();
	try {
		await flush();
		const row = rowByText(view.target, 'moderator');
		const deleteButton = row.querySelector<HTMLButtonElement>(
			'button[aria-label="Delete role moderator"]'
		);
		assert.ok(deleteButton, 'the custom role exposes its named delete action');
		deleteButton.click();
		await flush();

		assert.equal(deleteRequests.length, 0, 'opening the confirm sends no request');
		const confirm = dialogContent();
		assert.match(confirm.textContent ?? '', /Delete role\?/);

		buttonByText(confirm, 'Delete role').click();
		await flush();

		assert.equal(deleteRequests.length, 1);
		assert.equal(deleteRequests[0].id, 'role-mod');
		assert.deepEqual(successToasts, ['Role deleted']);
	} finally {
		view.destroy();
	}
});

test('the role table and permission editor keep narrow-safe Carbon structure', async () => {
	const view = mountUi();
	try {
		await flush();
		const roleTable = view.target.querySelector<HTMLTableElement>('table');
		assert.ok(roleTable, 'the role list is a semantic table');
		const headers = Array.from(roleTable.querySelectorAll('th')).map((header) =>
			header.textContent?.trim()
		);
		assert.deepEqual(headers, ['Name', 'Description', 'Type', 'Default', 'Permissions', 'Actions']);

		// Screen-reader-only default markers are absolutely positioned. Their
		// table cell must be the containing block so the 736px-wide table's
		// overflow wrapper can clip them; otherwise they anchor to the viewport
		// and push the page to 464px at a 390px viewport.
		const defaultHeaderIndex = headers.indexOf('Default');
		for (const row of Array.from(roleTable.querySelectorAll('tbody tr'))) {
			const cell = row.children[defaultHeaderIndex] as HTMLTableCellElement | undefined;
			assert.ok(cell, 'each role row has a Default cell');
			assert.ok(
				cell.className.includes('relative'),
				'the sr-only default marker is contained by its table cell'
			);
			assert.match(
				cell.textContent?.trim() ?? '',
				/^(Default|Not default)$/,
				'the screen-reader text remains available'
			);
		}
		const roleScroller = roleTable.parentElement;
		assert.ok(
			roleScroller?.className.includes('overflow-x-auto'),
			'the role table keeps its horizontal scroll container'
		);

		const { content } = await openCreateDialog(view);
		assert.ok(
			(content.className ?? '').includes('max-h-[90vh]'),
			'the create dialog is bounded by the viewport height'
		);
		const createBody = content.querySelector<HTMLElement>('.overflow-y-auto');
		assert.ok(createBody, 'the create dialog scrolls instead of clipping');
		buttonByText(content, 'Cancel').click();
		await flush();

		const opened = await openPermissionsDialog(view);
		const permissions = opened.content;
		assert.ok(
			(permissions.className ?? '').includes('w-[95vw]') &&
				(permissions.className ?? '').includes('h-[90vh]'),
			'the permissions editor keeps its wide, tall Carbon modal size'
		);
		const body = permissions.querySelector<HTMLElement>(':scope > div > div');
		assert.ok(body, 'the permissions editor has a layout body');
		assert.ok(
			body.className.includes('flex-col') && body.className.includes('md:flex-row'),
			'the permissions editor stacks below md and returns to a row from md up'
		);
		const main = body.lastElementChild as HTMLElement | null;
		assert.ok(main, 'the permissions editor has a main column');
		assert.ok(
			main.className.includes('min-w-0') && main.className.includes('flex-1'),
			'the main column can shrink instead of collapsing the row'
		);
		const scroller = main.querySelector<HTMLElement>('.overflow-y-auto');
		assert.ok(scroller, 'the permission matrix has its own scroll area');
		assert.ok(
			scroller.className.includes('min-h-0'),
			'the matrix scroll area can shrink inside the dialog'
		);
		const navLabels = Array.from(permissions.querySelectorAll('[role="tab"] > span')).filter(
			(span) => span.textContent?.includes('Permissions')
		);
		assert.equal(navLabels.length, 2, 'both permission sections expose a label');
		for (const label of navLabels) {
			assert.ok(
				label.className.includes('min-w-0') && label.className.includes('truncate'),
				'the tab label stays truncatable below md'
			);
			assert.ok(
				label.className.includes('md:flex-1'),
				'the tab label expands from md up so the count badge keeps the right edge'
			);
		}
	} finally {
		view.destroy();
	}
});
