// SPDX-License-Identifier: MPL-2.0
// Per-runtime handle for the synthetic fleet. Registration and the local
// socket adapter both need the one fleet instance owned by this demo session,
// so the association lives here instead of in either module.

import type { PublicDemoRuntime } from '../runtime';
import type { DemoFleet } from './types';

const fleets = new WeakMap<PublicDemoRuntime, DemoFleet>();

export function findDemoFleet(runtime: PublicDemoRuntime): DemoFleet | undefined {
	return fleets.get(runtime);
}

export function rememberDemoFleet(runtime: PublicDemoRuntime, fleet: DemoFleet): void {
	fleets.set(runtime, fleet);
}
