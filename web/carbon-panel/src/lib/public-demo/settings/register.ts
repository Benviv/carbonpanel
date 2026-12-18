// SPDX-License-Identifier: MPL-2.0
// OSS-519 registration adapter. ConfigService and TaskService are backed by one
// per-session settings state so a demo visitor can edit settings, stage changes
// and trigger tasks without touching a real server.

import { ConfigService } from '$lib/proto/carbonpanel/v1/config_pb';
import { RoleService } from '$lib/proto/carbonpanel/v1/role_pb';
import { ServerService } from '$lib/proto/carbonpanel/v1/server_pb';
import { SupportService } from '$lib/proto/carbonpanel/v1/support_pb';
import { TaskService } from '$lib/proto/carbonpanel/v1/task_pb';
import { UserService } from '$lib/proto/carbonpanel/v1/user_pb';
import { notifyScheduledBatchChanged } from '$lib/stores/scheduled-batch-events';
import type { PublicDemoRuntime } from '../runtime';
import { getDemoFleet } from '../fleet/register';
import { findDemoFleet } from '../fleet/registry';
import { createSeedModel } from '../fleet/seed';
import { applyDemoNextRestartBatch } from './config';
import {
	createDemoSettingsSession,
	createDemoSettingsSessionState,
	type DemoNodeMemoryCapacityLookup,
	type DemoSettingsSession
} from './index';
import type { DemoRuntimePatchApplier } from './state';
import { createDemoSupportHandlers } from './support';

const sessions = new WeakMap<PublicDemoRuntime, DemoSettingsSession>();
const registered = new WeakSet<PublicDemoRuntime>();

/** Seed settings for every server in the synthetic fleet seed. */
function demoSettingsServerIds(): string[] {
	return createSeedModel().servers.map((record) => record.server.id);
}

/**
 * A request names a server outside the seed only when the fleet created it in
 * this session. The fleet stays the source of truth, so reset drops created
 * IDs without adding a second fleet namespace to settings.
 */
function demoSettingsServerExists(runtime: PublicDemoRuntime): (serverId: string) => boolean {
	return (serverId) => findDemoFleet(runtime)?.state.server(serverId) !== undefined;
}

/** Commit a staged runtime patch into the synthetic fleet read model. */
function demoRuntimePatchApplier(runtime: PublicDemoRuntime): DemoRuntimePatchApplier {
	return (serverId, patch) => getDemoFleet(runtime).applyRuntimePatch(serverId, patch);
}

/** Read node memory capacity from the same fleet projection ListNodes serves. */
function demoNodeMemoryCapacity(runtime: PublicDemoRuntime): DemoNodeMemoryCapacityLookup {
	return (serverId) => getDemoFleet(runtime).nodeMemoryCapacity(serverId);
}

export function getDemoSettingsSession(runtime: PublicDemoRuntime): DemoSettingsSession {
	let session = sessions.get(runtime);
	if (!session) {
		session = createDemoSettingsSession(
			demoSettingsServerIds(),
			demoSettingsServerExists(runtime),
			demoRuntimePatchApplier(runtime),
			demoNodeMemoryCapacity(runtime)
		);
		sessions.set(runtime, session);
	}
	return session;
}

export function registerPublicDemoSettings(runtime: PublicDemoRuntime): void {
	const session = getDemoSettingsSession(runtime);
	runtime.registerService(ConfigService, session.config);
	runtime.registerService(TaskService, session.tasks);
	// Identity and application logs are read-only projections. Mutation methods
	// stay absent so the router answers them with a typed Unimplemented instead
	// of a fake success against a real user store, invite, token or log file.
	runtime.registerService(UserService, session.identity);
	runtime.registerService(RoleService, session.identity);
	runtime.registerService(SupportService, createDemoSupportHandlers(runtime));
	// StageServerRuntimeUpdate lives on ServerService but shares the settings
	// batch state, so the demo registers the one handler on the existing service
	// and keeps the fleet's lifecycle handlers intact.
	runtime.registerService(ServerService, {
		stageServerRuntimeUpdate: session.config.stageServerRuntimeUpdate
	});

	if (registered.has(runtime)) return;
	registered.add(runtime);
	// The fleet start/restart/recreate seam applies only NEXT_RESTART batches;
	// AT_TIME and IDLE remain staged for their own schedulers. The subscription
	// outlives reset(), matching the in-place state the handlers close over.
	getDemoFleet(runtime).onServerRunning(({ serverId }) => {
		try {
			if (applyDemoNextRestartBatch(session.state, serverId)) {
				if (session.state.lastBatchApplyError?.serverId === serverId) {
					session.state.lastBatchApplyError = undefined;
				}
				// The batch closed in the same lifecycle request. Refresh the
				// card and configuration form for this server only; no remount.
				notifyScheduledBatchChanged(serverId);
			}
		} catch (error) {
			// The fleet already committed the lifecycle transition. Keep the
			// refused batch open and record the typed refusal for the local seam
			// instead of rethrowing into, or faking success over, the lifecycle.
			session.state.lastBatchApplyError = {
				serverId,
				message:
					error instanceof Error ? error.message : 'staged runtime change could not be applied'
			};
		}
	});
	runtime.onReset(() => {
		// Handlers close over this state object, so replace its fields in place
		// rather than swapping a new object the registered closures cannot see.
		const next = createDemoSettingsSessionState(
			demoSettingsServerIds(),
			demoSettingsServerExists(runtime),
			demoRuntimePatchApplier(runtime),
			demoNodeMemoryCapacity(runtime)
		);
		// The content bundle owns the datapack apply seam and is reset through a
		// separate listener; keep its callback attached to the shared state.
		next.applyStagedDatapack = session.state.applyStagedDatapack;
		Object.assign(session.state, next);
	});
}
