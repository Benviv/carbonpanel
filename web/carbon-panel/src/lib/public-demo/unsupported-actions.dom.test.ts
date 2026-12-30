// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for secondary public-demo actions. Each component is mounted
// against the registered demo adapters, so the user sees the one honest refusal
// sentence instead of a raw transport error and no host/external service is
// touched.

import test, { after } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

const pageState = {
	url: new URL('http://localhost/settings'),
	params: {},
	data: {},
	state: {}
};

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
mock.module('$app/state', () => ({ page: pageState }));

// This suite pins the public-demo build contract; the production demo build
// selects the same module through the build alias. Without the mock Bun
// resolves the ordinary session, so the demo-only single-signal branches would
// stay unexercised and the contract could drift unnoticed.
mock.module('$lib/api/panel-session', () => ({
	isPublicDemoSession: () => true
}));

type ToastCall = { message: string; description?: string };
const errorToasts: ToastCall[] = [];
const successToasts: ToastCall[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown, options?: { description?: unknown }) =>
			errorToasts.push({
				message: String(message),
				description: options?.description === undefined ? undefined : String(options.description)
			}),
		success: (message: unknown, options?: { description?: unknown }) =>
			successToasts.push({
				message: String(message),
				description: options?.description === undefined ? undefined : String(options.description)
			}),
		info: () => {}
	}
}));

// paneforge only exports the `svelte` condition, which the Bun test runner does
// not request; the pane wrappers are irrelevant to these component seams.
const { default: ResizableStub } = await import('../../../test/fixtures/resizable-stub.svelte');
mock.module('$lib/components/ui/resizable', () => ({
	ResizablePaneGroup: ResizableStub,
	ResizablePane: ResizableStub,
	ResizableHandle: ResizableStub
}));

// The live socket has its own harness; these surfaces only need reactive
// connection state so the console can start its fallback polling branch.
const noop = () => {};
const unsubscribe = () => noop;
const { wsState } = await import('../../../test/fixtures/websocket-state.svelte.js');
mock.module('$lib/stores/websocket.svelte', () => ({
	wsClient: {
		state: wsState,
		isReady: false,
		connect: () => {},
		reconnect: noop,
		subscribe: noop,
		unsubscribe: noop,
		sendCommand: noop,
		onLogs: unsubscribe,
		onLogEntry: unsubscribe,
		onMessage: unsubscribe,
		onCommandResult: unsubscribe
	}
}));

const GENERATE_REFUSAL =
	'Generating support bundles is unavailable in the public demo; no archive is created.';
const UPLOAD_SUPPORT_REFUSAL =
	'Uploading support bundles is unavailable in the public demo; nothing is sent to a support service.';
const SCAN_REFUSAL =
	'Docker daemon auto-detection is unavailable in the public demo; no host is scanned.';
const MCLOGS_REFUSAL =
	'Uploading logs to mclo.gs is unavailable in the public demo; no log leaves this tab.';

