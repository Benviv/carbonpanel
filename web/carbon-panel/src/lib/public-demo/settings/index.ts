// SPDX-License-Identifier: MPL-2.0

import type { ConnectRouter } from '@connectrpc/connect';
import { ConfigService } from '$lib/proto/carbonpanel/v1/config_pb';
import { TaskService } from '$lib/proto/carbonpanel/v1/task_pb';
import { createDemoConfigHandlers, type DemoConfigHandlers, applyDemoUpdateBatch } from './config';
import { createDemoIdentityHandlers, type DemoIdentityHandlers } from './identity';
import { createDemoTaskHandlers, type DemoTaskHandlers } from './tasks';
import {
	createDemoSettingsSessionState,
	type DemoNodeMemoryCapacityLookup,
	type DemoRuntimePatchApplier,
	type DemoSettingsServerExists,
	type DemoSettingsSessionState,
	DEFAULT_DEMO_SERVER_ID
} from './state';

export interface DemoSettingsSession {
	state: DemoSettingsSessionState;
	config: DemoConfigHandlers;
	tasks: DemoTaskHandlers;
	/** Read-only synthetic users, roles and permission matrix. */
	identity: DemoIdentityHandlers;
	/** Simulate scheduler applying the open batch for a server. */
	applyOpenBatch(serverId: string): boolean;
}

/**
 * Create per-visitor demo settings/scheduling state. Each visitor/session gets
 * its own instance so demo interactions never leak across visitors.
 */
export function createDemoSettingsSession(
	serverIds?: string[],
	serverExists?: DemoSettingsServerExists,
	applyRuntimePatch?: DemoRuntimePatchApplier,
	nodeMemoryCapacity?: DemoNodeMemoryCapacityLookup
): DemoSettingsSession {
	const state = createDemoSettingsSessionState(
		serverIds,
		serverExists,
		applyRuntimePatch,
		nodeMemoryCapacity
	);
	const config = createDemoConfigHandlers(state);
	const tasks = createDemoTaskHandlers(state);
	const identity = createDemoIdentityHandlers(() => state.identity);
	return {
		state,
		config,
		tasks,
		identity,
		applyOpenBatch(serverId: string) {
			return applyDemoUpdateBatch(state, serverId);
		}
	};
}

/**
 * Register demo settings and scheduling handlers on a Connect router.
 * Missing methods remain unimplemented by the router (typed no-fallthrough).
 */
export function registerDemoSettings(router: ConnectRouter, session: DemoSettingsSession): void {
	router.service(ConfigService, session.config);
	router.service(TaskService, session.tasks);
}

export { applyDemoUpdateBatch, createDemoSettingsSessionState, DEFAULT_DEMO_SERVER_ID };
export type { DemoNodeMemoryCapacityLookup, DemoSettingsSessionState };
