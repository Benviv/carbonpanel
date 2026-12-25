// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
	type Datapack,
	DatapackSchema,
	type InstalledDatapack,
	InstalledDatapackSchema
} from '$lib/proto/carbonpanel/v1/datapack_pb';
import {
	type BrowseModResult,
	BrowseModResultSchema,
	type ModDependency,
	ModDependencySchema,
	type ModVersion,
	ModVersionSchema
} from '$lib/proto/carbonpanel/v1/mod_browse_pb';

const DEMO_DATE = new Date('2026-04-01T12:00:00Z');

export const DEMO_DATAPACK_CATALOG: Datapack[] = [
	create(DatapackSchema, {
		id: 'demo-terra-sample',
		indexer: 'demo',
		name: 'Terra Sample',
		slug: 'terra-sample',
		summary: 'Synthetic terrain datapack for demo browsing and install flows.',
		iconUrl: '',
		websiteUrl: 'https://example.invalid/datapacks/terra-sample',
		author: 'Carbon Demo',
		downloadCount: BigInt(4200),
		gameVersions: ['1.21.1', '1.21']
	}),
	create(DatapackSchema, {
		id: 'demo-villager-tweaks',
		indexer: 'demo',
		name: 'Villager Tweaks',
		slug: 'villager-tweaks',
		summary: 'Small gameplay tweaks used to exercise datapack search and install.',
		iconUrl: '',
		websiteUrl: 'https://example.invalid/datapacks/villager-tweaks',
		author: 'Carbon Demo',
		downloadCount: BigInt(1280),
		gameVersions: ['1.21.1']
	}),
	create(DatapackSchema, {
		id: 'demo-structure-pack',
		indexer: 'demo',
		name: 'Structure Sampler',
		slug: 'structure-sampler',
		summary: 'Original sample structures for map and content previews.',
		iconUrl: '',
		websiteUrl: 'https://example.invalid/datapacks/structure-sampler',
		author: 'Carbon Demo',
		downloadCount: BigInt(860),
		gameVersions: ['1.20.6', '1.21.1']
	})
];

export const DEMO_INSTALLED_DATAPACKS: InstalledDatapack[] = [
	create(InstalledDatapackSchema, {
		fileName: 'terra-sample.zip',
		displayName: 'Terra Sample',
		size: BigInt(24576),
		installedAt: timestampFromDate(DEMO_DATE),
		packFormat: '48',
		formatWarning: ''
	})
];

export const DEMO_MOD_RESULTS: BrowseModResult[] = [
	create(BrowseModResultSchema, {
		id: 'demo-sodium-like',
		slug: 'lumen-perf',
		title: 'Lumen Perf',
		description: 'Synthetic client performance mod for demo catalog flows.',
		iconUrl: '',
		author: 'Carbon Demo',
		downloads: BigInt(98000),
		categories: ['optimization', 'rendering'],
		platform: 'modrinth',
		clientSide: 'required',
		serverSide: 'unsupported',
		installed: false
	}),
	create(BrowseModResultSchema, {
		id: 'demo-fabric-api-like',
		slug: 'fabric-core-kit',
		title: 'Fabric Core Kit',
		description: 'Synthetic library mod used to test dependency resolution display.',
		iconUrl: '',
		author: 'Carbon Demo',
		downloads: BigInt(250000),
		categories: ['library'],
		platform: 'modrinth',
		clientSide: 'optional',
		serverSide: 'required',
		installed: true
	}),
	create(BrowseModResultSchema, {
		id: 'demo-map-addon',
		slug: 'cartograph-addon',
		title: 'Cartograph Addon',
		description: 'Synthetic map companion mod for world/map demo scenarios.',
		iconUrl: '',
		author: 'Carbon Demo',
		downloads: BigInt(12400),
		categories: ['utility', 'map'],
		platform: 'modrinth',
		clientSide: 'optional',
		serverSide: 'optional',
		installed: false
	}),
	create(BrowseModResultSchema, {
		id: 'demo-paper-essentials',
		slug: 'paper-essentials-sample',
		title: 'Essentials Sample',
		description: 'Synthetic Paper plugin for the shipped paper/1.21.1 demo server.',
		iconUrl: '',
		author: 'Carbon Demo',
		downloads: BigInt(6400),
		categories: ['utility', 'management'],
		platform: 'modrinth',
		clientSide: 'unsupported',
		serverSide: 'required',
		installed: false
	}),
	create(BrowseModResultSchema, {
		id: 'demo-neoforge-gameplay',
		slug: 'neoforge-gameplay-sample',
		title: 'NeoForge Gameplay Sample',
		description: 'Synthetic NeoForge mod for the shipped neoforge/1.21.1 demo server.',
		iconUrl: '',
		author: 'Carbon Demo',
		downloads: BigInt(8800),
		categories: ['gameplay'],
		platform: 'modrinth',
		clientSide: 'unsupported',
		serverSide: 'required',
		installed: false
	})
];

