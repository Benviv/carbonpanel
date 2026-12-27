// SPDX-License-Identifier: MPL-2.0
// Focused contract for the OSS-520 Studio REST adapter: deterministic seed,
// create/import read-back, honest deep-link refusal, reset isolation and the
// deterministic disabled indexer. No provider or external URL is contacted.
import test from 'node:test';
import assert from 'node:assert/strict';
import { Code, ConnectError } from '@connectrpc/connect';
import { PublicDemoRuntime } from '../runtime';
import { DEMO_MODPACK_ID } from '../fleet/minecraft';
import { registerPublicDemoStudio } from './register';
import { DEFAULT_EXPORT_OPTIONS, downloadPackExport } from '../../features/modpacks/studio/export';
import { formatRpcError } from '../../api/rpc-error';

const SEED_IDS = ['sample', 'demo-studio-starter'];

function runtimeWithStudio(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoStudio(runtime);
	return runtime;
}

async function call(
	runtime: PublicDemoRuntime,
	method: string,
	path: string,
	init?: RequestInit
): Promise<Response> {
	const url = new URL(path, 'http://demo.local');
	const request = new Request(url, { method, ...(init ?? {}) });
	const response = await runtime.dispatchRest(method, url.pathname, request);
	assert.ok(response, `${method} ${path} has a demo handler`);
	return response;
}

async function packIds(runtime: PublicDemoRuntime): Promise<string[]> {
	const response = await call(runtime, 'GET', '/api/v1/packwiz/packs');
	assert.equal(response.status, 200);
	const body = (await response.json()) as { packs: Array<{ id: string }> };
	return body.packs.map((pack) => pack.id);
}

function strings(value: unknown): string[] {
	if (typeof value === 'string') return [value];
	if (Array.isArray(value)) return value.flatMap(strings);
	if (value && typeof value === 'object') {
		return Object.values(value as Record<string, unknown>).flatMap(strings);
	}
	return [];
}

function assertNoTransportText(body: unknown): void {
	const joined = strings(body).join(' ');
	assert.doesNotMatch(joined, /HTTP\s*\d{3}|\[unimplemented\]|not implemented/i);
}

test('list serves the deterministic Studio seed including the sample deep link', async () => {
	const runtime = runtimeWithStudio();
	const response = await call(runtime, 'GET', '/api/v1/packwiz/packs');
	assert.equal(response.status, 200);
	const body = (await response.json()) as {
		packs: Array<{
			id: string;
			name: string;
			mc_version: string;
			mod_loader: string;
			mod_count: number;
		}>;
	};
	assert.deepEqual(
		body.packs.map((pack) => pack.id),
		SEED_IDS
	);
	const sample = body.packs.find((pack) => pack.id === 'sample');
	assert.equal(sample?.name, 'Studio Sample Pack');
	assert.equal(sample?.mc_version, '1.21.1');
	assert.equal(sample?.mod_loader, 'fabric');
	assert.equal(sample?.mod_count, 2);
	assertNoTransportText(body);
});

test('create is listed and read back exactly', async () => {
	const runtime = runtimeWithStudio();
	const created = await call(runtime, 'POST', '/api/v1/packwiz/packs', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({
			name: 'Demo Created Pack',
			author: 'Visitor',
			version: '2.0.0',
			mc_version: '1.21.4',
			mod_loader: 'neoforge',
			loader_version: '21.4.121'
		})
	});
	assert.equal(created.status, 201);
	const pack = (await created.json()) as { id: string; name: string };
	assert.equal(pack.id, 'demo-created-pack');
	assert.equal(pack.name, 'Demo Created Pack');

	const read = await call(runtime, 'GET', `/api/v1/packwiz/packs/${pack.id}`);
	assert.equal(read.status, 200);
	assert.deepEqual(await read.json(), pack);

	assert.deepEqual(await packIds(runtime), [...SEED_IDS, 'demo-created-pack']);

	const duplicate = await call(runtime, 'POST', '/api/v1/packwiz/packs', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Demo Created Pack' })
	});
	assert.equal(((await duplicate.json()) as { id: string }).id, 'demo-created-pack-2');
});

test('the demo transport serves the sample pack and returns a typed refusal for unknown ids', async () => {
	const runtime = runtimeWithStudio();
	const sample = await call(runtime, 'GET', '/api/v1/packwiz/packs/sample');
	assert.equal(sample.status, 200);
	assert.equal(((await sample.json()) as { id: string }).id, 'sample');

	const unknown = await call(runtime, 'GET', '/api/v1/packwiz/packs/not-in-demo');
	assert.equal(unknown.status, 404);
	const refusal = (await unknown.json()) as { error: { message: string } };
	assert.equal(refusal.error.message, 'This modpack is not available in the public demo.');
	assert.doesNotMatch(refusal.error.message, /HTTP\s*\d{3}|unimplemented|501/i);
});

