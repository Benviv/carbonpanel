// SPDX-License-Identifier: MPL-2.0
// Source contract for the pack-level Add Mods modal (OSS-502). The 2.2.0
// candidate rendered the shared result card as a non-wrapping horizontal row:
// the trailing `shrink-0` action cluster kept its width and the leading
// `flex min-w-0 flex-1` text column collapsed to 0 px at 390, hiding the title,
// author and description. This pins the modal to the shared card and the card
// to the narrow reflow the modal relies on, without changing the catalog calls.
//
// Manual review (optional; no server needed): build the web app, then load a
// static card at 390 px in headless Chrome and confirm the title/description
// widths are non-zero. The automated contract below covers the same rule in CI.

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';

const studioPage = fs.readFileSync(
	path.resolve(import.meta.dirname, '../../../../routes/modpacks/studio/[id]/+page.svelte'),
	'utf-8'
);
const resultCard = fs.readFileSync(
	path.resolve(import.meta.dirname, '../../mods/ModsCatalogResultCard.svelte'),
	'utf-8'
);

test('the pack Add Mods modal renders the shared catalog result card', () => {
	assert.match(
		studioPage,
		/import ModsCatalogResultCard from '\$lib\/features\/mods\/ModsCatalogResultCard\.svelte'/,
		'the studio modal must use the shared card, not a local row copy'
	);
	assert.match(
		studioPage,
		/\{#each searchResults as item \(item\.id\)\}[\s\S]*?<ModsCatalogResultCard/,
		'every catalog search result uses the shared card'
	);
	assert.match(studioPage, /maxCategories=\{2\}/, 'the pack row keeps its two-category budget');
});

test('the pack result keeps the client, server and both actions', () => {
	assert.match(studioPage, /addModToPack\(item, 'client'\)/, 'client-only add remains');
	assert.match(studioPage, /addModToPack\(item, 'server'\)/, 'server-only add remains');
	assert.match(studioPage, /addModToPack\(item, 'both'\)/, 'add-both remains');
	for (const label of ['+ Client', '+ Server', 'Add (Both)']) {
		assert.ok(studioPage.includes(label), `the ${label} action label remains`);
	}
});

test('the shared card gives the text column its own line below sm', () => {
	const tileClass = resultCard.match(/<CarbonTile\s+class="([^"]+)"/)?.[1] ?? '';
	assert.match(tileClass, /\bflex\b/, 'the desktop row is still a flex row');
	assert.match(tileClass, /\bflex-wrap\b/, 'the row may wrap at narrow widths');
	assert.match(tileClass, /\bgap-y-3\b/, 'wrapped rows keep vertical spacing');

	const contentClass =
		resultCard.match(/<div class="([^"]*flex min-w-0[^"]*items-start gap-3\.5[^"]*)"/)?.[1] ?? '';
	assert.match(contentClass, /\bbasis-full\b/, 'below sm the text column claims the full line');
	assert.match(contentClass, /\bsm:basis-0\b/, 'desktop restores the shared row basis');
	assert.match(contentClass, /\bmin-w-0\b/, 'the text column may still truncate long names');

	const actionClass =
		resultCard.match(/<div class="([^"]*w-full shrink-0[^"]*items-center gap-1\.5[^"]*)"/)?.[1] ??
		'';
	assert.match(actionClass, /\bw-full\b/, 'below sm the actions take their own row');
	assert.match(actionClass, /\bsm:w-auto\b/, 'desktop keeps the inline action row');
	assert.match(actionClass, /\bflex-wrap\b/, 'narrow actions wrap inside the card');
	assert.match(actionClass, /\bsm:flex-nowrap\b/, 'desktop actions stay on one line');
});

test('the card still renders a visible title, author and description', () => {
	assert.ok(resultCard.includes('{result.title}'), 'title stays in the card');
	assert.ok(resultCard.includes('by {result.author}'), 'author stays in the card');
	assert.ok(resultCard.includes('{result.description}'), 'description stays in the card');
	assert.ok(
		resultCard.includes('truncate text-base font-semibold'),
		'title truncates, never hides'
	);
	assert.ok(resultCard.includes('line-clamp-2 text-xs'), 'description still clamps to two lines');
});
