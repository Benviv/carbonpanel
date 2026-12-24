// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Real-DOM coverage for the browser heading: it must follow the same loader
// decision that names plugins/ or mods/ as the install destination, and it
// must keep the selected project title once a result is opened. Also covers
// the dialog's async ownership: a version lookup that resolves after a newer
// selection must not discard the newer raw version the wizard installs from
// (idx 29), and reopening must search with the active filter chips instead of
// the target defaults (idx 30).
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { Code, ConnectError } from '@connectrpc/connect';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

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
	page: { url: new URL('http://localhost/servers/srv-1'), params: { id: 'srv-1' }, data: {} }
}));
const toastCalls = {
	success: [] as string[],
	error: [] as Array<{ message: string; options?: Record<string, unknown> }>,
	dismissed: [] as Array<string | number>
};

mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: string, options?: Record<string, unknown>) => {
			toastCalls.error.push({ message, options });
			return 'failure-toast';
		},
		success: (message: string) => toastCalls.success.push(message),
		info: () => {},
		dismiss: (id: string | number) => toastCalls.dismissed.push(id)
	}
}));

const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');
const { rpcClient } = await import('$lib/api/rpc-client');
const { ModLoader, ServerSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ModBrowserDialog } = await import('./mod-browser-dialog.svelte');

type ModBrowseClient = {
	searchMods: () => Promise<{ results: Array<Record<string, unknown>> }>;
	getModVersions: () => Promise<{ versions: Array<Record<string, unknown>> }>;
	installMods: () => Promise<unknown>;
};

const modBrowseClient = rpcClient.modBrowse as unknown as ModBrowseClient;
const realModBrowseMethods = {
	searchMods: modBrowseClient.searchMods.bind(modBrowseClient),
	getModVersions: modBrowseClient.getModVersions.bind(modBrowseClient),
	installMods: modBrowseClient.installMods.bind(modBrowseClient)
};

const catalogResult = {
	id: 'plugin-1',
	slug: 'plugin-one',
	title: 'Example Plugin',
	description: 'A sample result',
	iconUrl: '',
	author: 'Test Author',
	downloads: 10n,
	categories: [],
	platform: 'modrinth',
	clientSide: 'unsupported',
	serverSide: 'required',
	installed: false
};

type SearchResponse = { results: Array<Record<string, unknown>> };
type SearchStub = () => Promise<SearchResponse>;

function stubModBrowse(
	results: Array<Record<string, unknown>> = [],
	search: SearchStub = async () => ({ results })
): void {
	Object.assign(modBrowseClient, {
		searchMods: search,
		getModVersions: async () => ({
			versions: [
				{
					id: 'version-1',
					versionNumber: '1.0.0',
					name: '1.0.0',
					versionType: 'release',
					fileName: 'example-plugin.jar',
					downloadUrl: 'https://cdn.example/example-plugin.jar',
					fileSize: 1n,
					dependencies: []
				}
			]
		}),
		installMods: async () => ({ success: true, installed: [], errors: [], message: '' })
	});
}

function stubModBrowseOverrides(overrides: Record<string, unknown>): void {
	Object.assign(modBrowseClient, overrides);
}

after(() => {
	Object.assign(modBrowseClient, realModBrowseMethods);
});

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

type Deferred<T> = {
	promise: Promise<T>;
	resolve: (value: T) => void;
	reject: (error: unknown) => void;
};

function deferred<T>(): Deferred<T> {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((yes, no) => {
		resolve = yes;
		reject = no;
	});
	return { promise, resolve, reject };
}

const server = { id: 'srv-1', mcVersion: '1.21.1', modLoader: ModLoader.FABRIC };

function catalogResultFor(slug: string) {
	return {
		id: `${slug}-id`,
		slug,
		title: slug,
		description: `${slug} description`,
		iconUrl: '',
		author: 'author',
		downloads: 10,
		categories: [],
		platform: 'modrinth',
		clientSide: 'optional',
		serverSide: 'required',
		installed: false
	};
}

function rawVersion(id: string) {
	return {
		id,
		versionNumber: id,
		name: id,
		versionType: 'release',
		fileName: `${id}.jar`,
		downloadUrl: `https://cdn/${id}.jar`,
		fileSize: 1,
		dependencies: []
	};
}

type RequiredDependency = { projectId: string; dependencyType: string; title?: string };