test('import reads the uploaded file name back from the pack list', async () => {
	const runtime = runtimeWithStudio();
	const form = new FormData();
	form.append(
		'file',
		new File([new Uint8Array([1, 2, 3])], 'Imported Demo Pack.mrpack', {
			type: 'application/zip'
		})
	);
	form.append('name', 'Imported Demo Pack');
	const response = await call(runtime, 'POST', '/api/v1/packwiz/packs/import', {
		method: 'POST',
		body: form
	});
	assert.equal(response.status, 201);
	const imported = (await response.json()) as { id: string; name: string };
	assert.equal(imported.id, 'imported-demo-pack');
	assert.equal(imported.name, 'Imported Demo Pack');

	const read = await call(runtime, 'GET', `/api/v1/packwiz/packs/${imported.id}`);
	assert.equal(read.status, 200);
	assert.deepEqual(await read.json(), imported);
	assert.ok((await packIds(runtime)).includes('imported-demo-pack'));
});

test('a malformed import is an explicit refusal and creates nothing', async () => {
	const runtime = runtimeWithStudio();
	const before = await packIds(runtime);
	const response = await call(runtime, 'POST', '/api/v1/packwiz/packs/import', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Not a multipart import' })
	});
	assert.equal(response.status, 400);
	const refusal = (await response.json()) as { error: { message: string } };
	assert.equal(refusal.error.message, 'Choose a modpack archive to import in the public demo.');
	assertNoTransportText(refusal);
	assert.deepEqual(await packIds(runtime), before);
});

test('a normal Studio detail load has no unregistered 501 seam', async () => {
	const runtime = runtimeWithStudio();
	for (const path of [
		'/api/v1/packwiz/packs/sample',
		'/api/v1/packwiz/packs/sample/files',
		'/api/v1/packwiz/packs/sample/updates',
		'/api/v1/packwiz/loaders/fabric/versions?game_version=1.21.1',
		'/api/v1/packwiz/sample/pack.toml'
	]) {
		const response = await call(runtime, 'GET', path);
		assert.equal(response.status, 200, path);
		const body = await response.text();
		assert.doesNotMatch(body, /HTTP\s*501|\[unimplemented\]|not implemented/i, path);
	}
});

test('seeded and imported packs contain no real provider URL', async () => {
	const runtime = runtimeWithStudio();
	const list = await call(runtime, 'GET', '/api/v1/packwiz/packs');
	for (const summary of ((await list.json()) as { packs: Array<{ id: string }> }).packs) {
		const read = await call(runtime, 'GET', `/api/v1/packwiz/packs/${summary.id}`);
		const body = (await read.json()) as unknown;
		const joined = strings(body).join(' ');
		assert.doesNotMatch(joined, /modrinth\.com|curseforge\.com|forgecdn|github\.com/i);
		for (const value of strings(body)) {
			if (/^https?:\/\//i.test(value)) assert.match(value, /^https?:\/\/[^/]*\.invalid\//i);
		}
	}
});

test('reset restores the seed and removes created packs', async () => {
	const runtime = runtimeWithStudio();
	await call(runtime, 'POST', '/api/v1/packwiz/packs', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Created Before Reset' })
	});
	assert.ok((await packIds(runtime)).includes('created-before-reset'));

	runtime.reset();
	assert.deepEqual(await packIds(runtime), SEED_IDS);
	const removed = await call(runtime, 'GET', '/api/v1/packwiz/packs/created-before-reset');
	assert.equal(removed.status, 404);
});

test('two runtimes keep independent Studio state', async () => {
	const first = runtimeWithStudio();
	const second = runtimeWithStudio();
	await call(first, 'POST', '/api/v1/packwiz/packs', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Visitor Only Pack' })
	});

	assert.ok((await packIds(first)).includes('visitor-only-pack'));
	assert.deepEqual(await packIds(second), SEED_IDS);
	const secondRead = await call(second, 'GET', '/api/v1/packwiz/packs/visitor-only-pack');
	assert.equal(secondRead.status, 404);
});

