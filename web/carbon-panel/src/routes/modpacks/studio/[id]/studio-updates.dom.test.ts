// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for OSS-448 in the pack studio route:
//  1. Reloading a pack or changing its Minecraft version must drop stale
//     "Update Ready" badges (and the Updates filter count) until Check updates
//     runs again.
//  2. Adding a catalog mod must let the operator pick among the already
//     resolved compatible versions, defaulting to a release build, and the
//     chosen version must be the one recorded in the pack.
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../../test/dom-setup.mjs';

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
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: {
		url: new URL('http://localhost/modpacks/studio/pack-1'),
		params: { id: 'pack-1' },
		data: {},
		state: {}
	}
}));
mock.module('svelte-sonner', () => ({
	toast: {
		success: () => {},
		error: () => {},
		info: () => {},
		warning: () => {},
		message: () => {},
		loading: () => {},
		dismiss: () => {},
		promise: () => {}
	}
}));

// --- Fake REST backend -------------------------------------------------------
type UpdateRow = {
	slug: string;
	name: string;
	platform: string;
	current_version_id: string;
	latest_version_id: string;
	latest_file_name: string;
	latest_download_url: string;
	update_available: boolean;
	pinned: boolean;
};

const updateRow: UpdateRow = {
	slug: 'alpha',
	name: 'Alpha',
	platform: 'modrinth',
	current_version_id: 'a1',
	latest_version_id: 'a2',
	latest_file_name: 'alpha-2.0.0.jar',
	latest_download_url: 'https://cdn.example/alpha-2.0.0.jar',
	update_available: true,
	pinned: false
};

let packMcVersion = '1.21.1';
let packModLoader = 'fabric';
let updates: UpdateRow[] = [];
let updateGate: Promise<void> | null = null;
let modPostBody: {
	slug: string;
	side: string;
	versionId: string;
	fileName: string;
} | null = null;
let packPutBody: Record<string, unknown> | null = null;
let packPutGate: Promise<void> | null = null;
const requests: string[] = [];

function json(body: unknown, status = 200): Response {
	return {
		ok: status >= 200 && status < 300,
		status,
		json: async () => body,
		text: async () => JSON.stringify(body)
	} as unknown as Response;
}

function currentPack() {
	return {
		id: 'pack-1',
		name: 'Test Pack',
		author: 'Tester',
		version: '1.0.0',
		mc_version: packMcVersion,
		mod_loader: packModLoader,
		loader_version: '0.16.0',
		updated_at: '2026-01-01T00:00:00Z',
		mods: [
			{
				slug: 'alpha',
				name: 'Alpha',
				file_name: 'alpha-1.0.0.jar',
				side: 'both',
				platform: 'modrinth',
				project_id: 'alpha-id',
				version_id: 'a1',
				download_url: 'https://cdn.example/alpha-1.0.0.jar',
				pinned: false
			}
		],
		datapacks: [],
		resourcepacks: [],
		shaderpacks: [],
		datapack_folder: 'datapacks'
	};
}

async function fakeApiFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
	const url = String(input);
	const method = init.method ?? 'GET';
	requests.push(`${method} ${url}`);

	if (url.includes('/loaders/')) return json({ versions: ['0.16.0'] });
	if (url.endsWith('/files')) return json({ files: [] });
	if (url.endsWith('/pack.toml')) {
		return { ok: true, status: 200, text: async () => '', json: async () => ({}) } as Response;
	}
	if (url.endsWith('/migrate')) {
		return json({
			compatible_count: 1,
			incompatible_count: 0,
			target_mc: packMcVersion,
			target_loader: 'fabric',
			mods: []
		});
	}
	if (method === 'PUT') {
		const body = JSON.parse(String(init.body)) as Record<string, unknown>;
		packPutBody = body;
		if (packPutGate) await packPutGate;
		packMcVersion = String(body.mc_version ?? packMcVersion);
		packModLoader = String(body.mod_loader ?? packModLoader);
		return json({});
	}
	return json(currentPack());
}

// The route imports every studio module through this helper, so stub it before
// the page is loaded.
mock.module('$lib/api/fetch', () => ({ apiFetch: fakeApiFetch }));

// --- Fake mod catalog RPC ----------------------------------------------------
const searchResult = {
	id: 'beta-mod-id',
	slug: 'beta-mod',
	title: 'Beta Mod',
	description: 'A mod with a beta first version',
	iconUrl: '',
	author: 'Tester',
	downloads: 10n,
	categories: ['utility'],
	platform: 'modrinth'
};

