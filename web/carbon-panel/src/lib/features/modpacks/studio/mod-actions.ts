// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Packwiz Studio mod management and catalog workflows: side/pin/remove/batch,
 * online search, version lookup and add-by-URL. The route keeps selection,
 * dialogs, toasts and the dependency sub-workflow; this module owns the exact
 * requests and the domain mapping. Catalog search and version lookup use the
 * generated ModBrowse RPCs; mod mutations use the generated PackwizService RPCs.
 */

import type { MessageInitShape } from '@bufbuild/protobuf';
import { ConnectError } from '@connectrpc/connect';
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import type {
	BrowseModResult,
	ModDependency,
	ModVersion
} from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import type { PackModSchema } from '$lib/proto/carbonpanel/v1/packwiz_pb';
import type { VersionDependency } from './dependencies';

/** Transport seam: the panel's real `apiFetch` satisfies this signature. */
export type ApiFetch = (
	input: RequestInfo | URL,
	init?: RequestInit
) => Response | Promise<Response>;

/** A mod entry as stored in a pack. */
export interface ModItem {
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
	kind?: string;
	optional?: boolean;
	default?: boolean;
	option_description?: string;
	hash?: string;
	hash_format?: string;
	sha512?: string;
}

/** A search result from the online mod catalog. */
export interface SearchModResult {
	id: string;
	slug: string;
	title: string;
	description: string;
	icon_url: string;
	author: string;
	downloads: number;
	categories: string[];
	platform: string;
}

/** A version choice returned by the catalog version lookup. */
export interface ModVersionChoice {
	id: string;
	name?: string;
	version_number?: string;
	/** Catalog release channel (`release`, `beta`, `alpha`), when reported. */
	version_type?: string;
	file_name?: string;
	fileName?: string;
	download_url?: string;
	downloadUrl?: string;
	file_size?: number;
	fileSize?: number;
	dependencies?: VersionDependency[];
}

/** Fields collected by the direct-download URL form. */
export interface UrlModInput {
	name: string;
	fileName: string;
	downloadUrl: string;
	side: 'both' | 'client' | 'server';
	pinned: boolean;
}

/** Batch actions supported by the pack mod endpoint. */
export type BatchModAction = 'set_side' | 'pin' | 'unpin' | 'remove';

/** Rotate a mod side with the historical both -> server -> client -> both order. */
export function nextModSide(side: string): 'both' | 'client' | 'server' {
	const nextSide: Record<string, 'both' | 'client' | 'server'> = {
		both: 'server',
		server: 'client',
		client: 'both'
	};
	return nextSide[side] || 'both';
}

/** Map a Studio mod entry onto the generated PackMod wire input shape. */
export function toProtoPackMod(mod: ModItem): MessageInitShape<typeof PackModSchema> {
	const size = mod.file_size;
	const truncated = typeof size === 'number' && Number.isFinite(size) ? Math.trunc(size) : NaN;
	const fileSize = Number.isSafeInteger(truncated) && truncated >= 0 ? BigInt(truncated) : 0n;
	return {
		slug: mod.slug,
		name: mod.name,
		fileName: mod.file_name,
		side: mod.side,
		platform: mod.platform,
		projectId: mod.project_id,
		versionId: mod.version_id,
		downloadUrl: mod.download_url,
		fileSize,
		pinned: mod.pinned ?? false,
		kind: mod.kind ?? '',
		optional: mod.optional ?? false,
		default: mod.default ?? false,
		optionDescription: mod.option_description ?? '',
		hash: mod.hash ?? '',
		hashFormat: mod.hash_format ?? '',
		sha512: mod.sha512 ?? ''
	};
}

/** Update a mod's side and pinned flag through PackwizService.UpdatePackMod. */
export async function patchMod(
	packId: string,
	slug: string,
	side: ModItem['side'],
	pinned: boolean
): Promise<void> {
	// Silent so the route keeps its single toast.error(actionErrorMessage(...)) path.
	await rpcClient.packwiz.updatePackMod({ packId, slug, side, pinned }, silentCallOptions);
}

/** Remove a mod from a pack through PackwizService.DeletePackMod. */
export async function removeModFromPack(packId: string, slug: string): Promise<void> {
	await rpcClient.packwiz.deletePackMod({ packId, slug }, silentCallOptions);
}

/** Apply a batch action to a set of slugs through PackwizService.BatchPackMods. */
export async function batchModAction(
	packId: string,
	action: BatchModAction,
	slugs: string[],
	side: string | undefined
): Promise<void> {
	await rpcClient.packwiz.batchPackMods(
		{ packId, action, slugs, side: side ?? '' },
		silentCallOptions
	);
}

/** Result of an online catalog search: either results or a display error. */
export interface ModSearchResult {
	results: SearchModResult[];
	error: string;
}