test('indexer status is deterministic and sync cannot claim success', async () => {
	const runtime = runtimeWithStudio();
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.ModpackService');
	assert.ok(registration);
	const modpack = registration.implementation as Record<string, (...args: unknown[]) => unknown>;

	const status = (await modpack.getIndexerStatus({})) as {
		indexersAvailable: Record<string, boolean>;
		totalModpacks: number;
		modpacksByIndexer: Record<string, number>;
	};
	assert.deepEqual(status.indexersAvailable, { modrinth: false, fuego: false });
	// The one synthetic pack is local, so no disabled indexer is credited with it.
	assert.equal(status.totalModpacks, 1);
	assert.deepEqual(status.modpacksByIndexer, {});

	let refusal: unknown;
	try {
		await modpack.syncModpacks({});
	} catch (error) {
		refusal = error;
	}
	assert.ok(refusal instanceof ConnectError);
	assert.equal(refusal.code, Code.FailedPrecondition);
	const message = formatRpcError(refusal, 'Failed to sync modpacks');
	assert.equal(message, 'External catalog sync is disabled in the public demo.');
	assert.doesNotMatch(message, /\[[a-z0-9_]+\]|unimplemented|HTTP\s*\d{3}/i);
});

test('modpack files resolve without a transport refusal and sync still refuses', async () => {
	const runtime = runtimeWithStudio();
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.ModpackService');
	assert.ok(registration);
	const modpack = registration.implementation as Record<string, (...args: unknown[]) => unknown>;

	// The seeded Studio pack has no generated archives yet, but the details
	// section must resolve a list rather than surface an unimplemented method.
	const seed = (await modpack.getModpackFiles({ id: 'sample' })) as { files: unknown[] };
	assert.ok(Array.isArray(seed.files));
	assert.equal(seed.files.length, 0);

	// The synthetic fleet preset also has no downloaded archives.
	const preset = (await modpack.getModpackFiles({ id: DEMO_MODPACK_ID })) as { files: unknown[] };
	assert.deepEqual(preset.files, []);

	// A saved Studio override is mapped to the generated file message.
	await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/files', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ path: 'config/demo.json', content: '{"demo":true}' })
	});
	const saved = (await modpack.getModpackFiles({ id: 'sample' })) as {
		files: Array<{ id: string; modpackId: string; fileName: string; fileLength: bigint }>;
	};
	assert.equal(saved.files.length, 1);
	assert.equal(saved.files[0].modpackId, 'sample');
	assert.equal(saved.files[0].fileName, 'demo.json');
	assert.ok(saved.files[0].fileLength > 0n);

	// A genuinely missing pack keeps the existing demo sentence, never a
	// generic transport code.
	await assert.rejects(
		async () => modpack.getModpackFiles({ id: 'not-in-demo' }),
		(error: unknown) => {
			assert.ok(error instanceof ConnectError);
			assert.equal(error.code, Code.NotFound);
			assert.equal(error.rawMessage, 'This modpack is not available in the public demo.');
			return true;
		}
	);

	// Reading files must not turn the remaining write into a second signal
	// shape: sync still refuses with the demo sentence.
	let refusal: unknown;
	try {
		await modpack.syncModpacks({});
	} catch (error) {
		refusal = error;
	}
	assert.ok(refusal instanceof ConnectError);
	assert.equal(refusal.code, Code.FailedPrecondition);
	assert.equal(
		formatRpcError(refusal, 'Failed to sync modpacks'),
		'External catalog sync is disabled in the public demo.'
	);
});

async function readPack(runtime: PublicDemoRuntime, id: string) {
	const response = await call(runtime, 'GET', `/api/v1/packwiz/packs/${id}`);
	assert.equal(response.status, 200);
	return (await response.json()) as {
		id: string;
		name: string;
		mc_version: string;
		mod_loader: string;
		loader_version: string;
		mods: Array<{ slug: string }>;
	};
}

async function refusalMessage(response: Response): Promise<string> {
	const body = (await response.json()) as { error: { message: string } };
	assertNoTransportText(body);
	assert.match(body.error.message.trim(), /[.!?]$/);
	return body.error.message;
}

test('PUT updates the stored pack and reads it back', async () => {
	const runtime = runtimeWithStudio();
	const updated = await call(runtime, 'PUT', '/api/v1/packwiz/packs/sample', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Renamed Demo Pack', author: 'Visitor' })
	});
	assert.equal(updated.status, 200);
	assert.deepEqual(await updated.json(), { success: true });

	const stored = await readPack(runtime, 'sample');
	assert.equal(stored.name, 'Renamed Demo Pack');
	assert.equal(stored.mc_version, '1.21.1');

	const missing = await call(runtime, 'PUT', '/api/v1/packwiz/packs/not-in-demo', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Nope' })
	});
	assert.equal(missing.status, 404);
	assert.equal(await refusalMessage(missing), 'This modpack is not available in the public demo.');
});

