// SPDX-License-Identifier: MPL-2.0

/**
 * Read-only server content surfaces for the public demo.
 *
 * Only list/read methods are exposed. Every mutation (upload, save, delete,
 * rename, backup create/restore/delete, module start/stop/create, mod install
 * or removal) stays out of the registration so Connect answers it with a typed
 * Unimplemented error. No handler can report a mutation success.
 */

import { clone, create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	ListActivityLogsResponseSchema,
	type ListActivityLogsRequest,
	type ListActivityLogsResponse
} from '$lib/proto/carbonpanel/v1/activity_pb';
import {
	ListBackupsResponseSchema,
	type ListBackupsRequest,
	type ListBackupsResponse
} from '$lib/proto/carbonpanel/v1/backup_pb';
import {
	FileInfoSchema,
	GetFileResponseSchema,
	ListFilesResponseSchema,
	type FileInfo,
	type GetFileRequest,
	type GetFileResponse,
	type ListFilesRequest,
	type ListFilesResponse
} from '$lib/proto/carbonpanel/v1/file_pb';
import {
	GetResolvedAliasesResponseSchema,
	ListModuleTemplatesResponseSchema,
	ListModulesResponseSchema,
	ModuleTemplateSchema,
	type GetResolvedAliasesRequest,
	type GetResolvedAliasesResponse,
	type ListModuleTemplatesRequest,
	type ListModuleTemplatesResponse,
	type ListModulesRequest,
	type ListModulesResponse,
	type ModuleTemplate
} from '$lib/proto/carbonpanel/v1/module_pb';
import {
	ListModsResponseSchema,
	type ListModsRequest,
	type ListModsResponse
} from '$lib/proto/carbonpanel/v1/mod_pb';
import {
	ListOperationsResponseSchema,
	type ListOperationsRequest,
	type ListOperationsResponse
} from '$lib/proto/carbonpanel/v1/operation_pb';
import { MemoryDemoFileStore } from './file-store';
import {
	DEMO_CONTENT_SERVER_IDS,
	DEMO_SERVER_CONTENT_EPOCH_SECONDS,
	DEMO_SERVER_NAMES,
	cloneDemoModuleTemplates,
	demoActivity,
	demoBackups,
	demoMods,
	demoModuleById,
	demoModules,
	demoOperations,
	isDemoContentServer,
	seedDemoServerFiles,
	type DemoContentServerId
} from './fixtures/server-content';

function notFound(message = 'Demo server not found.'): ConnectError {
	return new ConnectError(message, Code.NotFound);
}

// `MemoryDemoFileStore` reports path rejection and absence as plain Error
// messages. Only those become NotFound; anything else is a real read failure.
const DEMO_PATH_ERROR_MESSAGES = new Set([
	'Invalid path',
	'File not found',
	'Path not found',
	'Not a directory'
]);

function isDemoPathError(error: unknown): boolean {
	return error instanceof Error && DEMO_PATH_ERROR_MESSAGES.has(error.message);
}

function requireServer(serverId: string): DemoContentServerId {
	if (!isDemoContentServer(serverId)) throw notFound();
	return serverId;
}

function listPath(path: string): string {
	if (!path) return '/';
	return path.startsWith('/') ? path : `/${path}`;
}

function fileNode(store: MemoryDemoFileStore, info: FileInfo, tree: boolean): FileInfo {
	return create(FileInfoSchema, {
		name: info.name,
		path: info.path,
		isDir: info.isDir,
		size: info.size,
		modified: info.modified,
		isEditable: info.isEditable,
		children:
			tree && info.isDir ? store.list(info.path).map((child) => fileNode(store, child, tree)) : []
	});
}

function mimeType(path: string): string {
	switch (path.toLowerCase().split('.').pop() ?? '') {
		case 'json':
			return 'application/json';
		case 'properties':
		case 'toml':
		case 'yml':
		case 'yaml':
		case 'txt':
		case 'log':
			return 'text/plain';
		case 'jar':
			return 'application/java-archive';
		case 'svg':
			return 'image/svg+xml';
		default:
			return 'application/octet-stream';
	}
}

