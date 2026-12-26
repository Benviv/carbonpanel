// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the Mods tab: failures already toasted by the RPC
// interceptor must not add a component toast, while unmarked failures still
// toast exactly once.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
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

const errorToasts: string[] = [];
const successToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: (message: unknown) => successToasts.push(String(message)),
		info: () => {}
	}
}));

const { mount, unmount } = await import('svelte');
const { create } = await import('@bufbuild/protobuf');

// The browser dialog has its own seams; this test covers the tab's listing,
// toggle and delete call sites. Do not replace that module here: Bun's
// `mock.module` registry is process-global across test files, so a null dialog
// registered by this file can reach a later-discovered dialog DOM test and
// silently zero its searches and result rows. The tab mounts the real dialog
// closed (`browserDialogOpen` starts false) and none of these tests open it.

// Upload batches run through the real chunked-upload helper. Do not mock that
// module: Bun's `mock.module` registry is process-global across test files, so a
// stub here would leak into the real chunked-upload and Studio upload tests in
// the same run. Instead drive the helper's own seams — UploadService.InitUpload
// and a controllable XMLHttpRequest — so each test can still let two batches
// overlap.
type UploadXhr = {
	status: number;
	statusText: string;
	responseText: string;
	onload: (() => void) | null;
	onerror: (() => void) | null;
	onabort: (() => void) | null;
	complete(): void;
};
const pendingUploads = new Map<string, UploadXhr>();

class ControllableXhr implements UploadXhr {
	upload = { onprogress: null as (() => void) | null };
	status = 0;
	statusText = '';
	responseText = '';
	onload: (() => void) | null = null;
	onerror: (() => void) | null = null;
	onabort: (() => void) | null = null;

	open(): void {}
	setRequestHeader(): void {}
	addEventListener(): void {}
	abort(): void {
		this.onabort?.();
	}
	send(body: unknown): void {
		const name = body instanceof File ? body.name : '';
		pendingUploads.set(name, this);
	}
	complete(): void {
		this.status = 200;
		this.statusText = 'OK';
		this.responseText = JSON.stringify({ temp_path: '' });
		this.onload?.();
	}
}

const { rpcClient } = await import('$lib/api/rpc-client');
const originalModClient = rpcClient.mod;
const originalUploadClient = rpcClient.upload;
const originalTaskClient = { ...rpcClient.task };
function stubUploadClient(): void {
	(rpcClient as unknown as { upload: unknown }).upload = {
		initUpload: async ({ filename }: { filename?: string }) => ({
			sessionId: `session-${filename ?? 'file'}`
		}),
		getUploadStatus: async () => {
			throw new Error('unexpected status probe');
		},
		cancelUpload: async () => {}
	};
}
afterEach(() => {
	errorToasts.length = 0;
	successToasts.length = 0;
	(rpcClient as unknown as { mod: typeof originalModClient }).mod = originalModClient;
	(rpcClient as unknown as { upload: typeof originalUploadClient }).upload = originalUploadClient;
	Object.assign(rpcClient.task, originalTaskClient);
	pendingUploads.clear();
	localStorage.removeItem('chunked_upload_sessions');
});
const { ModSchema } = await import('$lib/proto/carbonpanel/v1/mod_pb');
const { ModLoader, ServerSchema, ServerStatus } =
	await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ServerMods } = await import('./server-mods.svelte');

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function taggedError(message: string): Error {
	return Object.assign(new Error(message), { __rpcToasted: true });
}

/**
 * Drive the hidden file input the way the Upload button does. `files` is a live
 * view of `value`, as in a browser: clearing the input also empties the
 * FileList a stale batch still holds a reference to (OSS-807).
 */
function selectFiles(target: HTMLElement, names: string[]): void {
	const input = target.querySelector<HTMLInputElement>('input[type="file"]');
	assert.ok(input, 'the upload control renders a file input');
	const files = names.map((name) => new File(['jar'], name, { type: 'application/java-archive' }));
	let value = '';
	// A browser keeps one FileList per selection and empties that same object
	// when the input is cleared, so a handler that captured it sees length 0.
	const liveFiles = {
		...files,
		get length() {
			return value === '' ? 0 : files.length;
		},
		item: (index: number) => (value === '' ? null : (files[index] ?? null))
	};
	Object.defineProperty(input, 'files', {
		configurable: true,
		get: () => liveFiles as unknown as FileList
	});
	Object.defineProperty(input, 'value', {
		configurable: true,
		get: () => value,
		set: (next: string) => {
			value = next;
		}
	});
	value = `C:\\fakepath\\${names[0]}`;
	input.dispatchEvent(new Event('change', { bubbles: true }));
}

