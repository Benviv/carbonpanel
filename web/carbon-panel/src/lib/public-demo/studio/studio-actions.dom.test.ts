// SPDX-License-Identifier: MPL-2.0
// Real-DOM behaviour for Studio action refusals in the public demo: the upload
// pre-step, deploy and export dialogs, mod actions and the synthetic indexer
// label. These mount the real components against the local demo runtime; no
// network, provider or real upload is used.
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import '../../../../test/dom-setup.mjs';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

const pageState = {
	url: new URL('http://localhost/modpacks/studio/sample'),
	params: { id: 'sample' } as Record<string, string>,
	data: {}
};

mock.module('$app/navigation', () => ({
	goto: async () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	invalidateAll: async () => {},
	onNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: async () => {}
}));
mock.module('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path.replace(/\[(\w+)\]/g, (_, key: string) => params?.[key] ?? `:${key}`),
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({ page: pageState }));
mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: 'public-demo',
	isPublicDemoSession: () => true,
	preparePanelSession: async () => ({ loadedAdapters: [], guardInstalled: true })
}));

const errorToasts: string[] = [];
const successToasts: string[] = [];
const infoToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: (message: unknown) => successToasts.push(String(message)),
		warning: (message: unknown) => successToasts.push(String(message)),
		info: (message: unknown) => infoToasts.push(String(message))
	}
}));

// Keep the real chunked upload for the demo refusal tests, but let individual
// tests drive the upload seam so they can reach the post-upload RPC or abort an
// in-flight transfer without a real XHR.
const actualChunkedUpload = await import('$lib/utils/chunked-upload');
let uploadFileImpl: typeof actualChunkedUpload.uploadFile = actualChunkedUpload.uploadFile;
mock.module('$lib/utils/chunked-upload', () => ({
	...actualChunkedUpload,
	uploadFile: (...args: Parameters<typeof actualChunkedUpload.uploadFile>) =>
		uploadFileImpl(...args)
}));

const flush = async (ms = 40) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 10_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(25);
	}
	throw new Error(message);
}

function textOf(element: Element | null): string {
	return (element?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

function buttonByText(text: string, root: ParentNode = document): HTMLButtonElement | undefined {
	return [...root.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
		textOf(button).includes(text)
	);
}

function requireButton(text: string, root: ParentNode = document): HTMLButtonElement {
	const button = buttonByText(text, root);
	assert.ok(button, `button "${text}" renders`);
	return button;
}

function selectFiles(files: File[]): void {
	const input = document.querySelector<HTMLInputElement>('input[type="file"]');
	assert.ok(input, 'the upload control renders a file input');
	const liveFiles = {
		...files,
		get length() {
			return files.length;
		},
		item: (index: number) => files[index] ?? null
	};
	Object.defineProperty(input, 'files', {
		configurable: true,
		get: () => liveFiles as unknown as FileList
	});
	Object.defineProperty(input, 'value', {
		configurable: true,
		get: () => `C:\\fakepath\\${files[0]?.name ?? ''}`,
		set: () => {}
	});
	input.dispatchEvent(new Event('change', { bubbles: true }));
}

function buttonByExactText(
	text: string,
	root: ParentNode = document
): HTMLButtonElement | undefined {
	return [...root.querySelectorAll<HTMLButtonElement>('button')].find(
		(button) => textOf(button) === text
	);
}

function requireExactButton(text: string, root: ParentNode = document): HTMLButtonElement {
	const button = buttonByExactText(text, root);
	assert.ok(button, `button "${text}" renders`);
	return button;
}

function setInputValue(input: HTMLInputElement, value: string): void {
	const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
	if (setter) setter.call(input, value);
	else input.value = value;
	input.dispatchEvent(new Event('input', { bubbles: true }));
}

const { createClient, createRouterTransport, Code, ConnectError } =
	await import('@connectrpc/connect');
const { getPublicDemoRuntime } = await import('../runtime');
await import('../boot');
const { registerPublicDemoFleet } = await import('../fleet/register');
const { getDemoStudioStore, registerPublicDemoStudio } = await import('./register');
const { installPublicDemoNetworkGuard } = await import('../guard');
const { UploadService } = await import('$lib/proto/carbonpanel/v1/upload_pb');
const { ServerService } = await import('$lib/proto/carbonpanel/v1/server_pb');
const { ModpackService } = await import('$lib/proto/carbonpanel/v1/modpack_pb');
const { MinecraftService } = await import('$lib/proto/carbonpanel/v1/minecraft_pb');
const { PackwizService } = await import('$lib/proto/carbonpanel/v1/packwiz_pb');

const runtime = getPublicDemoRuntime();
registerPublicDemoFleet(runtime);
registerPublicDemoStudio(runtime);

const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});

