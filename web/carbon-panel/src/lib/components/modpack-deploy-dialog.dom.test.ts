// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Real-DOM coverage for what the deploy dialog shows for an answer of
// POST /api/v1/packwiz/packs/{id}/deploy. The Go handler answers most errors
// with http.Error, which is a text/plain body ending in a newline, and two
// refusals and its successes as JSON (handleDeploy in
// internal/rpc/handlers/packwiz.go). plain and json below copy those two
// forms. The other answers are ones the handler does not send: the public
// demo's refusal, and what a proxy in front of the panel can answer.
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
const { rpcClient } = await import('$lib/api/rpc-client');
const { ServerSchema } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ModpackDeployDialog } = await import('./modpack-deploy-dialog.svelte');

const serverClient = rpcClient.server as unknown as { listServers: () => Promise<unknown> };
const realListServers = serverClient.listServers.bind(serverClient);
const realFetch = globalThis.fetch;
const realConsoleError = console.error;

after(() => {
	serverClient.listServers = realListServers;
});

afterEach(() => {
	globalThis.fetch = realFetch;
	console.error = realConsoleError;
	document.body.innerHTML = '';
	toasts.error.length = 0;
	toasts.success.length = 0;
});

const flush = () => new Promise((resolve) => setTimeout(resolve, 80));

const answer = (status: number, body: string, type: string) =>
	new Response(body, { status, headers: type ? { 'Content-Type': type } : {} });
// What http.Error writes.
const plain = (status: number, message: string) =>
	answer(status, `${message}\n`, 'text/plain; charset=utf-8');
// What the handler's writeJSON writes.
const json = (status: number, body: unknown) =>
	answer(status, `${JSON.stringify(body)}\n`, 'application/json');

// Opens the dialog, deploys to the one listed server and returns what the
// dialog shows. The fetch stub answers only the request the dialog must send.
async function deployAndRead(respond: () => Response | Promise<Response>) {
	serverClient.listServers = async () => ({
		servers: [create(ServerSchema, { id: 'srv-1', name: 'Alpha', mcVersion: '1.20.1' })]
	});
	const requests: unknown[] = [];
	globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
		requests.push([String(input), init?.method, JSON.parse(String(init?.body))]);
		return respond();
	}) as typeof fetch;
	// The dialog logs each failure. Keep the expected ones out of the output.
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

		assert.deepEqual(requests, [
			['/api/v1/packwiz/packs/pack-1/deploy', 'POST', { server_id: 'srv-1', mode: 'sync' }]
		]);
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
const unexpected = 'Unexpected response (HTTP 200)';
const page = '<html><body><h1>502 Bad Gateway</h1></body></html>';

const failures: Array<[name: string, respond: () => Response | Promise<Response>, shows: string]> =
	[
		['a missing server, in plain text', () => plain(404, 'server not found'), 'server not found'],
		['an unreadable config, in plain text', () => plain(500, unreadable), unreadable],
		['a second deploy on the same server, in JSON', () => json(409, { error: busy }), busy],
		['a server whose data is held, in plain text', () => plain(409, held), held],
		['a refusal with a message, in JSON', () => json(400, { success: false, message: 'no' }), 'no'],
		['a JSON error with no reason', () => json(500, {}), 'HTTP 500'],
		['the same, sent as plain text', () => plain(500, '{}'), 'HTTP 500'],
		['an error with an empty body', () => answer(502, '', ''), 'HTTP 502'],
		['an error page from a proxy', () => answer(502, page, 'text/html'), 'HTTP 502'],
		['a success status with a page', () => answer(200, page, 'text/html'), unexpected],
		['a success status with plain text', () => plain(200, 'ok'), unexpected],
		['a success status that reports no success', () => json(200, {}), unexpected],
		['a request that could not be sent', () => Promise.reject(new TypeError('offline')), 'offline']
	];

for (const [name, respond, shows] of failures) {
	test(`the deploy dialog shows the reason for ${name}`, async () => {
		const shown = await deployAndRead(respond);
		assert.deepEqual(shown, { error: [shows], success: [], alert: null, succeeded: 0 });
	});
}

for (const [body, message] of [
	[{ success: true, mode: 'sync', message: 'Server configured' }, 'Server configured'],
	[{ success: true }, 'Modpack deployed']
] as const) {
	test(`the deploy dialog reports a successful deploy as ${message}`, async () => {
		const shown = await deployAndRead(() => json(200, body));
		assert.deepEqual(shown, { error: [], success: [message], alert: message, succeeded: 1 });
	});
}
