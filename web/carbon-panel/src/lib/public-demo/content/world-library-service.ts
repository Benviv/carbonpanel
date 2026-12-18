// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import { ModLoader } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	BindWorldResponseSchema,
	ConfigDraftPreviewSchema,
	WorldConfigSchemaSchema,
	WorldEntrySchema,
	WorldImportJobSchema,
	WorldRevisionSchema,
	type BindWorldResponse,
	type CompatibilityReport,
	type ConfigDraftPreview,
	type ProviderCapability,
	type WorldConfigSchema,
	type WorldImportJob,
	type WorldRevision
} from '$lib/proto/carbonpanel/v1/world_pb';
import type {
	ArtifactSearchResult,
	BindWorldInput,
	CheckCompatibilityInput,
	ConfigSchemaInput,
	CreateWorldInput,
	CreateWorldResult,
	ImportWorldInput,
	ListBindingsInput,
	PreviewConfigInput,
	ResolveOperationInput,
	SearchArtifactsInput,
	UnbindWorldInput,
	WorldBindingView
} from '$lib/features/world-library/actions';
import type { DemoWorldLibrarySeed, DemoWorldLibraryService } from './contracts';
import {
	DEMO_WORLD_BINDINGS,
	DEMO_WORLD_ENTRIES,
	DEMO_WORLD_IMPORT_JOBS,
	DEMO_WORLD_REVISIONS
} from './fixtures/world-library';
import { WorldBindingSchema } from '$lib/proto/carbonpanel/v1/world_pb';
import { DEMO_NODE_LOCAL_ID } from '../ids';

function ts(iso = '2026-04-01T12:00:00Z') {
	return timestampFromDate(new Date(iso));
}

function cloneSeed(): DemoWorldLibrarySeed {
	return {
		entries: DEMO_WORLD_ENTRIES.map((e) => create(WorldEntrySchema, e)),
		revisions: Object.fromEntries(
			Object.entries(DEMO_WORLD_REVISIONS).map(([k, v]) => [
				k,
				v.map((r) => create(WorldRevisionSchema, r))
			])
		),
		bindings: DEMO_WORLD_BINDINGS.map((b) => create(WorldBindingSchema, b)),
		importJobs: DEMO_WORLD_IMPORT_JOBS.map((j) => create(WorldImportJobSchema, j))
	};
}

export class DemoWorldLibraryServiceImpl implements DemoWorldLibraryService {
	seed: DemoWorldLibrarySeed = cloneSeed();

	reset(): void {
		this.seed = cloneSeed();
	}

	async importWorld(
		input: ImportWorldInput
	): Promise<{ job?: WorldImportJob; revision?: WorldRevision }> {
		const entryId = input.entryId ?? `wld-demo-${input.requestId}`;
		const revisionId = `rev-demo-${input.requestId}`;
		const job = create(WorldImportJobSchema, {
			id: `job-${input.requestId}`,
			worldEntryId: entryId,
			sourcePlatform: input.sourcePlatform ?? input.source,
			sourceUrl: input.url ?? '',
			operator: 'demo-operator',
			licenseAttestation: input.licenseAttestation ?? 'synthetic-demo-content',
			phase: 'complete',
			resultRevisionId: revisionId,
			error: '',
			createdAt: ts(),
			updatedAt: ts()
		});
		const revision = create(WorldRevisionSchema, {
			id: revisionId,
			worldEntryId: entryId,
			sha256: `demo-sha256-${input.requestId}`,
			sizeBytes: BigInt(1048576),
			entryCount: 16,
			mcVersion: '1.21.1',
			dataVersion: '3955',
			modLoader: ModLoader.UNSPECIFIED,
			provenance: input.url ?? input.source,
			licenseAttestation: input.licenseAttestation ?? 'synthetic-demo-content',
			createdBy: 'demo-operator',
			createdAt: ts(),
			bound: false
		});
		const existing = this.seed.entries.find((e) => e.id === entryId);
		if (!existing) {
			this.seed.entries.unshift(
				create(WorldEntrySchema, {
					id: entryId,
					name: input.displayName || 'Imported Demo World',
					edition: 'java',
					family: 'survival',
					currentRevisionId: revisionId,
					revisionCount: 1,
					createdAt: ts(),
					updatedAt: ts()
				})
			);
			this.seed.revisions[entryId] = [revision];
		} else {
			const list = this.seed.revisions[entryId] ?? [];
			list.unshift(revision);
			this.seed.revisions[entryId] = list;
			existing.currentRevisionId = revisionId;
			existing.revisionCount = list.length;
			existing.updatedAt = ts();
		}
		this.seed.importJobs.unshift(job);
		return { job, revision };
	}

	async checkCompatibility(
		_input: CheckCompatibilityInput
	): Promise<CompatibilityReport | undefined> {
		return undefined;
	}

	async bindWorld(input: BindWorldInput): Promise<BindWorldResponse> {
		const revision = this.findRevision(input.revisionId);
		if (!revision) {
			throw new ConnectError('World revision not found.', Code.NotFound);
		}
		const existing = this.seed.bindings.find(
			(binding) => binding.serverId === input.serverId && binding.levelName === input.levelName
		);
		const binding = create(WorldBindingSchema, {
			id: existing?.id ?? `bind-demo-${input.serverId}-${input.levelName}`,
			serverId: input.serverId,
			levelName: input.levelName,
			revisionId: input.revisionId,
			nodeId: existing?.nodeId ?? DEMO_NODE_LOCAL_ID,
			generation: (existing?.generation ?? 0n) + 1n,
			consistency: 'verified stopped',
			boundAt: ts()
		});
		this.seed.bindings = [
			...this.seed.bindings.filter(
				(candidate) =>
					!(candidate.serverId === input.serverId && candidate.levelName === input.levelName)
			),
			binding
		];
		this.refreshBoundFlags();
		return create(BindWorldResponseSchema, {
			operationId: `op-${input.requestId}`,
			outcome: 'applied',
			consistency: 'verified stopped'
		});
	}

