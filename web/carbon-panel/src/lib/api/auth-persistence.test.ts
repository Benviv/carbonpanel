// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/navigation', () => ({ goto: async () => {} }));
mock.module('$app/paths', () => ({ resolve: (path: string) => path }));
mock.module('$lib/api/rpc-client', () => ({ rpcClient: {} }));

test('ordinary auth store checks browser storage on startup and both empty-state fallbacks', async () => {
	const reads: string[] = [];
	const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
	assert.ok(original);
	Object.defineProperty(globalThis, 'localStorage', {
		configurable: true,
		value: {
			getItem(key: string) {
				reads.push(key);
				return null;
			}
		}
	});
	try {
		const { authStore } = await import('$lib/stores/auth');
		assert.deepEqual(authStore.getHeaders(), {});
		assert.equal(authStore.getToken(), null);
		assert.deepEqual(reads, ['auth_token', 'auth_token', 'auth_token']);
	} finally {
		Object.defineProperty(globalThis, 'localStorage', original);
	}
});