const { rpcClient } = await import('$lib/api/rpc-client');
const services = {
	upload: UploadService,
	server: ServerService,
	modpack: ModpackService,
	minecraft: MinecraftService,
	packwiz: PackwizService
};
const originals: Record<string, unknown> = {};
for (const [key, service] of Object.entries(services)) {
	originals[key] = (rpcClient as unknown as Record<string, unknown>)[key];
	(rpcClient as unknown as Record<string, unknown>)[key] = createClient(
		service as never,
		transport
	);
}

const { mount, unmount } = await import('svelte');
let cleanup: (() => void) | null = null;

const MOD_REFUSAL = 'Changing mods in a Studio pack is not available in the public demo.';
const ADD_MOD_REFUSAL = 'Adding mods to a Studio pack is not available in the public demo.';
const CONTENT_REFUSAL =
	'Adding or changing datapacks, resource packs and shaders is not available in the public demo.';
const UPDATE_REFUSAL = 'Applying content updates is not available in the public demo.';
const MISSING_PACK = 'This modpack is not available in the public demo.';
const MISSING_OVERRIDE = 'That override file is not available in the public demo.';
const SEARCH_REFUSAL = 'Searching external content providers is not available in the public demo.';
const UPLOAD_REFUSAL = 'Uploading archives is not available in the public demo.';
const REMOTE_IMPORT_REFUSAL = 'Importing modpacks from a URL is not available in the public demo.';

before(() => {
	delete (window as Window & { __carbonPublicDemoGuard?: boolean }).__carbonPublicDemoGuard;
	assert.equal(installPublicDemoNetworkGuard(runtime), true);
});

after(() => {
	cleanup?.();
	for (const [key, original] of Object.entries(originals)) {
		(rpcClient as unknown as Record<string, unknown>)[key] = original;
	}
	delete (window as Window & { __carbonPublicDemoGuard?: boolean }).__carbonPublicDemoGuard;
	document.body.innerHTML = '';
});

async function mountComponent(
	component: unknown,
	props: Record<string, unknown> = {},
	beforeMount?: () => void
) {
	cleanup?.();
	document.body.innerHTML = '';
	runtime.reset();
	beforeMount?.();
	errorToasts.length = 0;
	successToasts.length = 0;
	infoToasts.length = 0;
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(component as never, { target, props });
	cleanup = () => {
		(unmount as (instance: unknown) => void)(instance);
		target.remove();
		cleanup = null;
	};
	await flush(120);
	return target;
}

test(
	'pack content upload shows the demo sentence, not a raw Connect error',
	{ timeout: 20_000 },
	async () => {
		const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
		const target = await mountComponent(PackContentPanel, {
			packId: 'sample',
			kind: 'datapack',
			items: [],
			mcVersion: '1.21.1',
			datapackFolder: 'world/datapacks',
			onchanged: async () => {}
		});
		await waitFor(() => buttonByText('Add Datapacks', target) !== undefined, 'add control renders');
		requireButton('Add Datapacks', target).click();
		await waitFor(() => buttonByText('Upload archive') !== undefined, 'upload tab renders');
		requireButton('Upload archive').click();
		await waitFor(
			() => document.querySelector('input[type="file"]') !== null,
			'the upload input renders'
		);
		selectFiles([new File(['zip'], 'demo-datapack.zip', { type: 'application/zip' })]);
		await waitFor(() => buttonByText('Upload datapack') !== undefined, 'upload button renders');
		requireButton('Upload datapack').click();

		await waitFor(() => errorToasts.length > 0, 'the refusal toast renders');
		assert.equal(errorToasts.at(-1), 'Uploading archives is not available in the public demo.');
		assert.doesNotMatch(errorToasts.join(' '), /\[[a-z0-9_]+\]|unimplemented|HTTP\s*\d{3}/i);
	}
);

test(
	'the Studio Overrides tab upload uses the same demo refusal',
	{ timeout: 20_000 },
	async () => {
		const { default: StudioDetail } =
			await import('../../../routes/modpacks/studio/[id]/+page.svelte');
		const target = await mountComponent(StudioDetail);
		await waitFor(
			() => (target.textContent ?? '').includes('Studio Sample Pack'),
			'the sample pack renders'
		);
		requireButton('Overrides', target).click();
		await waitFor(
			() => buttonByText('Upload Datapack', target) !== undefined,
			'upload button renders'
		);
		await waitFor(
			() => document.querySelector('input[type="file"]') !== null,
			'the upload input renders'
		);
		selectFiles([new File(['zip'], 'demo-datapack.zip', { type: 'application/zip' })]);

		await waitFor(() => errorToasts.length > 0, 'the refusal toast renders');
		assert.equal(errorToasts.at(-1), 'Uploading archives is not available in the public demo.');
		assert.doesNotMatch(errorToasts.join(' '), /\[[a-z0-9_]+\]|unimplemented|HTTP\s*\d{3}/i);
	}
);

