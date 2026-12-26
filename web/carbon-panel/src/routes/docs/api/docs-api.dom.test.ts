// SPDX-License-Identifier: MPL-2.0
// Route-level proof for the public-demo API reference honesty change. The route
// asks the build-selected session seam whether this is the isolated synthetic
// build; the mutable mock below exercises both answers in one process. The
// ordinary answer is restored after the file so later modules see the production
// seam.
import test, { after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import '../../../../test/dom-setup.mjs';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';

import serviceCatalog from './service-catalog.json';

// Happy DOM refuses to attach an iframe by default, but the production proof
// needs the real viewer element. Allowing the empty about:blank document does
// not fetch anything; the demo proof never mounts an iframe at all.
const happyDOM = (
	globalThis as {
		happyDOM?: { settings: { enableIframePageLoading: boolean } };
	}
).happyDOM;
if (happyDOM) happyDOM.settings.enableIframePageLoading = true;

mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	beforeNavigate: () => {},
	afterNavigate: () => {},
	invalidateAll: async () => {},
	onNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: async () => {}
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/docs/api'), params: {}, data: {} }
}));

// The build alias points this specifier at the demo session module. The mutable
// flag lets one process mount both sides of the same seam.
let demoMode = true;
mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: demoMode ? 'public-demo' : 'production',
	isPublicDemoSession: () => demoMode,
	preparePanelSession: async () => ({ loadedAdapters: [], guardInstalled: false })
}));

const requests: string[] = [];
const originalFetch = globalThis.fetch;
globalThis.fetch = (async (input: string | URL | Request) => {
	requests.push(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url);
	throw new Error('the API reference page must not fetch a spec or font');
}) as typeof fetch;

const flush = async (ms = 50) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

const { mount, unmount } = await import('svelte');
const { default: ApiDocsPage } = await import('./+page.svelte');

let cleanup: (() => void) | null = null;

function mountPage() {
	cleanup?.();
	document.body.innerHTML = '';
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ApiDocsPage as never, { target });
	cleanup = () => {
		unmount(instance as never);
		target.remove();
		cleanup = null;
	};
	return target;
}