test('DELETE removes the pack and a second delete is a 404 refusal', async () => {
	const runtime = runtimeWithStudio();
	const removed = await call(runtime, 'DELETE', '/api/v1/packwiz/packs/sample');
	assert.equal(removed.status, 200);
	assert.deepEqual(await removed.json(), { success: true });
	assert.equal((await call(runtime, 'GET', '/api/v1/packwiz/packs/sample')).status, 404);

	const again = await call(runtime, 'DELETE', '/api/v1/packwiz/packs/sample');
	assert.equal(again.status, 404);
	assert.equal(await refusalMessage(again), 'This modpack is not available in the public demo.');
});

test('clone creates a named copy that reads back', async () => {
	const runtime = runtimeWithStudio();
	const response = await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/clone', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Cloned Demo Pack' })
	});
	assert.equal(response.status, 201);
	const cloned = (await response.json()) as { id: string; name: string };
	assert.equal(cloned.id, 'cloned-demo-pack');
	assert.equal(cloned.name, 'Cloned Demo Pack');
	const original = await readPack(runtime, 'sample');
	const copy = await readPack(runtime, cloned.id);
	assert.equal(copy.name, 'Cloned Demo Pack');
	assert.equal(copy.mc_version, original.mc_version);
	assert.deepEqual(
		copy.mods.map((mod) => mod.slug),
		original.mods.map((mod) => mod.slug)
	);

	const missing = await call(runtime, 'POST', '/api/v1/packwiz/packs/not-in-demo/clone');
	assert.equal(missing.status, 404);
});

test('refresh reads the current stored pack back', async () => {
	const runtime = runtimeWithStudio();
	await call(runtime, 'PUT', '/api/v1/packwiz/packs/sample', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: 'Refreshed Demo Pack' })
	});
	const response = await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/refresh');
	assert.equal(response.status, 200);
	const refreshed = (await response.json()) as { id: string; name: string };
	assert.equal(refreshed.id, 'sample');
	assert.equal(refreshed.name, 'Refreshed Demo Pack');

	const missing = await call(runtime, 'POST', '/api/v1/packwiz/packs/not-in-demo/refresh');
	assert.equal(missing.status, 404);
});

test('an override file saves, reads back, deletes, and a missing path is not success', async () => {
	const runtime = runtimeWithStudio();
	const saved = await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/files', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ path: 'config/demo.json', content: '{"demo":true}' })
	});
	assert.equal(saved.status, 200);

	const listed = await call(runtime, 'GET', '/api/v1/packwiz/packs/sample/files');
	const files = ((await listed.json()) as { files: Array<{ path: string }> }).files;
	assert.ok(files.some((file) => file.path === 'config/demo.json'));

	const deleted = await call(
		runtime,
		'DELETE',
		'/api/v1/packwiz/packs/sample/files?path=config%2Fdemo.json'
	);
	assert.equal(deleted.status, 200);
	const after = await call(runtime, 'GET', '/api/v1/packwiz/packs/sample/files');
	assert.ok(
		!((await after.json()) as { files: Array<{ path: string }> }).files.some(
			(file) => file.path === 'config/demo.json'
		)
	);

	const missingFile = await call(
		runtime,
		'DELETE',
		'/api/v1/packwiz/packs/sample/files?path=config%2Fmissing.json'
	);
	assert.equal(missingFile.status, 404);
	assert.equal(
		await refusalMessage(missingFile),
		'That override file is not available in the public demo.'
	);

	const noPath = await call(runtime, 'DELETE', '/api/v1/packwiz/packs/sample/files');
	assert.equal(noPath.status, 400);
	assert.match(await refusalMessage(noPath), /override file to delete/i);
});

test('migration simulation leaves the pack alone and apply reports the committed state', async () => {
	const runtime = runtimeWithStudio();
	const simulate = await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/migrate', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ target_mc: '1.21.4', target_loader: 'neoforge', apply: false })
	});
	assert.equal(simulate.status, 200);
	const simulated = (await simulate.json()) as {
		current_mc: string;
		current_loader: string;
		target_mc: string;
		target_loader: string;
		compatible_count: number;
	};
	assert.equal(simulated.current_mc, '1.21.1');
	assert.equal(simulated.current_loader, 'fabric');
	assert.equal(simulated.target_mc, '1.21.4');
	assert.equal(simulated.target_loader, 'neoforge');
	assert.equal((await readPack(runtime, 'sample')).mc_version, '1.21.1');

	const applied = await call(runtime, 'POST', '/api/v1/packwiz/packs/sample/migrate', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ target_mc: '1.21.4', target_loader: 'neoforge', apply: true })
	});
	assert.equal(applied.status, 200);
	const report = (await applied.json()) as { current_mc: string; current_loader: string };
	// The applied report describes the read-back store, not the old snapshot.
	assert.equal(report.current_mc, '1.21.4');
	assert.equal(report.current_loader, 'neoforge');

	const stored = await readPack(runtime, 'sample');
	assert.equal(stored.mc_version, '1.21.4');
	assert.equal(stored.mod_loader, 'neoforge');
	assert.equal(stored.loader_version, 'latest');

	const missing = await call(runtime, 'POST', '/api/v1/packwiz/packs/not-in-demo/migrate', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ apply: false })
	});
	assert.equal(missing.status, 404);
});