function versionForProject(project: string, dependencies: RequiredDependency[] = []) {
	return {
		...rawVersion(project),
		name: project,
		fileName: `${project}.jar`,
		dependencies
	};
}

function stubInstallable(deps: RequiredDependency[], installMods: () => Promise<unknown>): void {
	stubModBrowseOverrides({
		searchMods: async () => ({ results: [catalogResultFor('alpha')] }),
		getModVersions: async (request: { project: string }) => ({
			versions: [versionForProject(request.project, request.project === 'alpha' ? deps : [])]
		}),
		installMods
	});
}

async function openInstallDetail(): Promise<ReturnType<typeof mountDialog>> {
	const dialog = mountDialog({ open: true, server });
	await flush();
	buttonContaining('Select Version').click();
	await flush();
	return dialog;
}

async function installFromDetail(): Promise<void> {
	buttonContaining('Install').click();
	await flush(150);
}

function serverFor(loader: number) {
	return create(ServerSchema, {
		id: 'srv-1',
		name: 'plugin-server',
		mcVersion: '1.21.4',
		modLoader: loader
	});
}

function mountUi(loader: number, queue = false) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ModBrowserDialog as never, {
		target,
		props: {
			open: true,
			server: serverFor(loader),
			onQueue: queue ? () => {} : undefined
		}
	});
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function buttons(): HTMLButtonElement[] {
	return Array.from(document.body.querySelectorAll('button'));
}

function buttonContaining(text: string): HTMLButtonElement {
	const button = buttons().find((candidate) => candidate.textContent?.includes(text));
	assert.ok(button, `expected a button containing ${JSON.stringify(text)}`);
	return button;
}

function selectVersionButtons(): HTMLButtonElement[] {
	return buttons().filter((candidate) => candidate.textContent?.trim() === 'Select Version');
}

function mountDialog(props: Record<string, unknown>) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: ModBrowserDialog as never,
		target,
		props
	});
	return {
		target,
		ui,
		destroy() {
			ui.$destroy();
			target.remove();
		}
	};
}

function dialogTitle(): HTMLElement {
	const title = document.querySelector('[data-slot="dialog-title"]');
	assert.ok(title, 'the browser must render its dialog title');
	return title as HTMLElement;
}

function dialogDescription(): string {
	return document.querySelector('[data-slot="dialog-description"]')?.textContent ?? '';
}

function searchPlaceholder(): string {
	const input = document.querySelector('input[type="search"]');
	assert.ok(input, 'the browser must render its search input');
	return input.getAttribute('placeholder') ?? '';
}

function bodyText(): string {
	return document.body.textContent ?? '';
}

// Keep the opening search in flight so the loading copy stays rendered.
function stubPendingSearch(): { release: () => void } {
	let release!: () => void;
	const pending = new Promise<SearchResponse>((resolve) => {
		release = () => resolve({ results: [] });
	});
	stubModBrowse([], () => pending);
	return { release };
}

afterEach(() => {
	document.body.innerHTML = '';
	toastCalls.success.length = 0;
	toastCalls.error.length = 0;
	toastCalls.dismissed.length = 0;
});

test('reopening the dialog searches with the active loader chip (idx 30)', async () => {
	const searches: Array<{ loader: string; mcVersion: string }> = [];
	Object.assign(modBrowseClient, {
		searchMods: async (request: { loader: string; mcVersion: string }) => {
			searches.push({ loader: request.loader, mcVersion: request.mcVersion });
			return { results: [catalogResultFor('alpha')] };
		},
		getModVersions: async () => ({ versions: [] }),
		installMods: async () => ({ success: true, installed: [], errors: [], message: '' })
	});

	const dialog = mountDialog({ open: false, server });
	try {
		dialog.ui.$set({ open: true });
		await flush();
		assert.equal(searches.length, 1, 'opening runs one search');
		assert.equal(searches[0].loader, 'fabric', 'the open uses the target loader');

		// A custom loader chip is component state, not target state.
		const filterInput = document.querySelector<HTMLInputElement>(
			'input[placeholder^="+ Add filter"]'
		);
		assert.ok(filterInput, 'the filter bar renders its input');
		filterInput.value = 'loader:forge';
		filterInput.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true }));
		filterInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		await flush();
		assert.equal(searches.at(-1)?.loader, 'forge', 'the custom chip drives the next search');

		dialog.ui.$set({ open: false });
		await flush();
		dialog.ui.$set({ open: true });
		await flush();
		assert.equal(
			searches.at(-1)?.loader,
			'forge',
			'closing and reopening must not fall back to the target loader defaults'
		);
	} finally {
		dialog.destroy();
	}
});