test(
	'the deploy dialog shows the demo refusal and no false success',
	{ timeout: 20_000 },
	async () => {
		const { default: DeployDialog } = await import('$lib/components/modpack-deploy-dialog.svelte');
		await mountComponent(DeployDialog, {
			open: true,
			packId: 'sample',
			packName: 'Studio Sample Pack',
			mcVersion: '1.21.1',
			modLoader: 'fabric'
		});
		await waitFor(() => {
			const deploy = buttonByText('Deploy to server');
			return deploy !== undefined && !deploy.disabled;
		}, 'deploy button becomes enabled');

		requireButton('Deploy to server').click();
		await waitFor(() => errorToasts.length > 0, 'the refusal toast renders');
		assert.equal(
			errorToasts.at(-1),
			'Deploying a modpack to a server is not available in the public demo.'
		);
		assert.ok(!successToasts.some((message) => message.includes('deployed')));
	}
);

test(
	'the page deploy action refuses with one toast and opens no dialog',
	{ timeout: 20_000 },
	async () => {
		const target = await mountStudioDetail();
		requireButton('Deploy to Server', target).click();

		await waitFor(() => errorToasts.length > 0, 'the deploy refusal renders');
		assert.equal(errorToasts.length, 1, 'exactly one refusal');
		assert.equal(
			errorToasts[0],
			'Deploying a modpack to a server is not available in the public demo.'
		);
		assert.equal(successToasts.length, 0);
		assert.equal(
			(document.body.textContent ?? '').includes('Deploy modpack'),
			false,
			'the deploy dialog does not open'
		);
		assert.doesNotMatch(errorToasts.join(' '), /unimplemented|HTTP\s*\d{3}/i);
	}
);

test(
	'the metadata save discloses the session-only reset instead of a silent revert',
	{ timeout: 20_000 },
	async () => {
		const target = await mountStudioDetail();
		requireButton('Save Settings', target).click();

		await waitFor(() => successToasts.length > 0, 'the save succeeds in the session store');
		assert.match(successToasts.at(-1) ?? '', /Saved for this demo session/);
		assert.match(successToasts.at(-1) ?? '', /Reloading restores the sample modpack/);
		assert.ok(target.querySelector('[data-demo-studio-save-notice]'));
		assert.doesNotMatch(successToasts.join(' '), /^Modpack settings saved$/);
	}
);

test(
	'the export dialog shows the demo refusal and saves nothing',
	{ timeout: 20_000 },
	async () => {
		const { default: ExportDialog } =
			await import('../../../routes/modpacks/studio/export-dialog.svelte');
		await mountComponent(ExportDialog, {
			open: true,
			packId: 'sample',
			packName: 'Studio Sample Pack',
			mods: []
		});
		await waitFor(() => buttonByText('Export .mrpack') !== undefined, 'export button renders');
		requireButton('Export .mrpack').click();

		await waitFor(() => errorToasts.length > 0, 'the refusal toast renders');
		assert.equal(errorToasts.at(-1), 'Pack exports are not available in the public demo.');
		assert.ok(!successToasts.some((message) => message.includes('Exported')));
	}
);

test(
	'modpack sync and create-server each produce one coherent refusal',
	{ timeout: 20_000 },
	async () => {
		const { default: ModpacksPage } = await import('../../../routes/modpacks/+page.svelte');
		const target = await mountComponent(ModpacksPage);
		await waitFor(
			() => buttonByText('Sync from', target) !== undefined,
			'the sync control renders'
		);

		requireButton('Sync from', target).click();
		await waitFor(() => errorToasts.length === 1, 'one sync refusal renders');
		assert.equal(errorToasts[0], 'Syncing modpack indexes is not available in the public demo.');
		await flush(1400);
		assert.equal(errorToasts.length, 1, 'the sync refusal is not duplicated');

		errorToasts.length = 0;
		const create = requireButton('Create server', target);
		create.click();
		await waitFor(() => errorToasts.length === 1, 'one create-server refusal renders');
		assert.equal(
			errorToasts[0],
			'Creating a server from a modpack is not available in the public demo.'
		);
		assert.equal(successToasts.length, 0, 'neither action reports success');
		assert.doesNotMatch(errorToasts.join(' '), /This operation is not supported|unimplemented/i);
		assert.equal(errorToasts.length, 1, 'create-server stays a single signal');
	}
);

