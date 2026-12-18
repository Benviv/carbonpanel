// SPDX-License-Identifier: MPL-2.0
// Synthetic Minecraft catalog for the public demo: versions, loaders, Docker
// images, loader builds and one modpack preset. Values are deterministic and
// deliberately small; nothing here is fetched, and every create path in the
// demo wizard must find a matching entry so it can finish locally.

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	DockerImageSchema,
	GetDockerImagesResponseSchema,
	GetLoaderVersionsResponseSchema,
	GetMinecraftVersionsResponseSchema,
	GetModLoadersResponseSchema,
	MinecraftVersionSchema,
	ModLoaderInfoSchema,
	type GetLoaderVersionsRequest,
	type GetMinecraftVersionsRequest,
	type GetModLoadersRequest,
	type GetDockerImagesRequest
} from '../../proto/carbonpanel/v1/minecraft_pb';
import {
	GetModpackConfigResponseSchema,
	GetModpackResponseSchema,
	GetModpackVersionsResponseSchema,
	IndexedModpackSchema,
	ListFavoritesResponseSchema,
	SearchModpacksResponseSchema,
	VersionSchema,
	type GetModpackConfigRequest,
	type GetModpackRequest,
	type GetModpackVersionsRequest,
	type ListFavoritesRequest,
	type SearchModpacksRequest,
	type Version
} from '../../proto/carbonpanel/v1/modpack_pb';

const DEMO_RELEASED = new Date('2025-12-02T10:00:00Z');

/** Newest first; `latest` mirrors the first entry. */
export const DEMO_MINECRAFT_VERSIONS = Object.freeze(['1.21.4', '1.21.1', '1.20.6'] as const);
export const DEMO_LATEST_MINECRAFT_VERSION = DEMO_MINECRAFT_VERSIONS[0];
export const DEMO_JAVA_IMAGE = 'itzg/minecraft-server:java21';
export const DEMO_FABRIC_IMAGE = 'itzg/minecraft-server:java21-fabric';

const LOADER_VERSIONS: Readonly<Record<string, readonly string[]>> = Object.freeze({
	'neoforge:1.21.1': ['21.1.84', '21.1.72', 'latest'],
	'neoforge:1.21.4': ['21.4.121', 'latest'],
	'fabric:1.21.4': ['0.16.10', '0.16.9', 'latest'],
	'fabric:1.21.1': ['0.16.9', '0.16.5', 'latest'],
	'forge:1.20.6': ['50.1.0', 'latest'],
	'quilt:1.21.1': ['0.27.0', 'latest']
});

/** One preset so the wizard's Modpack tile has a real local path. */
export const DEMO_MODPACK_ID = 'demo-modpack-atlas-expedition';
export const DEMO_MODPACK_VERSION_ID = 'demo-modpack-atlas-expedition-1.2.0';
export const DEMO_MODPACK_MC_VERSION = '1.21.1';

function ts(iso: string) {
	return timestampFromDate(new Date(iso));
}

export function demoMinecraftVersions() {
	return DEMO_MINECRAFT_VERSIONS.map((version) =>
		create(MinecraftVersionSchema, {
			id: version,
			type: 'release',
			releaseTime: DEMO_RELEASED.toISOString(),
			url: `demo://minecraft/versions/${version}`
		})
	);
}

export function demoModLoaders() {
	return [
		create(ModLoaderInfoSchema, {
			name: 'vanilla',
			displayName: 'Vanilla',
			description: 'Unmodified Mojang server.',
			supportsMods: false,
			supportsPlugins: false,
			category: 'official'
		}),
		create(ModLoaderInfoSchema, {
			name: 'paper',
			displayName: 'Paper',
			description: 'High-performance plugin server.',
			supportsMods: false,
			supportsPlugins: true,
			category: 'plugin'
		}),
		create(ModLoaderInfoSchema, {
			name: 'fabric',
			displayName: 'Fabric',
			description: 'Lightweight mod loader.',
			supportsMods: true,
			supportsPlugins: false,
			category: 'modded'
		}),
		create(ModLoaderInfoSchema, {
			name: 'neoforge',
			displayName: 'NeoForge',
			description: 'Modern Forge-compatible mod loader.',
			supportsMods: true,
			supportsPlugins: false,
			category: 'modded'
		})
	];
}

export function demoDockerImages() {
	return [
		create(DockerImageSchema, {
			tag: DEMO_JAVA_IMAGE,
			displayName: 'Java 21',
			description: 'Recommended for Minecraft 1.20.5 and newer.',
			recommended: true
		}),
		create(DockerImageSchema, {
			tag: DEMO_FABRIC_IMAGE,
			displayName: 'Java 21 · Fabric',
			description: 'Fabric runtime image for the demo preset.',
			recommended: false
		}),
		create(DockerImageSchema, {
			tag: 'itzg/minecraft-server:java21-neoforge',
			displayName: 'Java 21 · NeoForge',
			description: 'NeoForge runtime image.',
			recommended: false
		}),
		create(DockerImageSchema, {
			tag: 'itzg/minecraft-server:java21-paper',
			displayName: 'Java 21 · Paper',
			description: 'Paper runtime image.',
			recommended: false
		})
	];
}

