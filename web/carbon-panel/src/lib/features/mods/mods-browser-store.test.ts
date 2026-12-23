// SPDX-License-Identifier: MPL-2.0

// Behavior tests for the shared mods-browser state machine. Bun does not
// compile Svelte runes, so `$state` is mocked as an identity before the module
// is imported (the same isolation the websocket store test relies on) and the
// machine is driven purely through its events.

import { describe, test } from 'node:test';
import assert from 'node:assert/strict';

(globalThis as unknown as { $state: <T>(v: T) => T }).$state = (v) => v;

const { createModsBrowserStore } = await import('./mods-browser-store.svelte');
type Store = ReturnType<typeof createModsBrowserStore>;

import type { ModsBrowserPorts } from './mods-browser-store.svelte';
import type { PlanVersion } from './dependency-plan';

const result = (id: string, platform = 'modrinth') => ({
	id,
	slug: id,
	title: id,
	description: '',
	iconUrl: '',
	author: '',
	downloads: 1,
	categories: [],
	platform,
	installed: false
});

const version = (id: string, deps: PlanVersion['dependencies'] = []): PlanVersion => ({
	id,
	version_number: id,
	name: id,
	version_type: 'release',
	file_name: `${id}.jar`,
	download_url: `https://cdn/${id}.jar`,
	file_size: 1,
	dependencies: deps
});

function deferred<T>() {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
}

function makePorts(overrides: Partial<ModsBrowserPorts> = {}): ModsBrowserPorts {
	return {
		search: async () => ({ results: [result('mod-a')] }),
		versions: async () => ({
			versions: [version('1.0.0', [{ project_id: 'required-dep', dependency_type: 'required' }])]
		}),
		install: async () => ({
			success: true,
			installed: ['1.0.0.jar'],
			errors: [],
			message: 'Installed'
		}),
		...overrides
	};
}

function makeStore(overrides: Partial<ModsBrowserPorts> = {}): Store {
	return createModsBrowserStore(makePorts(overrides));
}

const serverTarget = {
	kind: 'server' as const,
	id: 'srv-1',
	loader: 'fabric',
	mcVersion: '1.21.1'
};

async function openWithResults(): Promise<Store> {
	const store = makeStore();
	store.setTarget(serverTarget);
	await store.submitSearch();
	return store;
}

async function installSingleFile(fileName: string | undefined, installed: string[]) {
	const store = makeStore({
		install: async () => ({ success: true, installed, errors: [], message: 'ok' })
	});
	store.setTarget(serverTarget);
	await store.submitSearch();
	const response = await store.installServerItems({
		items: [{ name: 'Root', file_name: fileName as string, download_url: 'u' }],
		root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 0 },
		rootFileName: fileName as string
	});
	return { store, response };
}

