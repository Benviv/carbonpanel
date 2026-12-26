// SPDX-License-Identifier: MPL-2.0
// Regression coverage for the Studio upload pre-step: the public-demo
// UploadService refuses at InitUpload with one sentence, so the helper must
// surface that sentence instead of a raw `[unimplemented]`/HTTP status and must
// never start the XHR transfer. Ordinary init failures keep their message.
import { after, test } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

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
	toast: { error: () => {}, success: () => {}, warning: () => {}, info: () => {} }
}));

const { Code, ConnectError, createClient, createRouterTransport } =
	await import('@connectrpc/connect');
const { UploadService } = await import('$lib/proto/carbonpanel/v1/upload_pb');
const { PublicDemoRuntime } = await import('$lib/public-demo/runtime');
const { registerPublicDemoStudio } = await import('$lib/public-demo/studio/register');
const { rpcClient } = await import('$lib/api/rpc-client');
const { uploadFile } = await import('./chunked-upload');

const DEMO_UPLOAD_REFUSAL = 'Uploading archives is not available in the public demo.';

function demoUploadClient() {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoStudio(runtime);
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
	return createClient(UploadService, transport);
}

const originalUploadClient = rpcClient.upload;

after(() => {
	(rpcClient as unknown as { upload: typeof originalUploadClient }).upload = originalUploadClient;
});

test('a demo upload is refused at InitUpload with one sentence and no transfer', async () => {
	const originalXhr = globalThis.XMLHttpRequest;
	let xhrConstructions = 0;
	// The helper must fail before it reaches streamUpload, which constructs XHR.
	(globalThis as { XMLHttpRequest?: unknown }).XMLHttpRequest = class {
		constructor() {
			xhrConstructions++;
			throw new Error('the demo must not start an XHR upload');
		}
	};
	(rpcClient as unknown as { upload: unknown }).upload = demoUploadClient();

	try {
		await assert.rejects(
			uploadFile(new File([new Uint8Array([1, 2, 3])], 'datapack.zip')),
			(error: Error) => {
				assert.equal(error.message, DEMO_UPLOAD_REFUSAL);
				assert.doesNotMatch(error.message, /\[[a-z0-9_]+\]|unimplemented|HTTP\s*\d{3}/i);
				return true;
			}
		);
		assert.equal(xhrConstructions, 0, 'no upload bytes may be sent');
	} finally {
		if (originalXhr) {
			globalThis.XMLHttpRequest = originalXhr;
		} else {
			delete (globalThis as { XMLHttpRequest?: unknown }).XMLHttpRequest;
		}
	}
});

test('an ordinary init failure keeps its message without a transport prefix', async () => {
	(rpcClient as unknown as { upload: unknown }).upload = {
		initUpload: async () => {
			throw new ConnectError('The archive is too large.', Code.InvalidArgument);
		}
	};

	await assert.rejects(uploadFile(new File([], 'large.zip')), {
		message: 'The archive is too large.'
	});
});