// Ordered like the catalog returns them: newest beta first, then a stable
// release, then an older alpha. The default choice must be the release (not
// versions[0]). The test deliberately picks the alpha, so neither an "always
// versions[0]" nor an "always default" build can satisfy the assertion.
const versionRows = [
	{
		id: 'v-beta',
		name: '2.0.0-beta',
		versionNumber: '2.0.0-beta',
		versionType: 'beta',
		fileName: 'beta-mod-2.0.0-beta.jar',
		downloadUrl: 'https://cdn.example/beta-mod-2.0.0-beta.jar',
		fileSize: 1n,
		dependencies: []
	},
	{
		id: 'v-release',
		name: '1.5.0',
		versionNumber: '1.5.0',
		versionType: 'release',
		fileName: 'beta-mod-1.5.0.jar',
		downloadUrl: 'https://cdn.example/beta-mod-1.5.0.jar',
		fileSize: 1n,
		dependencies: []
	},
	{
		id: 'v-alpha',
		name: '0.9.0-alpha',
		versionNumber: '0.9.0-alpha',
		versionType: 'alpha',
		fileName: 'beta-mod-0.9.0-alpha.jar',
		downloadUrl: 'https://cdn.example/beta-mod-0.9.0-alpha.jar',
		fileSize: 1n,
		dependencies: []
	}
];

const { rpcClient } = await import('$lib/api/rpc-client');
const modBrowse = rpcClient.modBrowse as unknown as {
	searchMods: (...args: unknown[]) => Promise<unknown>;
	getModVersions: (...args: unknown[]) => Promise<unknown>;
};
const realModBrowse = {
	searchMods: modBrowse.searchMods,
	getModVersions: modBrowse.getModVersions
};
const packwiz = rpcClient.packwiz as unknown as {
	getPack: (...args: unknown[]) => Promise<unknown>;
	updatePack: (...args: unknown[]) => Promise<unknown>;
	migratePack: (...args: unknown[]) => Promise<unknown>;
	checkUpdates: (...args: unknown[]) => Promise<unknown>;
	refreshPack: (...args: unknown[]) => Promise<unknown>;
	updatePackMod: (...args: unknown[]) => Promise<unknown>;
	deletePackMod: (...args: unknown[]) => Promise<unknown>;
	addPackMod: (...args: unknown[]) => Promise<unknown>;
};
const realPackwiz = {
	getPack: packwiz.getPack,
	updatePack: packwiz.updatePack,
	migratePack: packwiz.migratePack,
	checkUpdates: packwiz.checkUpdates,
	refreshPack: packwiz.refreshPack,
	updatePackMod: packwiz.updatePackMod,
	deletePackMod: packwiz.deletePackMod,
	addPackMod: packwiz.addPackMod
};

function currentProtoPack() {
	const pack = currentPack();
	return {
		id: pack.id,
		name: pack.name,
		author: pack.author,
		version: pack.version,
		mcVersion: pack.mc_version,
		modLoader: pack.mod_loader,
		loaderVersion: pack.loader_version,
		updatedAt: pack.updated_at,
		mods: pack.mods.map((mod) => ({
			slug: mod.slug,
			name: mod.name,
			fileName: mod.file_name,
			side: mod.side,
			platform: mod.platform,
			projectId: mod.project_id,
			versionId: mod.version_id,
			downloadUrl: mod.download_url,
			fileSize: 0n,
			pinned: mod.pinned,
			kind: 'mod',
			optional: false,
			default: false,
			optionDescription: '',
			hash: '',
			hashFormat: '',
			sha512: ''
		})),
		datapacks: [],
		resourcepacks: [],
		shaderpacks: [],
		datapackFolder: pack.datapack_folder,
		options: ''
	};
}

packwiz.getPack = async () => ({ pack: currentProtoPack() });
packwiz.updatePack = async (request) => {
	const pack = (request as { pack?: { mcVersion?: string; modLoader?: string } }).pack;
	packPutBody = {
		mc_version: pack?.mcVersion,
		mod_loader: pack?.modLoader
	};
	if (packPutGate) await packPutGate;
	packMcVersion = String(pack?.mcVersion ?? packMcVersion);
	packModLoader = String(pack?.modLoader ?? packModLoader);
	return { success: true };
};
packwiz.migratePack = async () => ({
	report: {
		packId: 'pack-1',
		currentMc: packMcVersion,
		currentLoader: packModLoader,
		targetMc: packMcVersion,
		targetLoader: 'fabric',
		totalMods: 0,
		compatibleCount: 1,
		incompatibleCount: 0,
		mods: []
	}
});
packwiz.checkUpdates = async () => {
	if (updateGate) await updateGate;
	return {
		updates: updates.map((row) => ({
			slug: row.slug,
			name: row.name,
			kind: 'mod',
			platform: row.platform,
			currentVersionId: row.current_version_id,
			latestVersionId: row.latest_version_id,
			latestFileName: row.latest_file_name,
			latestDownloadUrl: row.latest_download_url,
			latestHashFormat: '',
			latestHash: '',
			latestSha512: '',
			changelog: '',
			updateAvailable: row.update_available,
			pinned: row.pinned
		}))
	};
};
packwiz.refreshPack = async () => ({ success: true, message: 'ok' });
packwiz.updatePackMod = async () => ({ success: true });
packwiz.deletePackMod = async () => ({ success: true });
packwiz.addPackMod = async (request) => {
	const mod = (request as { mod?: typeof modPostBody }).mod;
	modPostBody = mod ?? null;
	return { success: true };
};