export interface DemoFileServiceHandlers {
	listFiles(request: ListFilesRequest): ListFilesResponse;
	getFile(request: GetFileRequest): GetFileResponse;
}

export interface DemoBackupServiceHandlers {
	listBackups(request: ListBackupsRequest): ListBackupsResponse;
}

export interface DemoActivityServiceHandlers {
	listActivityLogs(request: ListActivityLogsRequest): ListActivityLogsResponse;
}

export interface DemoModuleServiceHandlers {
	listModuleTemplates(request: ListModuleTemplatesRequest): ListModuleTemplatesResponse;
	listModules(request: ListModulesRequest): ListModulesResponse;
	getResolvedAliases(request: GetResolvedAliasesRequest): GetResolvedAliasesResponse;
}

export interface DemoModServiceHandlers {
	listMods(request: ListModsRequest): ListModsResponse;
}

export interface DemoOperationServiceHandlers {
	listOperations(request: ListOperationsRequest): ListOperationsResponse;
}

export interface DemoServerContent {
	files: DemoFileServiceHandlers;
	backups: DemoBackupServiceHandlers;
	activity: DemoActivityServiceHandlers;
	modules: DemoModuleServiceHandlers;
	mods: DemoModServiceHandlers;
	operations: DemoOperationServiceHandlers;
	reset(): void;
}

