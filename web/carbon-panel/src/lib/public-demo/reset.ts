// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import { getPublicDemoRuntime } from './runtime';

const DEMO_STORAGE_PREFIX = 'carbon-public-demo:';

/** Remove only demo-owned browser state and any credential-shaped leftovers. */
export function clearDemoStorage(): void {
	if (typeof window === 'undefined') return;
	for (const name of ['localStorage', 'sessionStorage'] as const) {
		try {
			const storage = window[name];
			storage.removeItem('auth_token');
			for (let i = storage.length - 1; i >= 0; i--) {
				const key = storage.key(i);
				if (key?.startsWith(DEMO_STORAGE_PREFIX)) storage.removeItem(key);
			}
		} catch {
			// Either storage getter may throw in a privacy-restricted context.
		}
	}
	document.cookie = 'cp_session=; Path=/; SameSite=Strict; Max-Age=0';
}

/**
 * Reset this tab and re-open the dashboard. A hard navigation reconstructs all
 * in-memory state, timers and simulated sockets, which is the documented
 * per-tab semantics for the public demo.
 */
export function resetPublicDemo(): void {
	getPublicDemoRuntime().reset();
	clearDemoStorage();
	window.location.assign('/');
}
