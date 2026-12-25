// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	DeleteDatapackResponseSchema,
	InstallDatapackResponseSchema,
	InstalledDatapackSchema,
	ListDatapacksResponseSchema,
	SearchDatapacksResponseSchema,
	UploadDatapackResponseSchema,
	type DeleteDatapackRequest,
	type DeleteDatapackResponse,
	type InstallDatapackRequest,
	type InstallDatapackResponse,
	type InstalledDatapack,
	type ListDatapacksRequest,
	type ListDatapacksResponse,
	type SearchDatapacksRequest,
	type SearchDatapacksResponse,
	type UploadDatapackRequest,
	type UploadDatapackResponse
} from '$lib/proto/carbonpanel/v1/datapack_pb';
import { ConfigApplyWindow } from '$lib/proto/carbonpanel/v1/config_pb';
import {
	GetModVersionsResponseSchema,
	InstallModsResponseSchema,
	SearchModsResponseSchema,
	type GetModVersionsRequest,
	type GetModVersionsResponse,
	type InstallModsRequest,
	type InstallModsResponse,
	type SearchModsRequest,
	type SearchModsResponse
} from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import type { DemoDatapackService, DemoModBrowseService } from './contracts';
import {
	DEMO_DATAPACK_CATALOG,
	DEMO_INSTALLED_DATAPACKS,
	DEMO_MOD_COMPATIBILITY,
	DEMO_MOD_RESULTS,
	DEMO_MOD_VERSIONS
} from './fixtures/catalog';
import { DEMO_SERVER_VANILLA_ID } from '../ids';
import { ensureDemoServerSettings, type DemoSettingsSessionState } from '../settings/state';
import { nextBatchId, nextItemId, requireReviewedBatch } from '../settings/config';

function normalize(s: string): string {
	return s.trim().toLowerCase();
}

function includesQuery(haystack: string, query: string): boolean {
	const q = normalize(query);
	return !q || normalize(haystack).includes(q);
}

/**
 * The browse requests carry the server's loader and Minecraft version. A
 * missing filter means "any", but a present filter must match the fixture's
 * declared compatibility so a Paper request cannot return Fabric mods.
 */
function matchesCompatibility(projectId: string, loader: string, mcVersion: string): boolean {
	const compatibility = DEMO_MOD_COMPATIBILITY[projectId];
	if (!compatibility) return false;
	const wantedLoader = normalize(loader);
	if (wantedLoader && !compatibility.loaders.includes(wantedLoader)) return false;
	const wantedVersion = normalize(mcVersion);
	if (wantedVersion && !compatibility.mcVersions.includes(wantedVersion)) return false;
	return true;
}

export class DemoCatalogService implements DemoDatapackService, DemoModBrowseService {
	private installedByServer = new Map<string, InstalledDatapack[]>();
	private installedModsByServer = new Map<string, string[]>();

	constructor(private readonly batchState?: DemoSettingsSessionState) {
		if (batchState) {
			batchState.applyStagedDatapack = (serverId, datapack) =>
				this.applyStagedDatapack(serverId, datapack);
		}
		this.reset();
	}

	reset(): void {
		this.installedByServer.clear();
		this.installedByServer.set(
			DEMO_SERVER_VANILLA_ID,
			DEMO_INSTALLED_DATAPACKS.map((d) => create(InstalledDatapackSchema, d))
		);
		this.installedModsByServer.clear();
	}

	/** Read-back for the synthetic installed-mod state (no list RPC exists yet). */
	listInstalledMods(serverId: string): string[] {
		return [...(this.installedModsByServer.get(serverId) ?? [])];
	}

	async searchDatapacks(request: SearchDatapacksRequest): Promise<SearchDatapacksResponse> {
		const query = request.query ?? '';
		const version = normalize(request.gameVersion ?? '');
		const filtered = DEMO_DATAPACK_CATALOG.filter((d) => {
			const matchesQuery =
				includesQuery(d.name, query) ||
				includesQuery(d.summary, query) ||
				includesQuery(d.slug, query);
			const matchesVersion = !version || d.gameVersions.some((v) => normalize(v) === version);
			return matchesQuery && matchesVersion;
		});
		const offset = Math.max(0, request.offset ?? 0);
		const limit = Math.max(0, request.limit ?? 20);
		const page = filtered.slice(offset, offset + limit);
		return create(SearchDatapacksResponseSchema, {
			datapacks: page,
			totalCount: filtered.length,
			pageSize: page.length,
			offset,
			warnings: []
		});
	}