export function createDemoServerContent(): DemoServerContent {
	const stores = new Map<DemoContentServerId, MemoryDemoFileStore>();
	// Templates are mutable protobuf messages. Keep a per-runtime seed so a
	// consumer that mutates a returned clone (or the internal copy) cannot leak
	// into another runtime, and reset restores the pristine graph.
	let moduleTemplates: ModuleTemplate[] = [];

	function reset(): void {
		stores.clear();
		for (const serverId of DEMO_CONTENT_SERVER_IDS) {
			const store = new MemoryDemoFileStore({
				clock: () => DEMO_SERVER_CONTENT_EPOCH_SECONDS,
				maxBytes: 8 * 1024 * 1024,
				maxFileBytes: 4 * 1024 * 1024,
				maxEntries: 256
			});
			seedDemoServerFiles(serverId, store);
			stores.set(serverId, store);
		}
		moduleTemplates = cloneDemoModuleTemplates();
	}

	function storeFor(serverId: string): MemoryDemoFileStore {
		const store = stores.get(requireServer(serverId));
		if (!store) throw notFound();
		return store;
	}

	reset();

	const files: DemoFileServiceHandlers = {
		listFiles(request) {
			const store = storeFor(request.serverId);
			const path = listPath(request.path);
			let entries;
			try {
				entries = store.list(path);
			} catch {
				throw new ConnectError('Demo file path not found.', Code.NotFound);
			}
			return create(ListFilesResponseSchema, {
				files: entries.map((entry) => fileNode(store, entry, request.tree))
			});
		},

		getFile(request) {
			const store = storeFor(request.serverId);
			try {
				const info = store.stat(request.path);
				if (!info || info.isDir) {
					throw new ConnectError('Demo file not found.', Code.NotFound);
				}
				return create(GetFileResponseSchema, {
					content: store.readBytes(request.path),
					mimeType: mimeType(request.path)
				});
			} catch (error) {
				if (error instanceof ConnectError) throw error;
				// Normalize only path rejection/traversal and absence to the same
				// NotFound as listFiles. An unexpected store failure must stay
				// Internal instead of masquerading as a missing file.
				if (isDemoPathError(error)) {
					throw new ConnectError('Demo file path not found.', Code.NotFound);
				}
				throw new ConnectError('Demo file could not be read.', Code.Internal);
			}
		}
	};

	const backups: DemoBackupServiceHandlers = {
		listBackups(request) {
			const serverId = requireServer(request.serverId);
			const all = demoBackups(serverId);
			const limit = request.limit > 0 ? request.limit : all.length;
			return create(ListBackupsResponseSchema, { backups: all.slice(0, limit) });
		}
	};

	const activity: DemoActivityServiceHandlers = {
		listActivityLogs(request) {
			const serverIds = request.serverId
				? [requireServer(request.serverId)]
				: [...DEMO_CONTENT_SERVER_IDS];
			let entries = serverIds
				.flatMap((serverId) => demoActivity(serverId))
				.sort((a, b) => Number((b.createdAt?.seconds ?? 0n) - (a.createdAt?.seconds ?? 0n)));
			if (request.actor) {
				const actor = request.actor.trim().toLowerCase();
				entries = entries.filter(
					(entry) =>
						entry.actorId.toLowerCase() === actor || entry.actorName.toLowerCase() === actor
				);
			}
			if (request.since) {
				const since = request.since.seconds;
				entries = entries.filter((entry) => (entry.createdAt?.seconds ?? 0n) >= since);
			}
			const limit = request.limit > 0 ? request.limit : entries.length;
			return create(ListActivityLogsResponseSchema, { entries: entries.slice(0, limit) });
		}
	};

	const modules: DemoModuleServiceHandlers = {
		listModuleTemplates(request) {
			let templates = moduleTemplates;
			if (request.type !== undefined) {
				templates = templates.filter((template) => template.type === request.type);
			}
			if (request.category) {
				const category = request.category.trim().toLowerCase();
				templates = templates.filter((template) => template.category.toLowerCase() === category);
			}
			return create(ListModuleTemplatesResponseSchema, {
				// Guarded seam: returned templates never alias `moduleTemplates`,
				// so a consumer mutation cannot leak into the next read.
				templates: templates.map((template) => clone(ModuleTemplateSchema, template))
			});
		},

		listModules(request) {
			let all;
			if (request.serverId) {
				all = demoModules(requireServer(request.serverId), moduleTemplates);
			} else {
				all = DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoModules(serverId, moduleTemplates));
			}
			const filtered = request.templateId
				? all.filter((module) => module.templateId === request.templateId)
				: all;
			return create(ListModulesResponseSchema, { modules: filtered });
		},

		getResolvedAliases(request) {
			const module = request.moduleId
				? demoModuleById(request.moduleId, moduleTemplates)
				: undefined;
			const serverId = request.serverId ?? module?.serverId ?? '';
			if (serverId) requireServer(serverId);
			return create(GetResolvedAliasesResponseSchema, {
				aliases: {
					'{{server.id}}': serverId,
					'{{server.name}}': isDemoContentServer(serverId) ? DEMO_SERVER_NAMES[serverId] : '',
					'{{module.id}}': module?.id ?? request.moduleId ?? ''
				}
			});
		}
	};

	const mods: DemoModServiceHandlers = {
		listMods(request) {
			return create(ListModsResponseSchema, { mods: demoMods(requireServer(request.serverId)) });
		}
	};

	const operations: DemoOperationServiceHandlers = {
		listOperations(request) {
			const all = request.serverId
				? demoOperations(requireServer(request.serverId))
				: DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoOperations(serverId));
			const filtered = request.outcome
				? all.filter((operation) => operation.outcome === request.outcome)
				: all;
			const limit = request.limit > 0 ? request.limit : filtered.length;
			const operationsPage = filtered.slice(0, limit);
			const countsByOutcome: Record<string, number> = {};
			for (const operation of operationsPage) {
				countsByOutcome[operation.outcome] = (countsByOutcome[operation.outcome] ?? 0) + 1;
			}
			return create(ListOperationsResponseSchema, {
				operations: operationsPage,
				countsByOutcome
			});
		}
	};

	return { files, backups, activity, modules, mods, operations, reset };
}
