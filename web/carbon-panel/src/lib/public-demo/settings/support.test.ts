// SPDX-License-Identifier: MPL-2.0
// Focused coverage for the public-demo application-log read. It is a bounded
// seeded transcript rather than a host file read, and reset starts a new one.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { createClient, createRouterTransport } from '@connectrpc/connect';
import {
	GetApplicationLogsRequestSchema,
	SupportService
} from '$lib/proto/carbonpanel/v1/support_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoFleet } from '../fleet/register';
import { registerPublicDemoSettings } from './register';

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	return runtime;
}

function client(runtime: PublicDemoRuntime) {
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
	return createClient(SupportService, transport);
}

function lines(content: string): string[] {
	return content.trim() === '' ? [] : content.trim().split('\n');
}

test('application logs are a bounded synthetic transcript, not a host file', async () => {
	const runtime = combinedRuntime();
	const logs = client(runtime);

	const all = await logs.getApplicationLogs(create(GetApplicationLogsRequestSchema, { tail: 0 }));
	assert.equal(all.filename, 'carbon-panel-demo.log');
	assert.ok(all.size > 0n);
	assert.match(all.content, /public demo/);
	assert.match(all.content, /seeded, not read from a host file/);
	assert.ok(lines(all.content).length >= 5);

	const tail = await logs.getApplicationLogs(create(GetApplicationLogsRequestSchema, { tail: 2 }));
	assert.equal(lines(tail.content).length, 2);
	assert.notEqual(tail.content, all.content);
});

test('reset re-seeds the application-log transcript', async () => {
	const runtime = combinedRuntime();
	const logs = client(runtime);

	const before = await logs.getApplicationLogs(
		create(GetApplicationLogsRequestSchema, { tail: 0 })
	);
	assert.match(before.content, /generation 0/);

	runtime.reset();

	const after = await logs.getApplicationLogs(create(GetApplicationLogsRequestSchema, { tail: 0 }));
	assert.match(after.content, /generation 1/);
	assert.notEqual(after.content, before.content);
});