/** Convert proto int64 values into JSON-safe numbers for pack payloads. */
export function protoInt64ToNumber(value: bigint | number): number {
	return typeof value === 'bigint' ? Number(value) : value;
}

/** Map a generated browse hit onto the Studio catalog result shape. */
export function mapBrowseModResult(result: BrowseModResult): SearchModResult {
	return {
		id: result.id,
		slug: result.slug,
		title: result.title,
		description: result.description,
		icon_url: result.iconUrl,
		author: result.author,
		downloads: protoInt64ToNumber(result.downloads),
		categories: result.categories,
		platform: result.platform
	};
}

/** Map a generated dependency onto the Studio reconciliation shape. */
export function mapModDependency(dependency: ModDependency): VersionDependency {
	return {
		project_id: dependency.projectId,
		version_id: dependency.versionId,
		dependency_type: dependency.dependencyType
	};
}

/** Map a generated version onto the Studio version-choice shape. */
export function mapModVersion(version: ModVersion): ModVersionChoice {
	return {
		id: version.id,
		name: version.name,
		version_number: version.versionNumber,
		version_type: version.versionType,
		file_name: version.fileName,
		download_url: version.downloadUrl,
		file_size: protoInt64ToNumber(version.fileSize),
		dependencies: version.dependencies?.map(mapModDependency) ?? []
	};
}

/** Keep a display-safe message from an RPC failure without leaking the code. */
function searchErrorMessage(error: unknown): string {
	if (error instanceof ConnectError) {
		return error.rawMessage || error.message || 'Search request failed';
	}
	if (error instanceof Error && error.message) return error.message;
	return 'Search request failed';
}

/**
 * Search the online mod catalog through the generated ModBrowse RPC. Failures
 * are returned as a display error so the route keeps its existing inline
 * message behavior instead of falling through to the generic catch.
 */
export async function searchOnlineMods(
	query: string,
	platform: string,
	loader: string,
	mcVersion: string
): Promise<ModSearchResult> {
	try {
		// Silent so the route's inline `searchError` stays the single visible
		// error path instead of also triggering the global RPC toast/loader.
		const response = await rpcClient.modBrowse.searchMods(
			{
				serverId: 'none',
				query: query.trim(),
				platform,
				loader: loader.toLowerCase(),
				mcVersion
			},
			silentCallOptions
		);
		return { results: response.results.map(mapBrowseModResult), error: '' };
	} catch (err) {
		return { results: [], error: searchErrorMessage(err) };
	}
}

/**
 * Resolve compatible versions for a catalog item. CurseForge looks up by id,
 * other platforms by slug (falling back to id). Throws the same
 * `No compatible versions found` error on a failed lookup.
 */
export async function findModVersions(
	item: SearchModResult,
	loader: string,
	mcVersion: string
): Promise<ModVersionChoice[]> {
	const modTarget = item.platform === 'curseforge' && item.id ? item.id : item.slug || item.id;
	try {
		// Silent so a failed lookup only surfaces through the route's own
		// "No compatible versions found" handling, not a duplicate global toast.
		const response = await rpcClient.modBrowse.getModVersions(
			{
				serverId: 'none',
				project: modTarget,
				platform: item.platform,
				loader: loader.toLowerCase(),
				mcVersion
			},
			silentCallOptions
		);
		return response.versions.map(mapModVersion);
	} catch (err) {
		throw new Error('No compatible versions found', { cause: err });
	}
}

/** Map a catalog item and chosen version into a pack mod entry. */
export function modFromSearch(
	item: SearchModResult,
	selectedVer: ModVersionChoice,
	side: ModItem['side']
): ModItem {
	return {
		slug: item.slug || item.id,
		name: item.title,
		file_name: selectedVer.file_name || selectedVer.fileName || 'mod.jar',
		side,
		platform: item.platform,
		project_id: item.id,
		version_id: selectedVer.id,
		download_url: selectedVer.download_url || selectedVer.downloadUrl || '',
		file_size: selectedVer.file_size || selectedVer.fileSize,
		pinned: false
	};
}

/** Add a new mod to a pack through PackwizService.AddPackMod. */
export async function addModToPack(packId: string, mod: ModItem): Promise<void> {
	await rpcClient.packwiz.addPackMod(
		{
			packId,
			mod: toProtoPackMod(mod),
			resolveDependencies: false,
			loader: '',
			mcVersion: ''
		},
		silentCallOptions
	);
}

/** Add a direct-download URL mod through PackwizService.AddUrlMod. */
export async function addUrlMod(packId: string, input: UrlModInput): Promise<{ name: string }> {
	const response = await rpcClient.packwiz.addUrlMod(
		{
			packId,
			name: input.name.trim(),
			fileName: input.fileName.trim(),
			downloadUrl: input.downloadUrl.trim(),
			side: input.side,
			pinned: input.pinned
		},
		silentCallOptions
	);
	if (!response.mod) throw new Error('Failed to add direct URL mod');
	return { name: response.mod.name };
}
