// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Packwiz Studio metadata/content workflow: read and save a project via the
 * generated PackwizService RPCs, characterise an MC-version change and compute
 * the content breakdown shown on the Studio export tab.
 */
import type { MessageInitShape } from '@bufbuild/protobuf';
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import type {
	Pack as ProtoPack,
	PackMod as ProtoPackMod,
	PackSchema as ProtoPackSchema
} from '$lib/proto/carbonpanel/v1/packwiz_pb';
import { protoInt64ToNumber, toProtoPackMod } from './mod-actions';

/** Transport seam retained for sibling Studio modules. */
export type ApiFetch = (
	input: RequestInfo | URL,
	init?: RequestInit
) => Response | Promise<Response>;

/** A mod entry as stored in a Studio project (content of the pack). */
export interface StudioPackMod {
	slug: string;
	name: string;
	file_name: string;
	side: 'both' | 'client' | 'server';
	platform: string;
	project_id: string;
	version_id: string;
	download_url: string;
	file_size?: number;
	pinned?: boolean;
	optional?: boolean;
	default?: boolean;
	kind?: string;
	option_description?: string;
	hash?: string;
	hash_format?: string;
	sha512?: string;
	[k: string]: unknown;
}

/** The metadata/content record returned by the packwiz project endpoint. */
export interface StudioPack {
	id: string;
	name: string;
	author: string;
	version: string;
	mc_version: string;
	mod_loader: string;
	loader_version: string;
	updated_at: string;
	mods: StudioPackMod[];
	datapacks?: StudioPackMod[];
	resourcepacks?: StudioPackMod[];
	shaderpacks?: StudioPackMod[];
	datapack_folder?: string;
	options?: Record<string, unknown>;
	[k: string]: unknown;
}

/** Map a generated PackMod onto the Studio pack-mod shape with JSON-safe types. */
export function mapProtoPackMod(mod: ProtoPackMod): StudioPackMod {
	return {
		slug: mod.slug,
		name: mod.name,
		file_name: mod.fileName,
		side: (mod.side === 'client' || mod.side === 'server'
			? mod.side
			: 'both') as StudioPackMod['side'],
		platform: mod.platform,
		project_id: mod.projectId,
		version_id: mod.versionId,
		download_url: mod.downloadUrl,
		file_size: protoInt64ToNumber(mod.fileSize),
		pinned: mod.pinned,
		optional: mod.optional,
		default: mod.default,
		...(mod.kind ? { kind: mod.kind } : {}),
		...(mod.optionDescription ? { option_description: mod.optionDescription } : {}),
		...(mod.hash ? { hash: mod.hash } : {}),
		...(mod.hashFormat ? { hash_format: mod.hashFormat } : {}),
		...(mod.sha512 ? { sha512: mod.sha512 } : {})
	};
}

/** Parse the proto JSON-encoded `[options]` table back into an object. */
export function parsePackOptions(raw: string): Record<string, unknown> | undefined {
	if (!raw) return undefined;
	let parsed: unknown;
	try {
		parsed = JSON.parse(raw);
	} catch (cause) {
		throw new Error('Pack options could not be parsed as JSON', { cause });
	}
	if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
		throw new Error('Pack options must be a JSON object');
	}
	return parsed as Record<string, unknown>;
}

/** Map a generated Pack onto the Studio project shape. */
export function mapProtoPack(pack: ProtoPack): StudioPack {
	const options = parsePackOptions(pack.options);
	return {
		id: pack.id,
		name: pack.name,
		author: pack.author,
		version: pack.version,
		mc_version: pack.mcVersion,
		mod_loader: pack.modLoader,
		loader_version: pack.loaderVersion,
		updated_at: pack.updatedAt,
		mods: (pack.mods ?? []).map(mapProtoPackMod),
		datapacks: (pack.datapacks ?? []).map(mapProtoPackMod),
		resourcepacks: (pack.resourcepacks ?? []).map(mapProtoPackMod),
		shaderpacks: (pack.shaderpacks ?? []).map(mapProtoPackMod),
		...(pack.datapackFolder ? { datapack_folder: pack.datapackFolder } : {}),
		...(options ? { options } : {})
	};
}