test(
	'modpack details loads files without a transport toast and keeps one create-server refusal',
	{ timeout: 20_000 },
	async () => {
		const { default: ModpacksPage } = await import('../../../routes/modpacks/+page.svelte');
		await mountComponent(ModpacksPage);
		await waitFor(
			() =>
				document.querySelector('button[aria-label="View details for Atlas Expedition"]') !== null,
			'the demo modpack card renders'
		);
		document
			.querySelector<HTMLButtonElement>('button[aria-label="View details for Atlas Expedition"]')
			?.click();
		await waitFor(
			() => (document.body.textContent ?? '').includes('No files indexed for this pack yet.'),
			'the files section resolves instead of erroring'
		);

		// Opening details must not add the generic unimplemented toast.
		assert.equal(errorToasts.length, 0, 'details loads with no transport toast');
		assert.ok(!(document.body.textContent ?? '').includes('Files could not be loaded.'));

		requireExactButton('Use in Server').click();
		await waitFor(() => errorToasts.length === 1, 'one create-server refusal renders');
		assert.equal(
			errorToasts[0],
			'Creating a server from a modpack is not available in the public demo.'
		);
		assert.doesNotMatch(errorToasts.join(' '), /This operation is not supported|unimplemented/i);
		assert.equal(successToasts.length, 0, 'the action reports no success');
	}
);

test('mod side, pin and remove toasts keep the demo sentence', { timeout: 20_000 }, async () => {
	const { default: StudioDetail } =
		await import('../../../routes/modpacks/studio/[id]/+page.svelte');
	await mountComponent(StudioDetail);
	await waitFor(
		() => document.querySelector('[data-testid="showcase-mods-table"]') !== null,
		'the mod table renders'
	);

	const side = document.querySelector<HTMLButtonElement>(
		'button[aria-label^="Toggle side for Demo Terrain Tweaks"]'
	);
	assert.ok(side);
	side.click();
	await waitFor(() => errorToasts.length === 1, 'side refusal toast renders');
	assert.equal(
		errorToasts.at(-1),
		'Changing mods in a Studio pack is not available in the public demo.'
	);

	errorToasts.length = 0;
	const pin = document.querySelector<HTMLButtonElement>(
		'button[aria-label="Pin version for Demo HUD Notes"]'
	);
	assert.ok(pin);
	pin.click();
	await waitFor(() => errorToasts.length === 1, 'pin refusal toast renders');
	assert.equal(
		errorToasts.at(-1),
		'Changing mods in a Studio pack is not available in the public demo.'
	);

	errorToasts.length = 0;
	const remove = document.querySelector<HTMLButtonElement>(
		'button[aria-label="Remove Demo Terrain Tweaks"]'
	);
	assert.ok(remove);
	remove.click();
	await waitFor(() => errorToasts.length === 1, 'remove refusal toast renders');
	assert.equal(
		errorToasts.at(-1),
		'Changing mods in a Studio pack is not available in the public demo.'
	);
});

test(
	'the modpacks library shows no false provider badge for the demo preset',
	{ timeout: 20_000 },
	async () => {
		const { default: ModpacksList } = await import('../../../routes/modpacks/+page.svelte');
		await mountComponent(ModpacksList);
		await waitFor(
			() => (document.body.textContent ?? '').includes('Atlas Expedition'),
			'the demo modpack renders'
		);
		const row = [...document.querySelectorAll('tr')].find((candidate) =>
			(candidate.textContent ?? '').includes('Atlas Expedition')
		);
		assert.ok(row, 'the demo modpack row renders');
		assert.match(row.textContent ?? '', /Demo library/);
		assert.doesNotMatch(row.textContent ?? '', /Modrinth|CurseForge/i);
	}
);

async function mountStudioDetail(): Promise<HTMLElement> {
	const { default: StudioDetail } =
		await import('../../../routes/modpacks/studio/[id]/+page.svelte');
	const target = await mountComponent(StudioDetail);
	await waitFor(
		() => (target.textContent ?? '').includes('Studio Sample Pack'),
		'the sample pack renders'
	);
	return target;
}

test('metadata save failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalUpdatePack = packwizClient.updatePack;
	packwizClient.updatePack = async () => {
		throw new ConnectError(MISSING_PACK, Code.NotFound);
	};
	try {
		requireButton('Save Settings', target).click();
		await waitFor(() => errorToasts.length > 0, 'the metadata refusal toast renders');
		assert.equal(errorToasts.at(-1), MISSING_PACK);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.updatePack = originalUpdatePack;
	}
});

