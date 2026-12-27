// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// OSS-520 Studio adapter. Packwiz Studio's 30 control operations use generated
// `PackwizService` RPCs, while HTTP exceptions (multipart import/files,
// loader versions, export, raw `pack.toml`) remain on `/api/v1/packwiz/...`. Register both seams over the per-runtime demo store so
// every mutation reads back locally and nothing here contacts Modrinth,
// CurseForge or a real archive host. The generated ModpackService gets a
// deterministic disabled indexer/sync so `/modpacks` does not leak a transport
// refusal on load.
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	GetIndexerStatusResponseSchema,
	GetModpackFilesResponseSchema,
	ModpackFileSchema,
	ModpackService,
	type GetModpackFilesRequest
} from '$lib/proto/carbonpanel/v1/modpack_pb';
import {
	CheckUpdatesResponseSchema,
	ClonePackResponseSchema,
	CreatePackResponseSchema,
	DeletePackFileResponseSchema,
	DeletePackResponseSchema,
	GetPackResponseSchema,
	ListPackFilesResponseSchema,
	ListPacksResponseSchema,
	MigratePackResponseSchema,
	MigrationModItemSchema,
	MigrationReportSchema,
	PackFileInfoSchema,
	PackModSchema,
	PackSchema,
	PackSummarySchema,
	PackwizService,
	RefreshPackResponseSchema,
	SavePackFileResponseSchema,
	SetDatapackFolderResponseSchema,
	SetMcVersionResponseSchema,
	StaleModInfoSchema,
	StaleReportSchema,
	UpdatePackResponseSchema,
	type CheckUpdatesRequest,
	type ClonePackRequest,
	type CreatePackRequest,
	type DeletePackFileRequest,
	type DeletePackRequest,
	type GetPackRequest,
	type ListPackFilesRequest,
	type MigratePackRequest,
	type PackMod as ProtoPackMod,
	type RefreshPackRequest,
	type SavePackFileRequest,
	type SetDatapackFolderRequest,
	type SetMcVersionRequest,
	type UpdatePackRequest
} from '$lib/proto/carbonpanel/v1/packwiz_pb';
import { UploadService } from '$lib/proto/carbonpanel/v1/upload_pb';
import { DEMO_MODPACK_ID } from '../fleet/minecraft';
import type { PublicDemoRuntime } from '../runtime';
import type { DemoStudioMod, DemoStudioPack } from './fixtures';
import { DemoStudioStore, type DemoStudioPackSummary } from './store';

const stores = new WeakMap<PublicDemoRuntime, DemoStudioStore>();
const registered = new WeakSet<PublicDemoRuntime>();

const LOADER_VERSIONS: Readonly<Record<string, readonly string[]>> = Object.freeze({
	fabric: ['0.16.10', '0.16.9', 'latest'],
	neoforge: ['21.4.121', '21.1.84', 'latest'],
	forge: ['50.1.0', 'latest'],
	quilt: ['0.27.0', 'latest']
});

function json(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: {
			'content-type': 'application/json; charset=utf-8',
			'x-carbon-public-demo': 'local'
		}
	});
}

function demoError(status: number, message: string): Response {
	return json({ error: { code: 'public_demo_unavailable', message } }, status);
}

/**
 * Studio mutations that need a provider, a remote archive or a real Minecraft
 * server cannot be simulated honestly. They are refused before any model or
 * provider call so the UI never hears a generic transport 501 or a success.
 */
function demoActionRefusal(message: string): Response {
	return demoError(400, message);
}

function text(body: string, status = 200): Response {
	return new Response(body, {
		status,
		headers: {
			'content-type': 'text/plain; charset=utf-8',
			'x-carbon-public-demo': 'local'
		}
	});
}

function packOr404(
	store: DemoStudioStore,
	id: string
): { pack: DemoStudioPack } | { response: Response } {
	const pack = store.get(id);
	return pack
		? { pack }
		: { response: demoError(404, 'This modpack is not available in the public demo.') };
}

