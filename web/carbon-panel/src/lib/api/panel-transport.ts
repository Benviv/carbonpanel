// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// The ordinary Panel build keeps its same-origin Connect transport. The public
// demo build aliases this module to the in-memory adapter; no runtime flag and
// no demo code are included here.
import type { Interceptor, Transport } from '@connectrpc/connect';
import { createConnectTransport } from '@connectrpc/connect-web';
import { authInterceptor } from './interceptor';

export const PANEL_TRANSPORT_KIND = 'production';

// Resolve the interceptor when a call runs, not while modules are initialising:
// authStore imports rpcClient, which imports this module, so a direct array
// entry would read authInterceptor during the circular-module TDZ.
const deferredAuthInterceptor: Interceptor = (next) => (request) => authInterceptor(next)(request);

export function createPanelTransport(): Transport {
	return createConnectTransport({
		baseUrl: '',
		interceptors: [deferredAuthInterceptor]
	});
}