const { mount, unmount } = await import('svelte');
const { default: StudioPackPage } = await import('./+page.svelte');

function flush(ms = 80): Promise<void> {
	return new Promise((resolve) => setTimeout(resolve, ms));
}

function bodyText(): string {
	return document.body.textContent ?? '';
}

function buttonWithText(text: string): HTMLButtonElement {
	const button = Array.from(document.querySelectorAll('button')).find((candidate) =>
		(candidate.textContent ?? '').includes(text)
	);
	assert.ok(button, `expected a button containing "${text}"`);
	return button;
}

function buttonByLabel(label: string): HTMLButtonElement {
	const button = document.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);
	assert.ok(button, `expected a button labelled "${label}"`);
	return button;
}

function selectForLabel(text: string): HTMLSelectElement {
	const label = Array.from(document.querySelectorAll('label')).find(
		(candidate) => (candidate.textContent ?? '').trim() === text
	);
	assert.ok(label, `expected a label "${text}"`);
	const element = document.getElementById((label as HTMLLabelElement).htmlFor);
	assert.ok(element instanceof HTMLSelectElement, `expected select associated with "${text}"`);
	return element;
}

function clickTab(id: string): void {
	const tab = document.querySelector(`[data-testid="tab-${id}"]`);
	assert.ok(tab, `expected tab "${id}"`);
	(tab as HTMLElement).click();
}

let mounted: Record<string, unknown> | null = null;

async function mountPage(): Promise<void> {
	const target = document.createElement('div');
	target.id = 'studio-test-root';
	document.body.appendChild(target);
	mounted = mount(StudioPackPage, { target }) as Record<string, unknown>;
	await flush();
}

afterEach(() => {
	if (mounted) {
		unmount(mounted);
		mounted = null;
	}
	document.body.innerHTML = '';
	updates = [];
	modPostBody = null;
	packPutBody = null;
	packPutGate = null;
	packMcVersion = '1.21.1';
	packModLoader = 'fabric';
	requests.length = 0;
});

after(() => {
	Object.assign(modBrowse, realModBrowse);
	Object.assign(packwiz, realPackwiz);
});

test('reloading a pack clears Update Ready badges and the Updates count', async () => {
	updates = [updateRow];
	await mountPage();

	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (1)'));

	clickTab('maintenance');
	await flush();
	buttonWithText('Run Refresh').click();
	await flush();

	// The refresh result is not a new availability check: the stale badge and
	// filter must be gone until Check updates runs again.
	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));

	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (1)'));
});

test('changing the Minecraft version clears stale update results', async () => {
	updates = [updateRow];
	await mountPage();

	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);

	const mcSelect = selectForLabel('Minecraft Version');
	const nextMc = Array.from(mcSelect.options)
		.map((option) => option.value)
		.find((value) => value && value !== '1.21.1');
	assert.ok(nextMc, 'expected another Minecraft version option');
	mcSelect.value = nextMc;
	mcSelect.dispatchEvent(new Event('change', { bubbles: true }));
	await flush(0);
	buttonWithText('Save Settings').click();
	await flush();

	assert.equal(packPutBody?.mc_version, nextMc);

	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));

	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (1)'));
});

test('changing only the mod loader clears stale update results', async () => {
	updates = [updateRow];
	await mountPage();

	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);

	// Same MC version, different loader: candidate filtering depends on both.
	const loaderSelect = selectForLabel('Mod Loader');
	loaderSelect.value = 'neoforge';
	loaderSelect.dispatchEvent(new Event('change', { bubbles: true }));
	await flush(0);
	buttonWithText('Save Settings').click();
	await flush();

	assert.equal(packPutBody?.mod_loader, 'neoforge');
	assert.equal(packPutBody?.mc_version, '1.21.1');

	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));
});