	async unbindWorld(input: UnbindWorldInput): Promise<{ removed: boolean }> {
		const index = this.seed.bindings.findIndex(
			(binding) => binding.serverId === input.serverId && binding.levelName === input.levelName
		);
		if (index < 0) return { removed: false };
		this.seed.bindings.splice(index, 1);
		this.refreshBoundFlags();
		return { removed: true };
	}

	/**
	 * `bound` is a projection of the binding table, not a per-entry owner flag.
	 * Recompute it for every revision after each mutation: rebinding one server
	 * to a different revision must not clear a revision another server still
	 * binds (the library would then render it as UNBOUND).
	 */
	private refreshBoundFlags(): void {
		const bound = new Set(this.seed.bindings.map((binding) => binding.revisionId));
		for (const list of Object.values(this.seed.revisions)) {
			for (const revision of list) {
				revision.bound = bound.has(revision.id);
			}
		}
	}

	async resolveWorldOperation(_input: ResolveOperationInput): Promise<{ outcome: string }> {
		// There is no operation journal in the demo model, so claiming recovery
		// would be a success without state. Refuse with a typed Connect error.
		throw new ConnectError(
			'World operation recovery is not modeled in the public demo.',
			Code.Unimplemented
		);
	}

	private findRevision(revisionId: string): WorldRevision | undefined {
		for (const list of Object.values(this.seed.revisions)) {
			const found = list.find((revision) => revision.id === revisionId);
			if (found) return found;
		}
		return undefined;
	}

	async getWorldConfigSchema(input: ConfigSchemaInput): Promise<WorldConfigSchema | undefined> {
		return create(WorldConfigSchemaSchema, {
			edition: input.edition,
			mcVersion: input.mcVersion,
			modLoader: input.modLoader as unknown as ModLoader,
			dataVersion: input.dataVersion,
			controls: [],
			presets: [],
			conflictRules: [],
			partial: false,
			observations: []
		});
	}

	async previewWorldConfig(_input: PreviewConfigInput): Promise<ConfigDraftPreview | undefined> {
		return create(ConfigDraftPreviewSchema, {
			changes: [],
			validationErrors: [],
			conflicts: [],
			restartRequired: [],
			summary: 'Demo preview: no changes applied.'
		});
	}

	async createWorldFromConfig(input: CreateWorldInput): Promise<CreateWorldResult> {
		const entry = create(WorldEntrySchema, {
			id: `wld-demo-${input.requestId}`,
			name: input.name,
			edition: input.edition,
			family: 'survival',
			currentRevisionId: `rev-demo-${input.requestId}`,
			revisionCount: 1,
			createdAt: ts(),
			updatedAt: ts()
		});
		const revision = create(WorldRevisionSchema, {
			id: `rev-demo-${input.requestId}`,
			worldEntryId: entry.id,
			sha256: `demo-sha256-${input.requestId}`,
			sizeBytes: BigInt(524288),
			entryCount: 8,
			mcVersion: input.mcVersion,
			dataVersion: input.dataVersion,
			modLoader: input.modLoader as unknown as ModLoader,
			provenance: 'demo://config-create',
			licenseAttestation: input.licenseAttestation ?? 'synthetic-demo-content',
			createdBy: 'demo-operator',
			createdAt: ts(),
			bound: false
		});
		this.seed.entries.unshift(entry);
		this.seed.revisions[entry.id] = [revision];
		return { entry, revision };
	}

	async searchWorldArtifacts(_input: SearchArtifactsInput): Promise<ArtifactSearchResult> {
		return { artifacts: [], nextCursor: '', rateLimited: false };
	}

	async getProviderCapabilities(): Promise<ProviderCapability[]> {
		return [];
	}

	async getRevision(revisionId: string): Promise<WorldRevision | undefined> {
		for (const list of Object.values(this.seed.revisions)) {
			const found = list.find((r) => r.id === revisionId);
			if (found) return create(WorldRevisionSchema, found);
		}
		return undefined;
	}

	async listRevisions(entryId: string): Promise<WorldRevision[]> {
		return (this.seed.revisions[entryId] ?? []).map((r) => create(WorldRevisionSchema, r));
	}

	async listBindings(input: ListBindingsInput): Promise<WorldBindingView[]> {
		return this.seed.bindings
			.filter((b) => !input.serverId || b.serverId === input.serverId)
			.filter((b) => !input.revisionId || b.revisionId === input.revisionId)
			.map((b) => ({
				id: b.id,
				serverId: b.serverId,
				levelName: b.levelName,
				revisionId: b.revisionId,
				nodeId: b.nodeId,
				generation: BigInt(b.generation ?? 0),
				consistency: b.consistency
			}));
	}

	async listImportJobs(entryId: string): Promise<WorldImportJob[]> {
		return this.seed.importJobs
			.filter((j) => j.worldEntryId === entryId)
			.map((j) => create(WorldImportJobSchema, j));
	}
}

export function createDemoWorldLibraryService(): DemoWorldLibraryServiceImpl {
	return new DemoWorldLibraryServiceImpl();
}