test('update check failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	await waitFor(
		() => document.querySelector('[data-testid="showcase-mods-table"]') !== null,
		'the mod table renders'
	);
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalCheckUpdates = packwizClient.checkUpdates;
	packwizClient.checkUpdates = async () => {
		throw new ConnectError(MISSING_PACK, Code.NotFound);
	};
	try {
		requireButton('Check Updates', target).click();
		await waitFor(() => errorToasts.length > 0, 'the update check refusal toast renders');
		assert.equal(errorToasts.at(-1), MISSING_PACK);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.checkUpdates = originalCheckUpdates;
	}
});

test('refresh failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	requireButton('Maintenance', target).click();
	await waitFor(
		() => buttonByText('Run Refresh', target) !== undefined,
		'the refresh action renders'
	);
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalRefreshPack = packwizClient.refreshPack;
	packwizClient.refreshPack = async () => {
		throw new ConnectError(MISSING_PACK, Code.NotFound);
	};
	try {
		requireButton('Run Refresh', target).click();
		await waitFor(() => errorToasts.length > 0, 'the refresh refusal toast renders');
		assert.equal(errorToasts.at(-1), MISSING_PACK);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.refreshPack = originalRefreshPack;
	}
});

test('override save failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	requireButton('Overrides', target).click();
	await waitFor(
		() => buttonByText('Add Override File', target) !== undefined,
		'the override action renders'
	);
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalSavePackFile = packwizClient.savePackFile;
	packwizClient.savePackFile = async () => {
		throw new ConnectError(MISSING_OVERRIDE, Code.InvalidArgument);
	};
	try {
		requireButton('Add Override File', target).click();
		await waitFor(() => buttonByText('Save File') !== undefined, 'the save file dialog renders');
		requireButton('Save File').click();
		await waitFor(() => errorToasts.length > 0, 'the override save refusal toast renders');
		assert.equal(errorToasts.at(-1), MISSING_OVERRIDE);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.savePackFile = originalSavePackFile;
	}
});

test('override delete failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const { default: StudioDetail } =
		await import('../../../routes/modpacks/studio/[id]/+page.svelte');
	const target = await mountComponent(StudioDetail, {}, () => {
		getDemoStudioStore(runtime).saveFile('sample', 'config/demo-settings.json', '{}');
	});
	await waitFor(
		() => (target.textContent ?? '').includes('Studio Sample Pack'),
		'the sample pack renders'
	);
	requireButton('Overrides', target).click();
	await waitFor(
		() => document.querySelector('button[aria-label="Delete file"]') !== null,
		'the override row renders'
	);
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalDeletePackFile = packwizClient.deletePackFile;
	packwizClient.deletePackFile = async () => {
		throw new ConnectError(MISSING_OVERRIDE, Code.InvalidArgument);
	};
	try {
		document.querySelector<HTMLButtonElement>('button[aria-label="Delete file"]')?.click();
		await waitFor(() => buttonByText('Delete File') !== undefined, 'the delete confirm renders');
		requireButton('Delete File').click();
		await waitFor(() => errorToasts.length > 0, 'the override delete refusal toast renders');
		assert.equal(errorToasts.at(-1), MISSING_OVERRIDE);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.deletePackFile = originalDeletePackFile;
	}
});

test('batch mod failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	await waitFor(
		() => document.querySelector('input[aria-label="Select demo-terrain-tweaks"]') !== null,
		'the selection checkbox renders'
	);
	document
		.querySelector<HTMLInputElement>('input[aria-label="Select demo-terrain-tweaks"]')
		?.click();
	await waitFor(() => buttonByExactText('Set Both', target) !== undefined, 'the batch bar renders');
	requireExactButton('Set Both', target).click();
	await waitFor(() => errorToasts.length > 0, 'the batch refusal toast renders');
	assert.equal(errorToasts.at(-1), MOD_REFUSAL);
	assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
});

test('add mod from URL failure keeps the demo sentence', { timeout: 20_000 }, async () => {
	const target = await mountStudioDetail();
	requireButton('Add Mods', target).click();
	await waitFor(
		() => buttonByText('Direct Download URL') !== undefined,
		'the direct URL tab renders'
	);
	requireButton('Direct Download URL').click();
	const input = await (async () => {
		await waitFor(
			() => document.querySelector('input[placeholder^="https://example.com/mods"]') !== null,
			'the download URL field renders'
		);
		return document.querySelector<HTMLInputElement>(
			'input[placeholder^="https://example.com/mods"]'
		);
	})();
	assert.ok(input, 'the download URL field is present');
	setInputValue(input, 'https://example.com/mods/demo.jar');
	await waitFor(() => buttonByText('Add Mod from URL') !== undefined, 'the add URL action renders');
	requireButton('Add Mod from URL').click();
	await waitFor(() => errorToasts.length > 0, 'the add mod refusal toast renders');
	assert.equal(errorToasts.at(-1), ADD_MOD_REFUSAL);
	assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
});

