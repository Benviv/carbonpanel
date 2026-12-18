// SPDX-License-Identifier: MPL-2.0
// OSS-520 registration adapter. The content bundle owns deterministic catalogs,
// world-library fixtures, bounded files and map overlays. Register the generated
// service subsets that have a real demo model and leave every other method to
// Connect's typed Unimplemented fallback.

import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { ActivityService } from '$lib/proto/carbonpanel/v1/activity_pb';
import { BackupService } from '$lib/proto/carbonpanel/v1/backup_pb';
import { DatapackService } from '$lib/proto/carbonpanel/v1/datapack_pb';
import { FileService } from '$lib/proto/carbonpanel/v1/file_pb';
import { ModBrowseService } from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import { ModuleService } from '$lib/proto/carbonpanel/v1/module_pb';
import { ModService } from '$lib/proto/carbonpanel/v1/mod_pb';
import { OperationService } from '$lib/proto/carbonpanel/v1/operation_pb';
import {
	BindWorldResponseSchema,
	CheckCompatibilityResponseSchema,
	CreateWorldFromConfigResponseSchema,
	GetBindingResponseSchema,
	GetImportJobResponseSchema,
	GetProviderCapabilitiesResponseSchema,
	GetRevisionResponseSchema,
	GetWorldConfigSchemaResponseSchema,
	GetWorldEntryResponseSchema,
	ImportWorldResponseSchema,
	ListBindingsResponseSchema,
	ListImportJobsResponseSchema,
	ListRevisionsResponseSchema,
	ListWorldEntriesResponseSchema,
	PreviewWorldConfigResponseSchema,
	ResolveWorldOperationResponseSchema,
	SearchWorldArtifactsResponseSchema,
	UnbindWorldResponseSchema,
	WorldService,
	type BindWorldRequest,
	type CheckCompatibilityRequest,
	type CreateWorldFromConfigRequest,
	type GetBindingRequest,
	type GetImportJobRequest,
	type GetRevisionRequest,
	type GetWorldConfigSchemaRequest,
	type GetWorldEntryRequest,
	type ImportWorldRequest,
	type ListBindingsRequest,
	type ListImportJobsRequest,
	type ListRevisionsRequest,
	type ListWorldEntriesRequest,
	type PreviewWorldConfigRequest,
	type ResolveWorldOperationRequest,
	type SearchWorldArtifactsRequest,
	type UnbindWorldRequest
} from '$lib/proto/carbonpanel/v1/world_pb';
import { WorldViewService } from '$lib/proto/carbonpanel/v1/worldview_pb';
import type { PublicDemoRuntime } from '../runtime';
import { getDemoSettingsSession } from '../settings/register';
import { createDemoContentBundle, type DemoContentBundle } from './index';
import type { DemoWorldLibraryService } from './contracts';
import { createDemoServerContent, type DemoServerContent } from './server-content';

const bundles = new WeakMap<PublicDemoRuntime, DemoContentBundle>();
const serverBundles = new WeakMap<PublicDemoRuntime, DemoServerContent>();
const registered = new WeakSet<PublicDemoRuntime>();

export function getDemoContentBundle(runtime: PublicDemoRuntime): DemoContentBundle {
	let bundle = bundles.get(runtime);
	if (!bundle) {
		// Datapack staging and the update batch share one settings session, so
		// the content bundle must exist against that session's state even when
		// content registers before settings.
		bundle = createDemoContentBundle(getDemoSettingsSession(runtime).state);
		bundles.set(runtime, bundle);
	}
	return bundle;
}

export function getDemoServerContent(runtime: PublicDemoRuntime): DemoServerContent {
	let bundle = serverBundles.get(runtime);
	if (!bundle) {
		bundle = createDemoServerContent();
		serverBundles.set(runtime, bundle);
	}
	return bundle;
}

// Class methods live on the prototype, while the runtime registry merges own
// enumerable handler properties. Bind them into plain objects so Datapack,
// ModBrowse and WorldView register their explicit method subsets.
function createDatapackService(bundle: DemoContentBundle) {
	const catalog = bundle.catalog;
	return {
		searchDatapacks: (request: Parameters<typeof catalog.searchDatapacks>[0]) =>
			catalog.searchDatapacks(request),
		installDatapack: (request: Parameters<typeof catalog.installDatapack>[0]) =>
			catalog.installDatapack(request),
		uploadDatapack: (request: Parameters<typeof catalog.uploadDatapack>[0]) =>
			catalog.uploadDatapack(request),
		listDatapacks: (request: Parameters<typeof catalog.listDatapacks>[0]) =>
			catalog.listDatapacks(request),
		deleteDatapack: (request: Parameters<typeof catalog.deleteDatapack>[0]) =>
			catalog.deleteDatapack(request)
	};
}

