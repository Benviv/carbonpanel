// SPDX-License-Identifier: MPL-2.0
// Deny-by-default seams for the public demo: REST dispatcher, fetch, XHR,
// beacons, native sockets and external navigation.
import test, { afterEach, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import '../../../test/dom-setup.mjs';
import { PublicDemoRuntime } from './runtime';
import {
	classifyPublicDemoNavigation,
	classifyPublicDemoRequest,
	installPublicDemoNetworkGuard
} from './guard';

const originals = {
	fetch: globalThis.fetch,
	xhr: window.XMLHttpRequest,
	websocket: window.WebSocket,
	sendBeacon: navigator.sendBeacon,
	open: window.open
};

let runtime: PublicDemoRuntime;

beforeEach(() => {
	runtime = new PublicDemoRuntime();
});

afterEach(() => {
	runtime.reset();
	document.body.innerHTML = '';
	globalThis.fetch = originals.fetch;
	window.XMLHttpRequest = originals.xhr;
	window.WebSocket = originals.websocket;
	if (originals.sendBeacon) navigator.sendBeacon = originals.sendBeacon;
	window.open = originals.open;
	delete (window as Window & { __carbonPublicDemoGuard?: boolean }).__carbonPublicDemoGuard;
});

test('fetch allows static assets and local REST, and refuses everything else', async () => {
	let staticCalls = 0;
	globalThis.fetch = (async (input: RequestInfo | URL) => {
		staticCalls++;
		return new Response(`static:${String(input)}`, { status: 200 });
	}) as typeof fetch;
	runtime.registerRestHandler('GET', '/api/v1/demo/:id', ({ params }) =>
		Promise.resolve(
			new Response(JSON.stringify({ id: params.id }), {
				status: 200,
				headers: { 'content-type': 'application/json' }
			})
		)
	);

	assert.equal(installPublicDemoNetworkGuard(runtime), true);
	assert.equal(installPublicDemoNetworkGuard(runtime), false);

	const staticResponse = await fetch('/assets/app.js');
	assert.equal(staticResponse.status, 200);
	assert.equal(staticCalls, 1);

	const rest = await fetch('/api/v1/demo/demo-vanilla');
	assert.equal(rest.status, 200);
	assert.deepEqual(await rest.json(), { id: 'demo-vanilla' });

	const unknown = await fetch('/api/v1/private');
	assert.equal(unknown.status, 501);
	assert.equal((await unknown.json()).error.code, 'public_demo_unavailable');

	const external = await fetch('https://example.invalid/collect');
	assert.equal(external.status, 403);

	const rpc = await fetch('/carbonpanel.v1.ServerService/ListServers', { method: 'POST' });
	assert.equal(rpc.status, 501);
	assert.equal(runtime.properties().deniedRequests.length >= 3, true);
});

test('navigation policy allows same-origin UI routes and blocks reserved prefixes', () => {
	const base = 'http://localhost/';
	assert.equal(classifyPublicDemoNavigation(new URL('/servers', base)).allowed, true);
	assert.equal(classifyPublicDemoNavigation(new URL('/servers/one/world', base)).allowed, true);
	assert.equal(classifyPublicDemoNavigation(new URL('/servers?x=1', base)).allowed, true);
	assert.equal(classifyPublicDemoNavigation(new URL('/api/v1/x', base)).allowed, false);
	assert.equal(classifyPublicDemoNavigation(new URL('/ws', base)).allowed, false);
	assert.equal(
		classifyPublicDemoNavigation(new URL('https://example.invalid/servers', base)).allowed,
		false
	);
	// Fetch/resource classification stays strict for the same UI route.
	assert.equal(classifyPublicDemoRequest(new URL('/servers', base), 'GET').allowed, false);
});

test('document clicks navigate UI links and prevent reserved ones', () => {
	globalThis.fetch = originals.fetch;
	installPublicDemoNetworkGuard(runtime);

	const internal = document.createElement('a');
	internal.href = '/servers';
	document.body.append(internal);
	const internalClick = new MouseEvent('click', { bubbles: true, cancelable: true });
	internal.dispatchEvent(internalClick);
	assert.equal(internalClick.defaultPrevented, false);

	const reserved = document.createElement('a');
	reserved.href = '/api/v1/private';
	document.body.append(reserved);
	const reservedClick = new MouseEvent('click', { bubbles: true, cancelable: true });
	reserved.dispatchEvent(reservedClick);
	assert.equal(reservedClick.defaultPrevented, true);
	assert.ok(runtime.properties().deniedRequests.some((entry) => entry.kind === 'navigation'));
});

test('encoded reserved paths cannot masquerade as static resources', async () => {
	globalThis.fetch = originals.fetch;
	installPublicDemoNetworkGuard(runtime);

	const encoded = await fetch('/%61pi/v1/x.json');
	assert.equal(encoded.status, 501);
	assert.equal((await encoded.json()).error.code, 'public_demo_unavailable');

	const doubleEncoded = await fetch('/%2561pi/v1/x.json');
	assert.equal(doubleEncoded.status, 501);

	const encodedRpc = await fetch('/carbonpanel%2Ev1.ServerService/ListServers');
	assert.equal(encodedRpc.status, 501);
	assert.ok(runtime.properties().deniedRequests.length >= 3);
});

test('encoded backslashes, authority forms and case variants stay refused', () => {
	const base = 'http://localhost/';
	for (const path of [
		'/%5Capi/v1',
		'/%5capi',
		'/%5C%5Capi/v1',
		'/%5Cws',
		'/%5Ccarbonpanel.v1.ServerService/ListServers',
		'/API/health',
		'/%2561pi/health',
		'/rpc/v1',
		'/grpc.reflection.v1.ServerReflection',
		'/readyz',
		'/openapi.json',
		'/api.v1.ServerService/ListServers'
	]) {
		assert.equal(classifyPublicDemoNavigation(new URL(path, base)).allowed, false, path);
		assert.equal(classifyPublicDemoRequest(new URL(path, base), 'GET').allowed, false, path);
	}

	// A protocol-relative target is parsed as another origin by the URL
	// constructor, so both policies refuse it before it can reach a host.
	assert.equal(classifyPublicDemoNavigation(new URL('//api/health', base)).allowed, false);
	assert.equal(classifyPublicDemoRequest(new URL('//api/health', base), 'GET').allowed, false);
});

test('fetch refuses encoded backslash resources instead of treating them as assets', async () => {
	let staticCalls = 0;
	globalThis.fetch = (async () => {
		staticCalls++;
		return new Response('static', { status: 200 });
	}) as typeof fetch;
	installPublicDemoNetworkGuard(runtime);

	for (const path of ['/%5Capi/app.js', '/%5capi', '/%5Cws']) {
		const response = await fetch(path);
		assert.notEqual(response.status, 200, path);
	}
	assert.equal(staticCalls, 0, 'no encoded reserved path reaches the real fetch');
});

test('beacons, actionless forms and detached downloads are blocked and recorded', async () => {
	globalThis.fetch = originals.fetch;
	installPublicDemoNetworkGuard(runtime);

	assert.equal(navigator.sendBeacon('/api/v1/beacon', 'data'), false);
	assert.ok(runtime.properties().deniedRequests.some((entry) => entry.kind === 'external'));

	const form = document.createElement('form');
	document.body.append(form);
	const submit = new Event('submit', { bubbles: true, cancelable: true });
	form.dispatchEvent(submit);
	assert.equal(submit.defaultPrevented, true);
	assert.ok(
		runtime.properties().deniedRequests.some((entry) => /without an action/.test(entry.reason))
	);

	const reservedForm = document.createElement('form');
	reservedForm.setAttribute('action', '/api/v1/form');
	reservedForm.setAttribute('method', 'post');
	document.body.append(reservedForm);
	const reservedSubmit = new Event('submit', { bubbles: true, cancelable: true });
	reservedForm.dispatchEvent(reservedSubmit);
	assert.equal(reservedSubmit.defaultPrevented, true);

	const count = runtime.properties().deniedRequests.length;
	const detached = document.createElement('a');
	detached.setAttribute('href', '/api/v1/download/session');
	detached.click();
	assert.equal(runtime.properties().deniedRequests.length, count + 1);
});

test('a submitter formaction/formmethod override cannot reach a reserved or write target', () => {
	installPublicDemoNetworkGuard(runtime);

	const form = document.createElement('form');
	form.setAttribute('action', '/servers');
	form.setAttribute('method', 'get');
	const submitter = document.createElement('button');
	submitter.setAttribute('type', 'submit');
	submitter.setAttribute('formaction', '/api/v1/form');
	form.append(submitter);
	document.body.append(form);

	const submit = new Event('submit', { bubbles: true, cancelable: true });
	Object.defineProperty(submit, 'submitter', { value: submitter });
	form.dispatchEvent(submit);
	assert.equal(submit.defaultPrevented, true, 'a reserved formaction is refused');
	assert.ok(
		runtime.properties().deniedRequests.some((entry) => entry.url.endsWith('/api/v1/form'))
	);

	submitter.setAttribute('formaction', '/servers');
	submitter.setAttribute('formmethod', 'post');
	const write = new Event('submit', { bubbles: true, cancelable: true });
	Object.defineProperty(write, 'submitter', { value: submitter });
	form.dispatchEvent(write);
	assert.equal(write.defaultPrevented, true, 'a submitter POST is refused');

	submitter.setAttribute('formmethod', 'get');
	const allowed = new Event('submit', { bubbles: true, cancelable: true });
	Object.defineProperty(allowed, 'submitter', { value: submitter });
	form.dispatchEvent(allowed);
	assert.equal(allowed.defaultPrevented, false, 'a same-origin GET formaction still runs');
});

test('window.location.assign refuses reserved paths with a typed error', () => {
	installPublicDemoNetworkGuard(runtime);
	assert.throws(
		() => window.location.assign('/api/v1/auth/oidc/login'),
		(error: unknown) => error instanceof DOMException && error.name === 'NotAllowedError'
	);
	assert.ok(runtime.properties().deniedRequests.some((entry) => entry.kind === 'navigation'));
});

test('XHR, beacons and native sockets fail closed without external traffic', async () => {
	globalThis.fetch = originals.fetch;
	installPublicDemoNetworkGuard(runtime);

	const xhr = new window.XMLHttpRequest();
	xhr.open('PUT', '/api/v1/upload');
	xhr.send();
	await Promise.resolve();
	assert.equal(xhr.status, 501);
	assert.match(xhr.responseText, /public_demo_unavailable/);

	assert.equal(navigator.sendBeacon('/api/v1/beacon', 'data'), false);
	assert.throws(() => new window.WebSocket('wss://example.invalid/ws'));
	assert.equal(window.open('https://example.invalid/popup'), null);
});