// --- Pack content panel error rendering -------------------------------------

const contentPanelProps = () => ({
	packId: 'sample',
	kind: 'datapack' as const,
	items: [],
	mcVersion: '1.21.1',
	datapackFolder: 'world/datapacks',
	onchanged: async () => {}
});

test('pack content search refusal renders in the add dialog', { timeout: 20_000 }, async () => {
	const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
	const target = await mountComponent(PackContentPanel, contentPanelProps());
	requireButton('Add Datapacks', target).click();
	await waitFor(
		() => (document.body.textContent ?? '').includes(SEARCH_REFUSAL),
		'the search refusal renders'
	);
	assert.ok((document.body.textContent ?? '').includes(SEARCH_REFUSAL));
	assert.doesNotMatch(document.body.textContent ?? '', /Search failed|HTTP\s*\d{3}/);
});

test(
	'pack content versions refusal renders after a successful search',
	{ timeout: 20_000 },
	async () => {
		const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
		const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
		const originalSearchContent = packwizClient.searchContent;
		packwizClient.searchContent = async () => ({
			kind: 'datapack',
			gameVersion: '1.21.1',
			totalHits: 1,
			results: [
				{
					id: 'demo-versioned',
					slug: 'demo-versioned',
					title: 'Demo Versioned Pack',
					description: 'Synthetic search result',
					iconUrl: '',
					author: 'Demo Operator',
					downloads: 1n,
					projectType: 'datapack',
					gameVersions: ['1.21.1']
				}
			]
		});
		try {
			const target = await mountComponent(PackContentPanel, contentPanelProps());
			requireButton('Add Datapacks', target).click();
			await waitFor(
				() => buttonByText('Demo Versioned Pack') !== undefined,
				'the search result renders before the version request'
			);
			requireButton('Demo Versioned Pack').click();
			await waitFor(
				() => (document.body.textContent ?? '').includes(SEARCH_REFUSAL),
				'the versions refusal renders'
			);
			assert.ok((document.body.textContent ?? '').includes(SEARCH_REFUSAL));
			assert.doesNotMatch(document.body.textContent ?? '', /Could not load versions|HTTP\s*\d{3}/);
		} finally {
			packwizClient.searchContent = originalSearchContent;
		}
	}
);

test('pack content install refusal keeps the demo sentence', { timeout: 20_000 }, async () => {
	const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalSearchContent = packwizClient.searchContent;
	const originalListContentVersions = packwizClient.listContentVersions;
	packwizClient.searchContent = async () => ({
		kind: 'datapack',
		gameVersion: '1.21.1',
		totalHits: 1,
		results: [
			{
				id: 'demo-installable',
				slug: 'demo-installable',
				title: 'Demo Installable Pack',
				description: 'Synthetic search result',
				iconUrl: '',
				author: 'Demo Operator',
				downloads: 1n,
				projectType: 'datapack',
				gameVersions: ['1.21.1']
			}
		]
	});
	packwizClient.listContentVersions = async () => ({
		versions: [
			{
				id: 'version-1',
				name: '1.0.0',
				versionNumber: '1.0.0',
				versionType: 'release',
				gameVersions: ['1.21.1'],
				loaders: ['fabric'],
				fileName: 'demo.zip',
				downloadUrl: 'https://example.invalid/demo.zip',
				fileSize: 10n,
				hashFormat: 'sha512',
				hash: 'abc',
				sha512: 'abc',
				changelog: ''
			}
		]
	});
	try {
		const target = await mountComponent(PackContentPanel, contentPanelProps());
		requireButton('Add Datapacks', target).click();
		await waitFor(
			() => buttonByText('Demo Installable Pack') !== undefined,
			'the search result renders'
		);
		requireButton('Demo Installable Pack').click();
		await waitFor(() => buttonByExactText('Install') !== undefined, 'the install action renders');
		requireExactButton('Install').click();
		await waitFor(() => errorToasts.length > 0, 'the install refusal toast renders');
		assert.equal(errorToasts.at(-1), CONTENT_REFUSAL);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.searchContent = originalSearchContent;
		packwizClient.listContentVersions = originalListContentVersions;
	}
});

