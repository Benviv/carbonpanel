// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Packwiz Studio content-file workflows: override files and indexed datapack
 * install via generated `PackwizService` RPCs, and raw `pack.toml` via HTTP.
 * The route owns dialogs, flags and toasts; this module owns the exact payloads
 * and text/list results.
 */
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import type {
	AddDatapackRequestSchema,
	DeletePackFileRequestSchema,
	ListPackFilesRequestSchema,
	PackFileInfo as ProtoPackFileInfo,
	SavePackFileRequestSchema
} from '$lib/proto/carbonpanel/v1/packwiz_pb';
import type { MessageInitShape } from '@bufbuild/protobuf';
import type { CallOptions } from '@connectrpc/connect';
import { protoInt64ToNumber } from './mod-actions';

/** Transport seam: the panel's real `apiFetch` satisfies this signature. */
export type ApiFetch = (
	input: RequestInfo | URL,
	init?: RequestInit
) => Response | Promise<Response>;

/** Minimal RPC seam for override file operations. */
export interface PackFilesRpcClient {
	listPackFiles(
		req: MessageInitShape<typeof ListPackFilesRequestSchema>,
		options?: CallOptions
	): Promise<{ files: ProtoPackFileInfo[] }>;
	savePackFile(
		req: MessageInitShape<typeof SavePackFileRequestSchema>,
		options?: CallOptions
	): Promise<{ success: boolean; path: string }>;
	deletePackFile(
		req: MessageInitShape<typeof DeletePackFileRequestSchema>,
		options?: CallOptions
	): Promise<{ success: boolean }>;
	addDatapack(
		req: MessageInitShape<typeof AddDatapackRequestSchema>,
		options?: CallOptions
	): Promise<{ success: boolean; fileName: string }>;
}

/** A file listed under a pack's overrides. */
export interface PackFileInfo {
	path: string;
	size: number;
	mod_time: string;
	category: string;
}

/** List the override files of a pack via `PackwizService.ListPackFiles`. */
export async function fetchPackFiles(
	packId: string,
	client: PackFilesRpcClient = rpcClient.packwiz
): Promise<PackFileInfo[]> {
	const data = await client.listPackFiles({ packId }, silentCallOptions);
	return (data.files ?? []).map((file) => ({
		path: file.path,
		size: protoInt64ToNumber(file.size),
		mod_time: file.modTime,
		category: file.category
	}));
}

/** Write a text override file via `PackwizService.SavePackFile`. */
export async function savePackFile(
	packId: string,
	path: string,
	content: string,
	client: PackFilesRpcClient = rpcClient.packwiz
): Promise<void> {
	await client.savePackFile({ packId, path, content }, silentCallOptions);
}

/** Delete an override file via `PackwizService.DeletePackFile`. */
export async function deletePackFile(
	packId: string,
	filePath: string,
	client: PackFilesRpcClient = rpcClient.packwiz
): Promise<void> {
	await client.deletePackFile({ packId, path: filePath }, silentCallOptions);
}

/**
 * GET the raw pack.toml text. Returns `null` when the response is not ok or
 * the request fails; the previous route behavior kept the last good text in
 * that case. Note the intentionally different `/api/v1/packwiz/{id}/pack.toml`
 * path (no `/packs/` segment).
 */
export async function fetchPackToml(packId: string, apiFetch: ApiFetch): Promise<string | null> {
	try {
		const res = await apiFetch(`/api/v1/packwiz/${packId}/pack.toml`);
		if (res.ok) return await res.text();
	} catch (err) {
		console.error('Failed to load raw tomls:', err);
	}
	return null;
}

/** Install an indexed datapack into a pack via `PackwizService.AddDatapack`. */
export async function installDatapack(
	packId: string,
	datapackId: string,
	gameVersion: string,
	indexer: string,
	client: Pick<PackFilesRpcClient, 'addDatapack'> = rpcClient.packwiz
): Promise<void> {
	await client.addDatapack({ packId, datapackId, gameVersion, indexer }, silentCallOptions);
}