/** Map a Studio project onto the generated Pack wire input shape. */
export function toProtoPack(pack: StudioPack): MessageInitShape<typeof ProtoPackSchema> {
	return {
		id: pack.id,
		name: pack.name,
		author: pack.author,
		version: pack.version,
		mcVersion: pack.mc_version,
		modLoader: pack.mod_loader,
		loaderVersion: pack.loader_version,
		updatedAt: pack.updated_at,
		mods: (pack.mods ?? []).map(toProtoPackMod),
		datapacks: (pack.datapacks ?? []).map(toProtoPackMod),
		resourcepacks: (pack.resourcepacks ?? []).map(toProtoPackMod),
		shaderpacks: (pack.shaderpacks ?? []).map(toProtoPackMod),
		datapackFolder: pack.datapack_folder ?? '',
		options: pack.options ? JSON.stringify(pack.options) : ''
	};
}

/**
 * Load a Studio project through the generated PackwizService.GetPack RPC.
 * Empty proto strings for `datapack_folder` and `options` are omitted so the
 * route's `'datapacks'` fallback and round-trip updates preserve semantics.
 */
export async function fetchStudioPack(packId: string): Promise<StudioPack | null> {
	// Silent so the route keeps its single loadError + toast error path.
	const response = await rpcClient.packwiz.getPack({ packId }, silentCallOptions);
	return response.pack ? mapProtoPack(response.pack) : null;
}

/**
 * True only when a previous MC version is known and differs. An empty baseline
 * (`loadedMCVersion === ''`) never marks a change, preserving the route's
 * first-load behavior.
 */
export function isMcVersionChanged(loadedMCVersion: string, currentVersion: string): boolean {
	return loadedMCVersion !== '' && currentVersion !== loadedMCVersion;
}

/**
 * All content items exported by the Studio detail dialog, in the historical
 * order: mods, datapacks, resourcepacks, then shaderpacks. Missing arrays are
 * treated as empty, exactly as the route's spread did.
 */
export function allPackContentMods(pack: StudioPack): StudioPackMod[] {
	return [
		...(pack.mods ?? []),
		...(pack.datapacks ?? []),
		...(pack.resourcepacks ?? []),
		...(pack.shaderpacks ?? [])
	];
}

/**
 * Save the whole project record via generated PackwizService.UpdatePack so
 * metadata, content lists and options stay in one request.
 */
export async function saveStudioPack(packId: string, pack: StudioPack): Promise<void> {
	await rpcClient.packwiz.updatePack({ packId, pack: toProtoPack(pack) }, silentCallOptions);
}

/** Counts derived from the loaded pack for the export-tab manifest breakdown. */
export interface PackContentBreakdown {
	total: number;
	both: number;
	client: number;
	server: number;
	pinned: number;
	clientOnly: number;
	curseforgeReady: number;
	overrides: number;
}

/**
 * Compute the content breakdown without touching the network. Counts mirror the
 * export tab's historical filters, including the numeric project/file-id rule
 * for CurseForge readiness.
 */
export function summarizePackContent(
	mods: StudioPackMod[],
	overrideCount: number
): PackContentBreakdown {
	const all = mods || [];
	return {
		total: all.length,
		both: all.filter((m) => m.side === 'both').length,
		client: all.filter((m) => m.side === 'client').length,
		server: all.filter((m) => m.side === 'server').length,
		pinned: all.filter((m) => m.pinned).length,
		clientOnly: all.filter((m) => m.side === 'client').length,
		curseforgeReady: all.filter(
			(m) => m.platform === 'curseforge' && /^\d+$/.test(m.project_id || '')
		).length,
		overrides: overrideCount
	};
}