test('pack content update refusal keeps the demo sentence', { timeout: 20_000 }, async () => {
	const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
	const item = {
		slug: 'demo-update',
		name: 'Demo Update',
		file_name: 'demo-update.zip',
		side: 'server' as const,
		platform: 'modrinth',
		project_id: 'project-1',
		version_id: 'version-1',
		download_url: 'https://example.invalid/demo.zip'
	};
	const target = await mountComponent(PackContentPanel, { ...contentPanelProps(), items: [item] });
	const packwizClient = rpcClient.packwiz as unknown as Record<string, unknown>;
	const originalCheckUpdates = packwizClient.checkUpdates;
	packwizClient.checkUpdates = async () => ({
		updates: [
			{
				slug: 'demo-update',
				name: 'Demo Update',
				kind: 'datapack',
				platform: 'modrinth',
				currentVersionId: 'version-1',
				latestVersionId: 'version-2',
				latestFileName: 'demo-update-2.zip',
				latestDownloadUrl: 'https://example.invalid/demo-2.zip',
				latestHashFormat: '',
				latestHash: '',
				latestSha512: '',
				changelog: '',
				updateAvailable: true,
				pinned: false
			}
		]
	});
	try {
		requireButton('Check Updates', target).click();
		await waitFor(
			() => successToasts.some((message) => message.includes('newer datapack')),
			'the update check result renders'
		);
		await waitFor(
			() => buttonByExactText('Update') !== undefined,
			'the apply update action renders'
		);
		requireExactButton('Update').click();
		await waitFor(() => errorToasts.length > 0, 'the update refusal toast renders');
		assert.equal(errorToasts.at(-1), UPDATE_REFUSAL);
		assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	} finally {
		packwizClient.checkUpdates = originalCheckUpdates;
	}
});

test('pack content delete refusal keeps the demo sentence', { timeout: 20_000 }, async () => {
	const { default: PackContentPanel } = await import('$lib/components/pack-content-panel.svelte');
	const item = {
		slug: 'demo-remove',
		name: 'Demo Remove',
		file_name: 'demo-remove.zip',
		side: 'server' as const,
		platform: 'modrinth',
		project_id: '',
		version_id: '',
		download_url: ''
	};
	const target = await mountComponent(PackContentPanel, { ...contentPanelProps(), items: [item] });
	const remove = target.querySelector<HTMLButtonElement>('button[aria-label="Remove Demo Remove"]');
	assert.ok(remove, 'the content row exposes a remove action');
	remove.click();
	await waitFor(() => buttonByExactText('Remove') !== undefined, 'the remove confirm renders');
	requireExactButton('Remove').click();
	await waitFor(() => errorToasts.length > 0, 'the delete refusal toast renders');
	assert.equal(errorToasts.at(-1), CONTENT_REFUSAL);
	assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
});

test('a demo modpack ZIP import shows one honest refusal toast', { timeout: 20_000 }, async () => {
	const { default: ModpacksList } = await import('../../../routes/modpacks/+page.svelte');
	await mountComponent(ModpacksList);
	await waitFor(
		() => (document.body.textContent ?? '').includes('Atlas Expedition'),
		'the demo modpack renders'
	);
	selectFiles([new File(['zip'], 'demo-pack.zip', { type: 'application/zip' })]);
	await waitFor(() => errorToasts.length > 0, 'the import refusal toast renders');
	assert.equal(errorToasts.at(-1), UPLOAD_REFUSAL);
	assert.equal(errorToasts.length, 1, 'one refusal shows one toast');
	assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
	assert.ok(!successToasts.some((message) => message.includes('imported')));
});