test('create refuses a blank name without adding a pack', async () => {
	const runtime = runtimeWithStudio();
	const before = await packIds(runtime);
	const response = await call(runtime, 'POST', '/api/v1/packwiz/packs', {
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ name: '   ' })
	});
	assert.equal(response.status, 400);
	assert.equal(await refusalMessage(response), 'Enter a modpack name to create a demo project.');
	assert.deepEqual(await packIds(runtime), before);
});

test('export and upload refusals surface one honest sentence through the real seams', async () => {
	const runtime = runtimeWithStudio();
	const apiFetch = async (input: RequestInfo | URL, init?: RequestInit) => {
		const url = new URL(String(input), 'http://demo.local');
		return call(runtime, init?.method ?? 'GET', `${url.pathname}${url.search}`, init);
	};

	let savedBlob = false;
	const exported = await downloadPackExport(
		'sample',
		'Studio Sample Pack',
		'mrpack',
		DEFAULT_EXPORT_OPTIONS,
		apiFetch,
		() => {
			savedBlob = true;
		}
	);
	assert.deepEqual(exported, {
		ok: false,
		message: 'Pack exports are not available in the public demo.'
	});
	assert.equal(savedBlob, false);

	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.UploadService');
	assert.ok(registration, 'the demo registers UploadService');
	const upload = registration.implementation as Record<string, () => unknown>;
	assert.throws(
		() => upload.initUpload(),
		(error: unknown) => {
			assert.ok(error instanceof ConnectError);
			assert.equal(error.code, Code.FailedPrecondition);
			assert.equal(error.rawMessage, 'Uploading archives is not available in the public demo.');
			assert.doesNotMatch(error.rawMessage, /\[[a-z0-9_]+\]|unimplemented/i);
			return true;
		}
	);
});

test('Studio mod and datapack actions are sentence-shaped refusals with no mutation', async () => {
	const runtime = runtimeWithStudio();
	const sampleBefore = await readPack(runtime, 'sample');

	for (const [method, path, body] of [
		['POST', '/api/v1/packwiz/packs/sample/mods', { slug: 'new-mod' }],
		['POST', '/api/v1/packwiz/packs/sample/mods/url', { name: 'URL Mod' }],
		['POST', '/api/v1/packwiz/packs/sample/mods/batch', { action: 'remove', slugs: ['a'] }],
		['PATCH', '/api/v1/packwiz/packs/sample/mods/a-mod', { side: 'server' }],
		['DELETE', '/api/v1/packwiz/packs/sample/mods/a-mod', undefined],
		['POST', '/api/v1/packwiz/packs/sample/datapacks', { datapack_id: 'dp-1' }],
		['POST', '/api/v1/packwiz/packs/sample/datapacks/upload', { file_name: 'dp.zip' }],
		['POST', '/api/v1/packwiz/packs/sample/content', { kind: 'datapack' }],
		['POST', '/api/v1/packwiz/packs/sample/content/url', { kind: 'datapack' }],
		['POST', '/api/v1/packwiz/packs/sample/content/upload', { kind: 'datapack' }],
		['PATCH', '/api/v1/packwiz/packs/sample/content/datapack/a-pack', { name: 'x' }],
		['DELETE', '/api/v1/packwiz/packs/sample/content/datapack/a-pack', undefined],
		['POST', '/api/v1/packwiz/packs/sample/updates', { kind: 'datapack' }]
	] as const) {
		const response = await call(runtime, method, path, {
			headers: { 'content-type': 'application/json' },
			body: body === undefined ? undefined : JSON.stringify(body)
		});
		assert.equal(response.status, 400, `${method} ${path}`);
		await refusalMessage(response);
	}

	for (const path of [
		'/api/v1/packwiz/packs/sample/content/search?kind=datapack',
		'/api/v1/packwiz/packs/sample/content/versions?kind=datapack'
	]) {
		const response = await call(runtime, 'GET', path);
		assert.equal(response.status, 400, path);
		await refusalMessage(response);
	}

	assert.deepEqual(await readPack(runtime, 'sample'), sampleBefore);
});

