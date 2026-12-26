// SPDX-License-Identifier: MPL-2.0
// The public-demo banner publishes the band it covers as
// --carbon-bottom-inset. The toaster stylesheet must consume that variable so a
// refusal is never hidden behind the fixed banner, while the ordinary build
// (where the variable is absent) keeps its existing offset.
//
// SvelteKit compiles component styles out of the test bundle, so this checks
// the emitted rule at its source: the scoped selector plus the offset
// declarations, and that no unscoped rule reads the demo inset.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const source = readFileSync(new URL('./sonner.svelte', import.meta.url), 'utf8');
const normalized = source.replace(/\/\*[\s\S]*?\*\//g, '').replace(/\s+/g, ' ');

test('the toaster lifts above the public-demo banner band in the demo profile', () => {
	const demoRule = normalized.match(
		/:global\(html:has\(\[data-demo-banner\]\) \.carbon-toaster\[data-sonner-toaster\]\) \{([^}]*)\}/
	);
	assert.ok(demoRule, 'the demo-scoped toaster rule is emitted');
	const declarations = demoRule[1];
	assert.match(
		declarations,
		/--offset-bottom: calc\( max\(var\(--carbon-floating-bar-clearance, 0px\), var\(--carbon-bottom-inset, 0px\)\) \+ var\(--carbon-space-5\) \) !important;/,
		'the desktop offset clears the larger of the banner inset and a floating bar'
	);
	assert.match(
		declarations,
		/--mobile-offset-bottom: calc\( max\(var\(--carbon-floating-bar-clearance, 0px\), var\(--carbon-bottom-inset, 0px\)\) \+ var\(--carbon-space-3\) \) !important;/,
		'the mobile offset uses the same inset'
	);

	// Negative: the inset must not be applied outside the demo scope, so an
	// ordinary document keeps Sonner's configured offsets.
	const outsideDemoRule = normalized.replace(demoRule[0], '');
	assert.ok(
		!outsideDemoRule.includes('--carbon-bottom-inset'),
		'no unscoped rule may consume the demo banner inset'
	);
});