function textOf(el: Element | null): string {
	return (el?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

function assertCatalogMatchesFixture(target: Element) {
	const total = target.querySelector('[data-testid="service-catalog-total"]');
	assert.ok(total, 'the catalog total is rendered');
	assert.equal(
		textOf(total),
		`${serviceCatalog.totals.services} services · ${serviceCatalog.totals.methods} methods`
	);
	assert.doesNotMatch(textOf(target), /\b15 services\b/, 'the stale total is not rendered');
	assert.doesNotMatch(textOf(target), /\b155 methods\b/, 'the stale method total is not rendered');

	const rows = [...target.querySelectorAll('[data-testid="service-row"]')];
	assert.equal(rows.length, serviceCatalog.totals.services, 'every service row is rendered');
	const renderedMethods = serviceCatalog.services.reduce(
		(sum, service) => sum + service.methods,
		0
	);
	assert.equal(renderedMethods, serviceCatalog.totals.methods, 'row counts sum to the total');

	for (const service of serviceCatalog.services) {
		const row = rows.find((candidate) => candidate.getAttribute('data-service') === service.name);
		assert.ok(row, `${service.name} is rendered`);
		const label = `${service.methods} ${service.methods === 1 ? 'method' : 'methods'}`;
		assert.match(textOf(row), new RegExp(`\\b${label}\\b`));
	}
}

afterEach(() => {
	cleanup?.();
	document.body.innerHTML = '';
	requests.length = 0;
});

after(() => {
	globalThis.fetch = originalFetch;
	demoMode = false;
});

test('the API reference route reads public-demo mode from the build session seam', () => {
	const source = readFileSync(new URL('./+page.svelte', import.meta.url), 'utf8');
	assert.match(source, /import \{ isPublicDemoSession \} from '\$lib\/api\/panel-session';/);
	assert.match(source, /const publicDemo = isPublicDemoSession\(\);/);
});

test('a public-demo session renders the honest notice with no viewer, spec link or request', async () => {
	demoMode = true;
	const target = mountPage();
	await flush(20);

	const notice = target.querySelector('[data-testid="public-demo-api-notice"]');
	assert.ok(notice, 'the public-demo notice is rendered');
	assert.match(textOf(notice), /running Carbon Panel controller/i);
	assert.match(textOf(notice), /not available in the isolated public demo/i);
	assert.match(textOf(notice), /static lists from the source tree/i);
	assert.match(textOf(notice), /makes no request/i);
	assert.match(textOf(notice), /Not available/i);

	// The generated viewer and every path that could fetch the reserved spec are
	// absent; the static catalog remains.
	assert.equal(target.querySelector('iframe'), null, 'the demo must not mount Scalar');
	assert.equal(target.querySelector('script[src*="scalar"]'), null);
	assert.equal(target.querySelector('[data-testid="open-raw-spec"]'), null);
	assert.equal(target.querySelector('a[href="/api/v1/openapi.yaml"]'), null);
	assert.equal(
		[...target.querySelectorAll('img, link, script, source')].some((element) =>
			(element.outerHTML ?? '').includes('fonts.scalar.com')
		),
		false,
		'the demo must not reference an external font origin'
	);
	assert.equal(requests.length, 0, 'the demo makes no spec or font request');

	assert.doesNotMatch(textOf(target), /\bLive\b/, 'the demo must not claim a live spec');
	assert.equal(
		[...target.querySelectorAll('span')].some((element) => textOf(element) === 'Live'),
		false,
		'the demo must not render the green live badge'
	);
	assert.doesNotMatch(textOf(target), /Generated from the service OpenAPI spec\./);
	assert.match(textOf(target), /Static ConnectRPC and REST catalog/);
	assert.match(textOf(target), /Service catalog/);
	assert.match(textOf(target), /Additional REST endpoints/);
	assertCatalogMatchesFixture(target);
	assert.match(
		textOf(target),
		/Generated spec endpoint; served by a running Carbon Panel controller/,
		'the spec catalog row stays honest'
	);

	const headings = [...target.querySelectorAll('h1, h2')].map((heading) => textOf(heading));
	assert.deepEqual(headings, [
		'API Reference',
		'Generated API reference',
		'Service catalog',
		'Additional REST endpoints'
	]);
	assert.equal(target.querySelectorAll('h1').length, 1);
});

test('the production seam keeps the Scalar viewer, live badge and raw spec link', async () => {
	demoMode = false;
	const target = mountPage();
	await flush(20);

	assert.equal(target.querySelector('[data-testid="public-demo-api-notice"]'), null);
	assert.ok(target.querySelector('iframe#openapispecs'), 'the Scalar viewer frame is mounted');
	assert.equal(target.querySelector('iframe#openapispecs')?.getAttribute('title'), 'API reference');
	assert.ok(
		target.querySelector('[data-testid="open-raw-spec"]'),
		'the raw spec action is present'
	);
	assert.equal(
		target.querySelector('[data-testid="open-raw-spec"]')?.getAttribute('href'),
		'/api/v1/openapi.yaml'
	);
	assert.match(textOf(target), /Interactive reference/);
	assert.match(textOf(target), /Loading API reference…/);
	assert.match(textOf(target), /Generated from the service OpenAPI spec\./);
	assert.match(textOf(target), /All generated ConnectRPC services/);
	assertCatalogMatchesFixture(target);

	const source = readFileSync(new URL('./+page.svelte', import.meta.url), 'utf8');
	assert.match(source, /url: '\/api\/v1\/openapi\.yaml'/);
	assert.match(source, /darkMode: \$\{dark\}/);
	assert.match(source, /window\.Scalar\.createApiReference/);
});
