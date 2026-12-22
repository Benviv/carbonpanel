// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the shared catalog result card's narrow-width reflow.
// The studio row carries three actions, so below `sm` the action group must
// take its own full row instead of squeezing the icon/title/description column
// while the desktop row keeps them side by side.

import test from 'node:test';
import assert from 'node:assert/strict';
import '../../../../test/dom-setup.mjs';

// `dom-setup` registers the DOM and the .svelte compiler plugin before this
// dynamic import resolves; the card imports CarbonTile/CarbonTag/CarbonButton.
const { createRawSnippet, mount, unmount } = await import('svelte');
const { default: ResultCard } = await import('./ModsCatalogResultCard.svelte');

const result = {
	title: 'Create',
	description: 'A technical mod for building contraptions.',
	iconUrl: '',
	author: 'simibubi',
	downloads: 12_345,
	categories: ['technology', 'utility'],
	platform: 'modrinth'
};

// `createRawSnippet` needs one root element; `contents` keeps it boxless so the
// three buttons behave like the studio snippet's direct action children.
const threeActions = createRawSnippet(() => ({
	render: () =>
		'<span class="contents"><button type="button">+ Client</button><button type="button">+ Server</button><button type="button">Add (Both)</button></span>'
}));

function mountCard() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ResultCard as never, {
		target,
		props: { result, actions: threeActions }
	});
	const root = target.firstElementChild as HTMLElement | null;
	assert.ok(root, 'the CarbonTile root renders');
	return {
		root,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

test('the tile root wraps its content at narrow widths', () => {
	const ui = mountCard();
	try {
		assert.ok(ui.root.classList.contains('flex'), 'the desktop layout stays a flex row');
		assert.ok(ui.root.classList.contains('flex-wrap'), 'the tile must let the action group wrap');
		assert.ok(
			Array.from(ui.root.classList).some((name) => name.startsWith('gap-y-')),
			'the wrapped rows need vertical spacing'
		);
	} finally {
		ui.unmount();
	}
});

test('the action group takes its own full-width row below sm', () => {
	const ui = mountCard();
	try {
		const actionGroup = ui.root.lastElementChild as HTMLElement | null;
		assert.ok(actionGroup, 'the action group is the trailing tile child');
		assert.ok(actionGroup.classList.contains('w-full'), 'a narrow card gives actions the full row');
		assert.ok(actionGroup.classList.contains('sm:w-auto'), 'desktop keeps the inline action row');
		assert.ok(
			actionGroup.classList.contains('flex-wrap'),
			'the three actions wrap inside their own row instead of crossing the card edge'
		);
		assert.ok(
			actionGroup.classList.contains('sm:flex-nowrap'),
			'the desktop action row stays on one line'
		);
		assert.ok(
			actionGroup.classList.contains('gap-1.5'),
			'wrapped action rows keep the intended gap on both axes'
		);
		assert.equal(
			actionGroup.querySelectorAll('button').length,
			3,
			'all three studio actions stay in one group'
		);
	} finally {
		ui.unmount();
	}
});

test('the reflow keeps the icon/title/description column intact', () => {
	const ui = mountCard();
	try {
		const content = ui.root.firstElementChild as HTMLElement | null;
		assert.ok(content, 'the content column is the leading tile child');
		assert.ok(content.classList.contains('min-w-0'), 'the content can still shrink and truncate');
		assert.ok(content.classList.contains('flex-1'), 'the content keeps the desktop flex weight');
		assert.ok(
			content.classList.contains('basis-full'),
			'below sm the text column claims the whole line instead of sharing it with the actions'
		);
		assert.ok(
			content.classList.contains('sm:basis-0'),
			'desktop returns to the shared flex basis so the inline row is unchanged'
		);
		assert.ok(content.querySelector('.truncate'), 'title/author truncation remains');
		assert.ok(
			content.querySelector('.line-clamp-2'),
			'description truncation still clamps to two lines'
		);
	} finally {
		ui.unmount();
	}
});
