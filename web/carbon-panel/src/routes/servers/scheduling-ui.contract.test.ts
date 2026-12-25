// SPDX-License-Identifier: MPL-2.0
// Contract checks around the route-level scheduling DOM journey: one compact
// dashboard card paired with telemetry, one reusable create/edit dialog, inline
// destructive confirmation (no stacked focus traps), and the narrow/theme rules
// the browser review must confirm.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const read = (path: string): string =>
	readFileSync(new URL(path, import.meta.url), 'utf8').replace(/\r\n/g, '\n');

const dialog = read('../../lib/components/ScheduleChangesDialog.svelte');
const card = read('../../lib/components/server-ui/ScheduledChanges.svelte');
const bar = read('../../lib/components/carbon/CarbonFloatingActionBar.svelte');
const toaster = read('../../lib/components/ui/sonner/sonner.svelte');
const configuration = read('../../lib/components/server-configuration.svelte');
const routing = read('../../lib/components/server-routing.svelte');
const settings = read('../../lib/components/server-settings.svelte');
const serverTabPanel = read('../../lib/components/server-ui/ServerTabPanel.svelte');
const route = read('./[id]/+page.svelte');
const appCss = read('../../app.css');

test('the schedule dialog is a Carbon modal with one labelled decision', () => {
	assert.match(dialog, /<CarbonModal/);
	assert.match(
		dialog,
		/isEdit\s*\?\s*'Review schedule'\s*:\s*nextRestartOnly\s*\?\s*'Schedule for next restart'\s*:\s*'Schedule changes'/
	);
	assert.match(dialog, /<fieldset>/);
	assert.match(dialog, /<legend>When should these changes apply\?<\/legend>/);
	assert.match(dialog, /role="radiogroup"/);
	for (const label of ['Next restart', 'When empty', 'Pick a time']) {
		assert.ok(dialog.includes(label), `${label} is an offered window`);
	}
	assert.match(dialog, /type="datetime-local"/);
	assert.match(dialog, /type="datetime-local"[\s\S]*?placeholder="Choose a time"/);
	assert.match(dialog, /Saved as UTC/);
	assert.match(dialog, /role="alert"/);
	assert.match(dialog, /role="status"|aria-live="polite"/);
	assert.doesNotMatch(dialog, /skip while running|idle fallback|cron control/i);
});