test('an older version lookup resolving last keeps the newer raw version (idx 29)', async () => {
	const lookups = new Map<string, Deferred<{ versions: unknown[] }>>();
	Object.assign(modBrowseClient, {
		searchMods: async () => ({ results: [catalogResultFor('alpha'), catalogResultFor('bravo')] }),
		getModVersions: (request: { project: string }) => {
			const pending = deferred<{ versions: unknown[] }>();
			lookups.set(request.project, pending);
			return pending.promise;
		},
		installMods: async () => ({ success: true, installed: [], errors: [], message: '' })
	});

	const queued: Array<{ selection: { version: { id: string } } }> = [];
	const dialog = mountDialog({
		open: true,
		server,
		onQueue: (mods: Array<{ selection: { version: { id: string } } }>) => queued.push(...mods)
	});
	try {
		await flush();
		assert.equal(selectVersionButtons().length, 2, 'both catalog results offer a version list');
		selectVersionButtons()[0].click();
		await flush(0);

		// BACK abandons the detail but the port request is still in flight.
		const back = document.querySelector<HTMLButtonElement>(
			'button[aria-label="Back to search results"]'
		);
		assert.ok(back, 'the detail view exposes BACK');
		back.click();
		await flush(0);

		// Select the second mod before the first lookup resolves.
		selectVersionButtons()[1].click();
		await flush(0);
		assert.deepEqual(
			[...lookups.keys()].sort(),
			['alpha', 'bravo'],
			'both version lookups are in flight'
		);

		// The newer selection resolves first, then the abandoned one.
		lookups.get('bravo')?.resolve({ versions: [rawVersion('v-bravo')] });
		await flush();
		lookups.get('alpha')?.resolve({ versions: [rawVersion('v-alpha')] });
		await flush();

		buttonContaining('Add to server setup').click();
		await flush();

		assert.equal(queued.length, 1, 'the newer selection still queues after the stale lookup');
		assert.equal(
			queued[0]?.selection.version.id,
			'v-bravo',
			'the queued selection carries the newer raw version'
		);
	} finally {
		dialog.destroy();
	}
});

test('a Folia install target is titled as Plugins and installs to plugins/', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.FOLIA);
	try {
		await flush();
		assert.equal(dialogTitle().textContent?.trim(), 'Browse & Install Online Plugins');
		assert.match(dialogDescription(), /Installs to plugins\//);
		assert.equal(searchPlaceholder(), 'Search Modrinth plugins...');
		assert.doesNotMatch(searchPlaceholder(), /mods/);
		assert.doesNotMatch(dialogTitle().textContent ?? '', /Mods/);
		assert.equal(dialogTitle().getAttribute('role'), 'heading');
		assert.equal(dialogTitle().getAttribute('aria-level'), '2');
		assert.ok(
			dialogTitle().id && document.querySelector(`[id="${dialogTitle().id}"]`) === dialogTitle(),
			'the dialog title is addressable for accessible naming'
		);
	} finally {
		ui.unmount();
	}
});

test('a plugin loader in queue mode keeps plugin wording', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.PAPER, true);
	try {
		await flush();
		assert.equal(dialogTitle().textContent?.trim(), 'Browse compatible plugins');
		assert.match(dialogDescription(), /Installs to plugins\//);
	} finally {
		ui.unmount();
	}
});

test('a NeoForge install target keeps mod wording and the mods/ destination', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.NEOFORGE);
	try {
		await flush();
		assert.equal(dialogTitle().textContent?.trim(), 'Browse & Install Online Mods');
		assert.match(dialogDescription(), /Installs to mods\//);
		assert.equal(searchPlaceholder(), 'Search Modrinth mods...');
	} finally {
		ui.unmount();
	}
});

test('a mod loader in queue mode keeps mod wording', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.FABRIC, true);
	try {
		await flush();
		assert.equal(dialogTitle().textContent?.trim(), 'Browse compatible mods');
		assert.match(dialogDescription(), /Installs to mods\//);
	} finally {
		ui.unmount();
	}
});