test('registered PackwizService serves local pack lifecycle and refuses mod mutations', async () => {
	const runtime = runtimeWithStudio();
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.PackwizService');
	assert.ok(registration, 'the demo registers PackwizService');
	const packwiz = registration.implementation as Record<string, (...args: unknown[]) => unknown>;

	const listed = (await packwiz.listPacks({})) as {
		packs: Array<{ id: string; mcVersion: string; modCount: number }>;
	};
	assert.deepEqual(
		listed.packs.map((pack) => pack.id),
		SEED_IDS
	);

	const got = (await packwiz.getPack({ packId: 'sample' })) as {
		pack?: { id: string; mods: Array<{ slug: string }> };
	};
	assert.equal(got.pack?.id, 'sample');
	assert.equal(got.pack?.mods.length, 2);

	const cloned = (await packwiz.clonePack({ packId: 'sample', name: 'RPC Clone' })) as {
		pack?: { id: string; name: string };
	};
	assert.equal(cloned.pack?.id, 'rpc-clone');
	assert.equal(cloned.pack?.name, 'RPC Clone');

	const refreshed = (await packwiz.refreshPack({ packId: 'rpc-clone' })) as { success: boolean };
	assert.equal(refreshed.success, true);

	const updates = (await packwiz.checkUpdates({ packId: 'rpc-clone', kind: '' })) as {
		updates: unknown[];
	};
	assert.deepEqual(updates.updates, []);

	const deleted = (await packwiz.deletePack({ packId: 'rpc-clone' })) as { success: boolean };
	assert.equal(deleted.success, true);

	for (const method of ['getPack', 'clonePack', 'refreshPack', 'checkUpdates', 'deletePack']) {
		assert.throws(
			() => packwiz[method]({ packId: 'not-in-demo' }),
			(error: unknown) => {
				assert.ok(error instanceof ConnectError, method);
				assert.equal(error.code, Code.NotFound, method);
				assert.equal(error.rawMessage, 'This modpack is not available in the public demo.', method);
				return true;
			}
		);
	}

	for (const [method, expected] of [
		['addPackMod', 'Adding mods to a Studio pack is not available in the public demo.'],
		['addUrlMod', 'Adding mods to a Studio pack is not available in the public demo.'],
		['updatePackMod', 'Changing mods in a Studio pack is not available in the public demo.'],
		['deletePackMod', 'Changing mods in a Studio pack is not available in the public demo.'],
		['batchPackMods', 'Changing mods in a Studio pack is not available in the public demo.']
	] as const) {
		assert.throws(
			() => packwiz[method]({ packId: 'sample' }),
			(error: unknown) => {
				assert.ok(error instanceof ConnectError, method);
				assert.equal(error.code, Code.FailedPrecondition, method);
				assert.equal(error.rawMessage, expected, method);
				return true;
			}
		);
	}
});

