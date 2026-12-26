// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the extracted Studio dependency reconciliation
// workflow: version lookup via generated ModBrowse RPCs, dependency installs
// via PackwizService.AddPackMod, required-only filtering, already-installed
// skips, cycle and depth guards, and best-effort failures.
import { afterEach, describe, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import type { DependencyInstallInput, InstalledPackMod, VersionDependency } from './dependencies';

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

const { rpcClient, silentCallOptions } = await import('$lib/api/rpc-client');
const { installRequiredDependencies } = await import('./dependencies');

interface BrowseRequest {
	serverId: string;
	project: string;
	platform: string;
	loader: string;
	mcVersion: string;
}

interface BrowseClient {
	getModVersions: (request: BrowseRequest, options?: unknown) => Promise<{ versions: unknown[] }>;
}

interface AddModRequest {
	packId: string;
	mod: Record<string, unknown>;
	resolveDependencies: boolean;
	loader: string;
	mcVersion: string;
}

const originalBrowseClient = rpcClient.modBrowse;
const originalPackwizClient = rpcClient.packwiz;

function stubVersions(
	handler: (request: BrowseRequest) => { versions: unknown[] } | Promise<{ versions: unknown[] }>
) {
	const requests: BrowseRequest[] = [];
	const optionsSeen: unknown[] = [];
	const stub: BrowseClient = {
		getModVersions: async (request, options) => {
			requests.push(request);
			optionsSeen.push(options);
			return handler(request);
		}
	};
	(rpcClient as unknown as { modBrowse: BrowseClient }).modBrowse = stub;
	return { requests, optionsSeen };
}

function stubInstalls(handler: (request: AddModRequest) => unknown | Promise<unknown>) {
	const installs: AddModRequest[] = [];
	const installOptions: unknown[] = [];
	(rpcClient as unknown as { packwiz: Record<string, unknown> }).packwiz = {
		addPackMod: async (request: AddModRequest, options?: unknown) => {
			installs.push(request);
			installOptions.push(options);
			return handler(request);
		}
	};
	return { installs, installOptions };
}

afterEach(() => {
	(rpcClient as unknown as { modBrowse: typeof originalBrowseClient }).modBrowse =
		originalBrowseClient;
	(rpcClient as unknown as { packwiz: typeof originalPackwizClient }).packwiz =
		originalPackwizClient;
});

function fixture(overrides: Partial<DependencyInstallInput> = {}) {
	const input: DependencyInstallInput = {
		deps: [],
		platform: 'modrinth',
		id: 'root-mod',
		side: 'both',
		packId: 'pack-1',
		modLoader: 'Fabric',
		mcVersion: '1.20.1',
		existingMods: [] as InstalledPackMod[],
		...overrides
	};
	return input;
}

function singleVersion(overrides: Record<string, unknown> = {}): Record<string, unknown> {
	return {
		id: 'v1',
		versionNumber: '0.1',
		name: 'Fabric API',
		versionType: 'release',
		fileName: 'fabric-api-0.1.jar',
		downloadUrl: 'https://dl/fabric-api-0.1.jar',
		fileSize: 42n,
		dependencies: [],
		...overrides
	};
}

const EXPECTED_VERSION_REQUEST: BrowseRequest = {
	serverId: 'none',
	project: 'fapi',
	platform: 'modrinth',
	loader: 'fabric',
	mcVersion: '1.20.1'
};

describe('studio dependency reconciliation', () => {
	test('installs required dependencies with exact requests', async () => {
		const deps: VersionDependency[] = [
			{ project_id: 'fapi', dependency_type: 'required' },
			{ project_id: 'cloth-config', dependency_type: 'optional' },
			{ dependency_type: 'required' }
		];
		const { requests, optionsSeen } = stubVersions(() => ({ versions: [singleVersion()] }));
		const { installs, installOptions } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 1);
		assert.deepEqual(requests, [EXPECTED_VERSION_REQUEST]);
		// Silent: the dependency walk skips failed lookups without a global toast.
		assert.deepEqual(optionsSeen, [silentCallOptions]);
		assert.deepEqual(installOptions, [silentCallOptions]);
		assert.deepEqual(installs, [
			{
				packId: 'pack-1',
				mod: {
					slug: 'fapi',
					name: 'Fabric API',
					fileName: 'fabric-api-0.1.jar',
					side: 'both',
					platform: 'modrinth',
					projectId: 'fapi',
					versionId: 'v1',
					downloadUrl: 'https://dl/fabric-api-0.1.jar',
					fileSize: 42n,
					pinned: false,
					kind: '',
					optional: false,
					default: false,
					optionDescription: '',
					hash: '',
					hashFormat: '',
					sha512: ''
				},
				resolveDependencies: false,
				loader: '',
				mcVersion: ''
			}
		]);
	});

	test('missing dependency_type defaults to required', async () => {
		const deps: VersionDependency[] = [{ project_id: 'fapi' }];
		const { requests } = stubVersions(() => ({ versions: [singleVersion()] }));
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 1);
		assert.deepEqual(requests, [EXPECTED_VERSION_REQUEST]);
		assert.equal(installs.length, 1);
	});

	test('does not reinstall mods already in the pack', async () => {
		const deps: VersionDependency[] = [
			{ project_id: 'fapi', dependency_type: 'required' },
			{ project_id: 'jei', dependency_type: 'required' }
		];
		const existing: InstalledPackMod[] = [
			{ slug: 'fabric-api', project_id: 'fapi' },
			{ slug: 'jei' }
		];
		const { requests } = stubVersions(() => {
			assert.fail('no version lookup may run for installed mods');
		});
		const { installs } = stubInstalls(() => {
			assert.fail('no install may run for installed mods');
		});

		const added = await installRequiredDependencies(fixture({ deps, existingMods: existing }));

		assert.equal(added, 0);
		assert.equal(requests.length, 0);
		assert.equal(installs.length, 0);
	});

	test('case-insensitive slug collisions skip after the version lookup', async () => {
		const deps: VersionDependency[] = [{ project_id: 'fapi', dependency_type: 'required' }];
		const existing: InstalledPackMod[] = [{ slug: 'Fapi', project_id: 'other' }];
		const { requests } = stubVersions(() => ({ versions: [singleVersion()] }));
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps, existingMods: existing }));

		assert.equal(added, 0);
		assert.equal(requests.length, 1);
		assert.equal(installs.length, 0);
	});

	test('seeds visited keys with the added mod platform as fallback', async () => {
		const deps: VersionDependency[] = [{ project_id: 'shared', dependency_type: 'required' }];
		const existing: InstalledPackMod[] = [{ slug: 'shared-mod', project_id: 'shared' }];
		const { requests } = stubVersions(() => {
			assert.fail('an existing mod without platform must still be seeded');
		});
		const { installs } = stubInstalls(() => {
			assert.fail('an existing mod must not be installed again');
		});

		const added = await installRequiredDependencies(fixture({ deps, existingMods: existing }));

		assert.equal(added, 0);
		assert.equal(requests.length, 0);
		assert.equal(installs.length, 0);
	});

	test('never reinstalls the added mod itself', async () => {
		const deps: VersionDependency[] = [{ project_id: 'root-mod', dependency_type: 'required' }];
		const { requests } = stubVersions(() => {
			assert.fail('the added mod is visited before the walk');
		});
		const { installs } = stubInstalls(() => {
			assert.fail('the added mod must not be installed again');
		});

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 0);
		assert.equal(requests.length, 0);
		assert.equal(installs.length, 0);
	});

	test('guards cycles through the visited set', async () => {
		const deps: VersionDependency[] = [{ project_id: 'a', dependency_type: 'required' }];
		const { requests } = stubVersions((request) => ({
			versions: [
				singleVersion({
					dependencies: [
						{ projectId: request.project === 'a' ? 'b' : 'a', dependencyType: 'required' }
					]
				})
			]
		}));
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 2);
		assert.deepEqual(
			requests.map((request) => request.project),
			['a', 'b']
		);
		assert.equal(installs.length, 2);
	});

	test('bounds the walk at three dependency levels', async () => {
		const deps: VersionDependency[] = [{ project_id: 'd1', dependency_type: 'required' }];
		const { requests } = stubVersions((request) => {
			const level = Number(request.project.replace('d', '')) || 0;
			return {
				versions: [
					singleVersion({
						dependencies: [{ projectId: `d${level + 1}`, dependencyType: 'required' }]
					})
				]
			};
		});
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 4);
		assert.equal(installs.length, 4);
		assert.ok(!requests.some((request) => request.project === 'd5'));
	});

	test('skips dependencies whose version lookup fails and keeps siblings', async () => {
		const deps: VersionDependency[] = [
			{ project_id: 'broken', dependency_type: 'required' },
			{ project_id: 'jei', dependency_type: 'required' }
		];
		const { requests, optionsSeen } = stubVersions((request) => {
			if (request.project === 'broken') throw new Error('not found');
			return { versions: [singleVersion()] };
		});
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 1);
		assert.deepEqual(
			requests.map((request) => request.project),
			['broken', 'jei']
		);
		// Best-effort skips stay silent even when the lookup fails.
		assert.deepEqual(optionsSeen, [silentCallOptions, silentCallOptions]);
		assert.equal(installs.length, 1);
		assert.equal(installs[0].mod.slug, 'jei');
	});

	test('skips dependencies with no compatible versions', async () => {
		const deps: VersionDependency[] = [{ project_id: 'fapi', dependency_type: 'required' }];
		const { requests } = stubVersions(() => ({ versions: [] }));
		const { installs } = stubInstalls(() => ({ success: true }));

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 0);
		assert.deepEqual(requests, [EXPECTED_VERSION_REQUEST]);
		assert.equal(installs.length, 0);
	});

	test('continues past failed install calls', async () => {
		const deps: VersionDependency[] = [
			{ project_id: 'rejected', dependency_type: 'required' },
			{ project_id: 'jei', dependency_type: 'required' }
		];
		const { requests } = stubVersions(() => ({ versions: [singleVersion()] }));
		const { installs } = stubInstalls((request) => {
			if (request.mod.slug === 'rejected') throw new Error('nope');
			return { success: true };
		});

		const added = await installRequiredDependencies(fixture({ deps }));

		assert.equal(added, 1);
		assert.equal(requests.length, 2);
		assert.equal(installs.length, 2);
	});
});
