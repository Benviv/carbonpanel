// SPDX-License-Identifier: MPL-2.0

export * from './contracts';
export * from './catalog-service';
export * from './file-store';
export * from './world-library-service';
export * from './worldview-service';
export * from './fixtures/catalog';
export * from './fixtures/world-library';
export * from './fixtures/maps';

import { createDemoCatalogService } from './catalog-service';
import { MemoryDemoFileStore } from './file-store';
import { createDemoWorldLibraryService } from './world-library-service';
import { createDemoWorldViewService } from './worldview-service';
import { DEMO_MAP_IMAGE_SVG } from './fixtures/maps';
import type { DemoContentBundle } from './contracts';
import type { DemoSettingsSessionState } from '../settings/state';

export function seedDemoFileStore(store: MemoryDemoFileStore): void {
	store.reset();
	store.mkdir('/world');
	store.mkdir('/world/datapacks');
	store.mkdir('/config');
	store.writeText(
		'/config/server.properties',
		'motd=Carbon Panel Demo\nmax-players=20\ndifficulty=normal\n'
	);
	store.writeText(
		'/world/datapacks/README.txt',
		'Synthetic demo datapacks live here. No real provider downloads.'
	);
	store.writeBytes(
		'/world/demo-map-preview.svg',
		new TextEncoder().encode(DEMO_MAP_IMAGE_SVG),
		'image/svg+xml',
		DEMO_MAP_IMAGE_SVG
	);
}

export function createDemoContentBundle(batchState?: DemoSettingsSessionState): DemoContentBundle {
	const files = new MemoryDemoFileStore();
	seedDemoFileStore(files);
	const catalog = createDemoCatalogService(batchState);
	const worldLibrary = createDemoWorldLibraryService();
	const worldView = createDemoWorldViewService();
	return {
		catalog,
		worldLibrary,
		files,
		worldView,
		reset() {
			catalog.reset();
			worldLibrary.reset();
			worldView.reset();
			seedDemoFileStore(files);
		}
	};
}
