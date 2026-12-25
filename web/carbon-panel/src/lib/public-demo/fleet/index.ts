// SPDX-License-Identifier: MPL-2.0
// Public entry point for the browser-only synthetic fleet.

export { createDemoFleet } from './fleet';
export {
	DEMO_FLEET_EPOCH_MS,
	DEMO_MAX_LOG_LINES,
	type DemoFleetModel,
	type DemoServerRecord
} from './seed';
export type {
	DemoFleet,
	DemoFleetEvent,
	DemoFleetEvents,
	DemoFleetListener,
	DemoFleetState,
	DemoNodeServiceHandlers,
	DemoServerMetrics,
	DemoServerServiceHandlers
} from './types';