	/**
	 * Stage a datapack into the server's one update batch. The batch identity is
	 * checked before anything is created or mutated, mirroring the production
	 * fence: a reviewed empty batch is joined, an unreviewed or replaced batch is
	 * refused, and the live installed list does not change until the batch applies.
	 */
	private stageDatapack(
		serverId: string,
		installed: InstalledDatapack,
		action: 'install' | 'upload',
		expectedBatchId: string,
		expectedBatchRevision: bigint
	): void {
		const state = this.batchState;
		if (!state) {
			throw new ConnectError(
				'datapack staging is unavailable in this demo session',
				Code.FailedPrecondition
			);
		}
		if (!ensureDemoServerSettings(state, serverId)) {
			throw new ConnectError('server not found', Code.NotFound);
		}
		const reviewedId = (expectedBatchId ?? '').trim();
		let batch = state.batches.get(serverId);
		if (!batch) {
			if (reviewedId !== '') {
				throw new ConnectError(
					`reviewed batch ${reviewedId} is no longer open`,
					Code.FailedPrecondition
				);
			}
			if (expectedBatchRevision !== 0n) {
				throw new ConnectError('no open batch was reviewed', Code.FailedPrecondition);
			}
			batch = {
				id: nextBatchId(state),
				serverId,
				window: ConfigApplyWindow.NEXT_RESTART,
				applyAtUnix: 0n,
				idleMinutes: 0,
				revision: 0n,
				legacyCron: false,
				items: []
			};
			state.batches.set(serverId, batch);
		} else {
			if (reviewedId === '') {
				throw new ConnectError(
					`server ${serverId} already has an open batch; refresh the batch before staging`,
					Code.FailedPrecondition
				);
			}
			requireReviewedBatch(state, serverId, reviewedId, expectedBatchRevision);
			if (batch.legacyCron) {
				throw new ConnectError(
					`batch ${batch.id} has an independently scheduled legacy trigger; apply or discard it before staging datapacks`,
					Code.FailedPrecondition
				);
			}
		}
		const existing = batch.items.find(
			(item) => item.kind === 'datapack' && item.stagedDatapack?.fileName === installed.fileName
		);
		if (existing) {
			existing.action = action;
			existing.summary = `${action} ${installed.fileName}`;
			existing.stagedDatapack = installed;
		} else {
			batch.items.push({
				id: nextItemId(state),
				kind: 'datapack',
				action,
				summary: `${action} ${installed.fileName}`,
				stagedDatapack: installed
			});
		}
		batch.revision += 1n;
		if (state.lastBatchApplyError?.serverId === serverId) state.lastBatchApplyError = undefined;
	}

	/** Apply a committed datapack item to the server-local installed list exactly once. */
	private applyStagedDatapack(serverId: string, datapack: InstalledDatapack): void {
		const list = this.installedByServer.get(serverId) ?? [];
		const idx = list.findIndex((d) => d.fileName === datapack.fileName);
		const installed = create(InstalledDatapackSchema, datapack);
		if (idx >= 0) list[idx] = installed;
		else list.push(installed);
		this.installedByServer.set(serverId, list);
	}

	async installDatapack(request: InstallDatapackRequest): Promise<InstallDatapackResponse> {
		const catalog = DEMO_DATAPACK_CATALOG.find((d) => d.id === request.datapackId);
		const fileName =
			request.fileName || (catalog ? `${catalog.slug}.zip` : `${request.datapackId}.zip`);
		const installed = create(InstalledDatapackSchema, {
			fileName,
			displayName: catalog?.name ?? request.datapackId,
			size: BigInt(24576),
			installedAt: timestampFromDate(new Date('2026-04-01T12:00:00Z')),
			packFormat: '48',
			formatWarning: ''
		});
		if (request.stage) {
			this.stageDatapack(
				request.serverId,
				installed,
				'install',
				request.expectedBatchId,
				request.expectedBatchRevision
			);
		} else {
			const list = this.installedByServer.get(request.serverId) ?? [];
			const idx = list.findIndex((d) => d.fileName === installed.fileName);
			if (idx >= 0) list[idx] = installed;
			else list.push(installed);
			this.installedByServer.set(request.serverId, list);
		}
		return create(InstallDatapackResponseSchema, { datapack: installed, staged: !!request.stage });
	}