test(
	'a non-silent import RPC failure after a successful upload shows one toast',
	{ timeout: 20_000 },
	async () => {
		const { authInterceptor } = await import('$lib/api/rpc-client');
		const { ConnectError, Code } = await import('@connectrpc/connect');
		const IMPORT_FAILURE = 'Importing this archive failed in the public demo.';
		const modpackRegistration = runtime
			.getServiceRegistrations()
			.find((entry) => entry.service.typeName === 'carbonpanel.v1.ModpackService');
		assert.ok(modpackRegistration, 'the demo registers ModpackService');

		// Mirror the production transport: the same auth interceptor toasts the
		// failure and tags it before the page catch runs.
		const interceptedTransport = createRouterTransport(
			(router) => {
				router.service(ModpackService, {
					...modpackRegistration.implementation,
					importUploadedModpack() {
						throw new ConnectError(IMPORT_FAILURE, Code.FailedPrecondition);
					}
				} as unknown as Parameters<typeof router.service>[1]);
			},
			{ transport: { interceptors: [authInterceptor] } }
		);

		const originalModpack = rpcClient.modpack;
		const originalUploadFile = uploadFileImpl;
		(rpcClient as unknown as Record<string, unknown>).modpack = createClient(
			ModpackService,
			interceptedTransport
		);
		uploadFileImpl = async () => ({ sessionId: 'demo-upload-session', tempPath: '' });
		try {
			const { default: ModpacksList } = await import('../../../routes/modpacks/+page.svelte');
			await mountComponent(ModpacksList);
			await waitFor(
				() => (document.body.textContent ?? '').includes('Atlas Expedition'),
				'the demo modpack renders'
			);

			selectFiles([new File(['zip'], 'demo-import.zip', { type: 'application/zip' })]);
			await waitFor(() => errorToasts.length > 0, 'the import failure toast renders');
			await flush(40);

			assert.equal(errorToasts.length, 1, 'the interceptor toast is not duplicated');
			assert.equal(errorToasts[0], IMPORT_FAILURE);
			assert.doesNotMatch(errorToasts.join(' '), /HTTP\s*\d{3}|\[[a-z0-9_]+\]|unimplemented/i);
			assert.ok(!successToasts.some((message) => message.includes('imported')));
		} finally {
			uploadFileImpl = originalUploadFile;
			(rpcClient as unknown as Record<string, unknown>).modpack = originalModpack;
		}
	}
);
test(
	'the demo Import control refuses before any dialog, RPC or external request',
	{ timeout: 20_000 },
	async () => {
		const { default: ModpacksList } = await import('../../../routes/modpacks/+page.svelte');
		await mountComponent(ModpacksList);
		await waitFor(
			() => (document.body.textContent ?? '').includes('Atlas Expedition'),
			'the demo modpack renders'
		);

		const modpackClient = rpcClient.modpack as unknown as Record<string, unknown>;
		const originalImportRemote = modpackClient.importRemoteModpack;
		let importCalls = 0;
		modpackClient.importRemoteModpack = async () => {
			importCalls += 1;
			return { message: 'should not run' };
		};

		const originalFetch = globalThis.fetch;
		let externalRequests = 0;
		globalThis.fetch = ((...args: Parameters<typeof fetch>) => {
			externalRequests += 1;
			return originalFetch(...args);
		}) as typeof fetch;

		try {
			requireExactButton('Import modpack').click();
			await waitFor(() => errorToasts.length === 1, 'the import refusal toast renders');
			await flush(80);

			assert.equal(errorToasts[0], REMOTE_IMPORT_REFUSAL);
			assert.equal(document.querySelector('[role="dialog"]'), null, 'no import dialog opens');
			assert.equal(importCalls, 0, 'no remote import RPC runs');
			assert.equal(externalRequests, 0, 'no external request is attempted');
			assert.doesNotMatch(
				errorToasts.join(' '),
				/This operation is not supported|unimplemented|HTTP\s*\d{3}/i
			);
			assert.equal(errorToasts.length, 1, 'the import refusal stays one signal');
		} finally {
			modpackClient.importRemoteModpack = originalImportRemote;
			globalThis.fetch = originalFetch;
		}
	}
);

test(
	'cancelling an in-flight upload shows the info toast, not an error',
	{ timeout: 20_000 },
	async () => {
		const originalUploadFile = uploadFileImpl;
		let uploadSignal: AbortSignal | undefined;
		// The component contracts with uploadFile: report progress, then reject
		// with "Upload cancelled" when the abort signal fires.
		uploadFileImpl = async (_file, options) => {
			options?.onProgress?.({
				sessionId: 'demo-upload-session',
				bytesUploaded: 1,
				totalBytes: 10,
				chunksUploaded: 0,
				totalChunks: 1,
				percentComplete: 10
			});
			uploadSignal = options?.signal;
			return new Promise<never>((_resolve, reject) => {
				options?.signal?.addEventListener('abort', () => reject(new Error('Upload cancelled')), {
					once: true
				});
			});
		};
		try {
			const { default: ModpacksList } = await import('../../../routes/modpacks/+page.svelte');
			await mountComponent(ModpacksList);
			await waitFor(
				() => (document.body.textContent ?? '').includes('Atlas Expedition'),
				'the demo modpack renders'
			);

			selectFiles([new File(['zip'], 'demo-cancel.zip', { type: 'application/zip' })]);
			await waitFor(
				() => document.querySelector('button[aria-label="Cancel import"]') !== null,
				'the cancel control renders while the upload runs'
			);
			document.querySelector<HTMLButtonElement>('button[aria-label="Cancel import"]')?.click();

			await waitFor(() => infoToasts.length > 0, 'the cancellation info toast renders');
			assert.equal(infoToasts.length, 1);
			assert.equal(infoToasts[0], 'Import cancelled');
			assert.equal(errorToasts.length, 0, 'cancellation is not an error');
			assert.equal(uploadSignal?.aborted, true, 'the upload signal was aborted');
			assert.ok(!successToasts.some((message) => message.includes('imported')));
		} finally {
			uploadFileImpl = originalUploadFile;
		}
	}
);
