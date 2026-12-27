// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Real-DOM coverage for what the deploy dialog shows when calling
// PackwizService.DeployPack over Connect.
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

// The dialog imports the real RPC client, which reaches the auth store. Stub
// only SvelteKit's virtual app modules.
mock.module('$app/navigation', () => ({ goto: () => Promise.resolve() }));
mock.module('$app/paths', () => ({ resolve: (path: string) => path }));
mock.module('$app/env', () => ({ browser: true }));
const toasts = { error: [] as string[], success: [] as string[] };
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => toasts.error.push(String(message)),
		success: (message: unknown) => toasts.success.push(String(message))
	}
}));

const { mount, unmount } = await import('svelte');
const { create } = await import('@bufbuild/protobuf');
const { Code, ConnectError } = await import('@connectrpc/connect');
const { rpcClient } = await import('$lib/api/rpc-client');
const { ServerSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ModpackDeployDialog } = await import('./modpack-deploy-dialog.svelte');

const serverClient = rpcClient.server as unknown as { listServers: () => Promise<unknown> };
const packwizClient = rpcClient.packwiz as unknown as {
	deployPack: (req: unknown, options?: unknown) => Promise<{ success: boolean; message: string }>;
};
const realListServers = serverClient.listServers.bind(serverClient);
const realDeployPack = packwizClient.deployPack.bind(packwizClient);
const realConsoleError = console.error;

after(() => {
	serverClient.listServers = realListServers;
	packwizClient.deployPack = realDeployPack;
});

afterEach(() => {
	console.error = realConsoleError;
	document.body.innerHTML = '';
	toasts.error.length = 0;
	toasts.success.length = 0;
});

const flush = () => new Promise((resolve) => setTimeout(resolve, 80));

async function deployAndRead(respond: () => Promise<{ success: boolean; message: string }>) {
	serverClient.listServers = async () => ({
		servers: [create(ServerSchema, { id: 'srv-1', name: 'Alpha', mcVersion: '1.20.1' })]
	});
	const requests: unknown[] = [];
	packwizClient.deployPack = async (req: unknown) => {
		requests.push(req);
		return respond();
	};
	console.error = () => {};

	let succeeded = 0;
	const target = document.body.appendChild(document.createElement('div'));
	const instance = mount(ModpackDeployDialog as never, {
		target,
		props: {
			open: true,
			packId: 'pack-1',
			packName: 'Deploy',
			mcVersion: '1.21.1',
			modLoader: 'neoforge',
			onSuccess: () => succeeded++
		}
	});
	try {
		await flush();
		const deploy = Array.from(document.body.querySelectorAll('button')).find((candidate) =>
			candidate.textContent?.includes('Deploy to server')
		);
		assert.ok(deploy, 'the dialog offers Deploy to server');
		deploy.click();
		await flush();

		assert.deepEqual(requests, [{ packId: 'pack-1', serverId: 'srv-1', mode: 'sync' }]);
		const alert = document.body.querySelector('[data-slot="alert-description"]');
		return {
			error: [...toasts.error],
			success: [...toasts.success],
			alert: alert?.textContent?.trim() ?? null,
			succeeded
		};
	} finally {
		unmount(instance);
	}
}

const busy =
	'a modpack deploy is already running on this server; wait for it to finish, then deploy again';
const held = 'a server archive export is in progress';
const unreadable = 'failed to get server config';

const failures: Array<[name: string, err: Error, shows: string]> = [
	['a missing server', new ConnectError('server not found', Code.NotFound), 'server not found'],
	['an unreadable config', new ConnectError(unreadable, Code.Internal), unreadable],
	['a second deploy on the same server', new ConnectError(busy, Code.FailedPrecondition), busy],
	['a server whose data is held', new ConnectError(held, Code.FailedPrecondition), held],
	[
		'a permission denial',
		new ConnectError(
			'insufficient permissions for servers/update on this server',
			Code.PermissionDenied
		),
		'insufficient permissions for servers/update on this server'
	],
	[
		'a public demo refusal',
		new ConnectError(
			'Deploying a modpack to a server is not available in the public demo.',
			Code.FailedPrecondition
		),
		'Deploying a modpack to a server is not available in the public demo.'
	],
	['a request that could not be sent', new TypeError('offline'), 'offline']
];

for (const [name, err, shows] of failures) {
	test(`the deploy dialog shows the reason for ${name}`, async () => {
		const shown = await deployAndRead(() => Promise.reject(err));
		assert.deepEqual(shown, { error: [shows], success: [], alert: null, succeeded: 0 });
	});
}

for (const [res, message] of [
	[{ success: true, message: 'Server configured' }, 'Server configured'],
	[{ success: true, message: '' }, 'Modpack deployed']
] as const) {
	test(`the deploy dialog reports a successful deploy as ${message}`, async () => {
		const shown = await deployAndRead(() => Promise.resolve(res));
		assert.deepEqual(shown, { error: [], success: [message], alert: message, succeeded: 1 });
	});
}