async function readJsonObject(request: Request): Promise<Record<string, unknown> | null> {
	try {
		const value = (await request.json()) as unknown;
		if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
		return value as Record<string, unknown>;
	} catch {
		return null;
	}
}

function stringField(body: Record<string, unknown>, key: string): string {
	const value = body[key];
	return typeof value === 'string' ? value : '';
}

function readBack(store: DemoStudioStore, id: string, status = 200): Response {
	const pack = store.get(id);
	if (!pack) return demoError(500, 'The demo could not read back the saved modpack.');
	return json(pack, status);
}

const MISSING_PACK_MESSAGE = 'This modpack is not available in the public demo.';
const ADD_MOD_REFUSAL_MESSAGE = 'Adding mods to a Studio pack is not available in the public demo.';
const MOD_REFUSAL_MESSAGE = 'Changing mods in a Studio pack is not available in the public demo.';
const CONTENT_REFUSAL_MESSAGE =
	'Adding or changing datapacks, resource packs and shaders is not available in the public demo.';
const UPDATE_APPLY_REFUSAL_MESSAGE =
	'Applying content updates is not available in the public demo.';
const EXTERNAL_SEARCH_REFUSAL_MESSAGE =
	'Searching external content providers is not available in the public demo.';

function toProtoPackSummary(entry: DemoStudioPackSummary) {
	return create(PackSummarySchema, {
		id: entry.id,
		name: entry.name,
		author: entry.author,
		version: entry.version,
		mcVersion: entry.mc_version,
		modLoader: entry.mod_loader,
		loaderVersion: entry.loader_version,
		modCount: entry.mod_count,
		updatedAt: entry.updated_at
	});
}

function toProtoPackMod(mod: DemoStudioMod) {
	return create(PackModSchema, {
		slug: mod.slug,
		name: mod.name,
		fileName: mod.file_name,
		side: mod.side,
		platform: mod.platform,
		projectId: mod.project_id,
		versionId: mod.version_id,
		downloadUrl: mod.download_url,
		fileSize: 0n,
		pinned: mod.pinned ?? false,
		optional: mod.optional ?? false
	});
}

function toProtoPack(pack: DemoStudioPack) {
	return create(PackSchema, {
		id: pack.id,
		name: pack.name,
		author: pack.author,
		version: pack.version,
		mcVersion: pack.mc_version,
		modLoader: pack.mod_loader,
		loaderVersion: pack.loader_version,
		updatedAt: pack.updated_at,
		mods: pack.mods.map(toProtoPackMod),
		datapacks: pack.datapacks.map(toProtoPackMod),
		resourcepacks: pack.resourcepacks.map(toProtoPackMod),
		shaderpacks: pack.shaderpacks.map(toProtoPackMod),
		datapackFolder: pack.datapack_folder ?? '',
		options: pack.options ? JSON.stringify(pack.options) : ''
	});
}

function parseDemoOptions(raw: string): Record<string, unknown> | undefined {
	if (!raw) return undefined;
	let parsed: unknown;
	try {
		parsed = JSON.parse(raw);
	} catch {
		throw new ConnectError('Pack options could not be parsed as JSON.', Code.InvalidArgument);
	}
	if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
		throw new ConnectError('Pack options must be a JSON object.', Code.InvalidArgument);
	}
	return parsed as Record<string, unknown>;
}

function toDemoStudioMod(mod: ProtoPackMod): DemoStudioMod {
	const side = mod.side === 'client' || mod.side === 'server' ? mod.side : 'both';
	return {
		slug: mod.slug,
		name: mod.name,
		file_name: mod.fileName,
		side,
		platform: mod.platform,
		project_id: mod.projectId,
		version_id: mod.versionId,
		download_url: mod.downloadUrl,
		pinned: mod.pinned,
		optional: mod.optional
	};
}