function createModBrowseService(bundle: DemoContentBundle) {
	const catalog = bundle.catalog;
	return {
		searchMods: (request: Parameters<typeof catalog.searchMods>[0]) => catalog.searchMods(request),
		getModVersions: (request: Parameters<typeof catalog.getModVersions>[0]) =>
			catalog.getModVersions(request)
		// Install stays typed Unavailable: the read-only installed-mod fixtures
		// cannot read a browser install back, so reporting success would be fake.
	};
}

function createWorldViewService(bundle: DemoContentBundle) {
	const worldView = bundle.worldView;
	return {
		listWorldViewTargets: (request: Parameters<typeof worldView.listWorldViewTargets>[0]) =>
			worldView.listWorldViewTargets(request),
		getWorldViewStatus: (request: Parameters<typeof worldView.getWorldViewStatus>[0]) =>
			worldView.getWorldViewStatus(request),
		getWorldViewSession: (request: Parameters<typeof worldView.getWorldViewSession>[0]) =>
			worldView.getWorldViewSession(request),
		listCapabilities: (request: Parameters<typeof worldView.listCapabilities>[0]) =>
			worldView.listCapabilities(request),
		listMapOverlays: (request: Parameters<typeof worldView.listMapOverlays>[0]) =>
			worldView.listMapOverlays(request),
		setMapOverlay: (request: Parameters<typeof worldView.setMapOverlay>[0]) =>
			worldView.setMapOverlay(request)
	};
}