test('a plugin target describes the in-flight search as plugins', async () => {
	const pending = stubPendingSearch();
	const ui = mountUi(ModLoader.FOLIA);
	try {
		await flush();
		assert.match(bodyText(), /Searching compatible plugins for MC 1\.21\.4\.\.\./);
		assert.doesNotMatch(bodyText(), /Searching compatible mods/);
	} finally {
		pending.release();
		await flush();
		ui.unmount();
	}
});

test('a mod target describes the in-flight search as mods', async () => {
	const pending = stubPendingSearch();
	const ui = mountUi(ModLoader.NEOFORGE);
	try {
		await flush();
		assert.match(bodyText(), /Searching compatible mods for MC 1\.21\.4\.\.\./);
		assert.doesNotMatch(bodyText(), /Searching compatible plugins/);
	} finally {
		pending.release();
		await flush();
		ui.unmount();
	}
});

test('an empty plugin result set reads as no matching plugins', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.FOLIA);
	try {
		await flush();
		assert.match(bodyText(), /No matching plugins found/);
		assert.doesNotMatch(bodyText(), /No matching mods found/);
	} finally {
		ui.unmount();
	}
});

test('an empty mod result set reads as no matching mods', async () => {
	stubModBrowse();
	const ui = mountUi(ModLoader.NEOFORGE);
	try {
		await flush();
		assert.match(bodyText(), /No matching mods found/);
		assert.doesNotMatch(bodyText(), /No matching plugins found/);
	} finally {
		ui.unmount();
	}
});

test('opening a result replaces the heading with the selected project title', async () => {
	stubModBrowse([catalogResult]);
	const ui = mountUi(ModLoader.FOLIA);
	try {
		await flush();
		const select = [...document.querySelectorAll('button')].find((button) =>
			button.textContent?.includes('Select Version')
		);
		assert.ok(select, 'the search result exposes its version selector');
		select.click();
		await flush();
		assert.equal(dialogTitle().textContent?.trim(), 'Example Plugin');
	} finally {
		ui.unmount();
	}
});

test('a total provider outage shows an honest retryable state', async () => {
	let searches = 0;
	stubModBrowseOverrides({
		searchMods: async () => {
			searches += 1;
			throw new ConnectError(
				'provider search unavailable: no mod provider responded (modrinth: network error)',
				Code.Unavailable
			);
		},
		getModVersions: async () => ({ versions: [] })
	});

	const dialog = mountDialog({ open: true, server });
	try {
		await flush();
		assert.ok(
			document.body.textContent?.includes('provider search unavailable'),
			'outage is surfaced'
		);
		assert.ok(
			!document.body.textContent?.includes('No matching mods found'),
			'an outage must not render the empty-catalog copy'
		);
		buttonContaining('Retry').click();
		await flush();
		assert.equal(searches, 2, 'Retry re-runs the search');
	} finally {
		dialog.destroy();
	}
});

test('a partial provider outage keeps results and shows a non-blocking notice', async () => {
	stubModBrowseOverrides({
		searchMods: async () => ({
			results: [catalogResultFor('alpha')],
			warnings: ['hangar: API error, status 500']
		}),
		getModVersions: async () => ({ versions: [] })
	});

	const dialog = mountDialog({ open: true, server });
	try {
		await flush();
		const text = document.body.textContent ?? '';
		assert.ok(text.includes('Some providers are unavailable'), 'partial notice is visible');
		assert.ok(text.includes('hangar: API error, status 500'), 'failed provider is named');
		assert.ok(text.includes('alpha'), 'surviving results remain visible');
		assert.ok(!text.includes('No matching mods found'), 'partial results are not an empty state');
	} finally {
		dialog.destroy();
	}
});

test('a true empty success keeps the normal empty state', async () => {
	stubModBrowseOverrides({
		searchMods: async () => ({ results: [], warnings: [] }),
		getModVersions: async () => ({ versions: [] })
	});

	const dialog = mountDialog({ open: true, server });
	try {
		await flush();
		const text = document.body.textContent ?? '';
		assert.ok(text.includes('No matching mods found'), 'normal empty copy is unchanged');
		assert.ok(
			!text.includes('Some providers are unavailable'),
			'empty success has no outage notice'
		);
	} finally {
		dialog.destroy();
	}
});

