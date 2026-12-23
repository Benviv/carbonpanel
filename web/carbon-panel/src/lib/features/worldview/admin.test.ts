// SPDX-License-Identifier: MPL-2.0
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { adminActions, buildAdminRequest, parseAdminDimension } from './admin';

test('admin actions are permission-gated with explicit consequences', () => {
	const denied = adminActions(false);
	assert.equal(denied.length, 4);
	assert.ok(denied.every((action) => !action.allowed));
	assert.ok(denied.every((action) => action.consequence.length > 0));
	assert.match(denied[0].deniedReason, /servers\/command/);
	const allowed = adminActions(true);
	assert.ok(allowed.every((action) => action.allowed));
});

test('a denied action builds no request regardless of map state', () => {
	for (const denied of adminActions(false)) {
		assert.equal(buildAdminRequest(denied, 'srv-1', { x: 1, z: 2 }), null, denied.id);
	}
});

test('allowed actions reuse SendCommand with honest commands', () => {
	const [teleport, save, pause, resume] = adminActions(true);
	assert.deepEqual(buildAdminRequest(teleport, 'srv-1', { x: 1.5, z: -2 }), {
		serverId: 'srv-1',
		command: '/execute at @s run tp @s 1.5 ~ -2'
	});
	assert.equal(buildAdminRequest(teleport, 'srv-1', null), null);
	assert.equal(buildAdminRequest(save, 'srv-1', null)?.command, 'save-all flush');
	assert.equal(buildAdminRequest(pause, 'srv-1', null)?.command, 'save-off');
	assert.deepEqual(buildAdminRequest(resume, 'srv-1', null), {
		serverId: 'srv-1',
		command: 'save-on'
	});
	assert.equal(buildAdminRequest(resume, '', null), null);
});

test('End and Nether teleports run in the selected dimension', () => {
	const [teleport] = adminActions(true, 'end');
	assert.deepEqual(buildAdminRequest(teleport, 'srv-1', { x: 245, z: -560 }, 'end'), {
		serverId: 'srv-1',
		command: '/execute in minecraft:the_end run tp @s 245 ~ -560'
	});
	assert.deepEqual(buildAdminRequest(teleport, 'srv-1', { x: -30, z: 44 }, 'nether'), {
		serverId: 'srv-1',
		command: '/execute in minecraft:the_nether run tp @s -30 ~ 44'
	});
	assert.deepEqual(buildAdminRequest(teleport, 'srv-1', { x: 1.5, z: -2 }, 'overworld'), {
		serverId: 'srv-1',
		command: '/execute at @s run tp @s 1.5 ~ -2'
	});
});

test('a teleport refuses a missing or unsupported dimension', () => {
	const [teleport] = adminActions(true, 'end');
	assert.equal(buildAdminRequest(teleport, 'srv-1', { x: 1, z: 2 }, null), null);
	assert.equal(buildAdminRequest(teleport, 'srv-1', { x: 1, z: 2 }, ''), null);
	assert.equal(buildAdminRequest(teleport, 'srv-1', { x: 1, z: 2 }, 'moon'), null);
	assert.equal(buildAdminRequest(teleport, 'srv-1', { x: 1, z: 2 }, 'minecraft:the_aether'), null);
	assert.equal(buildAdminRequest(teleport, 'srv-1', null, 'end'), null);
});

test('world-status namespaced dimension ids are accepted teleport targets', () => {
	const [teleport] = adminActions(true, 'minecraft:overworld');
	assert.deepEqual(
		buildAdminRequest(teleport, 'srv-1', { x: 128, z: -64 }, 'minecraft:overworld'),
		{
			serverId: 'srv-1',
			command: '/execute at @s run tp @s 128 ~ -64'
		}
	);
	assert.deepEqual(
		buildAdminRequest(teleport, 'srv-1', { x: 245, z: -560 }, 'minecraft:the_nether'),
		{
			serverId: 'srv-1',
			command: '/execute in minecraft:the_nether run tp @s 245 ~ -560'
		}
	);
	assert.deepEqual(buildAdminRequest(teleport, 'srv-1', { x: 0, z: 0 }, 'minecraft:the_end'), {
		serverId: 'srv-1',
		command: '/execute in minecraft:the_end run tp @s 0 ~ 0'
	});
});

test('dimension parsing tolerates case and surrounding whitespace', () => {
	assert.equal(parseAdminDimension('  Minecraft:Overworld '), 'overworld');
	assert.equal(parseAdminDimension('MINECRAFT:THE_NETHER'), 'nether');
	assert.equal(parseAdminDimension('\tminecraft:the_end\n'), 'end');
	assert.equal(parseAdminDimension(' Nether '), 'nether');
	assert.equal(parseAdminDimension('End'), 'end');
	assert.equal(parseAdminDimension('minecraft:the_aether'), null);
});

test('the teleport consequence names a non-Overworld dimension', () => {
	assert.match(
		adminActions(true, 'end')[0].consequence,
		/Moves your in-game player to the selected X\/Z in the End on this server\./
	);
	assert.match(
		adminActions(true, 'nether')[0].consequence,
		/selected X\/Z in the Nether on this server/
	);
	assert.doesNotMatch(adminActions(true, 'overworld')[0].consequence, / in the /);
	assert.doesNotMatch(adminActions(true)[0].consequence, / in the /);
	// Dimension only changes copy: the permission gate stays exactly as before.
	assert.ok(adminActions(false, 'end').every((action) => !action.allowed));
});