function isVersionTracked(mod: DemoStudioMod): boolean {
	if (mod.platform === 'curseforge') return true;
	if (mod.platform === 'modrinth') return mod.project_id !== '';
	return false;
}

function buildDemoStaleReport(pack: DemoStudioPack, targetMc: string) {
	const staleMods =
		pack.mc_version === targetMc
			? []
			: pack.mods.filter(isVersionTracked).map((mod) =>
					create(StaleModInfoSchema, {
						slug: mod.slug,
						name: mod.name,
						platform: mod.platform,
						currentVersionId: mod.version_id,
						reason: 'mc_version_changed'
					})
				);
	return create(StaleReportSchema, {
		packId: pack.id,
		previousMc: pack.mc_version,
		newMc: targetMc,
		staleMods,
		staleCount: staleMods.length
	});
}

function buildDemoMigrationReport(pack: DemoStudioPack, targetMc: string, targetLoader: string) {
	return create(MigrationReportSchema, {
		packId: pack.id,
		currentMc: pack.mc_version,
		currentLoader: pack.mod_loader,
		targetMc,
		targetLoader,
		totalMods: pack.mods.length,
		compatibleCount: pack.mods.length,
		incompatibleCount: 0,
		mods: pack.mods.map((mod) =>
			create(MigrationModItemSchema, {
				slug: mod.slug,
				name: mod.name,
				platform: mod.platform,
				currentVersionId: mod.version_id,
				compatible: true
			})
		)
	});
}

function isValidDemoFolder(folder: string): boolean {
	if (!folder || folder.startsWith('/') || folder.startsWith('\\') || folder.includes('\0')) {
		return false;
	}
	const parts = folder.split(/[/\\]+/);
	return parts.every((part) => part !== '' && part !== '.' && part !== '..');
}

export function getDemoStudioStore(runtime: PublicDemoRuntime): DemoStudioStore {
	let store = stores.get(runtime);
	if (!store) {
		store = new DemoStudioStore();
		stores.set(runtime, store);
	}
	return store;
}

