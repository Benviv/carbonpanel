// SPDX-License-Identifier: MPL-2.0
// Focused contract for the demo registry, REST dispatcher and reset lifecycle.
import test from 'node:test';
import assert from 'node:assert/strict';
import { PublicDemoRuntime } from './runtime';

function json(path: string): Response {
	return new Response(JSON.stringify({ path }), {
		status: 200,
		headers: { 'content-type': 'application/json' }
	});
}

test('explicit REST routes are matched and unknown paths return null', async () => {
	const runtime = new PublicDemoRuntime();
	runtime.registerRestHandler('GET', '/api/v1/demo/:id', ({ params }) => json(params.id));

	const matched = await runtime.dispatchRest(
		'GET',
		'/api/v1/demo/demo-vanilla',
		new Request('http://localhost/api/v1/demo/demo-vanilla')
	);
	assert.equal(matched?.status, 200);
	assert.deepEqual(await matched?.json(), { path: 'demo-vanilla' });

	const missing = await runtime.dispatchRest(
		'GET',
		'/api/v1/unknown',
		new Request('http://localhost/api/v1/unknown')
	);
	assert.equal(missing, null);
});

test('properties expose profile, source and registered coverage', () => {
	const runtime = new PublicDemoRuntime();
	const properties = runtime.properties();
	assert.equal(properties.profile, 'public-demo');
	assert.equal(properties.fixtureVersion, 1);
	assert.deepEqual(properties.counts, { nodes: 2, servers: 3, running: 1 });
	assert.equal(properties.session.authenticated, true);
	assert.ok(properties.sourceRevision.length > 0);
});

test('reset fences teardown hooks and rebuilds the single model', () => {
	const runtime = new PublicDemoRuntime();
	let tornDown = 0;
	runtime.registerTeardown(() => {
		tornDown++;
	});
	runtime.recordDenied('rest', 'GET', 'http://localhost/api/x', 'fixture');
	const before = runtime.currentModel;
	const after = runtime.reset();
	assert.equal(tornDown, 1);
	assert.equal(after.generation, before.generation + 1);
	assert.notEqual(after.servers, before.servers);
	assert.equal(runtime.properties().deniedRequests.length, 0);
});