describe('mods browser store — catalog region', () => {
	test('a search round-trips through the ports and clears the error state', async () => {
		const store = await openWithResults();
		assert.equal(store.searching, false);
		assert.equal(store.results.length, 1);
		assert.equal(store.results[0].id, 'mod-a');
		assert.equal(store.searchError, '');
	});

	test('a slow earlier search response can never overwrite newer results (E15)', async () => {
		const first = deferred<{ results: ReturnType<typeof result>[] }>();
		const second = deferred<{ results: ReturnType<typeof result>[] }>();
		const queue = [first.promise, second.promise];
		const store = makeStore({
			search: () => queue.shift() as Promise<{ results: ReturnType<typeof result>[] }>
		});
		store.setTarget(serverTarget);
		const firstRun = store.submitSearch();
		const secondRun = store.submitSearch();
		second.resolve({ results: [result('newer')] });
		await secondRun;
		assert.deepEqual(
			store.results.map((entry) => entry.id),
			['newer']
		);
		first.resolve({ results: [result('stale')] });
		await firstRun;
		assert.deepEqual(
			store.results.map((entry) => entry.id),
			['newer'],
			'the superseded response must be dropped'
		);
		assert.equal(store.searching, false);
	});

	test('setPlatform switches the catalog and re-searches', async () => {
		const requests: string[] = [];
		const store = makeStore({
			search: async (request) => {
				requests.push(request.platform);
				return { results: [] };
			}
		});
		store.setTarget(serverTarget);
		await store.setPlatform('curseforge');
		assert.equal(store.platform, 'curseforge');
		assert.deepEqual(requests, ['curseforge']);
	});

	test('search failures land in a recoverable error state, not an empty success', async () => {
		const store = makeStore({
			search: async () => {
				throw new Error('provider unreachable');
			}
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		assert.match(store.searchError, /provider unreachable/);
		assert.equal(store.results.length, 0);
		assert.equal(store.searching, false);
	});

	test('partial provider failure keeps results and exposes warnings', async () => {
		const store = makeStore({
			search: async () => ({
				results: [result('survivor')],
				warnings: ['hangar: API error, status 500']
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		assert.equal(store.searchError, '');
		assert.deepEqual(
			store.results.map((entry) => entry.id),
			['survivor']
		);
		assert.deepEqual(store.searchWarnings, ['hangar: API error, status 500']);
	});

	test('a true empty success clears warnings and stays empty', async () => {
		let response: { results: ReturnType<typeof result>[]; warnings?: string[] } = {
			results: [result('survivor')],
			warnings: ['modrinth: network error']
		};
		const store = makeStore({ search: async () => response });
		store.setTarget(serverTarget);
		await store.submitSearch();
		response = { results: [], warnings: [] };
		await store.submitSearch();
		assert.equal(store.searchError, '');
		assert.equal(store.results.length, 0);
		assert.deepEqual(store.searchWarnings, []);
	});

	test('a total failure still wins over stale warnings', async () => {
		let fail = false;
		const store = makeStore({
			search: async () => {
				if (fail) throw new Error('provider search unavailable: no mod provider responded');
				return { results: [], warnings: ['hangar: network error'] };
			}
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		assert.equal(store.searchWarnings.length, 1);
		fail = true;
		await store.submitSearch();
		assert.match(store.searchError, /provider search unavailable/);
		assert.deepEqual(store.searchWarnings, []);
	});
});

describe('mods browser store — detail region', () => {
	test('selectResult loads versions and pre-selects required dependencies', async () => {
		const store = await openWithResults();
		await store.selectResult(store.results[0]);
		assert.equal(store.versions.length, 1);
		assert.equal(store.selectedVersion?.id, '1.0.0');
		assert.equal(store.dependencySelection['required-dep'], true);
	});

	test('a stale versions response is dropped when a newer result is selected (E15)', async () => {
		const first = deferred<{ versions: PlanVersion[] }>();
		const second = deferred<{ versions: PlanVersion[] }>();
		const queue = [first.promise, second.promise];
		const guarded = createModsBrowserStore({
			...makePorts(),
			versions: () => queue.shift() as Promise<{ versions: PlanVersion[] }>
		});
		guarded.setTarget(serverTarget);
		await guarded.submitSearch();
		const runA = guarded.selectResult(result('a'));
		const runB = guarded.selectResult(result('b'));
		second.resolve({ versions: [version('b-1')] });
		await runB;
		assert.deepEqual(
			guarded.versions.map((entry) => entry.id),
			['b-1']
		);
		first.resolve({ versions: [version('a-1')] });
		await runA;
		assert.equal(guarded.selectedResult?.id, 'b', 'the newer selection must win');
		assert.deepEqual(
			guarded.versions.map((entry) => entry.id),
			['b-1'],
			'the superseded versions response must be dropped'
		);
	});

	test('selectResult is refused while an install is running (selection retention)', async () => {
		const install = deferred<{
			success: boolean;
			installed: string[];
			errors: string[];
			message: string;
		}>();
		const store = makeStore({ install: () => install.promise });
		store.setTarget(serverTarget);
		await store.submitSearch();
		const run = store.installServerItems({
			items: [{ name: 'm', file_name: 'm.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'm', title: 'm', version: '1', depCount: 0 },
			rootFileName: 'm.jar'
		});
		assert.equal(store.installing, true);
		await store.selectResult(result('other'));
		assert.equal(store.selectedResult, null, 'selection must not change mid-install');
		install.resolve({ success: true, installed: ['m.jar'], errors: [], message: 'ok' });
		await run;
	});

	test('version lookup failures land in a dedicated error state', async () => {
		const store = makeStore({
			versions: async () => {
				throw new Error('versions outage');
			}
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.selectResult(store.results[0]);
		assert.match(store.versionsError, /versions outage/);
		assert.equal(store.loadingVersions, false);
	});
});

describe('mods browser store — install region', () => {
	test('per-item outcomes distinguish installed from failed files (E10)', async () => {
		const store = makeStore({
			install: async () => ({
				success: true,
				installed: ['root.jar'],
				errors: [],
				message: 'Installed'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.installServerItems({
			items: [
				{ name: 'Root', file_name: 'root.jar', download_url: 'u1' },
				{ name: 'Dep', file_name: 'dep.jar', download_url: 'u2' }
			],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 1 },
			rootFileName: 'root.jar'
		});
		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[
				['Root', 'green'],
				['Dep', 'red']
			]
		);
		assert.match(store.installOutcomes[1].detail ?? '', /Not installed/);
	});

	test('a dependency-only install is never recorded as the root mod (E10)', async () => {
		const store = makeStore({
			install: async () => ({
				success: true,
				installed: ['dep.jar'],
				errors: [],
				message: 'Installed'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();

		const response = await store.installServerItems({
			items: [
				{ name: 'Root', file_name: 'root.jar', download_url: 'u1' },
				{ name: 'Dep', file_name: 'dep.jar', download_url: 'u2' }
			],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 1 },
			rootFileName: 'root.jar'
		});

		assert.equal(response.success, false, 'only the dependency was installed');
		assert.equal(
			response.message,
			'The selected mod file root.jar was not installed.',
			'the message must not claim dependencies were the only installed items'
		);
		assert.equal(store.sessionCount, 0, 'the root mod must not be recorded as installed');
		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[
				['Root', 'red'],
				['Dep', 'green']
			],
			'per-item outcome rows stay visible'
		);
	});

	test('a padded or path-bearing root file name matches the installed basename', async () => {
		const store = makeStore({
			install: async () => ({
				success: true,
				installed: ['root.jar'],
				errors: [],
				message: 'Installed'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();

		const response = await store.installServerItems({
			items: [{ name: 'Root', file_name: '  mods/root.jar  ', download_url: 'u1' }],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 0 },
			rootFileName: '  mods/root.jar  '
		});

		assert.equal(response.success, true, 'the trimmed basename must match the server list');
		assert.equal(store.sessionCount, 1);
		assert.equal(store.sessionInstalled[0].key, 'modrinth:root');
		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[['Root', 'green']],
			'the padded/path-bearing root row must use the same basename match'
		);
	});

	test('a slash-separated name compares by the Unix basename', async () => {
		const { store, response } = await installSingleFile('foo/bar.jar', ['bar.jar']);
		assert.equal(response.success, true, 'the last slash segment is the installed file');
		assert.equal(store.installOutcomes[0].tone, 'green');
	});

	test('a trailing slash is stripped like filepath.Base', async () => {
		const { store, response } = await installSingleFile('bar.jar/', ['bar.jar']);
		assert.equal(response.success, true, 'the server drops the trailing separator');
		assert.equal(store.installOutcomes[0].tone, 'green');
	});

	test('a backslash is a filename character, not a path separator', async () => {
		const different = await installSingleFile('mods\\bar.jar', ['bar.jar']);
		assert.equal(
			different.response.success,
			false,
			'Unix would install the literal backslash name, so a bare bar.jar must not match'
		);
		assert.equal(different.store.installOutcomes[0].tone, 'red');

		const exact = await installSingleFile('mods\\bar.jar', ['mods\\bar.jar']);
		assert.equal(exact.response.success, true, 'the literal backslash name is the basename');
		assert.equal(exact.store.installOutcomes[0].tone, 'green');
	});

	test('an empty or undefined name never matches an installed entry', async () => {
		const empty = await installSingleFile('', ['']);
		assert.equal(empty.response.success, false, 'an empty basename is not installed');
		assert.equal(empty.store.installOutcomes[0].tone, 'red');

		const missing = await installSingleFile(undefined, ['']);
		assert.equal(missing.response.success, false, 'a missing name must not throw or match');
		assert.equal(missing.store.installOutcomes[0].tone, 'red');
	});

	test('the root mod is recorded when only a dependency failed', async () => {
		const store = makeStore({
			install: async () => ({
				success: true,
				installed: ['root.jar'],
				errors: ['failed to save dep: disk full'],
				message: 'Installed'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();

		const response = await store.installServerItems({
			items: [
				{ name: 'Root', file_name: 'root.jar', download_url: 'u1' },
				{ name: 'Dep', file_name: 'dep.jar', download_url: 'u2' }
			],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 1 },
			rootFileName: 'root.jar'
		});

		assert.equal(response.success, true);
		assert.equal(store.sessionCount, 1);
		assert.equal(store.sessionInstalled[0].key, 'modrinth:root');
		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[
				['Root', 'green'],
				['Dep', 'red']
			]
		);
	});

	test('unresolved dependencies are appended and never silently dropped (E9)', async () => {
		const store = await openWithResults();
		await store.installServerItems({
			items: [{ name: 'Root', file_name: 'root.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '1', depCount: 1 },
			rootFileName: 'root.jar',
			unresolvedCount: 1
		});
		store.appendOutcomes([
			{
				key: 'dep:flaky',
				label: 'Flaky API',
				tone: 'yellow',
				detail: 'Unresolved: provider outage'
			}
		]);
		const skipped = store.installOutcomes.find((row) => row.key === 'dep:flaky');
		assert.ok(skipped, 'the unresolved dependency must be visible');
		assert.equal(skipped.tone, 'yellow');
	});

	test('a successful install appends exactly one session entry', async () => {
		const store = makeStore({
			install: async () => ({
				success: true,
				installed: ['root.jar'],
				errors: [],
				message: 'Installed'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.installServerItems({
			items: [{ name: 'Root', file_name: 'root.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'root', title: 'Root', version: '2.0', depCount: 2 },
			rootFileName: 'root.jar'
		});
		assert.equal(store.sessionCount, 1);
		assert.equal(store.sessionInstalled[0].key, 'modrinth:root');
		assert.equal(store.sessionInstalled[0].version, '2.0');
	});

	test('closing the dialog mid-install resets installing so reopen is not stuck (E7)', async () => {
		const install = deferred<{
			success: boolean;
			installed: string[];
			errors: string[];
			message: string;
		}>();
		const store = makeStore({ install: () => install.promise });
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.selectResult(store.results[0]);
		const run = store.installServerItems({
			items: [{ name: 'm', file_name: 'm.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'm', title: 'm', version: '1', depCount: 0 },
			rootFileName: 'm.jar'
		});
		store.closeDialog();
		assert.equal(store.installing, false, 'CLOSE must reset the install region');
		assert.equal(store.selectedResult, null);
		install.resolve({ success: true, installed: ['m.jar'], errors: [], message: 'ok' });
		await run;
		assert.equal(store.installing, false);
	});

	test('a stale install response after close+reopen cannot touch a newer install', async () => {
		const first = deferred<{
			success: boolean;
			installed: string[];
			errors: string[];
			message: string;
		}>();
		const second = deferred<{
			success: boolean;
			installed: string[];
			errors: string[];
			message: string;
		}>();
		const queue = [first.promise, second.promise];
		const store = makeStore({
			install: () =>
				queue.shift() as Promise<{
					success: boolean;
					installed: string[];
					errors: string[];
					message: string;
				}>
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		const runA = store.installServerItems({
			items: [{ name: 'a', file_name: 'a.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'a', title: 'a', version: '1', depCount: 0 },
			rootFileName: 'a.jar'
		});
		store.closeDialog();
		store.openDialog();
		const runB = store.installServerItems({
			items: [{ name: 'b', file_name: 'b.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'b', title: 'b', version: '2', depCount: 0 },
			rootFileName: 'b.jar'
		});
		assert.equal(store.installing, true, 'install B owns the region');
		first.resolve({ success: true, installed: ['a.jar'], errors: [], message: 'ok' });
		await runA;
		assert.equal(
			store.installing,
			true,
			'the stale response must not release the region while B is in flight'
		);
		assert.equal(store.installOutcomes.length, 0, "A's outcomes must be dropped");
		assert.equal(store.sessionCount, 0, 'A must not append a session entry');
		second.resolve({ success: true, installed: ['b.jar'], errors: [], message: 'ok' });
		await runB;
		assert.equal(store.installing, false, 'installing reflects B');
		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[['b', 'green']]
		);
		assert.equal(store.sessionCount, 1);
		assert.equal(store.sessionInstalled[0].key, 'modrinth:b');
		assert.equal(store.sessionInstalled[0].version, '2');
	});

	test('abandoning a dependency plan clears installing and drops its stale selection', async () => {
		const lookup = deferred<{ versions: PlanVersion[] }>();
		const store = makeStore({ versions: () => lookup.promise });
		store.setTarget(serverTarget);
		const selected = version('a', [{ project_id: 'dep-a', dependency_type: 'required' }]);
		store.selectVersion(selected);
		const installToken = store.beginInstall();
		const planning = store.planDependencies({
			version: selected,
			platform: 'modrinth',
			loader: 'fabric',
			mcVersion: '1.21.1'
		});
		assert.equal(store.installing, true);

		store.closeDetail();
		assert.equal(store.installing, false, 'BACK must abandon the install region immediately');
		assert.deepEqual(store.dependencySelection, {});

		lookup.resolve({
			versions: [version('dep-a-1', [{ project_id: 'transitive-a', dependency_type: 'required' }])]
		});
		await planning;

		assert.deepEqual(
			store.dependencySelection,
			{},
			'a plan for the abandoned detail must not write its selection'
		);
		store.endInstall(installToken);
		assert.equal(store.installing, false, 'the abandoned install must stay released');
	});

	test('BACK clears the visible install flag but keeps the newer install token current', () => {
		const store = makeStore();
		store.setTarget(serverTarget);

		const staleToken = store.beginInstall();
		const newerToken = store.beginInstall();
		assert.equal(store.installing, true, 'the newer beginInstall owns the region');

		store.closeDetail();
		assert.equal(store.installing, false, 'BACK must release the visible install flag');

		// BACK does not invalidate the install token, so a region re-entered
		// after it still has an owner: only the token that began that region
		// may release it. Both the stale token and the pre-BACK newer token
		// are superseded, so neither may clear it.
		const currentToken = store.beginInstall();
		store.endInstall(staleToken);
		assert.equal(store.installing, true, 'ending a stale token must not release the region');
		store.endInstall(newerToken);
		assert.equal(store.installing, true, 'ending a superseded token must not release the region');
		store.endInstall(currentToken);
		assert.equal(store.installing, false, 'the current token releases the region');
	});

	test('an install response that resolves after BACK still records its result', async () => {
		const install = deferred<{
			success: boolean;
			installed: string[];
			errors: string[];
			message: string;
		}>();
		const store = makeStore({ install: () => install.promise });
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.selectResult(store.results[0]);

		const run = store.installServerItems({
			items: [{ name: 'm', file_name: 'm.jar', download_url: 'u' }],
			root: { platform: 'modrinth', id: 'm', title: 'm', version: '1', depCount: 0 },
			rootFileName: 'm.jar'
		});
		store.closeDetail();
		assert.equal(store.installing, false, 'BACK must release the visible install flag');

		install.resolve({ success: true, installed: ['m.jar'], errors: [], message: 'ok' });
		await run;

		assert.deepEqual(
			store.installOutcomes.map((row) => [row.label, row.tone]),
			[['m', 'green']],
			'a successful response that completes after BACK must still record its outcome'
		);
		assert.equal(store.sessionCount, 1, 'the install must still be counted in the session');
		assert.equal(store.sessionInstalled[0].key, 'modrinth:m');
		assert.equal(store.installing, false);
	});

	test('overlapping plans keep the newer selection and install ownership', async () => {
		const firstLookup = deferred<{ versions: PlanVersion[] }>();
		const secondLookup = deferred<{ versions: PlanVersion[] }>();
		const queue = [firstLookup.promise, secondLookup.promise];
		const store = makeStore({
			versions: () => queue.shift() as Promise<{ versions: PlanVersion[] }>
		});
		store.setTarget(serverTarget);

		const versionA = version('a', [{ project_id: 'dep-a', dependency_type: 'required' }]);
		store.selectVersion(versionA);
		const tokenA = store.beginInstall();
		const planA = store.planDependencies({
			version: versionA,
			platform: 'modrinth',
			loader: 'fabric',
			mcVersion: '1.21.1'
		});

		const versionB = version('b', [{ project_id: 'dep-b', dependency_type: 'required' }]);
		store.selectVersion(versionB);
		const tokenB = store.beginInstall();
		const planB = store.planDependencies({
			version: versionB,
			platform: 'modrinth',
			loader: 'fabric',
			mcVersion: '1.21.1'
		});

		secondLookup.resolve({
			versions: [version('dep-b-1', [{ project_id: 'transitive-b', dependency_type: 'required' }])]
		});
		await planB;
		const selectionB = { ...store.dependencySelection };
		assert.deepEqual(selectionB, { 'dep-b': true, 'transitive-b': true });

		firstLookup.resolve({
			versions: [version('dep-a-1', [{ project_id: 'transitive-a', dependency_type: 'required' }])]
		});
		await planA;

		assert.deepEqual(
			store.dependencySelection,
			selectionB,
			'the older plan must not overwrite the newer target selection'
		);
		store.endInstall(tokenA);
		assert.equal(
			store.installing,
			true,
			"the older plan's completion must not release the newer install"
		);
		store.endInstall(tokenB);
		assert.equal(store.installing, false, 'the current install owns the release');
	});

	test('a superseded wizard install completion cannot clear a newer installing flag', async () => {
		const store = makeStore();
		store.setTarget({ kind: 'wizard', id: '', loader: 'fabric', mcVersion: '1.21.1' });

		const firstCompletion = deferred<void>();
		const firstInstall = (async () => {
			const token = store.beginInstall();
			await firstCompletion.promise;
			store.endInstall(token);
		})();
		assert.equal(store.installing, true);

		store.closeDialog();
		const secondToken = store.beginInstall();
		firstCompletion.resolve();
		await firstInstall;
		assert.equal(
			store.installing,
			true,
			'the closeDialog-superseded completion must not release the new install'
		);

		const secondCompletion = deferred<void>();
		const secondInstall = (async () => {
			const token = store.beginInstall();
			await secondCompletion.promise;
			store.endInstall(token);
		})();
		store.setTarget({ kind: 'wizard', id: 'other', loader: 'forge', mcVersion: '1.20.1' });
		const currentToken = store.beginInstall();
		secondCompletion.resolve();
		await secondInstall;
		assert.equal(
			store.installing,
			true,
			'the target-superseded completion must not release the new install'
		);

		store.endInstall(secondToken);
		store.endInstall(currentToken);
		assert.equal(store.installing, false, 'the current install can still release the region');
	});

	test('multi-item failures attribute each error to its own item (E10)', async () => {
		const store = makeStore({
			install: async () => ({
				success: false,
				installed: [],
				errors: ['failed to download root-mod: HTTP 404', 'failed to save dep-mod: disk full'],
				message: 'Failed to install selected mods'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		const response = await store.installServerItems({
			items: [
				{ name: 'root-mod', file_name: 'root.jar', download_url: 'u1' },
				{ name: 'dep-mod', file_name: 'dep.jar', download_url: 'u2' }
			],
			root: { platform: 'modrinth', id: 'root-mod', title: 'root-mod', version: '1', depCount: 1 },
			rootFileName: 'root.jar'
		});
		assert.equal(response.success, false);
		assert.equal(
			response.message,
			'Failed to install selected mods',
			'a server-reported failure keeps its own message'
		);
		assert.equal(store.sessionCount, 0);
		assert.match(store.installOutcomes[0].detail ?? '', /HTTP 404/);
		assert.match(store.installOutcomes[1].detail ?? '', /disk full/);
	});

	test('overlapping item names never borrow the root reason (E10)', async () => {
		const store = makeStore({
			install: async () => ({
				success: false,
				installed: [],
				errors: [
					'download Foo API failed with HTTP 404',
					'failed to publish Foo: permission denied',
					'incomplete download for Bar: unexpected EOF'
				],
				message: 'Failed to install selected mods'
			})
		});
		store.setTarget(serverTarget);
		await store.submitSearch();
		await store.installServerItems({
			items: [
				{ name: 'Foo API', file_name: 'foo-api.jar', download_url: 'u1' },
				{ name: 'Foo', file_name: 'foo.jar', download_url: 'u2' },
				{ name: 'Bar', file_name: 'bar.jar', download_url: 'u3' }
			],
			root: { platform: 'modrinth', id: 'foo-api', title: 'Foo API', version: '1', depCount: 2 },
			rootFileName: 'foo-api.jar'
		});
		assert.equal(store.installOutcomes[0].detail, 'download Foo API failed with HTTP 404');
		assert.equal(store.installOutcomes[1].detail, 'failed to publish Foo: permission denied');
		assert.equal(store.installOutcomes[2].detail, 'incomplete download for Bar: unexpected EOF');
	});

	test('closing keeps the query so a reopen re-runs it intentionally (E12)', async () => {
		const store = await openWithResults();
		store.query = 'sodium';
		store.closeDialog();
		assert.equal(store.query, 'sodium');
		assert.equal(store.results.length, 1, 'results stay until the next search');
	});
});

describe('mods browser store — opener context', () => {
	test('the first wizard catalog request keeps the compatible server-side filter', async () => {
		const requests: Array<{ serverId: string; loader: string; mcVersion: string; side?: string }> =
			[];
		const store = makeStore({
			search: async (request) => {
				requests.push(request);
				return { results: [] };
			}
		});
		store.setTarget({
			kind: 'wizard',
			id: '',
			loader: 'fabric',
			mcVersion: '1.21.1',
			side: 'server'
		});
		await store.openDialog();
		assert.deepEqual(
			[requests[0].serverId, requests[0].loader, requests[0].mcVersion, requests[0].side],
			['', 'fabric', '1.21.1', 'server'],
			'the opening request must match later wizard searches instead of searching unfiltered'
		);
	});

	test('opening for a provider without sides does not invent a side filter', async () => {
		const requests: Array<{ side?: string }> = [];
		const store = makeStore({
			search: async (request) => {
				requests.push(request);
				return { results: [] };
			}
		});
		store.setTarget({ kind: 'server', id: 'srv-1', loader: 'paper', mcVersion: '1.21.1' });
		await store.openDialog();
		assert.equal(requests[0].side, undefined);
	});

	test('an explicit manual filter overrides the opener default', async () => {
		const requests: Array<{ side?: string }> = [];
		const store = makeStore({
			search: async (request) => {
				requests.push(request);
				return { results: [] };
			}
		});
		store.setTarget({ ...serverTarget, side: 'server' });
		await store.openDialog();
		await store.submitSearch({ side: 'client' });
		assert.deepEqual(
			requests.map((request) => request.side),
			['server', 'client'],
			'manual searches keep their own filter'
		);
	});
});

describe('mods browser store — target identity', () => {
	test('TARGET_CHANGED resets everything and invalidates in-flight responses (E22)', async () => {
		const pending = deferred<{ results: ReturnType<typeof result>[] }>();
		const store = makeStore({ search: () => pending.promise });
		store.setTarget(serverTarget);
		const run = store.submitSearch();
		store.setTarget({ kind: 'wizard', id: '', loader: 'forge', mcVersion: '1.20.1' });
		pending.resolve({ results: [result('old-server')] });
		await run;
		assert.equal(store.results.length, 0, 'the stale target response must be dropped');
		assert.equal(store.target.loader, 'forge');
		assert.equal(store.query, '');
		assert.equal(store.sessionCount, 0);
	});
});