const installedMod = create(ModSchema, {
	id: 'mod-1',
	serverId: 'srv-1',
	fileName: 'example.jar',
	displayName: 'Example',
	description: '',
	version: '1.0.0',
	enabled: true,
	fileSize: 1024n,
	uploadedAt: { seconds: 1700000000n, nanos: 0 }
});

type ModClient = {
	listMods: (request?: {
		serverId?: string;
		checkUpdates?: boolean;
	}) => Promise<{ mods: unknown[] }>;
	updateMod: () => Promise<unknown>;
	deleteMod: () => Promise<unknown>;
	importUploadedMod: (request?: {
		serverId?: string;
		uploadSessionId?: string;
		displayName?: string;
	}) => Promise<unknown>;
};

function stubModClient(overrides: Partial<ModClient> = {}): ModClient {
	const stub: ModClient = {
		listMods: async () => ({ mods: [installedMod] }),
		updateMod: async () => ({}),
		deleteMod: async () => ({}),
		importUploadedMod: async () => ({}),
		...overrides
	};
	(rpcClient as unknown as { mod: ModClient }).mod = stub;
	return stub;
}

const server = create(ServerSchema, {
	id: 'srv-1',
	name: 'survival',
	containerId: 'container-1',
	status: ServerStatus.RUNNING,
	modLoader: ModLoader.FABRIC
});

function mountUiFor(serverValue: typeof server, extraProps: Record<string, unknown> = {}) {
	// The tab loads the per-server mod-update policy on mount. Stub the task
	// seam so tests covering mod call sites receive an explicit empty policy
	// instead of letting the real client fail and add a policy toast.
	Object.assign(rpcClient.task, {
		listTasks: async () => ({ tasks: [] }),
		listTaskExecutions: async () => ({ executions: [] })
	});
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerMods as never, {
		target,
		props: { server: serverValue, active: true, ...extraProps }
	});
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function mountUi() {
	return mountUiFor(server);
}

function clickToggle(target: HTMLElement): void {
	const button = target.querySelector('button[title="Disable"]') as HTMLButtonElement | null;
	assert.ok(button, 'the installed mod exposes a toggle');
	button.click();
}

test('the installed row exposes the status cell used by the narrow card grid', async () => {
	stubModClient();
	const ui = mountUi();
	try {
		await flush();
		const status = ui.target.querySelector('td.mods-status-cell');
		assert.ok(status, 'the status cell carries the narrow-grid marker');
		assert.match(status?.textContent ?? '', /Active/);
	} finally {
		ui.unmount();
	}
});

for (const variant of [
	{ label: 'mod', loader: ModLoader.FABRIC, directory: 'mods/' },
	{ label: 'plugin', loader: ModLoader.PAPER, directory: 'plugins/' }
] as const) {
	test(`Browse & Install uses the shared icon gap for the ${variant.label} target`, async () => {
		stubModClient({ listMods: async () => ({ mods: [] }) });
		const ui = mountUiFor(
			create(ServerSchema, {
				id: 'srv-1',
				name: 'survival',
				containerId: 'container-1',
				status: ServerStatus.RUNNING,
				modLoader: variant.loader
			})
		);
		try {
			await flush();
			const browse = Array.from(ui.target.querySelectorAll('button')).find((candidate) =>
				candidate.textContent?.includes('Browse & Install')
			);
			assert.ok(browse, 'the Browse & Install action renders');
			assert.ok(
				browse.className.includes('gap-[var(--carbon-button-icon-gap)]'),
				'the action inherits the shared icon-to-label gap'
			);
			const icon = browse.querySelector('svg');
			assert.ok(icon, 'the action keeps its leading icon');
			assert.doesNotMatch(
				icon.getAttribute('class') ?? '',
				/\b(?:mr|ml)-/,
				'the action must not add a physical icon margin'
			);
			assert.match(
				ui.target.textContent ?? '',
				new RegExp(variant.directory.replace('/', '\\/')),
				`the ${variant.label} target resolves its content directory`
			);
		} finally {
			ui.unmount();
		}
	});
}

