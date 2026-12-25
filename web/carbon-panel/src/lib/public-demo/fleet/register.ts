// SPDX-License-Identifier: MPL-2.0
// OSS-516 registration adapter. The fleet package owns typed explicit subsets
// of NodeService and ServerService; mounting them on the shared runtime makes
// every lifecycle, log and command write read back from the same fleet model.

import { Code, ConnectError } from '@connectrpc/connect';
import { MinecraftService } from '$lib/proto/carbonpanel/v1/minecraft_pb';
import { ModpackService } from '$lib/proto/carbonpanel/v1/modpack_pb';
import { NodeService } from '$lib/proto/carbonpanel/v1/node_pb';
import { ServerService } from '$lib/proto/carbonpanel/v1/server_pb';
import type { PublicDemoRuntime } from '../runtime';
import { createDemoFleet, type DemoFleet } from './index';
import { demoMinecraftHandlers, demoModpackHandlers } from './minecraft';
import { findDemoFleet, rememberDemoFleet } from './registry';

const registered = new WeakSet<PublicDemoRuntime>();

/** Return this runtime's fleet, creating it on first use. */
export function getDemoFleet(runtime: PublicDemoRuntime): DemoFleet {
	let fleet = findDemoFleet(runtime);
	if (!fleet) {
		fleet = createDemoFleet();
		rememberDemoFleet(runtime, fleet);
	}
	return fleet;
}

/**
 * Register the synthetic fleet on the demo runtime. Boot handlers stay as a
 * fallback for transports that load without this adapter; fleet methods replace
 * the same type names so the fleet model is the source of truth for the demo.
 */
export function registerPublicDemoFleet(runtime: PublicDemoRuntime): void {
	const fleet = getDemoFleet(runtime);
	// These operations would need a Docker host, server files or an external log service.
	// Refuse them here, at the first call, so the UI can show one demo sentence
	// instead of Connect's generic `[unimplemented]` error.
	const scanNodes = () => {
		throw new ConnectError(
			'Docker daemon auto-detection is unavailable in the public demo; no host is scanned.',
			Code.FailedPrecondition
		);
	};
	const uploadToMCLogs = () => {
		throw new ConnectError(
			'Uploading logs to mclo.gs is unavailable in the public demo; no log leaves this tab.',
			Code.FailedPrecondition
		);
	};
	const exportServerArchive = () => {
		throw new ConnectError(
			'Server archive export is unavailable in the public demo.',
			Code.FailedPrecondition
		);
	};
	runtime.registerService(NodeService, { ...fleet.nodeService, scanNodes });
	runtime.registerService(ServerService, {
		...fleet.serverService,
		uploadToMCLogs,
		exportServerArchive
	});
	// The create-server wizard needs a typed runtime catalog before it can
	// advance its engine step; these are deterministic handlers, not state.
	runtime.registerService(MinecraftService, demoMinecraftHandlers());
	runtime.registerService(ModpackService, demoModpackHandlers());

	if (registered.has(runtime)) return;
	registered.add(runtime);
	runtime.onReset(() => {
		// Re-fetch through the registry so the handler closures and the model
		// replaced by fleet.reset() stay in sync.
		getDemoFleet(runtime).reset();
	});
}