/**
 * Loader/version compatibility for the synthetic mod results and versions.
 * The browse RPC filters by the requested loader and Minecraft version, so a
 * Paper request must never receive these Fabric/NeoForge fixtures. Each shipped
 * demo server that can browse (paper/1.21.1 and neoforge/1.21.1) has at least
 * one compatible result; the Paper plugin also stays compatible with 1.21.4.
 * A loader/version pair with no fixture stays empty instead of borrowing
 * another loader's content.
 */
export const DEMO_MOD_COMPATIBILITY: Record<string, { loaders: string[]; mcVersions: string[] }> = {
	'demo-sodium-like': { loaders: ['fabric', 'quilt'], mcVersions: ['1.21.1', '1.21'] },
	'demo-fabric-api-like': { loaders: ['fabric', 'quilt'], mcVersions: ['1.21.1', '1.21'] },
	'demo-map-addon': {
		loaders: ['fabric', 'quilt', 'forge', 'neoforge'],
		mcVersions: ['1.21.1', '1.20.6']
	},
	'demo-paper-essentials': {
		loaders: ['paper', 'purpur', 'spigot', 'bukkit'],
		mcVersions: ['1.21.1', '1.21.4']
	},
	'demo-neoforge-gameplay': { loaders: ['neoforge', 'forge'], mcVersions: ['1.21.1'] }
};

function dep(
	projectId: string,
	dependencyType: string,
	title: string,
	versionId = ''
): ModDependency {
	return create(ModDependencySchema, { projectId, versionId, dependencyType, title });
}

export const DEMO_MOD_VERSIONS: Record<string, ModVersion[]> = {
	'demo-sodium-like': [
		create(ModVersionSchema, {
			id: 'lumen-perf-1.2.0',
			versionNumber: '1.2.0',
			name: 'Lumen Perf 1.2.0',
			versionType: 'release',
			fileName: 'lumen-perf-1.2.0.jar',
			downloadUrl: 'demo://mods/lumen-perf-1.2.0.jar',
			fileSize: BigInt(524288),
			dependencies: [dep('demo-fabric-api-like', 'required', 'Fabric Core Kit')]
		})
	],
	'demo-fabric-api-like': [
		create(ModVersionSchema, {
			id: 'fabric-core-kit-2.0.0',
			versionNumber: '2.0.0',
			name: 'Fabric Core Kit 2.0.0',
			versionType: 'release',
			fileName: 'fabric-core-kit-2.0.0.jar',
			downloadUrl: 'demo://mods/fabric-core-kit-2.0.0.jar',
			fileSize: BigInt(1048576),
			dependencies: []
		})
	],
	'demo-map-addon': [
		create(ModVersionSchema, {
			id: 'cartograph-addon-0.4.1',
			versionNumber: '0.4.1',
			name: 'Cartograph Addon 0.4.1',
			versionType: 'beta',
			fileName: 'cartograph-addon-0.4.1.jar',
			downloadUrl: 'demo://mods/cartograph-addon-0.4.1.jar',
			fileSize: BigInt(262144),
			dependencies: []
		})
	],
	'demo-paper-essentials': [
		create(ModVersionSchema, {
			id: 'paper-essentials-1.0.0',
			versionNumber: '1.0.0',
			name: 'Essentials Sample 1.0.0',
			versionType: 'release',
			fileName: 'paper-essentials-1.0.0.jar',
			downloadUrl: 'demo://plugins/paper-essentials-1.0.0.jar',
			fileSize: BigInt(196608),
			dependencies: []
		})
	],
	'demo-neoforge-gameplay': [
		create(ModVersionSchema, {
			id: 'neoforge-gameplay-1.0.0',
			versionNumber: '1.0.0',
			name: 'NeoForge Gameplay Sample 1.0.0',
			versionType: 'release',
			fileName: 'neoforge-gameplay-1.0.0.jar',
			downloadUrl: 'demo://mods/neoforge-gameplay-1.0.0.jar',
			fileSize: BigInt(327680),
			dependencies: []
		})
	]
};