test('the read-only empty state does not offer browse or upload actions', async () => {
	stubModClient({ listMods: async () => ({ mods: [] }) });
	const ui = mountUiFor(server, { readOnly: true });
	try {
		await flush();
		const text = ui.target.textContent ?? '';
		assert.match(text, /No mods installed/);
		assert.match(text, /no seeded mods or plugins/i);
		assert.doesNotMatch(text, /Browse the repository or upload/i);
		assert.equal(
			Array.from(ui.target.querySelectorAll('button')).some((button) =>
				(button.textContent ?? '').includes('Browse & install')
			),
			false,
			'the read-only demo must not offer a browse action'
		);
		assert.equal(
			Array.from(ui.target.querySelectorAll('button')).some((button) =>
				(button.textContent ?? '').includes('Browse & Install')
			),
			false,
			'the read-only demo must not offer the toolbar browse action'
		);
	} finally {
		ui.unmount();
	}
});

for (const variant of [
	{ label: 'mod', loader: ModLoader.FABRIC, noun: 'mod', directory: 'mods' },
	{ label: 'plugin', loader: ModLoader.PAPER, noun: 'plugin', directory: 'plugins' }
] as const) {
	test(`the loaded ${variant.label} tab searches with the loader noun`, async () => {
		stubModClient();
		const ui = mountUiFor(
			create(ServerSchema, {
				id: 'srv-1',
				name: 'survival',
				containerId: 'container-1',
				status: ServerStatus.RUNNING,
				modLoader: variant.loader
			})
		);
		try {
			await flush();
			const search = ui.target.querySelector<HTMLInputElement>('input[type="search"]');
			assert.ok(search, 'the loaded list exposes a search field');
			assert.equal(search.getAttribute('placeholder'), `Search installed ${variant.noun}s...`);
		} finally {
			ui.unmount();
		}
	});

	test(`the empty ${variant.label} tab names the loader noun`, async () => {
		stubModClient({ listMods: async () => ({ mods: [] }) });
		const ui = mountUiFor(
			create(ServerSchema, {
				id: 'srv-1',
				name: 'survival',
				containerId: 'container-1',
				status: ServerStatus.RUNNING,
				modLoader: variant.loader
			})
		);
		try {
			await flush();
			assert.match(ui.target.textContent ?? '', new RegExp(`No ${variant.noun}s installed`));
			assert.ok(
				ui.target.querySelector<HTMLInputElement>('input[type="search"]'),
				'a successfully loaded empty list still offers the search field'
			);
			const chip = ui.target.querySelector('.server-tab-title-row span');
			assert.ok(chip, 'the directory chip renders for content-capable loaders');
			assert.equal(chip.textContent?.trim(), `${variant.directory}/`);
		} finally {
			ui.unmount();
		}
	});
}

test('a vanilla server suppresses the chip and offers a Configuration link', async () => {
	stubModClient({ listMods: async () => ({ mods: [] }) });
	const ui = mountUiFor(
		create(ServerSchema, {
			id: 'srv-1',
			name: 'survival',
			containerId: 'container-1',
			status: ServerStatus.RUNNING,
			modLoader: ModLoader.VANILLA
		})
	);
	try {
		await flush();
		assert.equal(
			ui.target.querySelector('.server-tab-title-row span'),
			null,
			'a vanilla server has no content directory to advertise'
		);
		const configuration = Array.from(ui.target.querySelectorAll('a')).find((link) =>
			link.textContent?.includes('Open Configuration')
		);
		assert.ok(configuration, 'the vanilla empty state points at Configuration');
		assert.match(configuration.getAttribute('href') ?? '', /\?tab=configuration$/);
	} finally {
		ui.unmount();
	}
});

