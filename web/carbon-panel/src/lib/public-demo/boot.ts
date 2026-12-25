// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Boot-only registrations. These are intentionally the minimum reads the real
// shell/dashboard needs, backed by the shared demo model rather than HTTP. Any
// method not listed here is left to Connect's typed Unimplemented fallback.
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { AuthService } from '$lib/proto/carbonpanel/v1/auth_pb';
import { NodeService } from '$lib/proto/carbonpanel/v1/node_pb';
import { ClearServerLogsRequestSchema, ServerService } from '$lib/proto/carbonpanel/v1/server_pb';
import { findDemoFleet } from './fleet/registry';
import { getPublicDemoRuntime } from './runtime';

const runtime = getPublicDemoRuntime();

/**
 * Prefer the fleet registered by OSS-516. The runtime model is only a boot
 * fallback for a transport that loads before any fleet adapter; once the fleet
 * is registered, every read here returns the same objects it mutates instead
 * of a stale second seed.
 */
function fleetNow() {
	return findDemoFleet(runtime);
}

// ListAPITokens is read by /profile on mount. The synthetic session owns no
// API tokens, so answer with a bounded empty list instead of leaving the
// generated method Unimplemented. No token value is read, stored or minted.
runtime.registerService(AuthService, {
	getAuthStatus: () => ({
		localAuthEnabled: true,
		oidcEnabled: false,
		allowRegistration: false,
		firstUserSetup: false,
		anonymousAccessEnabled: false
	}),
	getCurrentUser: () => ({
		user: runtime.currentModel.session.user,
		permissions: runtime.currentModel.session.permissions,
		canLinkOidc: false
	}),
	listAPITokens: () => ({ apiTokens: [] })
});

runtime.registerService(NodeService, {
	listNodes: () => ({ nodes: fleetNow()?.state.nodes() ?? runtime.currentModel.nodes }),
	getNode: (request) => {
		const nodes = fleetNow()?.state.nodes() ?? runtime.currentModel.nodes;
		const node = nodes.find((entry) => entry.id === request.id);
		if (!node) throw new ConnectError('Demo node not found.', Code.NotFound);
		return { node };
	}
});

runtime.registerService(ServerService, {
	listServers: () => ({
		servers: fleetNow()?.state.servers() ?? runtime.currentModel.servers
	}),
	getServer: (request) => {
		const servers = fleetNow()?.state.servers() ?? runtime.currentModel.servers;
		const server = servers.find((entry) => entry.id === request.id);
		if (!server) throw new ConnectError('Demo server not found.', Code.NotFound);
		return { server };
	},
	getServerLogs: (request) => {
		const fleet = fleetNow();
		if (fleet) {
			if (!fleet.state.server(request.id)) {
				throw new ConnectError('Demo server not found.', Code.NotFound);
			}
			const logs = fleet.state.logs(request.id, request.tail);
			return { logs, total: logs.length };
		}
		const logs = runtime.currentModel.logs.get(request.id) ?? [];
		const tail = request.tail > 0 ? logs.slice(-request.tail) : logs;
		return { logs: [...tail], total: logs.length };
	},
	clearServerLogs: (request) => {
		const fleet = fleetNow();
		if (fleet) {
			fleet.serverService.clearServerLogs(create(ClearServerLogsRequestSchema, { id: request.id }));
			return {};
		}
		runtime.currentModel.logs.set(request.id, []);
		return {};
	}
});