export function registerPublicDemoStudio(runtime: PublicDemoRuntime): void {
	const store = getDemoStudioStore(runtime);

	runtime.registerRestHandler(
		'GET',
		'/api/v1/packwiz/loaders/:loader/versions',
		({ params, request }) => {
			const loader = params.loader.toLowerCase();
			const gameVersion = new URL(request.url).searchParams.get('game_version') ?? '';
			return json({
				loader,
				game_version: gameVersion,
				versions: [...(LOADER_VERSIONS[loader] ?? ['latest'])]
			});
		}
	);

	runtime.registerRestHandler('GET', '/api/v1/packwiz/packs', () => {
		return json({ packs: store.list() });
	});

	runtime.registerRestHandler('POST', '/api/v1/packwiz/packs', async ({ request }) => {
		const body = await readJsonObject(request);
		if (!body) return demoError(400, 'Enter a modpack name to create a demo project.');
		const name = stringField(body, 'name').trim();
		if (!name) return demoError(400, 'Enter a modpack name to create a demo project.');

		const created = store.create({
			name,
			author: stringField(body, 'author'),
			version: stringField(body, 'version'),
			mc_version: stringField(body, 'mc_version'),
			mod_loader: stringField(body, 'mod_loader'),
			loader_version: stringField(body, 'loader_version')
		});
		return readBack(store, created.id, 201);
	});

	runtime.registerRestHandler('POST', '/api/v1/packwiz/packs/import', async ({ request }) => {
		const contentType = request.headers.get('content-type') ?? '';
		if (!contentType.toLowerCase().includes('multipart/form-data')) {
			return demoError(400, 'Choose a modpack archive to import in the public demo.');
		}
		let form: FormData;
		try {
			form = await request.formData();
		} catch {
			return demoError(400, 'Choose a modpack archive to import in the public demo.');
		}
		const upload = form.get('file');
		const fileName =
			upload && typeof upload === 'object' && 'name' in upload ? String(upload.name) : '';
		if (!fileName) {
			return demoError(400, 'Choose a modpack archive to import in the public demo.');
		}
		const override = form.get('name');
		const imported = store.importPack(typeof override === 'string' ? override : '', fileName);
		return json(store.get(imported.id) ?? imported, 201);
	});

	runtime.registerRestHandler('GET', '/api/v1/packwiz/packs/:id', ({ params }) => {
		const result = packOr404(store, params.id);
		return 'response' in result ? result.response : json(result.pack);
	});

	runtime.registerRestHandler('PUT', '/api/v1/packwiz/packs/:id', async ({ params, request }) => {
		if (!store.has(params.id)) {
			return demoError(404, 'This modpack is not available in the public demo.');
		}
		const body = await readJsonObject(request);
		if (!body) return demoError(400, 'The demo could not read the modpack settings.');
		const updated = store.update(params.id, body as Partial<DemoStudioPack>);
		if (!updated) return demoError(404, 'This modpack is not available in the public demo.');
		// Read-back is the success condition; only then acknowledge the save.
		if (!store.get(params.id)) {
			return demoError(500, 'The demo could not read back the saved modpack.');
		}
		return json({ success: true });
	});

	runtime.registerRestHandler('DELETE', '/api/v1/packwiz/packs/:id', ({ params }) => {
		if (!store.remove(params.id)) {
			return demoError(404, 'This modpack is not available in the public demo.');
		}
		return json({ success: true });
	});

	runtime.registerRestHandler(
		'POST',
		'/api/v1/packwiz/packs/:id/clone',
		async ({ params, request }) => {
			if (!store.has(params.id)) {
				return demoError(404, 'This modpack is not available in the public demo.');
			}
			const body = (await readJsonObject(request)) ?? {};
			const name = stringField(body, 'name');
			const cloned = store.clonePack(params.id, name || undefined);
			if (!cloned) return demoError(404, 'This modpack is not available in the public demo.');
			return json(store.get(cloned.id) ?? cloned, 201);
		}
	);

	runtime.registerRestHandler('GET', '/api/v1/packwiz/packs/:id/files', ({ params }) => {
		const result = packOr404(store, params.id);
		if ('response' in result) return result.response;
		return json({ files: store.files(params.id) });
	});

	runtime.registerRestHandler(
		'POST',
		'/api/v1/packwiz/packs/:id/files',
		async ({ params, request }) => {
			if (!store.has(params.id)) {
				return demoError(404, 'This modpack is not available in the public demo.');
			}
			const body = await readJsonObject(request);
			const path = body ? stringField(body, 'path').trim() : '';
			if (!body || !path) return demoError(400, 'Enter a file path to save an override.');
			const content = stringField(body, 'content');
			const saved = store.saveFile(params.id, path, content);
			if (!saved) return demoError(404, 'This modpack is not available in the public demo.');
			if (!store.files(params.id).some((file) => file.path === path)) {
				return demoError(500, 'The demo could not read back the saved override.');
			}
			return json({ success: true });
		}
	);

	runtime.registerRestHandler(
		'DELETE',
		'/api/v1/packwiz/packs/:id/files',
		({ params, request }) => {
			if (!store.has(params.id)) {
				return demoError(404, 'This modpack is not available in the public demo.');
			}
			const path = new URL(request.url).searchParams.get('path')?.trim() ?? '';
			if (!path) return demoError(400, 'Choose an override file to delete.');
			// Read-back is the success condition: a missing path must not be
			// acknowledged as a delete that never happened.
			if (!store.deleteFile(params.id, path)) {
				return demoError(404, 'That override file is not available in the public demo.');
			}
			return json({ success: true });
		}
	);

	runtime.registerRestHandler('GET', '/api/v1/packwiz/packs/:id/updates', ({ params }) => {
		const result = packOr404(store, params.id);
		if ('response' in result) return result.response;
		return json({ updates: [] });
	});

	runtime.registerRestHandler('POST', '/api/v1/packwiz/packs/:id/refresh', ({ params }) => {
		if (!store.update(params.id, {})) {
			return demoError(404, 'This modpack is not available in the public demo.');
		}
		return readBack(store, params.id);
	});

	runtime.registerRestHandler(
		'POST',
		'/api/v1/packwiz/packs/:id/migrate',
		async ({ params, request }) => {
			const result = packOr404(store, params.id);
			if ('response' in result) return result.response;
			const body = (await readJsonObject(request)) ?? {};
			const targetMc = stringField(body, 'target_mc') || result.pack.mc_version;
			const targetLoader = stringField(body, 'target_loader') || result.pack.mod_loader;
			const apply = body.apply === true;
			let committed = result.pack;
			if (apply) {
				store.update(params.id, {
					mc_version: targetMc,
					mod_loader: targetLoader,
					loader_version: 'latest'
				});
				// The applied response must describe what the store now holds, not
				// the pre-update snapshot it was computed from.
				const stored = store.get(params.id);
				if (!stored) return demoError(500, 'The demo could not read back the migrated modpack.');
				committed = stored;
			}
			const report = {
				pack_id: committed.id,
				current_mc: committed.mc_version,
				current_loader: committed.mod_loader,
				target_mc: targetMc,
				target_loader: targetLoader,
				total_mods: committed.mods.length,
				compatible_count: committed.mods.length,
				incompatible_count: 0,
				mods: committed.mods.map((mod) => ({
					slug: mod.slug,
					name: mod.name,
					platform: mod.platform,
					current_version_id: mod.version_id,
					compatible: true
				}))
			};
			return json(report);
		}
	);

	runtime.registerRestHandler('GET', '/api/v1/packwiz/:id/pack.toml', ({ params }) => {
		const toml = store.rawToml(params.id);
		return toml === undefined
			? demoError(404, 'This modpack is not available in the public demo.')
			: text(toml);
	});

	// Explicit refusals for Studio actions that cannot run honestly in a
	// browser-only demo. They use the dialog's own message shape so a visitor
	// sees one sentence instead of a transport status.
	runtime.registerRestHandler('GET', '/api/v1/packwiz/packs/:id/export/:format', () => {
		return text('Pack exports are not available in the public demo.', 400);
	});

	runtime.registerRestHandler('POST', '/api/v1/packwiz/packs/:id/deploy', () => {
		return json(
			{
				success: false,
				message: 'Deploying a modpack to a server is not available in the public demo.'
			},
			400
		);
	});

	// Interactive Studio mod and datapack mutations need a real provider,
	// archive host or server. Refuse each UI-called path with one sentence and
	// leave the stored pack untouched; none of these may report success.
	const modRefusal = () => demoActionRefusal(MOD_REFUSAL_MESSAGE);
	const addModRefusal = () => demoActionRefusal(ADD_MOD_REFUSAL_MESSAGE);
	const contentRefusal = () => demoActionRefusal(CONTENT_REFUSAL_MESSAGE);
	const updateRefusal = () => demoActionRefusal(UPDATE_APPLY_REFUSAL_MESSAGE);
	for (const [method, path] of [
		['POST', '/api/v1/packwiz/packs/:id/mods'],
		['POST', '/api/v1/packwiz/packs/:id/mods/url']
	] as const) {
		runtime.registerRestHandler(method, path, addModRefusal);
	}
	for (const [method, path] of [
		['POST', '/api/v1/packwiz/packs/:id/mods/batch'],
		['PATCH', '/api/v1/packwiz/packs/:id/mods/:slug'],
		['DELETE', '/api/v1/packwiz/packs/:id/mods/:slug']
	] as const) {
		runtime.registerRestHandler(method, path, modRefusal);
	}
	runtime.registerRestHandler(
		'PUT',
		'/api/v1/packwiz/packs/:id/datapack-folder',
		async ({ params, request }) => {
			if (!store.has(params.id)) return demoError(404, MISSING_PACK_MESSAGE);
			const body = await readJsonObject(request);
			if (!body) return demoError(400, 'Enter a valid pack-relative datapack folder.');
			const folder = stringField(body, 'folder').trim();
			if (!isValidDemoFolder(folder)) {
				return demoError(400, 'Enter a valid pack-relative datapack folder.');
			}
			if (!store.update(params.id, { datapack_folder: folder })) {
				return demoError(404, MISSING_PACK_MESSAGE);
			}
			return json({ success: true, folder });
		}
	);

	for (const [method, path] of [
		['POST', '/api/v1/packwiz/packs/:id/datapacks'],
		['POST', '/api/v1/packwiz/packs/:id/datapacks/upload'],
		['POST', '/api/v1/packwiz/packs/:id/content'],
		['POST', '/api/v1/packwiz/packs/:id/content/url'],
		['POST', '/api/v1/packwiz/packs/:id/content/upload'],
		['PATCH', '/api/v1/packwiz/packs/:id/content/:kind/:slug'],
		['DELETE', '/api/v1/packwiz/packs/:id/content/:kind/:slug']
	] as const) {
		runtime.registerRestHandler(method, path, contentRefusal);
	}
	runtime.registerRestHandler('POST', '/api/v1/packwiz/packs/:id/updates', updateRefusal);
	for (const path of [
		'/api/v1/packwiz/packs/:id/content/search',
		'/api/v1/packwiz/packs/:id/content/versions'
	] as const) {
		runtime.registerRestHandler('GET', path, () =>
			demoActionRefusal(EXTERNAL_SEARCH_REFUSAL_MESSAGE)
		);
	}

	// The Studio upload pre-step is a Connect call (`UploadService.InitUpload`)
	// that runs before any archive bytes are sent. Leaving it unregistered made
	// Connect answer with a raw `[unimplemented]` sentence. Refuse it here, at
	// the first call, so the client shows one demo sentence and never starts the
	// XHR transfer or reaches a provider/import path.
	const uploadRefusal = () => {
		throw new ConnectError(
			'Uploading archives is not available in the public demo.',
			Code.FailedPrecondition
		);
	};
	runtime.registerService(UploadService, {
		initUpload: uploadRefusal,
		getUploadStatus: uploadRefusal,
		uploadChunk: uploadRefusal,
		cancelUpload: uploadRefusal
	});

	// Generated PackwizService contract used by Studio list/detail and mod
	// management (OSS-337). Local pack lifecycle operations read back from the
	// per-runtime store; provider-backed mod mutations stay explicit refusals.
	runtime.registerService(PackwizService, {
		listPacks() {
			return create(ListPacksResponseSchema, {
				packs: store.list().map(toProtoPackSummary)
			});
		},
		getPack(request: GetPackRequest) {
			const pack = store.get(request.packId);
			if (!pack) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			return create(GetPackResponseSchema, { pack: toProtoPack(pack) });
		},
		clonePack(request: ClonePackRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const cloned = store.clonePack(request.packId, request.name || undefined);
			if (!cloned) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			return create(ClonePackResponseSchema, { pack: toProtoPack(store.get(cloned.id) ?? cloned) });
		},
		refreshPack(request: RefreshPackRequest) {
			if (!store.update(request.packId, {})) {
				throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			}
			return create(RefreshPackResponseSchema, {
				success: true,
				message: 'Pack re-indexed and refreshed successfully'
			});
		},
		checkUpdates(request: CheckUpdatesRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			return create(CheckUpdatesResponseSchema, { updates: [] });
		},
		deletePack(request: DeletePackRequest) {
			if (!store.remove(request.packId)) {
				throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			}
			return create(DeletePackResponseSchema, { success: true });
		},
		addPackMod() {
			throw new ConnectError(ADD_MOD_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		addUrlMod() {
			throw new ConnectError(ADD_MOD_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		updatePackMod() {
			throw new ConnectError(MOD_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		deletePackMod() {
			throw new ConnectError(MOD_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		batchPackMods() {
			throw new ConnectError(MOD_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		createPack(request: CreatePackRequest) {
			const input = request.pack;
			const name = input?.name.trim() ?? '';
			if (!name) {
				throw new ConnectError(
					'Enter a modpack name to create a demo project.',
					Code.InvalidArgument
				);
			}
			const options = parseDemoOptions(input?.options ?? '');
			const created = store.create({
				name,
				author: input?.author ?? '',
				version: input?.version ?? '',
				mc_version: input?.mcVersion ?? '',
				mod_loader: input?.modLoader ?? '',
				loader_version: input?.loaderVersion ?? '',
				options
			});
			const stored = store.get(created.id);
			if (!stored) {
				throw new ConnectError('The demo could not read back the saved modpack.', Code.Internal);
			}
			return create(CreatePackResponseSchema, { pack: toProtoPack(stored) });
		},
		updatePack(request: UpdatePackRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const input = request.pack;
			if (!input) {
				throw new ConnectError(
					'The demo could not read the modpack settings.',
					Code.InvalidArgument
				);
			}
			const options = parseDemoOptions(input.options);
			const updated = store.update(request.packId, {
				name: input.name,
				author: input.author,
				version: input.version,
				mc_version: input.mcVersion,
				mod_loader: input.modLoader,
				loader_version: input.loaderVersion,
				mods: input.mods.map(toDemoStudioMod),
				datapacks: input.datapacks.map(toDemoStudioMod),
				resourcepacks: input.resourcepacks.map(toDemoStudioMod),
				shaderpacks: input.shaderpacks.map(toDemoStudioMod),
				...(input.datapackFolder ? { datapack_folder: input.datapackFolder } : {}),
				options
			});
			if (!updated) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			if (!store.get(request.packId)) {
				throw new ConnectError('The demo could not read back the saved modpack.', Code.Internal);
			}
			return create(UpdatePackResponseSchema, { success: true });
		},
		setDatapackFolder(request: SetDatapackFolderRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const folder = request.folder.trim();
			if (!isValidDemoFolder(folder)) {
				throw new ConnectError(
					'Enter a valid pack-relative datapack folder.',
					Code.InvalidArgument
				);
			}
			if (!store.update(request.packId, { datapack_folder: folder })) {
				throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			}
			return create(SetDatapackFolderResponseSchema, { success: true, folder });
		},
		setMcVersion(request: SetMcVersionRequest) {
			const pack = store.get(request.packId);
			if (!pack) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const targetMc = request.targetMc.trim();
			if (!targetMc) {
				throw new ConnectError('target_mc is required', Code.InvalidArgument);
			}
			const stale = buildDemoStaleReport(pack, targetMc);
			if (!request.apply) {
				return create(SetMcVersionResponseSchema, { stale });
			}
			store.update(request.packId, { mc_version: targetMc });
			const stored = store.get(request.packId);
			if (!stored) {
				throw new ConnectError('The demo could not read back the updated modpack.', Code.Internal);
			}
			const migration = buildDemoMigrationReport(stored, targetMc, stored.mod_loader);
			return create(SetMcVersionResponseSchema, { stale, migration });
		},
		migratePack(request: MigratePackRequest) {
			const pack = store.get(request.packId);
			if (!pack) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const targetMc = request.targetMc.trim();
			if (!targetMc) {
				throw new ConnectError('target_mc is required', Code.InvalidArgument);
			}
			const targetLoader = request.targetLoader.trim() || 'fabric';
			let committed = pack;
			if (request.apply) {
				store.update(request.packId, {
					mc_version: targetMc,
					mod_loader: targetLoader,
					loader_version: 'latest'
				});
				const stored = store.get(request.packId);
				if (!stored) {
					throw new ConnectError(
						'The demo could not read back the migrated modpack.',
						Code.Internal
					);
				}
				committed = stored;
			}
			return create(MigratePackResponseSchema, {
				report: buildDemoMigrationReport(committed, targetMc, targetLoader)
			});
		},
		applyUpdates() {
			throw new ConnectError(UPDATE_APPLY_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		listPackFiles(request: ListPackFilesRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			return create(ListPackFilesResponseSchema, {
				files: store.files(request.packId).map((file) =>
					create(PackFileInfoSchema, {
						path: file.path,
						size: BigInt(file.size),
						modTime: file.mod_time,
						category: file.category
					})
				)
			});
		},
		savePackFile(request: SavePackFileRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const path = request.path.trim();
			if (!path) {
				throw new ConnectError('Enter a file path to save an override.', Code.InvalidArgument);
			}
			const saved = store.saveFile(request.packId, path, request.content);
			if (!saved) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			if (!store.files(request.packId).some((file) => file.path === path)) {
				throw new ConnectError('The demo could not read back the saved override.', Code.Internal);
			}
			return create(SavePackFileResponseSchema, { success: true, path });
		},
		deletePackFile(request: DeletePackFileRequest) {
			if (!store.has(request.packId)) throw new ConnectError(MISSING_PACK_MESSAGE, Code.NotFound);
			const path = request.path.trim();
			if (!path) {
				throw new ConnectError('Choose an override file to delete.', Code.InvalidArgument);
			}
			if (!store.deleteFile(request.packId, path)) {
				throw new ConnectError(
					'That override file is not available in the public demo.',
					Code.NotFound
				);
			}
			return create(DeletePackFileResponseSchema, { success: true });
		},
		searchContent() {
			throw new ConnectError(EXTERNAL_SEARCH_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		listContentVersions() {
			throw new ConnectError(EXTERNAL_SEARCH_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		addContent() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		addContentUrl() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		updateContent() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		deleteContent() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		uploadContent() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		addDatapack() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		uploadDatapack() {
			throw new ConnectError(CONTENT_REFUSAL_MESSAGE, Code.FailedPrecondition);
		},
		deployPack() {
			throw new ConnectError(
				'Deploying a modpack to a server is not available in the public demo.',
				Code.FailedPrecondition
			);
		}
	});

	runtime.registerService(ModpackService, {
		getIndexerStatus() {
			return create(GetIndexerStatusResponseSchema, {
				// The demo serves its own synthetic local library. External indexers
				// stay visibly unconfigured, so the single pack is deliberately not
				// attributed to any of them.
				indexersAvailable: { modrinth: false, fuego: false },
				totalModpacks: 1,
				modpacksByIndexer: {}
			});
		},
		getModpackFiles(request: GetModpackFilesRequest) {
			// `ModpackDetails` loads this on every open. The demo library is local
			// and has no downloaded archives, so the synthetic preset answers with
			// an empty list instead of letting Connect report the method missing.
			// Studio override files saved in this tab are mapped as real entries.
			const files = store.files(request.id).map((file, sortIndex) =>
				create(ModpackFileSchema, {
					id: `${request.id}:${file.path}`,
					modpackId: request.id,
					displayName: file.path,
					fileName: file.path.split('/').pop() || file.path,
					fileLength: BigInt(file.size),
					gameVersions: [],
					sortIndex,
					sha256: ''
				})
			);
			if (store.has(request.id) || request.id === DEMO_MODPACK_ID) {
				return create(GetModpackFilesResponseSchema, { files });
			}
			throw new ConnectError('This modpack is not available in the public demo.', Code.NotFound);
		},
		syncModpacks() {
			// No provider is contacted and the synthetic library does not change,
			// so this cannot report a successful sync.
			throw new ConnectError(
				'External catalog sync is disabled in the public demo.',
				Code.FailedPrecondition
			);
		}
	});

	if (registered.has(runtime)) return;
	registered.add(runtime);
	runtime.onReset(() => getDemoStudioStore(runtime).reset());
}
