// SPDX-License-Identifier: MPL-2.0
// Minimal public-demo ProxyService. The demo has no TCP proxy, Velocity
// forwarding secret or listener inventory, so every read reports that state
// explicitly instead of leaving the generated service Unimplemented (which the
// RPC interceptor would turn into a misleading "not supported" toast).
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, type ServiceImpl } from '@connectrpc/connect';
import {
	GetProxyListenersResponseSchema,
	GetProxyRoutesResponseSchema,
	GetProxyStatusResponseSchema,
	GetServerRoutingResponseSchema,
	ProxyService,
	type GetProxyListenersRequest,
	type GetProxyListenersResponse,
	type GetProxyRoutesRequest,
	type GetProxyRoutesResponse,
	type GetProxyStatusRequest,
	type GetProxyStatusResponse,
	type GetServerRoutingRequest,
	type GetServerRoutingResponse
} from '../../proto/carbonpanel/v1/proxy_pb';
import { DEMO_SERVER_MODDED_ID, DEMO_SERVER_PAPER_ID, DEMO_SERVER_VANILLA_ID } from '../ids';

const SEEDED_SERVER_IDS = new Set([
	DEMO_SERVER_VANILLA_ID,
	DEMO_SERVER_PAPER_ID,
	DEMO_SERVER_MODDED_ID
]);

export interface DemoProxyServiceOptions {
	/** Resolve whether a server exists in this visitor's fleet. */
	serverExists?(serverId: string): boolean;
}

export interface DemoProxyServiceHandlers {
	getProxyRoutes(request: GetProxyRoutesRequest): GetProxyRoutesResponse;
	getProxyStatus(request: GetProxyStatusRequest): GetProxyStatusResponse;
	getProxyListeners(request: GetProxyListenersRequest): GetProxyListenersResponse;
	getServerRouting(request: GetServerRoutingRequest): GetServerRoutingResponse;
}

/**
 * Read-only not-configured handlers. Mutations and secret access stay absent
 * from this object, so the router answers them with a typed Unimplemented
 * rather than pretending to rotate or sync a secret the demo does not have.
 */
export function createDemoProxyService(
	options: DemoProxyServiceOptions = {}
): DemoProxyServiceHandlers & Partial<ServiceImpl<typeof ProxyService>> {
	const serverExists = (serverId: string) =>
		options.serverExists ? options.serverExists(serverId) : SEEDED_SERVER_IDS.has(serverId);
	return {
		getProxyStatus(_request: GetProxyStatusRequest) {
			return create(GetProxyStatusResponseSchema, {
				enabled: false,
				baseUrl: '',
				listenPorts: [],
				listeners: [],
				listenPort: 0,
				running: false,
				activeRoutes: 0
			});
		},
		getProxyRoutes(_request: GetProxyRoutesRequest) {
			return create(GetProxyRoutesResponseSchema, { routes: [] });
		},
		getProxyListeners(_request: GetProxyListenersRequest) {
			return create(GetProxyListenersResponseSchema, { listeners: [] });
		},
		getServerRouting(request: GetServerRoutingRequest) {
			// A routing read for an unknown/deleted server is a missing resource,
			// not a successful "proxy disabled" answer.
			if (!serverExists(request.serverId)) {
				throw new ConnectError('Demo server not found.', Code.NotFound);
			}
			return create(GetServerRoutingResponseSchema, {
				proxyEnabled: false,
				proxyHostname: '',
				suggestedHostname: '',
				baseUrl: '',
				listenPort: 0,
				proxyListenerId: ''
			});
		}
	};
}