test('PackwizService respects reset and isolates state across runtimes', async () => {
	const packwizOf = (runtime: PublicDemoRuntime) => {
		const registration = runtime
			.getServiceRegistrations()
			.find((entry) => entry.service.typeName === 'carbonpanel.v1.PackwizService');
		assert.ok(registration, 'the demo registers PackwizService');
		return registration.implementation as Record<string, (...args: unknown[]) => unknown>;
	};
	const listIds = async (packwiz: Record<string, (...args: unknown[]) => unknown>) => {
		const listed = (await packwiz.listPacks({})) as { packs: Array<{ id: string }> };
		return listed.packs.map((pack) => pack.id);
	};

	const first = runtimeWithStudio();
	const second = runtimeWithStudio();
	const firstPackwiz = packwizOf(first);
	const secondPackwiz = packwizOf(second);

	await firstPackwiz.clonePack({ packId: 'sample', name: 'Isolated RPC Clone' });
	assert.ok((await listIds(firstPackwiz)).includes('isolated-rpc-clone'));
	assert.deepEqual(await listIds(secondPackwiz), SEED_IDS);
	assert.throws(
		() => secondPackwiz.getPack({ packId: 'isolated-rpc-clone' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);

	first.reset();
	assert.deepEqual(await listIds(firstPackwiz), SEED_IDS);
	assert.throws(
		() => firstPackwiz.getPack({ packId: 'isolated-rpc-clone' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('PackwizService covers create, update, datapack folder, mc version and migrate', async () => {
	const runtime = runtimeWithStudio();
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.PackwizService');
	assert.ok(registration, 'the demo registers PackwizService');
	const packwiz = registration.implementation as Record<string, (...args: unknown[]) => unknown>;

	const created = (await packwiz.createPack({
		pack: {
			name: 'RPC Created Pack',
			author: 'Visitor',
			version: '1.2.0',
			mcVersion: '1.20.1',
			modLoader: 'fabric',
			loaderVersion: '0.16.0',
			options: '{"acceptable-game-versions":["1.20.1"]}'
		}
	})) as { pack?: { id: string; name: string; options: string } };
	assert.equal(created.pack?.id, 'rpc-created-pack');
	assert.equal(created.pack?.options, '{"acceptable-game-versions":["1.20.1"]}');

	for (const badOptions of ['{bad', '[]', '"str"', 'null']) {
		assert.throws(
			() => packwiz.createPack({ pack: { name: 'Bad', options: badOptions } }),
			(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
		);
	}

	assert.throws(
		() => packwiz.createPack({ pack: { name: '   ' } }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);

	const updated = (await packwiz.updatePack({
		packId: 'rpc-created-pack',
		pack: {
			id: 'ignored',
			name: 'RPC Updated Pack',
			author: 'Visitor 2',
			version: '1.3.0',
			mcVersion: '1.20.1',
			modLoader: 'fabric',
			loaderVersion: '0.16.9',
			mods: [
				{
					slug: 'sodium',
					name: 'Sodium',
					fileName: 'sodium.jar',
					side: 'client',
					platform: 'modrinth',
					projectId: 'AANobbMI',
					versionId: 'v1',
					downloadUrl: '',
					pinned: false,
					optional: false
				}
			],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapackFolder: 'world/datapacks',
			options: '{"acceptable-game-versions":["1.20.1","1.20.4"]}'
		}
	})) as { success: boolean };
	assert.equal(updated.success, true);

	assert.throws(
		() => packwiz.updatePack({ packId: 'not-in-demo', pack: { name: 'x', options: '' } }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
	assert.throws(
		() => packwiz.updatePack({ packId: 'rpc-created-pack', pack: { name: 'x', options: '[]' } }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);

	const folder = (await packwiz.setDatapackFolder({
		packId: 'rpc-created-pack',
		folder: 'config/openloader/data'
	})) as { success: boolean; folder: string };
	assert.equal(folder.success, true);
	assert.equal(folder.folder, 'config/openloader/data');
	assert.throws(
		() => packwiz.setDatapackFolder({ packId: 'rpc-created-pack', folder: '../escape' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);
	assert.throws(
		() => packwiz.setDatapackFolder({ packId: 'not-in-demo', folder: 'datapacks' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);

	// REST PUT /datapack-folder shares the same validation and store mutation.
	const restFolder = await call(
		runtime,
		'PUT',
		'/api/v1/packwiz/packs/rpc-created-pack/datapack-folder',
		{
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ folder: 'datapacks' })
		}
	);
	assert.equal(restFolder.status, 200);
	assert.deepEqual(await restFolder.json(), { success: true, folder: 'datapacks' });
	const restBadFolder = await call(
		runtime,
		'PUT',
		'/api/v1/packwiz/packs/rpc-created-pack/datapack-folder',
		{
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ folder: '../escape' })
		}
	);
	assert.equal(restBadFolder.status, 400);
	const restMissingFolder = await call(
		runtime,
		'PUT',
		'/api/v1/packwiz/packs/not-in-demo/datapack-folder',
		{
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ folder: 'datapacks' })
		}
	);
	assert.equal(restMissingFolder.status, 404);

	// Clearing options via updatePack removes stored options instead of keeping old keys.
	await packwiz.updatePack({
		packId: 'rpc-created-pack',
		pack: {
			id: 'rpc-created-pack',
			name: 'RPC Updated Pack',
			author: 'Visitor 2',
			version: '1.3.0',
			mcVersion: '1.20.1',
			modLoader: 'fabric',
			loaderVersion: '0.16.9',
			mods: [
				{
					slug: 'sodium',
					name: 'Sodium',
					fileName: 'sodium.jar',
					side: 'client',
					platform: 'modrinth',
					projectId: 'AANobbMI',
					versionId: 'v1',
					downloadUrl: '',
					pinned: false,
					optional: false
				}
			],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapackFolder: 'datapacks',
			options: ''
		}
	});
	const cleared = (await packwiz.getPack({ packId: 'rpc-created-pack' })) as {
		pack?: { options: string };
	};
	assert.equal(cleared.pack?.options, '');

	const dryMc = (await packwiz.setMcVersion({
		packId: 'rpc-created-pack',
		targetMc: '1.21.1',
		apply: false
	})) as { stale?: { staleCount: number }; migration?: unknown };
	assert.equal(dryMc.stale?.staleCount, 1);
	assert.equal(dryMc.migration, undefined);

	const appliedMc = (await packwiz.setMcVersion({
		packId: 'rpc-created-pack',
		targetMc: '1.21.1',
		apply: true
	})) as { stale?: { newMc: string }; migration?: { targetMc: string; compatibleCount: number } };
	assert.equal(appliedMc.stale?.newMc, '1.21.1');
	assert.equal(appliedMc.migration?.targetMc, '1.21.1');
	assert.equal(appliedMc.migration?.compatibleCount, 1);

	const dryMigrate = (await packwiz.migratePack({
		packId: 'rpc-created-pack',
		targetMc: '1.21.4',
		targetLoader: 'neoforge',
		apply: false
	})) as { report?: { currentMc: string; targetMc: string; targetLoader: string } };
	assert.equal(dryMigrate.report?.currentMc, '1.21.1');
	assert.equal(dryMigrate.report?.targetMc, '1.21.4');
	assert.equal(dryMigrate.report?.targetLoader, 'neoforge');

	const appliedMigrate = (await packwiz.migratePack({
		packId: 'rpc-created-pack',
		targetMc: '1.21.4',
		targetLoader: 'neoforge',
		apply: true
	})) as { report?: { currentMc: string; currentLoader: string } };
	assert.equal(appliedMigrate.report?.currentMc, '1.21.4');
	assert.equal(appliedMigrate.report?.currentLoader, 'neoforge');
	assert.throws(
		() =>
			packwiz.migratePack({
				packId: 'not-in-demo',
				targetMc: '1.21.4',
				targetLoader: '',
				apply: false
			}),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
	assert.throws(
		() =>
			packwiz.migratePack({
				packId: 'rpc-created-pack',
				targetMc: '',
				targetLoader: '',
				apply: false
			}),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);

	runtime.reset();
	assert.throws(
		() => packwiz.getPack({ packId: 'rpc-created-pack' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);
});

test('PackwizService covers pack files and refuses external content/update RPCs', async () => {
	const runtime = runtimeWithStudio();
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === 'carbonpanel.v1.PackwizService');
	assert.ok(registration, 'the demo registers PackwizService');
	const packwiz = registration.implementation as Record<string, (...args: unknown[]) => unknown>;

	// Text override files CRUD matches REST store semantics.
	const saved = (await packwiz.savePackFile({
		packId: 'sample',
		path: 'config/demo.toml',
		content: 'hello = true\n'
	})) as { success: boolean; path: string };
	assert.deepEqual(saved, {
		$typeName: 'carbonpanel.v1.SavePackFileResponse',
		success: true,
		path: 'config/demo.toml'
	});

	const listed = (await packwiz.listPackFiles({ packId: 'sample' })) as {
		files: Array<{ path: string; category: string }>;
	};
	assert.ok(listed.files.some((file) => file.path === 'config/demo.toml'));

	assert.throws(
		() => packwiz.savePackFile({ packId: 'sample', path: '   ', content: 'x' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.InvalidArgument
	);
	assert.throws(
		() => packwiz.deletePackFile({ packId: 'sample', path: 'config/missing.toml' }),
		(error: unknown) => error instanceof ConnectError && error.code === Code.NotFound
	);

	const deleted = (await packwiz.deletePackFile({
		packId: 'sample',
		path: 'config/demo.toml'
	})) as { success: boolean };
	assert.equal(deleted.success, true);

	// External content, provider search/version lookup, and update apply refuse identically to REST.
	for (const [method, expectedMessage] of [
		['applyUpdates', 'Applying content updates is not available in the public demo.'],
		['searchContent', 'Searching external content providers is not available in the public demo.'],
		[
			'listContentVersions',
			'Searching external content providers is not available in the public demo.'
		],
		[
			'addContent',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'addContentUrl',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'updateContent',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'deleteContent',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'uploadContent',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'addDatapack',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		[
			'uploadDatapack',
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.'
		],
		['deployPack', 'Deploying a modpack to a server is not available in the public demo.']
	] as const) {
		assert.throws(
			() => packwiz[method]({ packId: 'sample' }),
			(error: unknown) =>
				error instanceof ConnectError &&
				error.code === Code.FailedPrecondition &&
				error.rawMessage === expectedMessage,
			`${method} must refuse with exact REST demo sentence`
		);
	}
});