	async uploadDatapack(request: UploadDatapackRequest): Promise<UploadDatapackResponse> {
		const fileName = request.fileName || `upload-${request.uploadSessionId}.zip`;
		const installed = create(InstalledDatapackSchema, {
			fileName,
			displayName: fileName.replace(/\.zip$/i, ''),
			size: BigInt(12288),
			installedAt: timestampFromDate(new Date('2026-04-01T12:00:00Z')),
			packFormat: '',
			formatWarning: ''
		});
		if (request.stage) {
			this.stageDatapack(
				request.serverId,
				installed,
				'upload',
				request.expectedBatchId,
				request.expectedBatchRevision
			);
		} else {
			const list = this.installedByServer.get(request.serverId) ?? [];
			list.push(installed);
			this.installedByServer.set(request.serverId, list);
		}
		return create(UploadDatapackResponseSchema, {
			datapack: installed,
			message: request.stage
				? 'Datapack staged. The world was not changed.'
				: 'Uploaded to demo fixture store',
			staged: !!request.stage
		});
	}

	async listDatapacks(request: ListDatapacksRequest): Promise<ListDatapacksResponse> {
		return create(ListDatapacksResponseSchema, {
			datapacks: (this.installedByServer.get(request.serverId) ?? []).map((d) =>
				create(InstalledDatapackSchema, d)
			)
		});
	}

	async deleteDatapack(request: DeleteDatapackRequest): Promise<DeleteDatapackResponse> {
		const list = this.installedByServer.get(request.serverId) ?? [];
		this.installedByServer.set(
			request.serverId,
			list.filter((d) => d.fileName !== request.fileName)
		);
		return create(DeleteDatapackResponseSchema, {});
	}

	async searchMods(request: SearchModsRequest): Promise<SearchModsResponse> {
		const query = request.query ?? '';
		const filtered = DEMO_MOD_RESULTS.filter(
			(m) =>
				(includesQuery(m.title, query) ||
					includesQuery(m.description, query) ||
					includesQuery(m.slug, query)) &&
				matchesCompatibility(m.id, request.loader, request.mcVersion)
		);
		return create(SearchModsResponseSchema, {
			results: filtered,
			count: filtered.length,
			warnings: []
		});
	}

	async getModVersions(request: GetModVersionsRequest): Promise<GetModVersionsResponse> {
		const versions = matchesCompatibility(request.project, request.loader, request.mcVersion)
			? (DEMO_MOD_VERSIONS[request.project] ?? [])
			: [];
		return create(GetModVersionsResponseSchema, { versions, count: versions.length });
	}

	async installMods(request: InstallModsRequest): Promise<InstallModsResponse> {
		const current = this.installedModsByServer.get(request.serverId) ?? [];
		const installed: string[] = [];
		const errors: string[] = [];
		for (const item of request.items) {
			const fileName = (item.fileName || item.name || '').trim();
			if (!fileName) {
				errors.push('A mod item has no file name.');
				continue;
			}
			if (!current.includes(fileName)) current.push(fileName);
			installed.push(fileName);
		}
		this.installedModsByServer.set(request.serverId, current);
		const success = errors.length === 0 && installed.length > 0;
		return create(InstallModsResponseSchema, {
			success,
			installed,
			errors,
			message: success
				? `Installed ${installed.length} demo mod(s)`
				: installed.length > 0
					? `Installed ${installed.length} demo mod(s); ${errors.length} item(s) failed`
					: 'No mods installed'
		});
	}
}

export function createDemoCatalogService(
	batchState?: DemoSettingsSessionState
): DemoCatalogService {
	return new DemoCatalogService(batchState);
}