const { create } = await import('@bufbuild/protobuf');
const { createClient, createRouterTransport } = await import('@connectrpc/connect');
const { ConfigService } = await import('$lib/proto/carbonpanel/v1/config_pb');
const { SupportService } = await import('$lib/proto/carbonpanel/v1/support_pb');
const { NodeService } = await import('$lib/proto/carbonpanel/v1/node_pb');
const { ServerService } = await import('$lib/proto/carbonpanel/v1/server_pb');
const { ServerSchema, ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { PublicDemoRuntime } = await import('./runtime');
const { registerPublicDemoFleet } = await import('./fleet/register');
const { registerPublicDemoSettings } = await import('./settings/register');

const runtime = new PublicDemoRuntime();
registerPublicDemoFleet(runtime);
registerPublicDemoSettings(runtime);
const transport = createRouterTransport((router) => {
	for (const registration of runtime.getServiceRegistrations()) {
		router.service(
			registration.service,
			registration.implementation as Parameters<typeof router.service>[1]
		);
	}
});

const { rpcClient } = await import('$lib/api/rpc-client');
const replacements: Record<string, unknown> = {
	config: createClient(ConfigService, transport),
	support: createClient(SupportService, transport),
	node: createClient(NodeService, transport),
	server: createClient(ServerService, transport)
};
const originals: Record<string, unknown> = {};
for (const [key, client] of Object.entries(replacements)) {
	originals[key] = (rpcClient as unknown as Record<string, unknown>)[key];
	(rpcClient as unknown as Record<string, unknown>)[key] = client;
}

// Refusals must stay in this tab. Any external request or popup is a failure.
const externalRequests: string[] = [];
const openedUrls: string[] = [];
const originalFetch = globalThis.fetch;
const originalOpen = window.open;
globalThis.fetch = ((input: unknown) => {
	externalRequests.push(String(input));
	throw new Error('external fetch blocked by test');
}) as typeof fetch;
window.open = ((url?: string | URL) => {
	if (url !== undefined) openedUrls.push(String(url));
	return null;
}) as typeof window.open;

const { mount, unmount } = await import('svelte');
let cleanup: (() => void) | null = null;

after(() => {
	cleanup?.();
	for (const [key, original] of Object.entries(originals)) {
		(rpcClient as unknown as Record<string, unknown>)[key] = original;
	}
	globalThis.fetch = originalFetch;
	window.open = originalOpen;
	document.body.innerHTML = '';
});

const flush = async (ms = 60) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitFor(check: () => boolean, message: string, timeoutMs = 15_000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		if (check()) return;
		await flush(20);
	}
	throw new Error(message);
}

async function mountUi(component: unknown, props: Record<string, unknown> = {}) {
	cleanup?.();
	document.body.innerHTML = '';
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(component as never, { target, props });
	cleanup = () => {
		unmount(instance);
		target.remove();
		cleanup = null;
	};
	await flush(80);
	return target;
}

function buttonByText(target: HTMLElement, text: string): HTMLButtonElement | undefined {
	return [...target.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
		(button.textContent ?? '').replace(/\s+/g, ' ').trim().includes(text)
	);
}

function resetObservations() {
	errorToasts.length = 0;
	successToasts.length = 0;
	externalRequests.length = 0;
	openedUrls.length = 0;
	runtime.reset();
}

function assertHonest(call: ToastCall, message: string) {
	assert.equal(call.message, message);
	assert.doesNotMatch(message, /\[unimplemented\]|unknown config key|HTTP 5\d\d/i);
}

test(
	'support bundle generation shows the demo refusal without an archive',
	{ timeout: 20_000 },
	async () => {
		resetObservations();
		const { default: SupportSettings } =
			await import('$lib/features/settings/support-settings.svelte');
		const target = await mountUi(SupportSettings);

		const generate = buttonByText(target, 'Generate and download');
		assert.ok(generate, 'the generate control renders');
		generate.click();

		await waitFor(() => errorToasts.length > 0, 'the refusal appears');
		assert.equal(errorToasts.length, 1, 'exactly one failure toast');
		assert.equal(errorToasts[0].message, 'Failed to generate support bundle');
		assert.equal(errorToasts[0].description, GENERATE_REFUSAL);
		assert.doesNotMatch(
			`${errorToasts[0].message} ${errorToasts[0].description}`,
			/\[unimplemented\]|unknown config key|HTTP 5\d\d/i
		);
		assert.equal(successToasts.length, 0, 'no false success is shown');
		assert.equal(
			(target.textContent ?? '').includes('Support bundle ready for download'),
			false,
			'no bundle is offered'
		);
		assert.deepEqual(externalRequests, [], 'no external request is made');
	}
);

test(
	'support bundle upload shows the demo refusal without support egress',
	{ timeout: 20_000 },
	async () => {
		resetObservations();
		const { default: SupportSettings } =
			await import('$lib/features/settings/support-settings.svelte');
		const target = await mountUi(SupportSettings);

		const upload = buttonByText(target, 'Upload to support');
		assert.ok(upload, 'the upload control renders');
		upload.click();

		await waitFor(() => errorToasts.length > 0, 'the refusal appears');
		assert.equal(errorToasts.length, 1, 'exactly one failure toast');
		assert.equal(errorToasts[0].message, 'Failed to upload support bundle');
		assert.equal(errorToasts[0].description, UPLOAD_SUPPORT_REFUSAL);
		assert.doesNotMatch(
			`${errorToasts[0].message} ${errorToasts[0].description}`,
			/\[unimplemented\]|unknown config key|HTTP 5\d\d/i
		);
		assert.equal(successToasts.length, 0, 'no false success is shown');
		assert.equal(
			(target.textContent ?? '').includes('Support bundle uploaded'),
			false,
			'no upload success is shown'
		);
		assert.deepEqual(externalRequests, [], 'no external request is made');
	}
);

