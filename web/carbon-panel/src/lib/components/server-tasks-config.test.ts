// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import test from 'node:test';
import assert from 'node:assert/strict';
import { TaskType } from '$lib/proto/carbonpanel/v1/task_pb';
import { keepUnshownTaskConfig } from './server-tasks-config';

const backupForm = JSON.stringify({
	backup_name: 'weekly',
	paths: [],
	compress: false,
	retention_days: 0,
	min_backups: 0,
	max_backups: 0
});

function storedBackup(config: string) {
	return { taskType: TaskType.BACKUP, config };
}

test('stored keys the form did not write are kept, with their stored values', () => {
	const stored = storedBackup(
		JSON.stringify({
			backup_name: 'nightly',
			paths: ['world'],
			compress: true,
			retention_days: 7,
			min_backups: 3,
			max_backups: 5,
			exclude: ['logs/**'],
			stop_for_backup: true,
			nested: { a: [1, null, { b: false }] }
		})
	);
	assert.deepEqual(JSON.parse(keepUnshownTaskConfig(stored, TaskType.BACKUP, backupForm)), {
		...JSON.parse(backupForm),
		exclude: ['logs/**'],
		stop_for_backup: true,
		nested: { a: [1, null, { b: false }] }
	});
});

test('a key the form wrote replaces the stored one, also when the new value is empty', () => {
	const stored = storedBackup(
		JSON.stringify({ backup_name: 'nightly', paths: ['world'], compress: true, exclude: ['x'] })
	);
	const sent = JSON.parse(keepUnshownTaskConfig(stored, TaskType.BACKUP, backupForm));
	assert.equal(sent.backup_name, 'weekly');
	assert.deepEqual(sent.paths, []);
	assert.equal(sent.compress, false);
});

test('a stored key that differs from a form key only in case is replaced too', () => {
	// The scheduler would read each of these into the setting the form wrote:
	// it matches keys without regard to case, and reads a long s or a Kelvin
	// sign as the letter.
	const stored = storedBackup(
		JSON.stringify({
			Paths: 'world',
			BACKUP_NAME: 'old',
			'compre\u017f\u017f': 'yes',
			'max_bac\u212aups': '5',
			Exclude: []
		})
	);
	assert.deepEqual(JSON.parse(keepUnshownTaskConfig(stored, TaskType.BACKUP, backupForm)), {
		...JSON.parse(backupForm),
		Exclude: []
	});
});

test('the form config is sent unchanged when the stored config has nothing more', () => {
	for (const config of ['', '{}', JSON.stringify({ backup_name: 'nightly', paths: ['world'] })]) {
		assert.equal(
			keepUnshownTaskConfig(storedBackup(config), TaskType.BACKUP, backupForm),
			backupForm
		);
	}
	// A type with no fields still sends an empty config for an empty stored object.
	assert.equal(
		keepUnshownTaskConfig({ taskType: TaskType.RESTART, config: '{}' }, TaskType.RESTART, ''),
		''
	);
});

test('nothing is kept when the editor changed the task type', () => {
	const stored = storedBackup(JSON.stringify({ exclude: ['logs/**'], stop_for_backup: true }));
	const commandForm = JSON.stringify({ command: 'say hi' });
	assert.equal(keepUnshownTaskConfig(stored, TaskType.COMMAND, commandForm), commandForm);
	// A type with no fields sends an empty config, as it did before.
	assert.equal(keepUnshownTaskConfig(stored, TaskType.RESTART, ''), '');
});

test('a stored config that is not a JSON object keeps nothing', () => {
	for (const config of ['{"exclude":', 'not json', 'null', '[1,2]', '"text"', '7', 'true']) {
		assert.equal(
			keepUnshownTaskConfig(storedBackup(config), TaskType.BACKUP, backupForm),
			backupForm,
			`stored config ${config}`
		);
		assert.equal(
			keepUnshownTaskConfig({ taskType: TaskType.RESTART, config }, TaskType.RESTART, ''),
			'',
			`stored config ${config}, type with no fields`
		);
	}
});

test('a type with no form fields keeps its whole stored config', () => {
	const config = { world: 'world_nether', radius: 1500, shape: 'square' };
	const stored = { taskType: TaskType.CHUNKY_PREGEN, config: JSON.stringify(config) };
	assert.deepEqual(JSON.parse(keepUnshownTaskConfig(stored, TaskType.CHUNKY_PREGEN, '')), config);
});

