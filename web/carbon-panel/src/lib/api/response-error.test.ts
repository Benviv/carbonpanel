// SPDX-License-Identifier: MPL-2.0
// Contract for the shared REST error message: a demo JSON envelope yields its
// sentence, a plain-text body keeps its text with protocol prefixes stripped,
// and an unreadable body falls back without leaking a raw transport status.
import { describe, test } from 'node:test';
import assert from 'node:assert/strict';

import { apiErrorMessage } from './response-error';

function response(body: string, status = 501): Response {
	return new Response(body, {
		status,
		headers: { 'content-type': 'text/plain; charset=utf-8' }
	});
}

describe('apiErrorMessage', () => {
	test('reads the sentence from a demo JSON envelope', async () => {
		const body = JSON.stringify({
			error: {
				code: 'public_demo_unavailable',
				message: 'Adding mods to a Studio pack is not available in the public demo.'
			}
		});
		assert.equal(
			await apiErrorMessage(response(body)),
			'Adding mods to a Studio pack is not available in the public demo.'
		);
	});

	test('strips a plain-text [unimplemented] protocol prefix', async () => {
		assert.equal(
			await apiErrorMessage(response('[unimplemented] This action is unavailable.')),
			'This action is unavailable.'
		);
		assert.equal(
			await apiErrorMessage(response('[not_found] [failed_precondition] Retry later.')),
			'Retry later.'
		);
	});

	test('returns a plain-text body without a prefix unchanged', async () => {
		assert.equal(await apiErrorMessage(response('already installed', 409)), 'already installed');
	});

	test('uses the fallback for an empty body or JSON without a message', async () => {
		assert.equal(await apiErrorMessage(response(''), 'HTTP 501'), 'HTTP 501');
		assert.equal(await apiErrorMessage(response('{"error":{"code":"x"}}'), 'HTTP 501'), 'HTTP 501');
	});

	test('never returns a raw RPC-style code for a JSON envelope', async () => {
		const message = await apiErrorMessage(
			response(JSON.stringify({ error: 'This API is not available in the public demo.' }), 501)
		);
		assert.equal(message, 'This API is not available in the public demo.');
		assert.doesNotMatch(message, /HTTP\s*501|\[unimplemented\]|not implemented/i);
	});
});
