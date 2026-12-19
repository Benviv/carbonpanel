// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the shared catalog search bar: a narrow surface can
// clip the placeholder entirely, so the input carries the same section noun as
// a persistent accessible name at every width.

import test from 'node:test';
import assert from 'node:assert/strict';
import '../../../../test/dom-setup.mjs';

const { mount, unmount } = await import('svelte');
const { default: SearchBar } = await import('./ModsCatalogSearchBar.svelte');

function mountBar(placeholder = 'Search mods...') {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(SearchBar as never, {
		target,
		props: { placeholder, onsubmit: () => {} }
	});
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

for (const width of [1440, 390]) {
	test(`the catalog search input keeps an accessible name at ${width}px`, () => {
		const ui = mountBar();
		ui.target.style.width = `${width}px`;
		try {
			const input = ui.target.querySelector<HTMLInputElement>('input[type="search"]');
			assert.ok(input, 'the catalog search input renders');
			assert.equal(
				input.getAttribute('aria-label'),
				'Search mods',
				'the section noun names the input independently of the placeholder'
			);
			assert.equal(input.getAttribute('placeholder'), 'Search mods...');
		} finally {
			ui.unmount();
		}
	});
}

test('the input keeps its name when the placeholder is hidden', () => {
	const ui = mountBar();
	try {
		const input = ui.target.querySelector<HTMLInputElement>('input[type="search"]');
		assert.ok(input, 'the catalog search input renders');
		input.removeAttribute('placeholder');
		assert.equal(
			input.getAttribute('aria-label'),
			'Search mods',
			'the name survives the placeholder disappearing from the narrow box'
		);
	} finally {
		ui.unmount();
	}
});

test('an empty placeholder still falls back to the search label', () => {
	const ui = mountBar('');
	try {
		const input = ui.target.querySelector<HTMLInputElement>('input[type="search"]');
		assert.ok(input, 'the catalog search input renders');
		assert.equal(input.getAttribute('aria-label'), 'Search');
	} finally {
		ui.unmount();
	}
});
