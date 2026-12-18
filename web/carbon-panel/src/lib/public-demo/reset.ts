// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import { getPublicDemoRuntime } from './runtime';

const DEMO_STORAGE_PREFIX = 'carbon-public-demo:';

/** Remove only demo-owned browser state and any credential-shaped leftovers. */
export function clearDemoStorage(): void {
	if (typeof window === 'undefined') return;
	try {
		localStorage.removeItem('auth_token');
		for (const key of Object.keys(localStorage)) {
			if (key.startsWith(DEMO_STORAGE_PREFIX)) localStorage.removeItem(key);
		}
	} catch {
		// Storage can be unavailable in a privacy-restricted context.
	}
	try {
		sessionStorage.clear();
	} catch {
		// The demo model is in memory; storage availability is not required.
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
