// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Packwiz Studio maintenance workflows: update checking and re-index refresh
 * via the generated PackwizService RPCs. The route owns flags and toasts; this
 * module owns the RPC requests and the slug-keyed update map/count derivation.
 */
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import type { PackUpdate } from '$lib/proto/carbonpanel/v1/packwiz_pb';

/** Transport seam: the panel's real `apiFetch` satisfies this signature. */
export type ApiFetch = (
	input: RequestInfo | URL,
	init?: RequestInit
) => Response | Promise<Response>;

/** One mod's available update as reported by the pack update endpoint. */
export interface ModUpdateInfo {
	slug: string;
	name: string;
	platform: string;
	current_version_id: string;
	latest_version_id: string;
	latest_file_name: string;
	latest_download_url: string;
	update_available: boolean;
	pinned: boolean;
}

/** Result of an update check: a slug-keyed map and the number of available updates. */
export interface PackUpdateResult {
	updates: Record<string, ModUpdateInfo>;
	availableCount: number;
}

/** Map a generated PackUpdate onto the Studio update info shape. */
export function mapProtoPackUpdate(update: PackUpdate): ModUpdateInfo {
	return {
		slug: update.slug,
		name: update.name,
		platform: update.platform,
		current_version_id: update.currentVersionId,
		latest_version_id: update.latestVersionId,
		latest_file_name: update.latestFileName,
		latest_download_url: update.latestDownloadUrl,
		update_available: update.updateAvailable,
		pinned: update.pinned
	};
}

/** Check available updates for a pack through PackwizService.CheckUpdates. */
export async function fetchPackUpdates(packId: string): Promise<PackUpdateResult> {
	// Silent so the route keeps its single toast.error(actionErrorMessage(...)) path.
	const response = await rpcClient.packwiz.checkUpdates({ packId, kind: '' }, silentCallOptions);
	const updates = response.updates ?? [];
	const map: Record<string, ModUpdateInfo> = {};
	let availableCount = 0;
	for (const raw of updates) {
		const mapped = mapProtoPackUpdate(raw);
		map[mapped.slug] = mapped;
		if (mapped.update_available) availableCount++;
	}
	return { updates: map, availableCount };
}

/** Trigger a re-index refresh through PackwizService.RefreshPack. */
export async function refreshPack(packId: string): Promise<void> {
	// Silent so the route keeps its single toast.error(actionErrorMessage(...)) path.
	await rpcClient.packwiz.refreshPack({ packId }, silentCallOptions);
}
