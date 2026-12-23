// SPDX-License-Identifier: MPL-2.0
import { describe, expect, test } from 'bun:test';
import { assetCacheKey, withAssetCacheKey } from './asset-cache.mjs';

const page =
	'<link rel="stylesheet" href="./assets/styles.css" />' +
	'<script src="./assets/script.js"></script>';

function keyed(css, script) {
	return withAssetCacheKey(
		withAssetCacheKey(page, './assets/styles.css', css),
		'./assets/script.js',
		script
	);
}

function keyOf(html, assetPath) {
	const escaped = assetPath.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
	const match = html.match(new RegExp(`${escaped}\\?v=([^"']*)`));
	expect(match).not.toBeNull();
	return match[1];
}

describe('homepage asset cache keys', () => {
	test('keys are stable and use the pinned ?v=<12 lowercase hex> format', () => {
		expect(assetCacheKey('body{}')).toBe(assetCacheKey('body{}'));
		const html = keyed('css', 'js');
		expect(html).toBe(keyed('css', 'js'));
		for (const assetPath of ['./assets/styles.css', './assets/script.js']) {
			expect(keyOf(html, assetPath)).toMatch(/^[0-9a-f]{12}$/);
		}
		expect(html).toContain(`./assets/styles.css?v=${assetCacheKey('css')}"`);
		expect(html).toContain(`./assets/script.js?v=${assetCacheKey('js')}"`);
		expect(html).not.toMatch(/\?version/);
	});

	test('a CSS-only change alters only the stylesheet key', () => {
		const before = keyed('css', 'js');
		const after = keyed('css changed', 'js');
		expect(keyOf(after, './assets/styles.css')).not.toBe(keyOf(before, './assets/styles.css'));
		expect(keyOf(after, './assets/script.js')).toBe(keyOf(before, './assets/script.js'));
		expect(after.match(/\?v=/g)).toHaveLength(2);
	});

	test('a valid single clean reference still passes', () => {
		const html = withAssetCacheKey(page, './assets/styles.css', 'css');
		expect(html.match(/\.\/assets\/styles\.css/g)).toHaveLength(1);
		expect(html).toContain(`./assets/styles.css?v=${assetCacheKey('css')}"`);
		expect(html).toContain('<script src="./assets/script.js"></script>');
	});

	test('a clean reference does not excuse a manual reference for the same asset', () => {
		for (const query of ['?v=20261113f', '?version=2', '?version']) {
			const mixed = page + `<link rel="stylesheet" href="./assets/styles.css${query}" />`;
			expect(() => withAssetCacheKey(mixed, './assets/styles.css', 'css')).toThrow(
				'Expected no manual-version "./assets/styles.css" references, found 1'
			);
		}
	});

	test('duplicated manual references are rejected explicitly', () => {
		const manual =
			'<link rel="stylesheet" href="./assets/styles.css?v=20261113f" />' +
			'<link rel="stylesheet" href="./assets/styles.css?version=2" />';
		expect(() => withAssetCacheKey(page + manual, './assets/styles.css', 'css')).toThrow(
			'Expected no manual-version "./assets/styles.css" references, found 2'
		);
	});

	test('missing or duplicated clean references fail closed', () => {
		expect(() =>
			withAssetCacheKey('<script src="./assets/script.js"></script>', './assets/styles.css', 'css')
		).toThrow('Expected one "./assets/styles.css" reference, found 0');
		expect(() => withAssetCacheKey(page + page, './assets/styles.css', 'css')).toThrow(
			'Expected one "./assets/styles.css" reference, found 2'
		);
	});
});
