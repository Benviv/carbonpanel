// SPDX-License-Identifier: MPL-2.0
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { shouldGuardNavigation, unsavedLeaveMessage } from './unsaved-nav-guard';

test('clean server detail page never guards navigation', () => {
	assert.equal(shouldGuardNavigation([], '/servers/srv-1', '/servers', 'link'), false);
	assert.equal(shouldGuardNavigation([], '/servers/srv-1', null, 'leave', true), false);
});

test('same-pathname tab switches and popstate stay unguarded while drafts remain mounted', () => {
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers/srv-1', 'goto'),
		false
	);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers/srv-1', 'link'),
		false
	);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers/srv-1', 'popstate'),
		false
	);
});

test('same-pathname reload (willUnload), cross-route popstate, null destination, and leave guard when dirty', () => {
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers/srv-1', 'link', true),
		true
	);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers', 'popstate'),
		true
	);
	assert.equal(shouldGuardNavigation(['Configuration'], '/servers/srv-1', null, 'goto'), true);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers', 'link'),
		true
	);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', '/servers/srv-2', 'goto'),
		true
	);
	assert.equal(
		shouldGuardNavigation(['Configuration'], '/servers/srv-1', undefined, 'leave', true),
		true
	);
});

test('leave prompt names one or multiple dirty sections clearly', () => {
	assert.equal(
		unsavedLeaveMessage(['Server Settings']),
		'You have unsaved changes in Server Settings. Leave this page and discard them?'
	);
	assert.equal(
		unsavedLeaveMessage(['Server Settings', 'Configuration']),
		'You have unsaved changes in: Server Settings, Configuration. Leave this page and discard them?'
	);
});
