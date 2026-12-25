// SPDX-License-Identifier: MPL-2.0

/**
 * Adapter contracts for the public demo content lane (OSS-520).
 *
 * These interfaces are the handoff seam for wiring deterministic demo fixtures
 * into the demo runtime. They intentionally model only the content, file and
 * world-view interactions owned by this lane; fleet, settings, auth and
 * production transport remain outside scope.
 */

import type {
	Datapack,
	DeleteDatapackRequest,
	DeleteDatapackResponse,
	InstallDatapackRequest,
	InstallDatapackResponse,
	InstalledDatapack,
	ListDatapacksRequest,
	ListDatapacksResponse,
	SearchDatapacksRequest,
	SearchDatapacksResponse,
	UploadDatapackRequest,
	UploadDatapackResponse
} from '$lib/proto/carbonpanel/v1/datapack_pb';
import type { FileInfo } from '$lib/proto/carbonpanel/v1/file_pb';
import type {
	BrowseModResult,
	GetModVersionsRequest,
	GetModVersionsResponse,
	InstallModsRequest,
	InstallModsResponse,
	SearchModsRequest,
	SearchModsResponse
} from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import type {
	Capability,
	ListCapabilitiesRequest,
	ListCapabilitiesResponse,
	ListMapOverlaysRequest,
	ListMapOverlaysResponse,
	ListWorldViewTargetsRequest,
	ListWorldViewTargetsResponse,
	GetWorldViewSessionRequest,
	GetWorldViewSessionResponse,
	GetWorldViewStatusRequest,
	GetWorldViewStatusResponse,
	MapOverlay,
	SetMapOverlayRequest,
	SetMapOverlayResponse,
	WorldViewTarget
} from '$lib/proto/carbonpanel/v1/worldview_pb';
import type { WorldLibraryActionRequests } from '$lib/features/world-library/actions';
import type {
	WorldBinding,
	WorldEntry,
	WorldImportJob,
	WorldRevision
} from '$lib/proto/carbonpanel/v1/world_pb';

export interface DemoCatalogState {
	datapacks: InstalledDatapack[];
	datapackCatalog: Datapack[];
	modResults: BrowseModResult[];
}

export interface DemoDatapackService {
	searchDatapacks(request: SearchDatapacksRequest): Promise<SearchDatapacksResponse>;
	installDatapack(request: InstallDatapackRequest): Promise<InstallDatapackResponse>;
	uploadDatapack(request: UploadDatapackRequest): Promise<UploadDatapackResponse>;
	listDatapacks(request: ListDatapacksRequest): Promise<ListDatapacksResponse>;
	deleteDatapack(request: DeleteDatapackRequest): Promise<DeleteDatapackResponse>;
}

export interface DemoModBrowseService {
	searchMods(request: SearchModsRequest): Promise<SearchModsResponse>;
	getModVersions(request: GetModVersionsRequest): Promise<GetModVersionsResponse>;
	installMods(request: InstallModsRequest): Promise<InstallModsResponse>;
}

export interface DemoWorldLibrarySeed {
	entries: WorldEntry[];
	revisions: Record<string, WorldRevision[]>;
	bindings: WorldBinding[];
	importJobs: WorldImportJob[];
}

export interface DemoWorldLibraryService extends WorldLibraryActionRequests {
	seed: DemoWorldLibrarySeed;
	reset(): void;
}

export interface DemoFileEntry {
	path: string;
	info: FileInfo;
	/** UTF-8 text content for editable text files; absent for binary fixtures. */
	text?: string;
	/** Bounded binary payload for synthetic/download fixtures. */
	bytes?: Uint8Array;
}

export interface DemoFileStore {
	list(path: string): FileInfo[];
	readText(path: string): string;
	writeText(path: string, content: string): FileInfo;
	writeBytes(path: string, bytes: Uint8Array, mime?: string): FileInfo;
	delete(path: string): void;
	mkdir(path: string): FileInfo;
	stat(path: string): FileInfo | undefined;
	reset(): void;
	/** Current in-memory bytes used by stored file payloads. */
	usedBytes(): number;
}

export interface DemoWorldViewSeed {
	targets: WorldViewTarget[];
	capabilitiesByTarget: Record<string, Capability[]>;
	overlaysByTarget: Record<string, MapOverlay[]>;
}

export interface DemoWorldViewService {
	listWorldViewTargets(request: ListWorldViewTargetsRequest): Promise<ListWorldViewTargetsResponse>;
	getWorldViewStatus(request: GetWorldViewStatusRequest): Promise<GetWorldViewStatusResponse>;
	getWorldViewSession(request: GetWorldViewSessionRequest): Promise<GetWorldViewSessionResponse>;
	listCapabilities(request: ListCapabilitiesRequest): Promise<ListCapabilitiesResponse>;
	listMapOverlays(request: ListMapOverlaysRequest): Promise<ListMapOverlaysResponse>;
	setMapOverlay(request: SetMapOverlayRequest): Promise<SetMapOverlayResponse>;
	reset(): void;
}

export interface DemoContentBundle {
	catalog: DemoDatapackService & DemoModBrowseService;
	worldLibrary: DemoWorldLibraryService;
	files: DemoFileStore;
	worldView: DemoWorldViewService;
	reset(): void;
}