test('a stored key named like an object built-in is kept as plain data', () => {
	const stored = storedBackup('{"__proto__":{"polluted":true},"constructor":"x","exclude":["a"]}');
	const sent = keepUnshownTaskConfig(stored, TaskType.BACKUP, backupForm);
	assert.deepEqual(
		Object.keys(JSON.parse(sent)).sort(),
		['__proto__', 'constructor', 'exclude', ...Object.keys(JSON.parse(backupForm))].sort()
	);
});

// For each key the scheduler reads and the form does not always write: one
// value the scheduler's decoder reads, then values it refuses the config for.
const webhookForm = JSON.stringify({ url: 'https://example.com/hook', max_retries: 3 });
const modpackForm = JSON.stringify({ git_url: 'https://example.com/pack.git', branch: 'main' });
const unshownKeys: [TaskType, string, Record<string, [unknown, ...unknown[]]>][] = [
	[
		TaskType.BACKUP,
		backupForm,
		{
			exclude: [['logs/**'], 'logs/**', ['logs/**', 5], { a: 'b' }, 5, true],
			stop_for_backup: [true, 1, 'true', []]
		}
	],
	[
		TaskType.WEBHOOK,
		webhookForm,
		{
			headers: [{ 'X-Environment': 'fixture' }, ['X-Environment'], { a: 1 }, 'a', 5],
			secret: ['', 0, false, []]
		}
	],
	[
		TaskType.MODPACK_UPDATE,
		modpackForm,
		{
			graceful_restart: [true, 1, 'yes'],
			graceful_countdown_seconds: [30, '30', 1.5, true],
			maintenance_window_cron: ['0 4 * * *', 4, false],
			stage_config_updates: [false, 0],
			pre_update_snapshot: [true, 'true'],
			auto_rollback_on_failure: [true, {}],
			boot_gate_timeout_secs: [120, '120', 1e300]
		}
	],
	[
		TaskType.CHUNKY_PREGEN,
		'',
		{
			world: ['world_nether', 5],
			radius: [1500, '1500', 0.5],
			shape: ['square', ['square']],
			center_x: [8, '8'],
			center_z: [-8, false]
		}
	]
];

test('a stored value the scheduler cannot read is dropped, and the save sends what it sent before', () => {
	for (const [taskType, form, keys] of unshownKeys) {
		for (const [key, [, ...unreadable]] of Object.entries(keys)) {
			for (const value of unreadable) {
				for (const name of [key, key.toUpperCase()]) {
					const stored = { taskType, config: JSON.stringify({ [name]: value }) };
					assert.equal(
						keepUnshownTaskConfig(stored, taskType, form),
						form,
						`${TaskType[taskType]} ${stored.config}`
					);
				}
			}
		}
	}
});

test('the same keys are kept with a value the scheduler reads, and with null', () => {
	for (const [taskType, form, keys] of unshownKeys) {
		for (const [key, [readable]] of Object.entries(keys)) {
			for (const value of [readable, null]) {
				const stored = { taskType, config: JSON.stringify({ [key]: value }) };
				assert.deepEqual(
					JSON.parse(keepUnshownTaskConfig(stored, taskType, form)),
					{ ...(form ? JSON.parse(form) : {}), [key]: value },
					`${TaskType[taskType]} ${stored.config}`
				);
			}
		}
	}
});

test('a null inside a list or a map is kept, as the scheduler reads it', () => {
	const backup = { exclude: ['logs/**', null] };
	assert.deepEqual(
		JSON.parse(
			keepUnshownTaskConfig(storedBackup(JSON.stringify(backup)), TaskType.BACKUP, backupForm)
		),
		{ ...JSON.parse(backupForm), ...backup }
	);
	const webhook = { headers: { 'X-Environment': null } };
	const stored = { taskType: TaskType.WEBHOOK, config: JSON.stringify(webhook) };
	assert.deepEqual(JSON.parse(keepUnshownTaskConfig(stored, TaskType.WEBHOOK, webhookForm)), {
		...JSON.parse(webhookForm),
		...webhook
	});
});

test('dropping an unreadable value leaves the other stored keys', () => {
	const stored = storedBackup(
		JSON.stringify({ exclude: 'logs/**', stop_for_backup: true, note: 5, world: 5 })
	);
	assert.deepEqual(JSON.parse(keepUnshownTaskConfig(stored, TaskType.BACKUP, backupForm)), {
		...JSON.parse(backupForm),
		stop_for_backup: true,
		// The backup decoder knows neither key, so their types do not matter to it.
		note: 5,
		world: 5
	});
});
