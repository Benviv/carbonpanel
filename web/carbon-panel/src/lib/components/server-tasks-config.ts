// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import { TaskType, type ScheduledTask } from '$lib/proto/carbonpanel/v1/task_pb';

function isObject(value: unknown): value is Record<string, unknown> {
	return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function parseObject(json: string): Record<string, unknown> | null {
	try {
		const value: unknown = JSON.parse(json);
		return isObject(value) ? value : null;
	} catch {
		return null;
	}
}

/**
 * A config key as the scheduler's JSON decoder compares it with a field name:
 * without regard to case, and with the long s read as an s.
 */
function foldKey(key: string): string {
	return key.toLowerCase().replace(/\u017f/g, 's');
}

const stringOrNull = (value: unknown) => value === null || typeof value === 'string';

/** Whether the scheduler's decoder reads a JSON value into a field of each Go type. */
const readableAs = {
	string: (value: unknown) => typeof value === 'string',
	bool: (value: unknown) => typeof value === 'boolean',
	int: (value: unknown) => Number.isSafeInteger(value),
	strings: (value: unknown) => Array.isArray(value) && value.every(stringOrNull),
	stringMap: (value: unknown) => isObject(value) && Object.values(value).every(stringOrNull)
};

/**
 * The config keys the scheduler reads that the form does not always write, with
 * the Go type of each. A copy of the structs the scheduler decodes a config
 * into: `BackupTaskConfig`, `webhook.Config`, `ModpackUpdateTaskConfig` and
 * `ChunkyPregenTaskConfig`. Keep it in step with them.
 *
 * The decoder reports an error for the whole config when one of these has
 * another type. Every runner but the pregeneration one then fails the run, so
 * such a value is not sent back. Keys that are not listed are unknown to the
 * decoder, which ignores them.
 */
const unshownKeyTypes: Partial<Record<TaskType, Record<string, keyof typeof readableAs>>> = {
	[TaskType.BACKUP]: { exclude: 'strings', stop_for_backup: 'bool' },
	// The form writes `secret` only when one is typed or stored.
	[TaskType.WEBHOOK]: { headers: 'stringMap', secret: 'string' },
	[TaskType.MODPACK_UPDATE]: {
		graceful_restart: 'bool',
		graceful_countdown_seconds: 'int',
		maintenance_window_cron: 'string',
		stage_config_updates: 'bool',
		pre_update_snapshot: 'bool',
		auto_rollback_on_failure: 'bool',
		boot_gate_timeout_secs: 'int'
	},
	[TaskType.CHUNKY_PREGEN]: {
		world: 'string',
		radius: 'int',
		shape: 'string',
		center_x: 'int',
		center_z: 'int'
	}
};

/** Whether the scheduler can read a stored value for a key the form did not write. */
function schedulerReads(taskType: TaskType, key: string, value: unknown): boolean {
	const types = unshownKeyTypes[taskType] ?? {};
	const name = foldKey(key);
	// A null leaves the field unset, whatever its type.
	if (value === null || !Object.keys(types).includes(name)) return true;
	return readableAs[types[name]](value);
}

/**
 * The config to send when the task editor saves an existing task.
 *
 * The editor rebuilds a task's config from its own fields, and the scheduler
 * reads settings the editor has no field for: a backup's `stop_for_backup` and
 * `exclude`, a webhook's `headers`, the restart and rollback settings of a
 * modpack update, and all of a pregeneration task's. Saving must not drop
 * them, so every stored key that `formConfig` does not write is sent back,
 * unless it holds a value the scheduler cannot read.
 *
 * A key in `formConfig` always replaces the stored one, so the form must write
 * every key it owns, also when the user clears the field. A key it leaves out
 * is kept. The scheduler matches keys without regard to case, so a stored key
 * that differs from a form key only in case is that form key, and is dropped.
 * `formConfig` is the JSON object the form built, or `''` for a task type that
 * has no fields.
 *
 * Nothing is kept, and `formConfig` is returned unchanged, when the editor
 * changed the task type, so that one type's settings do not reach another, and
 * when the stored config is not a JSON object.
 */
export function keepUnshownTaskConfig(
	stored: Pick<ScheduledTask, 'taskType' | 'config'>,
	taskType: TaskType,
	formConfig: string
): string {
	if (stored.taskType !== taskType) return formConfig;
	const kept = parseObject(stored.config);
	const form = formConfig === '' ? {} : parseObject(formConfig);
	if (!kept || !form) return formConfig;
	const written = new Set(Object.keys(form).map(foldKey));
	for (const [key, value] of Object.entries(kept)) {
		if (written.has(foldKey(key)) || !schedulerReads(taskType, key, value)) delete kept[key];
	}
	if (Object.keys(kept).length === 0) return formConfig;
	return JSON.stringify({ ...kept, ...form });
}
