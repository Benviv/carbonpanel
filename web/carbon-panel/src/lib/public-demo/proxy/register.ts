// SPDX-License-Identifier: MPL-2.0
// OSS-516 registration adapter for the read-only demo proxy state.
import { ProxyService } from '../../proto/carbonpanel/v1/proxy_pb';
import { findDemoFleet } from '../fleet/registry';
import type { PublicDemoRuntime } from '../runtime';
import { createDemoProxyService } from './proxy-service';

export function registerPublicDemoProxy(runtime: PublicDemoRuntime): void {
	runtime.registerService(
		ProxyService,
		createDemoProxyService({
			// Resolve at request time: the fleet may register after this adapter,
			// and a server created or deleted later in the session must be honored.
			serverExists: (serverId) => {
				const fleet = findDemoFleet(runtime);
				if (fleet) return fleet.state.server(serverId) !== undefined;
				return runtime.currentModel.servers.some((server) => server.id === serverId);
			}
		})
	);
}
