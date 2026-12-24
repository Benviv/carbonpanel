// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Whether a console command turns world saving on (OSS-358).
 *
 * Mirrors `command.EnablesWorldSaves` on the backend so the console can warn
 * before sending: while a backup owns the server's lifecycle transition, the
 * backend refuses `save-on`. Accepts the vanilla forms ("save-on", "save on"),
 * a single leading slash, surrounding whitespace and one command per line.
 * `execute ... run save-on` counts too: the console source can run it, and an
 * exact match on the first token would miss it. A datapack `function` can still
 * hide one; that is documented as out of scope on the issue.
 */
export function enablesWorldSaves(text: string): boolean {
	return text.split('\n').some((line) => {
		const normalized = line.trim().toLowerCase().split(/\s+/).join(' ');
		const stripped = (normalized.startsWith('/') ? normalized.slice(1) : normalized).trim();
		if (stripped === 'save-on' || stripped === 'save on') return true;
		const target = executedCommand(stripped);
		return target !== null && enablesWorldSaves(target);
	});
}

/** The nested command after `execute ... run`, if this is an execute invocation. */
function executedCommand(normalized: string): string | null {
	if (!normalized.startsWith('execute ')) return null;
	const rest = normalized.slice('execute '.length);
	if (rest.startsWith('run ')) return rest.slice('run '.length);
	const separator = ' run ';
	const index = rest.indexOf(separator);
	return index < 0 ? null : rest.slice(index + separator.length);
}