test('a load error shows the retry state without filter counts or search', async () => {
	stubModClient({
		listMods: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUiFor(
		create(ServerSchema, {
			id: 'srv-1',
			name: 'survival',
			containerId: 'container-1',
			status: ServerStatus.RUNNING,
			modLoader: ModLoader.FABRIC
		})
	);
	try {
		await flush();
		const text = ui.target.textContent ?? '';
		assert.match(text, /Couldn't load installed mods/);
		assert.doesNotMatch(text, /All \(/);
		assert.doesNotMatch(text, /Enabled \(/);
		assert.doesNotMatch(text, /Disabled \(/);
		assert.equal(
			ui.target.querySelector('input[type="search"]'),
			null,
			'there is nothing to search while the list failed to load'
		);
		assert.ok(
			Array.from(ui.target.querySelectorAll('button')).some((button) =>
				button.textContent?.includes('Retry')
			),
			'the error state keeps its retry action'
		);
	} finally {
		ui.unmount();
	}
});

test('the compact detail line keeps file, size and update date reachable', async () => {
	stubModClient();
	const ui = mountUi();
	try {
		await flush();
		const compact = ui.target.querySelector('.compact-detail');
		assert.ok(compact, 'the row carries the narrow-layout detail line');
		assert.match(compact.textContent ?? '', /example\.jar/);
		assert.match(compact.textContent ?? '', /1 KB/);
		assert.match(compact.textContent ?? '', /2023/);
	} finally {
		ui.unmount();
	}
});

for (const width of [1440, 390]) {
	test(`the installed row names Download and Delete at ${width}px`, async () => {
		stubModClient();
		const ui = mountUi();
		ui.target.style.width = `${width}px`;
		try {
			await flush();
			const download = ui.target.querySelector<HTMLButtonElement>(
				'button[aria-label="Download example.jar"]'
			);
			assert.ok(download, 'the download icon button carries its accessible name');
			assert.equal(download.getAttribute('title'), 'Download mod file');
			const remove = ui.target.querySelector<HTMLButtonElement>(
				'button[aria-label="Delete Example"]'
			);
			assert.ok(remove, 'the delete icon button carries its accessible name');
			assert.equal(remove.getAttribute('title'), 'Delete Example');
		} finally {
			ui.unmount();
		}
	});
}

test('the delete icon button still opens the confirmation instead of deleting', async () => {
	let deletes = 0;
	stubModClient({
		deleteMod: async () => {
			deletes += 1;
			return {};
		}
	});
	const ui = mountUi();
	try {
		await flush();
		const remove = ui.target.querySelector<HTMLButtonElement>(
			'button[aria-label="Delete Example"]'
		);
		assert.ok(remove, 'the delete icon button carries its accessible name');
		remove.click();
		await flush();
		assert.equal(deletes, 0, 'the row action must not delete before confirmation');
		const dialog = document.querySelector('[role="dialog"]');
		assert.ok(dialog, 'the delete confirmation opens');
		assert.match(dialog.textContent ?? '', /Delete mod\?/);
		assert.ok(
			Array.from(dialog.querySelectorAll('button')).some((button) =>
				button.textContent?.includes('Delete Mod')
			),
			'the confirmation keeps its explicit delete action'
		);
	} finally {
		ui.unmount();
	}
});

test('the compact detail and table keep a contiguous heading outline with no new focus stops', async () => {
	stubModClient();
	const ui = mountUi();
	try {
		await flush();
		const levels = Array.from(
			ui.target.querySelectorAll<HTMLHeadingElement>('h1, h2, h3, h4, h5, h6')
		).map((heading) => Number(heading.tagName.slice(1)));
		assert.deepEqual(
			levels,
			[2, 3, 4],
			'the panel, table title and row names run 2 -> 3 -> 4 without a skipped level'
		);
		const compact = ui.target.querySelector('.compact-detail');
		assert.ok(compact, 'the row carries the narrow-layout detail line');
		assert.equal(
			compact.querySelector('a, button, input, select, textarea, [tabindex]'),
			null,
			'the compact detail adds no focus stop inside the row'
		);
	} finally {
		ui.unmount();
	}
});

test('a completed update check announces its summary from one live region', async () => {
	stubModClient();
	const ui = mountUi();
	try {
		await flush();
		const check = ui.target.querySelector(
			'button[aria-label="Check for updates"]'
		) as HTMLButtonElement | null;
		assert.ok(check, 'the check trigger is present');
		check.click();
		await flush();
		// The summarizer counts the single installed file with no preview state.
		const summary = 'Checked 1 installed file.';
		const announcing = [...ui.target.querySelectorAll('[role="status"]')].filter((node) =>
			(node.textContent ?? '').includes(summary)
		);
		assert.equal(announcing.length, 1, 'the check summary is announced exactly once');
	} finally {
		ui.unmount();
	}
});

test('a tagged mod-listing failure adds no component toast', async () => {
	stubModClient({
		listMods: async () => {
			throw taggedError('Mods rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, []);
	} finally {
		ui.unmount();
	}
});

test('an unmarked mod-listing failure produces exactly one component toast', async () => {
	stubModClient({
		listMods: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, ['Failed to load mods']);
	} finally {
		ui.unmount();
	}
});

test('a tagged mod-toggle failure adds no component toast', async () => {
	stubModClient({
		updateMod: async () => {
			throw taggedError('Toggle rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickToggle(ui.target);
		await flush();
		assert.deepEqual(errorToasts, []);
	} finally {
		ui.unmount();
	}
});

test('an unmarked mod-toggle failure produces exactly one component toast', async () => {
	stubModClient({
		updateMod: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickToggle(ui.target);
		await flush();
		assert.deepEqual(errorToasts, ['Failed to toggle mod']);
	} finally {
		ui.unmount();
	}
});

test('finishing an older upload batch leaves the newer batch intact (idx 34)', async () => {
	const imports: string[] = [];
	const originalXhr = globalThis.XMLHttpRequest;
	(globalThis as { XMLHttpRequest: unknown }).XMLHttpRequest = ControllableXhr;
	stubUploadClient();
	stubModClient({
		importUploadedMod: async (request) => {
			imports.push(request?.displayName ?? '');
			return {};
		}
	});

	const ui = mountUi();
	try {
		await flush();

		// Batch A starts and stays in flight on its first file.
		selectFiles(ui.target, ['a.jar']);
		await flush(0);
		// Batch B starts before A settles (same server, newer controller).
		selectFiles(ui.target, ['b1.jar', 'b2.jar']);
		await flush(0);

		// A finishes after B claimed the shared controller: it must stop and
		// leave B's controller/loop alone.
		pendingUploads.get('a.jar')?.complete();
		await flush();

		pendingUploads.get('b1.jar')?.complete();
		await flush();
		pendingUploads.get('b2.jar')?.complete();
		await flush();

		assert.deepEqual(
			imports,
			['b1.jar', 'b2.jar'],
			'the stale batch imports nothing and the newer batch imports every file'
		);
		// A's finally cleared the file input after B had selected its files.
		// The winning batch must still report its own snapshot, not the now
		// empty live FileList, and the stale batch must stay silent (OSS-807).
		assert.deepEqual(
			successToasts,
			['Staged 2 mod(s) for the next apply window'],
			'only the winning batch toasts, with the count it actually staged'
		);
	} finally {
		ui.unmount();
		(globalThis as { XMLHttpRequest: unknown }).XMLHttpRequest = originalXhr;
	}
});

test('a failed update check keeps the installed rows and reports on the strip (idx 44)', async () => {
	stubModClient({
		listMods: async (request) => {
			if (request?.checkUpdates) throw new Error('provider unavailable');
			return { mods: [installedMod] };
		}
	});

	const ui = mountUi();
	try {
		await flush();
		const check = Array.from(ui.target.querySelectorAll('button')).find(
			(candidate) => candidate.textContent?.trim() === 'Check for updates'
		);
		assert.ok(check, 'the update check action is available');
		check.click();
		await flush();

		assert.ok(
			ui.target.querySelector('td.mods-status-cell'),
			'the installed list survives a failed update check'
		);
		assert.match(ui.target.textContent ?? '', /Example/, 'the installed row still renders');
		assert.doesNotMatch(
			ui.target.textContent ?? '',
			/Couldn't load installed mods/,
			'a check failure must not replace the list with the load-error state'
		);
		// Slice 4 adds a separate persistent selection-notice live region ahead
		// of the update strip; both are role=status, so target the strip element.
		const status = ui.target.querySelector('div[role="status"]');
		assert.ok(status, 'the status strip renders');
		assert.equal(
			status.querySelector('h1, h2, h3, h4, h5, h6'),
			null,
			'the status strip adds no heading level'
		);
		assert.match(
			status.textContent ?? '',
			/Update check failed/,
			'the strip reports the failed check'
		);
	} finally {
		ui.unmount();
	}
});
