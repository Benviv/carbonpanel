// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Read one clear message from a failed REST response. The demo guard returns a
 * JSON `{ error: { message } }` envelope; ordinary panel errors may be plain
 * text. Transport prefixes such as `[unimplemented]` are stripped so a dialog
 * never shows a protocol code as its explanation.
 */
export async function apiErrorMessage(
	response: Response,
	fallback = 'The request failed.'
): Promise<string> {
	try {
		const raw = (await response.text()).trim();
		if (!raw) return fallback;
		let parsedJson = false;
		try {
			const body = JSON.parse(raw) as unknown;
			parsedJson = true;
			if (body && typeof body === 'object') {
				const record = body as Record<string, unknown>;
				const error = record.error;
				const message =
					typeof error === 'string'
						? error
						: error && typeof error === 'object'
							? (error as Record<string, unknown>).message
							: record.message;
				if (typeof message === 'string' && message.trim()) return message.trim();
			}
		} catch {
			// Not JSON: keep the plain text response.
		}
		if (parsedJson) return fallback;
		const stripped = raw.replace(/^\s*(?:\[[a-z0-9_]+\]\s*)+/i, '').trim();
		return stripped || fallback;
	} catch {
		return fallback;
	}
}