test('a fully successful install keeps one success toast and no failure summary', async () => {
	stubInstallable([], async () => ({
		success: true,
		installed: ['alpha.jar'],
		errors: [],
		message: 'Installed alpha'
	}));

	const dialog = await openInstallDetail();
	try {
		await installFromDetail();
		assert.deepEqual(toastCalls.error, [], 'a full success must not raise an error toast');
		assert.deepEqual(
			toastCalls.success,
			['Installed alpha'],
			'the single success toast is unchanged'
		);
		assert.ok(!bodyText().includes('Failed:'), 'no structured failure summary is rendered');
		assert.ok(bodyText().includes('1 added'), 'the session count is unchanged');
	} finally {
		dialog.destroy();
	}
});

test('a partial install names each failed item with its reason', async () => {
	stubInstallable([{ projectId: 'dep-one', dependencyType: 'required' }], async () => ({
		success: false,
		installed: ['alpha.jar'],
		errors: ['failed to download dep-one: HTTP 404'],
		message: 'Failed to install selected mods'
	}));

	const dialog = await openInstallDetail();
	try {
		await installFromDetail();
		assert.equal(toastCalls.error.length, 1, 'a partial install still raises one error toast');
		assert.equal(
			document.body.style.pointerEvents,
			'',
			'the modal must not disable pointer events on the toast/header layer'
		);
		const { message, options } = toastCalls.error[0];
		assert.equal(
			message,
			'Failed to install selected mods (1 item failed)',
			'the lead keeps the server message plus the failed count'
		);
		assert.ok(
			!message.includes('failed to download dep-one: HTTP 404'),
			'the raw server error is not repeated in the lead'
		);
		assert.equal(
			options?.description,
			'dep-one (failed to download dep-one: HTTP 404)',
			'the failed item and reason are carried by the compact row summary'
		);
		assert.equal(options?.position, 'top-center', 'the failure toast sits clear of the footer');

		const text = bodyText();
		assert.ok(text.includes('Last install result'), 'the per-item outcome rows stay visible');
		assert.ok(text.includes('dep-one'), 'the failed row names the dependency');
		assert.ok(text.includes('HTTP 404'), 'the failed row keeps its detail');
	} finally {
		dialog.destroy();
	}
});

test('Escape dismisses the failure toast without closing the dialog', async () => {
	stubInstallable([{ projectId: 'dep-one', dependencyType: 'required' }], async () => ({
		success: false,
		installed: ['alpha.jar'],
		errors: ['failed to download dep-one: HTTP 404'],
		message: 'Failed to install selected mods'
	}));

	const dialog = await openInstallDetail();
	try {
		await installFromDetail();
		const content = document.querySelector('[data-slot="dialog-content"]');
		assert.ok(content, 'the install dialog is open');
		const escape = new KeyboardEvent('keydown', {
			key: 'Escape',
			bubbles: true,
			cancelable: true
		});
		content.dispatchEvent(escape);
		assert.equal(escape.defaultPrevented, true, 'the toast consumes the Escape before the dialog');
		assert.deepEqual(toastCalls.dismissed, ['failure-toast'], 'Escape dismisses the failure toast');
		assert.equal(
			document.querySelector('[data-slot="dialog-content"]'),
			content,
			'the dialog stays open for a retry'
		);
	} finally {
		dialog.destroy();
	}
});

test('more failures than the cap collapse into a remaining count', async () => {
	const deps = ['dep-one', 'dep-two', 'dep-three', 'dep-four'].map((projectId) => ({
		projectId,
		dependencyType: 'required'
	}));
	stubInstallable(deps, async () => ({
		success: false,
		installed: ['alpha.jar'],
		errors: deps.map((dep) => `failed to download ${dep.projectId}: disk full`),
		message: 'Failed to install selected mods'
	}));

	const dialog = await openInstallDetail();
	try {
		await installFromDetail();
		assert.equal(toastCalls.error.length, 1);
		const { message, options } = toastCalls.error[0];
		const structured = String(options?.description ?? '');
		assert.equal(message, 'Failed to install selected mods (4 items failed)');
		assert.ok(!message.includes('disk full'), 'the lead does not repeat the raw error text');
		assert.ok(structured.includes('dep-one'), 'the first failure is named');
		assert.ok(structured.includes('dep-two'), 'the second failure is named');
		assert.ok(structured.includes('dep-three'), 'the third failure is named');
		assert.ok(structured.includes('+1 more'), 'failures beyond the cap collapse into a count');
		assert.ok(!structured.includes('dep-four'), 'the capped failure is not repeated by name');
		assert.ok(bodyText().includes('dep-four'), 'all per-item outcome rows remain visible');
	} finally {
		dialog.destroy();
	}
});