test('the create and edit surfaces reuse one dialog with an edit-only review section', () => {
	assert.match(dialog, /mode\?: 'schedule' \| 'edit'/);
	assert.match(dialog, /mode = 'schedule'/);
	assert.match(dialog, /isEdit = \$derived\(mode === 'edit'\)/);
	assert.match(dialog, /\{#if isEdit\}[\s\S]*?Changes in this schedule/);
	assert.match(dialog, /Scheduled changes under review/);
	assert.match(dialog, /Remove scheduled change:/);
	assert.match(dialog, /Remove change/);
	assert.match(dialog, /Delete scheduled batch/);
	assert.match(dialog, /onremove/);
	assert.match(dialog, /onremovebatch/);
	// Removal is the only content edit. The dialog never renders an add control
	// or an editable value for a reviewed row.
	assert.doesNotMatch(dialog, /Add unsaved changes/);
	assert.doesNotMatch(dialog, /<input[^>]+bind:value=\{item/);
	// Destructive confirmation is inline so a second CarbonModal cannot stack a
	// second focus trap over the review dialog.
	assert.match(dialog, /review-confirm/);
	assert.doesNotMatch(dialog, /<CarbonConfirm/);
});

test('the dialog reflects an empty review without offering an impossible save', () => {
	assert.match(dialog, /reviewEmpty = \$derived\(isEdit && count === 0\)/);
	assert.match(dialog, /data-testid="schedule-review-empty"/);
	assert.match(dialog, /No scheduled changes remain\. The live server was not changed\./);
	assert.match(dialog, /\{#if reviewEmpty \|\| legacy\}/);
	assert.match(dialog, /reviewEmpty \? 'Close' : 'Close without changing the window'/);
});

test('both themes use Carbon tokens rather than fixed colors', () => {
	for (const [name, source] of [
		['dialog', dialog],
		['card', card],
		['route', route],
		['bar', bar]
	] as const) {
		assert.ok(source.includes('var(--card)') || source.includes('bg-card'), name);
		assert.ok(source.includes('accent-text'), name);
		assert.ok(source.includes('var(--border)') || source.includes('border-border'), name);
		assert.doesNotMatch(source, /#[0-9a-fA-F]{3,8}\b/, `${name} must not hard-code a theme color`);
	}
});

test('narrow layouts stack the dialog and dashboard card without overflow', () => {
	assert.match(dialog, /@media \(max-width: 30rem\)/);
	assert.match(dialog, /\.dialog-footer :global\(button\) \{[\s\S]*?flex: 1 1 100%/);
	assert.match(card, /@media \(max-width: 30rem\)/);
	assert.match(card, /flex-wrap: wrap/);
	assert.match(card, /min-width: 0/);
	assert.match(card, /overflow-wrap: anywhere/);
});

test('the card stays at the top while telemetry rejoins the runtime grid', () => {
	assert.match(route, /data-testid="scheduled-card-slot"/);
	assert.match(route, /class="w-full max-w-xl"/);
	assert.match(route, /hidden=\{!scheduledCardVisible\}/);
	assert.match(route, /scheduledCardVisible = \$derived\(/);
	assert.ok(
		route.includes('$scheduledBatch.open || ($scheduledBatch.loaded && !!$scheduledBatch.error)'),
		'the card is visible for an open batch or a visible read error'
	);
	assert.doesNotMatch(route, /data-testid="scheduled-dashboard-split"/);
	assert.match(
		route,
		/<ScheduledChanges serverId=\{server\.id\} restoreFocusFallback=\{runtimeMetricsTrigger\} \/>/
	);
	assert.match(route, /bind:this=\{runtimeMetricsTrigger\}/);
	assert.match(route, /data-testid="runtime-metrics-toggle"/);
	assert.match(route, /\[data-testid='runtime-metrics-toggle'\]:focus/);
	assert.match(
		route,
		/data-testid="showcase-runtime-tiles"[\s\S]*?Engine specs[\s\S]*?<!-- Tile: Resource telemetry -->[\s\S]*?data-testid="resource-telemetry-heading"[\s\S]*?<\/div>\s*<\/div>\s*<!-- Startup/,
		'telemetry is back after Engine specs inside the collapsible runtime grid'
	);
	assert.doesNotMatch(route, /sm:col-span-2/, 'Engine specs shares the second row with telemetry');
	assert.equal(
		(route.match(/<ScheduledChanges/g) ?? []).length,
		1,
		'the card is mounted once, outside the tab panels'
	);
	assert.match(
		route,
		/<ServerSettings \{server\} onUpdate=\{loadServer\} \/>\s*<\/ServerTabPanel>/,
		'Overview no longer owns a scheduled list/action block'
	);
});

test('the card is compact and exposes only the review action', () => {
	assert.match(card, /Scheduled update/);
	assert.match(card, /class="scheduled-update-card !border-warning\/50"/);
	assert.match(card, /data-testid="scheduled-count"/);
	assert.match(card, /scheduleWindowHeadline/);
	assert.match(card, /scheduleWindowDetail/);
	assert.match(card, /Review schedule/);
	assert.match(
		card,
		/onclick=\{\(event: MouseEvent\) => \{[\s\S]*?reviewTrigger = event\.currentTarget[\s\S]*?editOpen = true;[\s\S]*?\}\}[\s\S]*?disabled=\{batchLoading\}/
	);
	assert.doesNotMatch(card, /Add unsaved changes/);
	assert.doesNotMatch(card, /Delete batch/);
	assert.doesNotMatch(card, /<CarbonConfirm/);
	assert.doesNotMatch(card, /fragments\/UpdateBatch/);
	assert.match(card, /<ScheduleChangesDialog/);
});

test('the card keeps its dialog mounted when the last item closes the batch', () => {
	assert.match(card, /\{:else if active\}/);
	assert.match(
		card,
		/\{:else if active\}[\s\S]*?<\/CarbonTile>[\s\S]*?\{\/if\}[\s\S]*?<ScheduleChangesDialog/,
		'the dialog is outside the active card conditional'
	);
	assert.match(card, /onclose=\{handleEditClose\}/);
	assert.match(
		card,
		/batchId=\{batch\.batchId\}/,
		'a replacement batch re-seeds the window editor'
	);
	assert.match(card, /reviewTrigger = event\.currentTarget/);
	assert.match(
		card,
		/if \(!isFocusable\(reviewTrigger\)\) restoreFocusFallback\?\.focus\(\)/,
		'the fallback tests the trigger itself, so an error branch also lands on the visible anchor'
	);
	assert.match(card, /expectedBatchRevision: BigInt\(batch\.revision\)/);
});

test('the floating bar keeps its own immutable scheduling integration', () => {
	assert.match(
		bar,
		/const batchLoaded = \$derived\(batch\.serverId === serverId && batch\.loaded\)/
	);
	assert.match(
		bar,
		/const batchLoading = \$derived\(batch\.serverId === serverId && batch\.loading\)/
	);
	assert.match(bar, /const batchError = \$derived\(batchLoaded && !!batch\.error\)/);
	assert.match(
		bar,
		/batchLoaded && !batchLoading && !batchError && !pendingBatch && schedulable\.length > 0/
	);
	assert.match(bar, /Schedule changes/);
	assert.match(bar, /Could not read scheduled changes/);
	assert.match(bar, /Retry/);
	assert.match(bar, /pendingBatch[\s\S]*?'Discard'[\s\S]*?: dirtyCount > 1/);
	assert.match(bar, /pendingBatch[\s\S]*?'Apply now'[\s\S]*?: dirtyCount > 1/);
	assert.match(bar, /Add to scheduled batch/);
	assert.match(bar, /!batchLegacy/, 'legacy batches never offer an append');
	assert.match(bar, /const canAddToBatch[\s\S]*?pendingBatch[\s\S]*?schedulable\.length > 0/);
	assert.match(bar, /\?\s*'Undo all'/);
	assert.match(
		bar,
		/<ScheduleChangesDialog[\s\S]*?bind:open=\{scheduleOpen\}[\s\S]*?restoreFocusTo=\{focusTarget\}[\s\S]*?onsubmit=\{scheduleAll\}/
	);
	assert.match(
		bar,
		/dirtyList\.filter\(\(entry\) => entry\.schedule && entry\.scheduleReady\?\.\(\) !== false\)/
	);
	assert.match(bar, /await refreshScheduledBatch\(serverId\)[\s\S]*?if \(reviewed\.open\)/);
	assert.match(
		bar,
		/entry\.schedule!\(window, identity\.revision, identity\.batchId/,
		'each stage joins the identity the previous mutation acknowledged'
	);
	assert.match(bar, /acknowledgeStageIdentity\(\{/);
});

test('toasts lift above the floating bar at every width', () => {
	assert.match(
		toaster,
		/:global\(html\[data-carbon-floating-bar-visible\] \.carbon-toaster\[data-sonner-toaster\]\) \{[\s\S]*?--offset-bottom: calc\([\s\S]*?--carbon-floating-bar-clearance/,
		'the desktop toast offset uses the published bar clearance'
	);
	assert.match(
		toaster,
		/:global\(html\[data-carbon-floating-bar-visible\] \.carbon-toaster\[data-sonner-toaster\]\) \{[\s\S]*?--mobile-offset-bottom: calc\([\s\S]*?--carbon-floating-bar-clearance/,
		'the mobile toast offset uses the same clearance'
	);
	assert.doesNotMatch(
		toaster,
		/@media \(min-width: 601px\) and \(max-width: 639px\)/,
		'the clearance is not limited to the old narrow-band media query'
	);
});

test('the floating bar focus anchor clears the page heading and the bar', () => {
	const source = bar;
	const idle = /:global\(\.schedule-focus-anchor\)\s*\{([^}]*)\}/.exec(source)?.[1] ?? '';
	const focused =
		/:global\(\.schedule-focus-anchor:focus\),\s*:global\(\.schedule-focus-anchor:focus-visible\)\s*\{([^}]*)\}/.exec(
			source
		)?.[1] ?? '';
	assert.match(idle, /position:\s*fixed/);
	assert.match(
		idle,
		/bottom:\s*calc\(var\(--carbon-floating-bar-clearance, 0px\) \+ 0\.75rem\)/,
		'the focused chip sits in the gap above the bar instead of over the heading'
	);
	assert.doesNotMatch(
		idle,
		/top:\s*3\.5rem/,
		'the anchor no longer starts inside the page heading'
	);
	assert.match(idle, /pointer-events:\s*none/);
	assert.match(focused, /clip-path:\s*none/);
	assert.match(focused, /outline:\s*2px solid/);

	// F1: on a phone the focused ring must stay at or above the toast band.
	// Model the tallest observed toast (the 89px two-line validation message)
	// plus Sonner's 12px edge gap (--carbon-space-3) and the ring extent
	// (2px outline + 2px offset). The narrow reserve has to cover that sum.
	const narrow =
		/@media \(max-width: 600px\)\s*\{\s*:global\(\.schedule-focus-anchor\)\s*\{([^}]*)\}/.exec(
			source
		)?.[1] ?? '';
	const narrowReserve = /\+ (\d+)px\)/.exec(narrow)?.[1];
	assert.equal(
		narrowReserve,
		'112',
		'the <=600px anchor reserves the modeled toast band and ring extent'
	);
	const toastHeightPx = 89;
	const toastGapPx = 12;
	const ringExtentPx = 4;
	assert.ok(
		Number(narrowReserve) >= toastHeightPx + toastGapPx + ringExtentPx,
		'ring bottom stays above an 89px toast at the 12px edge gap'
	);
	assert.match(
		narrow,
		/bottom:\s*calc\(\s*max\(var\(--carbon-focus-clearance\), var\(--carbon-focus-inset\)\) \+ 112px\)/,
		'both the bar clearance and the demo banner inset feed the narrow reserve'
	);
	// Desktop geometry stays byte-for-byte: 1440px never matches this block,
	// and the 48rem rule keeps the original 1.5rem inset.
	assert.match(idle, /bottom:\s*calc\(var\(--carbon-floating-bar-clearance, 0px\) \+ 0\.75rem\)/);
	assert.match(
		source,
		/@media \(min-width: 48rem\)\s*\{\s*:global\(\.schedule-focus-anchor\)\s*\{[^}]*bottom:\s*calc\(var\(--carbon-floating-bar-clearance, 0px\) \+ 1\.5rem\)/s,
		'the desktop anchor keeps its 1.5rem inset'
	);
});

test('server-detail forms reserve the floating bar clearance', () => {
	assert.match(serverTabPanel, /reserveFloatingBar\?: boolean/);
	assert.match(
		serverTabPanel,
		/scroll-padding-bottom: calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)\s*\)/s,
		'the form body scrollport reserves the published bar height'
	);
	assert.match(
		serverTabPanel,
		/data-server-tab-bar-clearance/,
		'a real trailing spacer extends the form scroll extent'
	);
	assert.match(
		serverTabPanel,
		/block-size: calc\(var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)\)/,
		'the spacer and scroll padding use the same Carbon token'
	);

	assert.match(
		route,
		/<ServerTabPanel[\s\S]*?title="Server Settings"[\s\S]*?reserveFloatingBar/,
		'Overview opts into the shared clearance contract'
	);
	assert.match(
		route,
		/data-server-detail-bar-clearance/,
		'the page reserves bar height after its tab content'
	);
	assert.match(
		route,
		/scroll-padding-bottom: max\(\s*var\(--carbon-bottom-inset, 0px\),\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)\s*\)\s*\)/s,
		'main reserves the taller of the demo banner and the bar for into-view scrolling'
	);

	assert.match(settings, /class="server-settings-body/, 'Overview owns a named scrollport');
	assert.match(settings, /data-server-settings-bar-clearance/);
	assert.match(
		settings,
		/scroll-padding-bottom: calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)/s,
		'Overview reserves the bar height inside its own scroller'
	);

	assert.match(routing, /reserveFloatingBar/);
	assert.match(routing, /data-routing-save-reason|routing-save-reason/);
	assert.match(
		routing,
		/revealAboveFloatingBar/,
		'the in-header refusal reason is scrolled clear of the bar'
	);
	assert.match(
		routing,
		/revealBlockedReason/,
		'the header reason has its own reveal path, outside the field scrollport'
	);

	assert.match(
		configuration,
		/reserveFloatingBar/,
		'Configuration opts into the shared clearance contract'
	);
});

test('only the demo adds banner clearance to notifications once the save bar closes', () => {
	const banner = read('../../lib/public-demo/DemoBanner.svelte');
	assert.ok(banner.includes('html:not([data-carbon-floating-bar-visible]) .carbon-toaster'));
	for (const name of ['--offset-bottom', '--mobile-offset-bottom']) {
		assert.match(banner, new RegExp(name + ': calc\\(\\s*var\\(--carbon-bottom-inset, 0px\\)'));
	}
	assert.match(toaster, /html:has\(\[data-demo-banner\]\)/);
	assert.match(
		toaster,
		/max\(var\(--carbon-floating-bar-clearance, 0px\), var\(--carbon-bottom-inset, 0px\)\)/
	);
});

test('the fixed save bar clears the demo banner without changing ordinary anchoring', () => {
	const wrapper = bar.match(/\{#if dirtyCount > 0\}\s*<div\s+class="([^"]+)"/)?.[1] ?? '';
	assert.match(wrapper, /\bbottom-0\b/);
	assert.match(wrapper, /\bsm:bottom-6\b/);
	assert.ok(wrapper.includes('mb-[var(--carbon-bottom-inset,0px)]'));
	assert.ok(wrapper.includes('env(safe-area-inset-bottom)'));
	assert.match(
		bar,
		/if \(root\.style\.getPropertyValue\('--carbon-bottom-inset'\)\) \{[^}]*host\.closest\('#carbon-main'\)[^}]*observer\?\.observe\(scrollport\)/
	);
	assert.match(bar, /observer\?\.disconnect\(\)/);
});

test('the page and every form scrollport reserve the bar only while it is mounted', () => {
	// The token is the bar's measured footprint from the viewport bottom.
	assert.match(bar, /Math\.ceil\(window\.innerHeight - host\.getBoundingClientRect\(\)\.top\)/);

	// The page-level spacer is inert without a mounted bar and reserves the
	// same token once the bar publishes it.
	assert.match(
		route,
		/\.server-detail-bar-clearance\s*\{\s*display:\s*none;\s*\}/,
		'a clean server page contributes no trailing band'
	);
	assert.match(
		route,
		/:global\(html\[data-carbon-floating-bar-visible\]\) \.server-detail-bar-clearance\s*\{[^}]*display:\s*block;[^}]*flex:\s*none;[^}]*block-size:\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)/s,
		'the page spacer appears with the bar and reserves the token'
	);
	assert.match(
		route,
		/:global\(html\[data-carbon-floating-bar-visible\] #carbon-main\)\s*\{\s*scroll-padding-bottom:\s*max\(\s*var\(--carbon-bottom-inset, 0px\),\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ var\(--carbon-space-4\)\s*\)\s*\);/s,
		'the page scroll container pads by the taller of the demo banner and the mounted bar'
	);

	// The form body is the real scrollport, and its spacer only renders in
	// form mode so fill tabs never inherit a phantom gap.
	assert.match(appCss, /\.server-tab-body--form\s*\{\s*overflow-y:\s*auto;\s*\}/);
	assert.match(appCss, /--carbon-space-4:\s*0\.75rem/);
	assert.match(serverTabPanel, /\{#if reserveFloatingBar && mode === 'form'\}/);

	// Overview's inner scroller is the element focus scrolling targets.
	assert.match(settings, /class="server-settings-body[^"]*overflow-y-auto/);

	// Routing keeps the in-header refusal reason and the first field clear
	// when the browser's own focus scroll runs.
	assert.match(
		routing,
		/\.routing-save-reason\s*\{[^}]*scroll-margin-bottom:\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ 1rem\)/s
	);
	assert.match(
		routing,
		/:global\(\.routing-tab-panel #hostname\)\s*\{\s*scroll-margin-bottom:\s*calc\(\s*var\(--carbon-floating-bar-clearance, 0px\) \+ 1rem\)/s
	);
});

test('configuration delegates scheduling to the shared bar without inline batch UI', () => {
	assert.doesNotMatch(configuration, /<UpdateBatch/);
	assert.doesNotMatch(configuration, /Apply window/);
	assert.doesNotMatch(configuration, /Staged changes/);
	assert.doesNotMatch(
		configuration,
		/<ScheduleChangesDialog/,
		'the single schedule dialog stays owned by the floating bar'
	);
	assert.match(
		configuration,
		/requestSchedule\('configuration'\)/,
		'an active server footer asks the one bar-owned action'
	);
});

test('the card and dialog lock content actions during a replacement read or removal', () => {
	assert.match(
		card,
		/let batchLoading = \$derived\(batch\.serverId === serverId && batch\.loading\)/
	);
	assert.match(card, /disabled=\{batchLoading\}/);
	assert.match(dialog, /busy = \$derived\(submitting \|\| removing !== null\)/);
	assert.match(dialog, /disabled=\{busy\}/);
	assert.match(dialog, /onclick=\{\(\) => void askRemove\(item\.id\)\}/);
});

test('both server-page world mounts pass the real server state to the Live toggle', () => {
	assert.match(
		route,
		/import \{[^}]*\bServerStatus\b[^}]*\} from '\$lib\/proto\/carbonpanel\/v1\/common_pb'/
	);
	assert.match(
		route,
		/serverRunning=\{server\.status === ServerStatus\.RUNNING \|\|\s*server\.status === ServerStatus\.STARTING\}/
	);
	assert.equal(
		route.match(
			/serverRunning=\{server\.status === ServerStatus\.RUNNING \|\|\s*server\.status === ServerStatus\.STARTING\}/g
		)?.length,
		2,
		'the preview card and the dialog both report the server state'
	);
	assert.doesNotMatch(
		route,
		/<WorldViewWorkspace[^>]*serverRunning=\{true\}/,
		'no mount hard-codes the Live toggle on'
	);
});
