// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Public-demo WebSocketDependencies adapter. The normal build aliases this
// module away, so the native socket never enters the demo and this adapter
// never enters the production bundle.
import type { WebSocketDependencies } from '$lib/stores/websocket.svelte';
import { getPublicDemoRuntime } from './runtime';
import { createLocalDemoSocket } from './socket';

const runtime = getPublicDemoRuntime();

export const defaultWebSocketDependencies: WebSocketDependencies = {
	enabled: () => typeof window !== 'undefined',
	url: () => '/ws',
	token: () => runtime.currentModel.session.token,
	createSocket: (url) => createLocalDemoSocket(url, runtime),
	setTimeout: ((...args: Parameters<typeof setTimeout>) =>
		globalThis.setTimeout(...args)) as typeof setTimeout,
	clearTimeout: (timer) => globalThis.clearTimeout(timer),
	setInterval: ((...args: Parameters<typeof setInterval>) =>
		globalThis.setInterval(...args)) as typeof setInterval,
	clearInterval: (timer) => globalThis.clearInterval(timer)
};
