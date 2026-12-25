// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Public-demo transport. The normal Panel build aliases this module away; this
// file and everything it imports are therefore absent from ordinary assets.
import {
	createRouterTransport,
	type ContextValues,
	type Interceptor,
	type StreamResponse,
	type Transport,
	type UnaryResponse
} from '@connectrpc/connect';
import type {
	DescMessage,
	DescMethodStreaming,
	DescMethodUnary,
	MessageInitShape
} from '@bufbuild/protobuf';
import { authInterceptor } from '$lib/api/interceptor';
import { getPublicDemoRuntime } from './runtime';
// Boot handlers must be registered before the first dispatch.
import './boot';

const deferredAuthInterceptor: Interceptor = (next) => (request) => authInterceptor(next)(request);

class PublicDemoTransport implements Transport {
	private inner: Transport | null = null;
	private innerRegistryVersion = -1;

	private router(): Transport {
		const runtime = getPublicDemoRuntime();
		if (!this.inner || this.innerRegistryVersion !== runtime.registryVersion) {
			const registrations = runtime.getServiceRegistrations();
			this.inner = createRouterTransport(
				(router) => {
					for (const registration of registrations) {
						router.service(
							registration.service,
							registration.implementation as Parameters<typeof router.service>[1]
						);
					}
				},
				{ transport: { interceptors: [deferredAuthInterceptor] } }
			);
			this.innerRegistryVersion = runtime.registryVersion;
		}
		return this.inner;
	}

	unary<I extends DescMessage, O extends DescMessage>(
		method: DescMethodUnary<I, O>,
		signal: AbortSignal | undefined,
		timeoutMs: number | undefined,
		header: HeadersInit | undefined,
		input: MessageInitShape<I>,
		contextValues?: ContextValues
	): Promise<UnaryResponse<I, O>> {
		return this.router().unary(method, signal, timeoutMs, header, input, contextValues);
	}

	stream<I extends DescMessage, O extends DescMessage>(
		method: DescMethodStreaming<I, O>,
		signal: AbortSignal | undefined,
		timeoutMs: number | undefined,
		header: HeadersInit | undefined,
		input: AsyncIterable<MessageInitShape<I>>,
		contextValues?: ContextValues
	): Promise<StreamResponse<I, O>> {
		return this.router().stream(method, signal, timeoutMs, header, input, contextValues);
	}
}

export const PANEL_TRANSPORT_KIND = 'public-demo';

/** Build the in-memory transport. It never reaches window.fetch or WebSocket. */
export function createPanelTransport(): Transport {
	return new PublicDemoTransport();
}