test(
	'node auto-detect shows the demo refusal without opening a results dialog',
	{ timeout: 20_000 },
	async () => {
		resetObservations();
		const { default: NodeSettings } = await import('$lib/features/settings/node-settings.svelte');
		const target = await mountUi(NodeSettings);

		const autoDetect = buttonByText(target, 'Auto-detect');
		assert.ok(autoDetect, 'the auto-detect control renders');
		await waitFor(() => !autoDetect.disabled, 'auto-detect enables after nodes load');
		autoDetect.click();

		await waitFor(() => errorToasts.length > 0, 'the refusal appears');
		assert.equal(errorToasts.length, 1, 'exactly one failure toast');
		assertHonest(errorToasts[0], `Auto-detect failed: ${SCAN_REFUSAL}`);
		assert.equal(autoDetect.disabled, false, 'the scan control re-enables');
		assert.equal(
			(document.body.textContent ?? '').includes('Docker daemons detected'),
			false,
			'no detected-daemon dialog is offered'
		);
		assert.deepEqual(externalRequests, [], 'no host scan or external request is made');
	}
);

test(
	'console mclo.gs upload keeps one demo refusal signal and never opens a URL',
	{ timeout: 20_000 },
	async () => {
		resetObservations();
		const { default: ServerConsole } = await import('$lib/components/server-console.svelte');
		const server = create(ServerSchema, {
			id: 'demo-server-vanilla',
			name: 'Demo Vanilla',
			containerId: 'demo-container-vanilla',
			status: ServerStatus.RUNNING
		});

		// In the demo build this call travels through the RPC interceptor, which
		// shows the single refusal toast and tags the error before the console
		// sees it. This suite swaps in the demo transport client directly, so run
		// the real adapter and reproduce that interceptor boundary here: one
		// transport toast, then the tagged refusal reaches the component.
		const serverClient = rpcClient.server as unknown as {
			uploadToMCLogs: (request: unknown) => Promise<unknown>;
		};
		const originalUpload = serverClient.uploadToMCLogs;
		let refusal: Error | undefined;
		serverClient.uploadToMCLogs = async function uploadWithInterceptor(request: unknown) {
			try {
				return await originalUpload.call(serverClient, request);
			} catch (error) {
				refusal = error instanceof Error ? error : new Error(String(error));
				errorToasts.push({ message: `Failed to upload to mclo.gs: ${refusal.message}` });
				Object.assign(refusal, { __rpcToasted: true });
				throw refusal;
			}
		};

		try {
			const target = await mountUi(ServerConsole, { server, active: false });

			const upload = target.querySelector<HTMLButtonElement>(
				'[aria-label="Upload logs to mclo.gs"]'
			);
			assert.ok(upload, 'the mclo.gs upload control renders');
			upload.click();

			await waitFor(() => refusal !== undefined, 'the demo refusal reaches the console');
			await flush();
			assert.ok(
				refusal?.message.includes(MCLOGS_REFUSAL),
				'the real demo adapter produces the bounded refusal'
			);
			assert.equal(errorToasts.length, 1, 'the interceptor toast stays the only failure signal');
			assert.equal(
				target.querySelector('[role="alert"]')?.textContent?.trim() ?? '',
				'',
				'the tagged refusal is not mirrored into a second assertive announcement'
			);
			assert.equal(successToasts.length, 0, 'no false success is shown');
			assert.deepEqual(openedUrls, [], 'no mclo.gs URL is opened');
			assert.deepEqual(externalRequests, [], 'no external upload is made');
		} finally {
			serverClient.uploadToMCLogs = originalUpload;
		}
	}
);
