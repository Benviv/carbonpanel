// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio override-file and raw-TOML
// workflows: outgoing URLs/methods/bodies stay byte-identical, the legacy
// `files || []` and text-only-on-ok semantics are preserved, and failures
// surface the response message instead of raw guard JSON.
import { describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import { Code, ConnectError } from '@connectrpc/connect';
import { inlineRpcMessage } from '$lib/api/rpc-error';
import type { ApiFetch, PackFilesRpcClient } from './pack-resources';

mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: false }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/'), params: {}, data: {} }
}));
mock.module('svelte-sonner', () => ({
	toast: { error: () => {}, success: () => {}, info: () => {} }
}));

const { deletePackFile, fetchPackFiles, fetchPackToml, installDatapack, savePackFile } =
	await import('./pack-resources');

interface RecordedRequest {
	url: string;
	init?: RequestInit;
}

function transport(handler: (url: string, init?: RequestInit) => Response) {
	const requests: RecordedRequest[] = [];
	const apiFetch: ApiFetch = (input, init) => {
		const url = typeof input === 'string' ? input : String(input);
		requests.push({ url, init });
		return handler(url, init);
	};
	return { apiFetch, requests };
}

function rpcStub(overrides: Partial<PackFilesRpcClient> = {}) {
	const calls: Array<{ method: string; req: unknown }> = [];
	const client: PackFilesRpcClient = {
		async listPackFiles(req) {
			calls.push({ method: 'listPackFiles', req });
			return overrides.listPackFiles ? overrides.listPackFiles(req) : { files: [] };
		},
		async savePackFile(req) {
			calls.push({ method: 'savePackFile', req });
			return overrides.savePackFile
				? overrides.savePackFile(req)
				: { success: true, path: req.path ?? '' };
		},
		async deletePackFile(req) {
			calls.push({ method: 'deletePackFile', req });
			return overrides.deletePackFile ? overrides.deletePackFile(req) : { success: true };
		},
		async addDatapack(req) {
			calls.push({ method: 'addDatapack', req });
			return overrides.addDatapack
				? overrides.addDatapack(req)
				: { success: true, fileName: 'dp.zip' };
		}
	};
	return { client, calls };
}

describe('studio pack resources', () => {
	test('lists override files through PackwizService.ListPackFiles', async () => {
		const { client, calls } = rpcStub({
			async listPackFiles() {
				return {
					files: [
						{
							$typeName: 'carbonpanel.v1.PackFileInfo',
							path: 'config/a.json',
							size: 12n,
							modTime: 't',
							category: 'config'
						}
					]
				};
			}
		});
		assert.deepEqual(await fetchPackFiles('pack-1', client), [
			{ path: 'config/a.json', size: 12, mod_time: 't', category: 'config' }
		]);
		assert.deepEqual(calls, [{ method: 'listPackFiles', req: { packId: 'pack-1' } }]);
	});

	test('treats an empty files list as empty', async () => {
		const { client } = rpcStub();
		assert.deepEqual(await fetchPackFiles('pack-1', client), []);
	});

	test('propagates errors when listing files fails', async () => {
		const { client } = rpcStub({
			async listPackFiles() {
				throw new Error('backend unavailable');
			}
		});
		await assert.rejects(fetchPackFiles('pack-1', client), /backend unavailable/);
	});

	test('saves an override file through PackwizService.SavePackFile', async () => {
		const { client, calls } = rpcStub();
		await savePackFile('pack-1', 'config/settings.json', '{"a":1}', client);
		assert.deepEqual(calls, [
			{
				method: 'savePackFile',
				req: { packId: 'pack-1', path: 'config/settings.json', content: '{"a":1}' }
			}
		]);
	});

	test('deletes an override file through PackwizService.DeletePackFile', async () => {
		const { client, calls } = rpcStub();
		await deletePackFile('pack 1', 'config/a b.json', client);
		assert.deepEqual(calls, [
			{
				method: 'deletePackFile',
				req: { packId: 'pack 1', path: 'config/a b.json' }
			}
		]);
	});

	test('reads raw pack.toml text from the non-/packs/ route', async () => {
		const { apiFetch, requests } = transport(() => new Response('name="A"'));
		assert.equal(await fetchPackToml('pack-1', apiFetch), 'name="A"');
		assert.deepEqual(requests, [{ url: '/api/v1/packwiz/pack-1/pack.toml', init: undefined }]);
	});

	test('returns null for raw pack.toml on a failed response', async () => {
		const { apiFetch } = transport(() => new Response('', { status: 404 }));
		assert.equal(await fetchPackToml('pack-1', apiFetch), null);
	});

	test('returns null for raw pack.toml when the transport rejects', async () => {
		const original = console.error;
		console.error = () => {};
		try {
			const apiFetch: ApiFetch = () => Promise.reject(new Error('offline'));
			assert.equal(await fetchPackToml('pack-1', apiFetch), null);
		} finally {
			console.error = original;
		}
	});

	test('installs an indexed datapack through PackwizService.AddDatapack', async () => {
		const { client, calls } = rpcStub();
		await installDatapack('pack-1', 'dp-1', '1.21.1', 'modrinth', client);
		assert.deepEqual(calls, [
			{
				method: 'addDatapack',
				req: {
					packId: 'pack-1',
					datapackId: 'dp-1',
					gameVersion: '1.21.1',
					indexer: 'modrinth'
				}
			}
		]);
	});

	test('propagates errors when datapack install fails', async () => {
		const { client } = rpcStub({
			async addDatapack() {
				throw new Error('already installed');
			}
		});
		await assert.rejects(installDatapack('pack-1', 'dp-1', '1.21.1', 'modrinth', client), {
			message: 'already installed'
		});
	});

	test('shows the demo sentence from a refused datapack install', async () => {
		const refusal =
			'Adding or changing datapacks, resource packs and shaders is not available in the public demo.';
		const { client } = rpcStub({
			async addDatapack() {
				throw new ConnectError(refusal, Code.FailedPrecondition);
			}
		});
		await assert.rejects(
			installDatapack('pack-1', 'dp-1', '1.21.1', 'modrinth', client),
			(error: unknown) => {
				assert.ok(error instanceof ConnectError);
				const shown = inlineRpcMessage(error, 'Install failed');
				assert.equal(shown, refusal);
				assert.doesNotMatch(shown, /HTTP\s*501|\[unimplemented\]|\[failed_precondition\]/i);
				return true;
			}
		);
	});

	test('surfaces a delete refusal message without a raw status', async () => {
		const { client } = rpcStub({
			async deletePackFile() {
				throw new Error('That override file is not available in the public demo.');
			}
		});
		await assert.rejects(deletePackFile('pack-1', 'config/missing.json', client), {
			message: 'That override file is not available in the public demo.'
		});
	});
});
