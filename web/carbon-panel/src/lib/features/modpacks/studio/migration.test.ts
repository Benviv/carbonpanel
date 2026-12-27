// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio version-migration workflow:
// outgoing PackwizService.MigratePack requests must preserve packId, targetMc,
// targetLoader, apply, and silentCallOptions; proto reports map cleanly onto
// the Studio shape; Connect errors strip prefixes and empty failures fall back.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { MigrationReport, MigrationRequest } from './migration';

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

const { Code, ConnectError } = await import('@connectrpc/connect');
const { rpcClient, silentCallOptions } = await import('$lib/api/rpc-client');
const { MIGRATION_FAILURE_MESSAGE, migrationErrorMessage, runMigration } =
	await import('./migration');

const originalPackwizClient = rpcClient.packwiz;

function stubMigratePack(
	handler: (
		request: { packId: string; targetMc: string; targetLoader: string; apply: boolean },
		options?: unknown
	) => Promise<{ report?: unknown }>
) {
	const calls: Array<{
		request: { packId: string; targetMc: string; targetLoader: string; apply: boolean };
		options?: unknown;
	}> = [];
	(rpcClient as unknown as { packwiz: Record<string, unknown> }).packwiz = {
		migratePack: async (
			request: { packId: string; targetMc: string; targetLoader: string; apply: boolean },
			options?: unknown
		) => {
			calls.push({ request, options });
			return handler(request, options);
		}
	};
	return calls;
}

afterEach(() => {
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function protoReport(overrides: Record<string, unknown> = {}) {
	return {
		packId: 'pack-1',
		currentMc: '1.20.1',
		currentLoader: 'fabric',
		targetMc: '1.21.1',
		targetLoader: 'fabric',
		totalMods: 2,
		compatibleCount: 1,
		incompatibleCount: 1,
		mods: [
			{
				slug: 'ok-mod',
				name: 'Compatible Mod',
				platform: 'modrinth',
				currentVersionId: 'v1',
				targetVersionId: 'v2',
				targetFileName: 'ok-2.jar',
				targetDownloadUrl: 'https://cdn.example/ok-2.jar',
				compatible: true
			},
			{
				slug: 'stale-mod',
				name: 'Stale Mod',
				platform: 'curseforge',
				currentVersionId: 'v3',
				targetVersionId: '',
				targetFileName: '',
				targetDownloadUrl: '',
				compatible: false
			}
		],
		...overrides
	};
}

function expectedReport(): MigrationReport {
	return {
		pack_id: 'pack-1',
		current_mc: '1.20.1',
		current_loader: 'fabric',
		target_mc: '1.21.1',
		target_loader: 'fabric',
		total_mods: 2,
		compatible_count: 1,
		incompatible_count: 1,
		mods: [
			{
				slug: 'ok-mod',
				name: 'Compatible Mod',
				platform: 'modrinth',
				current_version_id: 'v1',
				target_version_id: 'v2',
				target_file_name: 'ok-2.jar',
				target_download_url: 'https://cdn.example/ok-2.jar',
				compatible: true
			},
			{
				slug: 'stale-mod',
				name: 'Stale Mod',
				platform: 'curseforge',
				current_version_id: 'v3',
				compatible: false
			}
		]
	};
}

function request(overrides: Partial<MigrationRequest> = {}): MigrationRequest {
	return {
		packId: 'pack-1',
		targetMc: '1.21.1',
		targetLoader: 'fabric',
		...overrides
	};
}

describe('studio version migration', () => {
	test('simulation sends the exact RPC request and maps the report', async () => {
		const calls = stubMigratePack(async () => ({ report: protoReport() }));

		const actual = await runMigration(request(), false);

		assert.deepEqual(actual, expectedReport());
		assert.deepEqual(calls, [
			{
				request: {
					packId: 'pack-1',
					targetMc: '1.21.1',
					targetLoader: 'fabric',
					apply: false
				},
				options: silentCallOptions
			}
		]);
	});

	test('apply flips only the apply flag in the request', async () => {
		const calls = stubMigratePack(async () => ({ report: protoReport() }));

		await runMigration(request(), true);

		assert.deepEqual(calls, [
			{
				request: {
					packId: 'pack-1',
					targetMc: '1.21.1',
					targetLoader: 'fabric',
					apply: true
				},
				options: silentCallOptions
			}
		]);
	});

	test('preserves loader and target values verbatim in the request', async () => {
		const calls = stubMigratePack(async () => ({ report: protoReport() }));

		await runMigration(request({ targetMc: '1.21.4', targetLoader: 'NeoForge' }), false);

		assert.deepEqual(calls[0].request, {
			packId: 'pack-1',
			targetMc: '1.21.4',
			targetLoader: 'NeoForge',
			apply: false
		});
	});

	test('throws when the response omits report', async () => {
		stubMigratePack(async () => ({ report: undefined }));
		await assert.rejects(runMigration(request(), false), /Version migration simulation failed/);
	});

	test('propagates Connect errors and strips code prefixes in migrationErrorMessage', async () => {
		stubMigratePack(async () => {
			throw new ConnectError(
				'Version migration is not available in the public demo.',
				Code.FailedPrecondition
			);
		});

		await assert.rejects(runMigration(request(), false), (err: unknown) => {
			assert.equal(
				migrationErrorMessage(err),
				'Version migration is not available in the public demo.'
			);
			return true;
		});
	});

	test('error message keeps plain error text and falls back for empty values', () => {
		assert.equal(migrationErrorMessage(new Error('HTTP 409')), 'HTTP 409');
		assert.equal(migrationErrorMessage('boom'), MIGRATION_FAILURE_MESSAGE);
		assert.equal(migrationErrorMessage(undefined), MIGRATION_FAILURE_MESSAGE);
		assert.equal(migrationErrorMessage(new Error('')), MIGRATION_FAILURE_MESSAGE);
		assert.equal(migrationErrorMessage(null), MIGRATION_FAILURE_MESSAGE);
	});
});
