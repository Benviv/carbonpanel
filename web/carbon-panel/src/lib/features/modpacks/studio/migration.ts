// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Packwiz Studio version-migration workflow: simulate or apply a move of a
 * pack to a target Minecraft version and mod loader through generated
 * `PackwizService.MigratePack`. The route owns the form state, toasts and the
 * post-apply reload; this module owns the exact request and the reported
 * compatibility outcome.
 */
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import type { MigrationReport as ProtoMigrationReport } from '$lib/proto/carbonpanel/v1/packwiz_pb';
import { actionErrorMessage } from './action-error';

/** One mod's compatibility outcome in a migration report. */
export interface MigrationMod {
	slug: string;
	name: string;
	platform: string;
	current_version_id: string;
	target_version_id?: string;
	target_file_name?: string;
	target_download_url?: string;
	compatible: boolean;
}

/** Compatibility report returned by the migration simulation/apply RPC. */
export interface MigrationReport {
	pack_id: string;
	current_mc: string;
	current_loader: string;
	target_mc: string;
	target_loader: string;
	total_mods: number;
	compatible_count: number;
	incompatible_count: number;
	mods: MigrationMod[];
}

/** Pack context and target versions for a migration run. */
export interface MigrationRequest {
	packId: string;
	targetMc: string;
	targetLoader: string;
}

/** Fallback message used by the route when a migration failure has no message. */
export const MIGRATION_FAILURE_MESSAGE = 'Version migration simulation failed';

function mapProtoMigrationReport(report: ProtoMigrationReport): MigrationReport {
	return {
		pack_id: report.packId,
		current_mc: report.currentMc,
		current_loader: report.currentLoader,
		target_mc: report.targetMc,
		target_loader: report.targetLoader,
		total_mods: report.totalMods,
		compatible_count: report.compatibleCount,
		incompatible_count: report.incompatibleCount,
		mods: (report.mods ?? []).map((mod) => ({
			slug: mod.slug,
			name: mod.name,
			platform: mod.platform,
			current_version_id: mod.currentVersionId,
			...(mod.targetVersionId ? { target_version_id: mod.targetVersionId } : {}),
			...(mod.targetFileName ? { target_file_name: mod.targetFileName } : {}),
			...(mod.targetDownloadUrl ? { target_download_url: mod.targetDownloadUrl } : {}),
			compatible: mod.compatible
		}))
	};
}

/**
 * Runs a migration simulation (`apply = false`) or applies it (`apply = true`)
 * via `PackwizService.MigratePack` and returns the compatibility report.
 */
export async function runMigration(
	request: MigrationRequest,
	apply: boolean
): Promise<MigrationReport> {
	const response = await rpcClient.packwiz.migratePack(
		{
			packId: request.packId,
			targetMc: request.targetMc,
			targetLoader: request.targetLoader,
			apply
		},
		silentCallOptions
	);
	if (!response.report) throw new Error(MIGRATION_FAILURE_MESSAGE);
	return mapProtoMigrationReport(response.report);
}

/** Resolves the error text the route shows for a failed migration run. */
export function migrationErrorMessage(err: unknown): string {
	return actionErrorMessage(err, MIGRATION_FAILURE_MESSAGE);
}
