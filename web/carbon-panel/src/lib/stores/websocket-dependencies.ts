// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Production socket seam. The public demo build aliases this module to a local
// in-memory frame adapter; the normal build keeps the native same-origin socket.
import { browser } from '$app/env';
import { get } from 'svelte/store';
import { authStore } from '$lib/stores/auth';
import type { WebSocketDependencies } from './websocket.svelte';

export const defaultWebSocketDependencies: WebSocketDependencies = {
	enabled: () => browser,
	url: () =>
		`${window.location.protocol === 'https:' ? 'wss:' : 'ws:'}//${window.location.host}/ws`,
	token: () => get(authStore).token || '',
	createSocket: (url) => {
		// Pre-upgrade authentication uses the cookie (MINE-164).
		authStore.refreshBrowserSessionCookie();
		return new WebSocket(url);
	},
	setTimeout: ((...args: Parameters<typeof setTimeout>) =>
		globalThis.setTimeout(...args)) as typeof setTimeout,
	clearTimeout: (timer) => globalThis.clearTimeout(timer),
	setInterval: ((...args: Parameters<typeof setInterval>) =>
		globalThis.setInterval(...args)) as typeof setInterval,
	clearInterval: (timer) => globalThis.clearInterval(timer)
};
