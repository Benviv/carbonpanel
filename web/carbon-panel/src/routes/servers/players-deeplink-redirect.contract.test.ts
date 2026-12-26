// SPDX-License-Identifier: MPL-2.0
// OSS-547: the public-demo Players deep link must leave the 404 fallthrough and
// land on the canonical query-param tab without losing the encoded server id.
import test from 'node:test';
import assert from 'node:assert/strict';
import '../../../test/dom-setup.mjs';
import { isRedirect } from '@sveltejs/kit';
import { load } from './[id]/players/+page';

// SvelteKit's client redirect helper validates the target against the current
// origin. Happy DOM starts at about:blank (origin "null"), which would look
// external, so give the harness a normal http origin before exercising load.
(window as unknown as { happyDOM?: { setURL(url: string): void } }).happyDOM?.setURL(
	'http://localhost/'
);

type LoadEvent = Parameters<typeof load>[0];

function redirectFor(id: string, search = ''): { status: number; location: string } {
	const url = new URL(`https://panel.example/servers/${encodeURIComponent(id)}/players${search}`);
	try {
		load({ params: { id }, url } as unknown as LoadEvent);
	} catch (error) {
		assert.ok(isRedirect(error), 'the players route must throw a SvelteKit redirect');
		return error;
	}
	assert.fail('the players route must not render without redirecting');
}

test('the literal players path redirects to the canonical tab with a 307', () => {
	const result = redirectFor('demo-server-paper');

	assert.equal(result.status, 307);
	assert.equal(result.location, '/servers/demo-server-paper?tab=players');
});

test('the server id is encoded and unrelated query params survive', () => {
	const id = 'team alpha/../x?y#z';
	const result = redirectFor(id, '?foo=1&tab=console&bar=a%20b');
	const target = new URL(result.location, 'https://panel.example');

	assert.equal(result.status, 307);
	assert.equal(target.pathname, `/servers/${encodeURIComponent(id)}`);
	assert.deepEqual(target.searchParams.getAll('tab'), ['players']);
	assert.equal(target.searchParams.get('foo'), '1');
	assert.equal(target.searchParams.get('bar'), 'a b');
	assert.ok(!result.location.includes(id), 'the raw id never appears in the redirect');
});