export function demoMinecraftHandlers() {
	return {
		getMinecraftVersions(_request: GetMinecraftVersionsRequest) {
			return create(GetMinecraftVersionsResponseSchema, {
				versions: demoMinecraftVersions(),
				latest: DEMO_LATEST_MINECRAFT_VERSION
			});
		},
		getModLoaders(_request: GetModLoadersRequest) {
			return create(GetModLoadersResponseSchema, { modloaders: demoModLoaders() });
		},
		getDockerImages(_request: GetDockerImagesRequest) {
			return create(GetDockerImagesResponseSchema, { images: demoDockerImages() });
		},
		getLoaderVersions(request: GetLoaderVersionsRequest) {
			const key = `${request.loader.trim().toLowerCase()}:${request.mcVersion.trim()}`;
			const versions = LOADER_VERSIONS[key];
			// An unknown pair has no build in the demo catalog. Returning an empty
			// list keeps "Latest" selectable without inventing a release.
			return create(GetLoaderVersionsResponseSchema, {
				versions: versions ? [...versions] : []
			});
		}
	};
}

function demoModpack() {
	return create(IndexedModpackSchema, {
		id: DEMO_MODPACK_ID,
		indexerId: 'demo-atlas',
		// The preset is synthetic, not a Modrinth/CurseForge result. Keeping the
		// provider slot local avoids a false provider badge on `/modpacks`.
		indexer: 'demo',
		name: 'Atlas Expedition',
		slug: 'atlas-expedition',
		summary: 'A synthetic adventure preset bundled with the public demo.',
		description: 'Synthetic exploration and building preset. No files are downloaded.',
		logoUrl: '',
		websiteUrl: 'https://example.invalid/modpacks/atlas-expedition',
		downloadCount: 1_024,
		categories: '["adventure","building"]',
		gameVersions: `["${DEMO_MODPACK_MC_VERSION}"]`,
		modLoaders: '["fabric"]',
		latestFileId: DEMO_MODPACK_VERSION_ID,
		dateCreated: ts('2025-11-01T09:00:00Z'),
		dateModified: ts('2025-12-01T09:00:00Z'),
		dateReleased: ts('2025-12-01T09:00:00Z'),
		mcVersion: DEMO_MODPACK_MC_VERSION,
		javaVersion: 21,
		dockerImage: DEMO_FABRIC_IMAGE,
		recommendedRam: 4_096,
		isFavorited: true,
		indexError: ''
	});
}

function demoModpackVersions(): Version[] {
	return [
		create(VersionSchema, {
			id: DEMO_MODPACK_VERSION_ID,
			displayName: '1.2.0',
			releaseType: 'release',
			fileDate: ts('2025-12-01T09:00:00Z'),
			sortIndex: 0,
			versionNumber: '1.2.0',
			sha256: 'demo-sha256-atlas-expedition-120',
			gameVersions: [DEMO_MODPACK_MC_VERSION]
		}),
		create(VersionSchema, {
			id: 'demo-modpack-atlas-expedition-1.1.0',
			displayName: '1.1.0',
			releaseType: 'release',
			fileDate: ts('2025-11-10T09:00:00Z'),
			sortIndex: 1,
			versionNumber: '1.1.0',
			sha256: 'demo-sha256-atlas-expedition-110',
			gameVersions: [DEMO_MODPACK_MC_VERSION, '1.20.6']
		})
	];
}

function requireDemoModpack(id: string) {
	if (id !== DEMO_MODPACK_ID) {
		throw new ConnectError('Modpack not found in the demo library.', Code.NotFound);
	}
	return demoModpack();
}

export function demoModpackHandlers() {
	const versions = demoModpackVersions();
	return {
		searchModpacks(request: SearchModpacksRequest) {
			const query = request.query.trim().toLowerCase();
			const pack = demoModpack();
			const matches =
				!query ||
				pack.name.toLowerCase().includes(query) ||
				pack.summary.toLowerCase().includes(query);
			const page = Math.max(1, request.page || 1);
			const pageSize = request.pageSize > 0 ? request.pageSize : 20;
			const modpacks = matches && page === 1 ? [pack] : [];
			return create(SearchModpacksResponseSchema, {
				modpacks,
				total: matches ? 1 : 0,
				page,
				pageSize
			});
		},
		getModpack(request: GetModpackRequest) {
			return create(GetModpackResponseSchema, { modpack: requireDemoModpack(request.id) });
		},
		listFavorites(_request: ListFavoritesRequest) {
			return create(ListFavoritesResponseSchema, { modpacks: [demoModpack()] });
		},
		getModpackConfig(request: GetModpackConfigRequest) {
			requireDemoModpack(request.id);
			return create(GetModpackConfigResponseSchema, {
				config: {
					mc_version: DEMO_MODPACK_MC_VERSION,
					memory: '4096',
					docker_image: DEMO_FABRIC_IMAGE
				}
			});
		},
		getModpackVersions(request: GetModpackVersionsRequest) {
			requireDemoModpack(request.id);
			return create(GetModpackVersionsResponseSchema, { versions });
		}
	};
}
