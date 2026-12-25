// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Synthetic session bootstrap for the public demo. This runs before the root
// layout's auth checks, so the real route guards see a signed-in sample operator
// without accepting or persisting a real credential.
import { browser } from '$app/env';
import { get } from 'svelte/store';
import { authStore } from '$lib/stores/auth';
import { clearDemoStorage } from './reset';
import { installPublicDemoNetworkGuard } from './guard';
import { loadOptionalFleetAdapters } from './fleet-loader';
import { getPublicDemoRuntime } from './runtime';

export const PANEL_SESSION_KIND = 'public-demo';

/** True only in this isolated synthetic build. */
export function isPublicDemoSession(): boolean {
	return true;
}

let prepared = false;

export interface PrepareSessionResult {
	loadedAdapters: string[];
	guardInstalled: boolean;
}

export async function preparePanelSession(): Promise<PrepareSessionResult> {
	if (!browser) return { loadedAdapters: [], guardInstalled: false };
	const runtime = getPublicDemoRuntime();
	if (prepared) {
		// Signing out returns to /login without remounting the layout. Restore
		// the synthetic operator without re-registering adapters or waiting for
		// a second layout auth check.
		if (!get(authStore).isAuthenticated) restoreDemoSession(false);
		return {
			loadedAdapters: [],
			guardInstalled: runtime.properties().guardInstalled
		};
	}

	// The demo origin must never inherit a real Panel token or cookie.
	clearDemoStorage();
	const guardInstalled = installPublicDemoNetworkGuard(runtime);
	const loadedAdapters = loadOptionalFleetAdapters();
	restoreDemoSession(true);
	prepared = true;
	return { loadedAdapters, guardInstalled };
}

function restoreDemoSession(isLoading: boolean) {
	const session = getPublicDemoRuntime().currentModel.session;
	authStore.restoreState({
		user: session.user,
		token: session.token,
		permissions: session.permissions,
		isAuthenticated: true,
		isLoading,
		localAuthEnabled: true,
		oidcEnabled: false,
		canLinkOidc: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: false
	});
}
