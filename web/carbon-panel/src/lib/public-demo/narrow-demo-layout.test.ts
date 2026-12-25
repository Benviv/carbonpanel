// SPDX-License-Identifier: MPL-2.0
//
// OSS-547 regression contracts for the narrow public-demo layout. The banner is
// fixed above the page, so two things must stay true at phone widths:
//
//  - the Studio settings column is compact enough that its in-flow Save
//    Settings control clears the reserved banner band on first paint, and the
//    shared shell keeps scroll padding in step with that band;
//  - the Players tab releases its nested fill/scroll chain and sizes to its
//    content, so the first roster row is reachable by scrolling the page
//    instead of an inner 264px scroller.
//
// Source contracts are intentional here: happy-dom cannot perform layout, and
// the browser-facing proof lives in the demo gate and the served-artifact
// probe recorded on the PR.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));

function source(rel: string): string {
	return readFileSync(join(here, rel), 'utf8').replace(/\r\n/g, '\n');
}

const shell = source('../components/carbon/CarbonShell.svelte');
const studio = source('../../routes/modpacks/studio/[id]/+page.svelte');
const serverPage = source('../../routes/servers/[id]/+page.svelte');
const players = source('../components/server-players.svelte');
const tabPanel = source('../components/server-ui/ServerTabPanel.svelte');

test('the shell reserves the banner band without overriding floating-bar clearance', () => {
	// Keep the base rule low-specificity so the floating-bar rule can reserve
	// the larger of the two bands regardless of stylesheet order.
	assert.match(
		shell,
		/:global\(:where\(#carbon-main\)\)\s*\{\s*margin-bottom:\s*var\(--carbon-bottom-inset, 0px\);\s*scroll-padding-bottom:\s*var\(--carbon-bottom-inset, 0px\);\s*\}/
	);
	assert.doesNotMatch(shell, /style="[^"]*scroll-padding-bottom/, 'scroll padding is not inline');
});

test('the floating save bar and demo banner bands coexist in scroll padding', () => {
	// The floating-bar rule must outrank the base rule and reserve the larger
	// of the two bands, never replace one with the other.
	assert.match(
		serverPage,
		/:global\(html\[data-carbon-floating-bar-visible\] #carbon-main\)\s*\{\s*scroll-padding-bottom:\s*max\(\s*var\(--carbon-bottom-inset, 0px\),\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)\s*\)\s*\);/s,
		'the mounted bar reserves whichever band is taller'
	);
});

test('the studio settings column clears the banner band at phone widths', () => {
	// The narrow settings tile tightens its section, header and field gaps.
	// Without that, the Save Settings button's lower edge lands under the
	// fixed banner at 390x844 (OSS-547 M1). The tile also reserves a narrow
	// bottom band so the transient Loader Version helper line cannot push the
	// button back under the banner on first paint.
	assert.match(studio, /font-sans text-foreground max-sm:space-y-4/);
	assert.match(studio, /border-border pb-5 max-sm:pb-4 sm:flex-row/);
	assert.match(studio, /space-y-4 rounded-none border-border max-sm:-mt-3 max-sm:space-y-3/);
	assert.match(studio, /<div class="space-y-3 max-sm:space-y-2">/);
});

test('the players panel opts out of the narrow fill scrollport', () => {
	assert.match(
		players,
		/<ServerTabPanel[\s\S]*?narrowNatural[\s\S]*?>/,
		'Players asks ServerTabPanel for natural height at narrow widths'
	);
	assert.match(
		players,
		/overflow-auto p-3 max-md:flex-none max-md:overflow-visible sm:p-4/,
		'the roster wrapper stops being the narrow scroll owner'
	);
});

test('the players tab releases every flex and overflow ancestor at narrow widths', () => {
	assert.match(
		serverPage,
		/activeTab === 'players' \? 'max-md:min-h-0 max-md:flex-none' : ''/,
		'the tab body floor no longer squeezes the players panel'
	);
	assert.match(
		serverPage,
		/activeTab ===\n?\s*'players'\n?\s*\? 'max-md:flex-none max-md:overflow-visible'/,
		'the transient tab panel stops clipping the players panel'
	);
	assert.match(
		serverPage,
		/activeTab === 'players'\n?\s*\? 'max-md:h-auto max-md:flex-none'/,
		'the inner flex column sizes to its content'
	);
});

test('tab panels contain their absolutely positioned descendants', () => {
	// The Players panel's `sr-only` live region is position:absolute. Without a
	// positioned ancestor it resolves against the initial containing block,
	// escapes #carbon-main's overflow clipping, and its off-screen 1x1 box
	// extends the document's scroll height (OSS-547: 1469px vs an 844px
	// viewport at 390x844). The shared scroll-target class is applied to the
	// persistent and dynamic tab panels, so making it the containing block
	// keeps every such node inside main's scrollport.
	assert.match(
		serverPage,
		/\.server-detail-scroll-target\s*\{\s*position:\s*relative;\s*scroll-margin-top:/,
		'the tab panel is the containing block for its absolutely positioned descendants'
	);
});

test('deep links scroll the shell scrollport instead of the document', () => {
	const helper = source('../utils/deep-link-scroll.ts');
	assert.match(
		serverPage,
		/trackDeepLinkPanel\(\{\s*panel,\s*scroller: document\.getElementById\('carbon-main'\)/,
		'the Players deep link targets the app scrollport'
	);
	assert.match(
		helper,
		/scroller\.scrollTo\(\{ top: Math\.max\(0, top\) \}\)/,
		'only #carbon-main scrolls, so the viewport-height shell stays put'
	);
	assert.match(
		helper,
		/new Observer\(\(\) => \{/,
		'the deep link re-aligns when async tab content grows the panel'
	);
	assert.match(helper, /else \{\s*panel\.scrollIntoView\(\{ block: 'start' \}\);/);
	assert.match(
		serverPage,
		/if \(deepLinkScrollSettled\) \{[\s\S]*?Keep that helper alive[\s\S]*?return;/,
		'data loading does not tear down a helper that is still settling'
	);
	assert.match(
		serverPage,
		/onDestroy\(\(\) => \{\s*deepLinkDisposed = true;\s*deepLinkStop\?\.\(\);\s*\}\);/,
		'component teardown stops the observer and listeners'
	);
});

test('the narrow-natural panel styles cancel the shared fill policy', () => {
	assert.match(tabPanel, /data-narrow-natural=\{narrowNatural \? 'true' : undefined\}/);
	assert.match(
		tabPanel,
		/@media \(width < 48rem\) \{[\s\S]*?\.server-tab-panel\[data-narrow-natural\] \{\s*flex: none;\s*height: auto;[\s\S]*?\.server-tab-panel\[data-narrow-natural\] \.server-tab-body \{\s*flex: none;\s*overflow: visible;/,
		'both the panel and its body leave the fill scrollport below md'
	);
});