test('a runtime edit made during a save still invalidates updates when saved', async () => {
	updates = [updateRow];
	await mountPage();
	buttonWithText('Check Updates').click();
	await flush();
	assert.match(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (1)'));

	let releaseSave!: () => void;
	packPutGate = new Promise<void>((resolve) => (releaseSave = resolve));
	buttonWithText('Save Settings').click();
	await flush(0);
	assert.equal(packPutBody?.mod_loader, 'fabric');

	const modLoader = selectForLabel('Mod Loader');
	modLoader.value = 'neoforge';
	modLoader.dispatchEvent(new Event('change', { bubbles: true }));
	await flush(0);
	packPutGate = null;
	releaseSave();
	await flush();
	assert.equal(packModLoader, 'fabric');
	assert.match(bodyText(), /Update Ready/);

	buttonWithText('Save Settings').click();
	await flush();
	assert.equal(packPutBody?.mod_loader, 'neoforge');
	assert.equal(packModLoader, 'neoforge');
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));
});

test('pinning a mod clears stale update results', async () => {
	updates = [updateRow];
	await mountPage();

	buttonWithText('Check Updates').click();
	await flush();
	assert.ok(buttonWithText('Updates (1)'));

	buttonByLabel('Pin version for Alpha').click();
	await flush();

	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));
});

test('removing a mod drops its stale update from the badge', async () => {
	updates = [updateRow];
	await mountPage();

	buttonWithText('Check Updates').click();
	await flush();
	assert.ok(buttonWithText('Updates (1)'));

	buttonByLabel('Remove Alpha').click();
	await flush();

	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));
});

test('a check-updates response that resolves after invalidation is dropped', async () => {
	updates = [updateRow];
	await mountPage();

	let release!: () => void;
	updateGate = new Promise<void>((resolve) => (release = resolve));
	buttonWithText('Check Updates').click();
	await flush(0);

	// Pin toggles invalidate the cached results while the request is in flight.
	buttonByLabel('Pin version for Alpha').click();
	await flush();
	release();
	updateGate = null;
	await flush();

	clickTab('mods');
	await flush();
	assert.doesNotMatch(bodyText(), /Update Ready/);
	assert.ok(buttonWithText('Updates (0)'));
});

async function openCatalog() {
	await mountPage();
	buttonWithText('Add Mods').click();
	await flush();

	const search = document.querySelector<HTMLInputElement>(
		'input[placeholder^="Search online mods"]'
	);
	assert.ok(search, 'expected the catalog search input');
	search.value = 'beta';
	search.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
	search.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
	await flush();
}

test('the operator can install a non-default compatible version', async () => {
	modBrowse.searchMods = async () => ({ results: [searchResult] });
	modBrowse.getModVersions = async () => ({ versions: versionRows });
	await openCatalog();

	assert.match(bodyText(), /Beta Mod/);
	buttonWithText('+ Client').click();
	await flush();

	const versionSelect = document.querySelector<HTMLSelectElement>(
		'[data-testid="studio-add-version"]'
	);
	assert.ok(versionSelect, 'expected the version picker');
	assert.equal(versionSelect.value, 'v-release', 'release version is preselected');

	// Pick an entry that is neither the default release nor versions[0].
	versionSelect.value = 'v-alpha';
	versionSelect.dispatchEvent(new Event('change', { bubbles: true }));
	await flush(0);

	buttonWithText('Add to Pack').click();
	await flush();

	assert.ok(modPostBody, 'expected the chosen mod to be added');
	assert.notEqual(
		modPostBody.versionId,
		versionRows[0].id,
		'the first catalog entry must not be installed when another version is chosen'
	);
	assert.equal(modPostBody.versionId, 'v-alpha');
	assert.equal(modPostBody.fileName, 'beta-mod-0.9.0-alpha.jar');
	assert.equal(modPostBody.slug, 'beta-mod');
	assert.equal(modPostBody.side, 'client');
});

test('a late catalog response cannot replace the most recently requested picker', async () => {
	const second = { ...searchResult, id: 'second-mod-id', slug: 'second-mod', title: 'Second Mod' };
	modBrowse.searchMods = async () => ({ results: [searchResult, second] });
	let resolveEarlier!: (result: { versions: typeof versionRows }) => void;
	const earlier = new Promise<{ versions: typeof versionRows }>((resolve) => {
		resolveEarlier = resolve;
	});
	modBrowse.getModVersions = async (request) =>
		(request as { project: string }).project === searchResult.slug
			? earlier
			: { versions: versionRows };
	await openCatalog();

	const addClientButtons = document.querySelectorAll<HTMLButtonElement>(
		'button[title="Add as client-only"]'
	);
	assert.equal(addClientButtons.length, 2);
	addClientButtons[0].click();
	addClientButtons[1].click();
	await flush();
	assert.match(bodyText(), /Choose a version of Second Mod/);

	resolveEarlier({ versions: versionRows });
	await flush();
	assert.match(bodyText(), /Choose a version of Second Mod/);
	assert.doesNotMatch(bodyText(), /Choose a version of Beta Mod/);

	buttonWithText('Add to Pack').click();
	await flush();
	assert.ok(modPostBody);
	assert.equal(modPostBody.slug, second.slug);
});