/** Map the action-shaped world library model onto the generated WorldService. */ function createWorldService(
	library: DemoWorldLibraryService
) {
	return {
		async listWorldEntries(request: ListWorldEntriesRequest) {
			const query = request.query.trim().toLowerCase();
			const edition = request.edition.trim().toLowerCase();
			const entries = library.seed.entries.filter((entry) => {
				if (edition && entry.edition.toLowerCase() !== edition) return false;
				if (query && !entry.name.toLowerCase().includes(query)) return false;
				return true;
			});
			return create(ListWorldEntriesResponseSchema, { entries });
		},

		async getWorldEntry(request: GetWorldEntryRequest) {
			const entry = library.seed.entries.find((candidate) => candidate.id === request.worldEntryId);
			return create(GetWorldEntryResponseSchema, { entry });
		},

		async listRevisions(request: ListRevisionsRequest) {
			const revisions = await library.listRevisions(request.worldEntryId);
			return create(ListRevisionsResponseSchema, { revisions });
		},

		async getRevision(request: GetRevisionRequest) {
			const revision = await library.getRevision(request.revisionId);
			return create(GetRevisionResponseSchema, { revision });
		},

		async listBindings(request: ListBindingsRequest) {
			const bindings = library.seed.bindings.filter(
				(binding) =>
					(!request.serverId || binding.serverId === request.serverId) &&
					(!request.revisionId || binding.revisionId === request.revisionId)
			);
			return create(ListBindingsResponseSchema, { bindings });
		},

		async getBinding(request: GetBindingRequest) {
			const binding = library.seed.bindings.find(
				(candidate) =>
					candidate.serverId === request.serverId &&
					(!request.levelName || candidate.levelName === request.levelName)
			);
			return create(GetBindingResponseSchema, { binding });
		},

		async listImportJobs(request: ListImportJobsRequest) {
			const jobs = library.seed.importJobs.filter(
				(job) => !request.worldEntryId || job.worldEntryId === request.worldEntryId
			);
			const limited = request.limit > 0 ? jobs.slice(0, request.limit) : jobs;
			return create(ListImportJobsResponseSchema, { jobs: limited });
		},

		async getImportJob(request: GetImportJobRequest) {
			const job = library.seed.importJobs.find((candidate) => candidate.id === request.jobId);
			return create(GetImportJobResponseSchema, { job });
		},

		async importWorld(request: ImportWorldRequest) {
			const result = await library.importWorld({
				source: request.source as 'url' | 'upload' | 'backup',
				url: request.url,
				uploadId: request.uploadId,
				displayName: request.displayName,
				sourcePlatform: request.sourcePlatform,
				licenseAttestation: request.licenseAttestation,
				sha256Checksum: request.sha256Checksum,
				requestId: request.requestId
			});
			return create(ImportWorldResponseSchema, { job: result.job, revision: result.revision });
		},

		async checkCompatibility(request: CheckCompatibilityRequest) {
			const report = await library.checkCompatibility({
				revisionId: request.revisionId,
				serverId: request.serverId,
				targetMcVersion: request.targetMcVersion
			});
			return create(CheckCompatibilityResponseSchema, { report });
		},

		async bindWorld(request: BindWorldRequest) {
			// World binding publishes immediately and has no durable deferral, so
			// production normalises an empty window to 'now'. Only the deferred
			// windows are refused here instead of being cast through to the library.
			if (request.window !== 'now' && request.window !== '') {
				throw new ConnectError(
					'Binding a world on the next restart or while idle is not supported; world binding publishes immediately, so bind with window now.',
					Code.FailedPrecondition
				);
			}
			return create(
				BindWorldResponseSchema,
				await library.bindWorld({
					serverId: request.serverId,
					levelName: request.levelName,
					revisionId: request.revisionId,
					window: 'now',
					requestId: request.requestId
				})
			);
		},

		async unbindWorld(request: UnbindWorldRequest) {
			const result = await library.unbindWorld({
				serverId: request.serverId,
				levelName: request.levelName,
				requestId: request.requestId
			});
			return create(UnbindWorldResponseSchema, { removed: result.removed });
		},

		async resolveWorldOperation(request: ResolveWorldOperationRequest) {
			const result = await library.resolveWorldOperation({
				serverId: request.serverId,
				operationId: request.operationId,
				action: request.action as 'recover' | 'rollback',
				note: request.note
			});
			return create(ResolveWorldOperationResponseSchema, { outcome: result.outcome });
		},

		async getWorldConfigSchema(request: GetWorldConfigSchemaRequest) {
			const schema = await library.getWorldConfigSchema({
				edition: request.edition,
				mcVersion: request.mcVersion,
				modLoader: request.modLoader,
				dataVersion: request.dataVersion
			});
			return create(GetWorldConfigSchemaResponseSchema, { schema });
		},

		async previewWorldConfig(request: PreviewWorldConfigRequest) {
			const preview = await library.previewWorldConfig({
				edition: request.edition,
				mcVersion: request.mcVersion,
				modLoader: request.modLoader,
				dataVersion: request.dataVersion,
				values: request.values,
				preset: request.preset
			});
			return create(PreviewWorldConfigResponseSchema, { preview });
		},

		async createWorldFromConfig(request: CreateWorldFromConfigRequest) {
			const result = await library.createWorldFromConfig({
				name: request.name,
				edition: request.edition,
				mcVersion: request.mcVersion,
				modLoader: request.modLoader,
				dataVersion: request.dataVersion,
				values: request.values,
				preset: request.preset,
				licenseAttestation: request.licenseAttestation,
				requestId: request.requestId
			});
			return create(CreateWorldFromConfigResponseSchema, {
				entry: result.entry,
				revision: result.revision
			});
		},

		async searchWorldArtifacts(request: SearchWorldArtifactsRequest) {
			const result = await library.searchWorldArtifacts({
				provider: request.provider as 'modrinth' | 'curseforge',
				query: request.query,
				mcVersion: request.mcVersion,
				modLoader: request.modLoader,
				projectType: request.projectType,
				limit: request.limit,
				cursor: request.cursor
			});
			return create(SearchWorldArtifactsResponseSchema, result);
		},

		async getProviderCapabilities() {
			const providers = await library.getProviderCapabilities();
			return create(GetProviderCapabilitiesResponseSchema, { providers });
		}
	};
}

export function registerPublicDemoContent(runtime: PublicDemoRuntime): void {
	const bundle = getDemoContentBundle(runtime);
	const serverContent = getDemoServerContent(runtime);
	runtime.registerService(DatapackService, createDatapackService(bundle));
	runtime.registerService(ModBrowseService, createModBrowseService(bundle));
	runtime.registerService(WorldService, createWorldService(bundle.worldLibrary));
	runtime.registerService(WorldViewService, createWorldViewService(bundle));
	// Read-only server content. Every handler below is a list/read; mutations
	// remain absent and therefore resolve to Connect's typed Unimplemented.
	runtime.registerService(FileService, serverContent.files);
	runtime.registerService(BackupService, serverContent.backups);
	runtime.registerService(ActivityService, serverContent.activity);
	runtime.registerService(ModuleService, serverContent.modules);
	runtime.registerService(ModService, serverContent.mods);
	runtime.registerService(OperationService, serverContent.operations);

	if (registered.has(runtime)) return;
	registered.add(runtime);
	runtime.onReset(() => {
		bundle.reset();
		serverContent.reset();
	});
}
