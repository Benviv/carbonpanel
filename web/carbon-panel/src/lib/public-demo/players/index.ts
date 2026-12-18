// SPDX-License-Identifier: MPL-2.0
// Public entry point for the demo player directory and read-only service.

export {
	createDemoPlayerDirectory,
	DEMO_PLAYER_IDENTITY_KEYS,
	DEMO_PLAYER_SERVER_NAMES
} from './fixtures';
export type { DemoPlayerDirectory, DemoPlayerRecord } from './fixtures';
export { createDemoPlayerService } from './service';
export type { DemoPlayerService } from './service';
export { demoPlayerSkin, hasDemoPlayerSkin } from './skins';
export type { DemoSkinKind } from './skins';
