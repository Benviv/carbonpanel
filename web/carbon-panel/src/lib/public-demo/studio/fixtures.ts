// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Deterministic Studio fixtures. They model the packwiz project shape the REST
// adapter serves, but every file and URL is synthetic: no provider is queried
// and no archive is downloaded.
export type DemoStudioModSide = 'both' | 'client' | 'server';

export interface DemoStudioMod {
	slug: string;
	name: string;
	file_name: string;
	side: DemoStudioModSide;
	platform: string;
	project_id: string;
	version_id: string;
	download_url: string;
	pinned?: boolean;
	optional?: boolean;
}

export interface DemoStudioPack {
	id: string;
	name: string;
	author: string;
	version: string;
	mc_version: string;
	mod_loader: string;
	loader_version: string;
	updated_at: string;
	mods: DemoStudioMod[];
	datapacks: DemoStudioMod[];
	resourcepacks: DemoStudioMod[];
	shaderpacks: DemoStudioMod[];
	datapack_folder?: string;
	options?: Record<string, unknown>;
}

export const DEMO_STUDIO_SEED_TIME = '2026-12-01T09:00:00.000Z';

function syntheticMod(slug: string, name: string): DemoStudioMod {
	return {
		slug,
		name,
		file_name: `${slug}.jar`,
		side: 'both',
		platform: 'demo',
		project_id: '',
		version_id: '',
		download_url: ''
	};
}

/** The `sample` id is the stable deep link used by `/modpacks/studio/sample`. */
export function demoStudioSeedPacks(): DemoStudioPack[] {
	return [
		{
			id: 'sample',
			name: 'Studio Sample Pack',
			author: 'Demo Operator',
			version: '1.0.0',
			mc_version: '1.21.1',
			mod_loader: 'fabric',
			loader_version: '0.16.9',
			updated_at: DEMO_STUDIO_SEED_TIME,
			mods: [
				syntheticMod('demo-terrain-tweaks', 'Demo Terrain Tweaks'),
				syntheticMod('demo-hud-notes', 'Demo HUD Notes')
			],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapack_folder: 'world/datapacks'
		},
		{
			id: 'demo-studio-starter',
			name: 'Studio Starter Pack',
			author: 'Demo Operator',
			version: '0.1.0',
			mc_version: '1.21.4',
			mod_loader: 'neoforge',
			loader_version: '21.4.121',
			updated_at: DEMO_STUDIO_SEED_TIME,
			mods: [],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapack_folder: 'world/datapacks'
		}
	];
}
