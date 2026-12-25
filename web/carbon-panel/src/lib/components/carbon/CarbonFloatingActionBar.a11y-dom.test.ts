// SPDX-License-Identifier: MPL-2.0
// Real DOM tests for the OSS-464 floating action bar. These mount the actual
// component in a standards DOM (see test/dom-setup.mjs) and drive it through
// click events; they do not inspect component source or mock internals.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { compileModule } from 'svelte/compiler';
import { transformWithOxc } from 'vite';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';
import type { DirtySectionEntry } from '../../stores/dirty-sections.svelte';
import type { ScheduleWindowDraft } from '../../features/servers/schedule-window';
import type {
	DirtySectionSaveEligibility,
	DirtySectionSaveTiming
} from '../../stores/dirty-sections.svelte';

// The bar reads the shared scheduled-batch store, whose RPC client imports
// auth/navigation modules. The route harness supplies the same stubs.
mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/'), params: {}, data: {} }
}));

// The build alias points this specifier at the public-demo session adapter. The
// component reads the flag at instantiation, so a mutable closure lets one
// process mount both modes; the default keeps every other test in production.
let demoMode = false;
mock.module('$lib/api/panel-session', () => ({
	PANEL_SESSION_KIND: demoMode ? 'public-demo' : 'production',
	isPublicDemoSession: () => demoMode,
	preparePanelSession: async () => {}
}));

// The DOM harness above compiles .svelte files only. The bar also pulls in
// svelte-sonner, whose toast state lives in a `.svelte.js` runes module the
// plain Bun loader cannot evaluate, so this file extends the harness with the
// module compiler (same registration pattern, disjoint file filter). Types in
// `.svelte.ts` are stripped with the same oxc transform the real build uses.
interface BunTestBuilder {
	onLoad: (
		options: { filter: RegExp },
		callback: (args: { path: string }) => Promise<{ contents: string; loader: string } | undefined>
	) => void;
}

(
	globalThis as {
		Bun?: { plugin: (plugin: { name: string; setup: (build: BunTestBuilder) => void }) => void };
	}
).Bun?.plugin({
	name: 'svelte-runes-module-test',
	setup(build) {
		build.onLoad({ filter: /\.svelte\.(ts|js)$/ }, async (args) => {
			const source = readFileSync(args.path, 'utf8');
			const stripped = args.path.endsWith('.ts')
				? (
						await transformWithOxc(source, args.path, {
							lang: 'ts',
							target: 'esnext',
							typescript: { onlyRemoveTypeImports: true }
						})
					).code
				: source;
			const { js } = compileModule(stripped, {
				filename: args.path,
				generate: 'client',
				dev: true
			});
			return { contents: js.code, loader: 'js' };
		});
	}
});

// `dom-setup` registers the DOM and the .svelte compiler plugin before these
// dynamic imports resolve. Svelte itself must also use its client build.
const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { toast } = await import('svelte-sonner');
const { default: CarbonFloatingActionBar } = await import('./CarbonFloatingActionBar.svelte');
const { dirtySections } = await import('../../stores/dirty-sections.svelte');
const { resetScheduledBatch } = await import('../../stores/scheduled-batch');
const { rpcClient } = await import('$lib/api/rpc-client');

interface FakeBatch {
	open: boolean;
	batchId: string;
	window: number;
	applyAtUnix: bigint;
	idleMinutes: number;
	revision: bigint;
	legacyCron?: boolean;
	items: Array<{ id: string; kind: string; action: string; summary: string }>;
}

function closedBatch(): FakeBatch {
	return {
		open: false,
		batchId: '',
		window: 0,
		applyAtUnix: 0n,
		idleMinutes: 0,
		revision: 0n,
		items: []
	};
}

function openBatch(overrides: Partial<FakeBatch> = {}): FakeBatch {
	return {
		open: true,
		batchId: 'batch-1',
		window: 0,
		applyAtUnix: 0n,
		idleMinutes: 0,
		revision: 1n,
		items: [{ id: 'item-1', kind: 'config', action: 'update', summary: 'config: motd' }],
		...overrides
	};
}

let batchReadCount = 0;
let batchRead: () => Promise<FakeBatch> = async () => closedBatch();

function setBatch(read: FakeBatch | (() => Promise<FakeBatch>)) {
	batchRead = typeof read === 'function' ? read : async () => read;
	batchReadCount = 0;
}

(rpcClient as unknown as { config: Record<string, unknown> }).config = {
	getUpdateBatch: async () => {
		batchReadCount += 1;
		return batchRead();
	},
	updateServerConfig: async () => ({ categories: [] }),
	discardUpdateBatch: async () => ({})
};

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function mountUi(Component: unknown, props: Record<string, unknown> = {}) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	// Components are compiler-generated constructors; the dynamic import types
	// deliberately stay loose so the test drives only the public prop seam.
	const instance = mount(Component as never, { target, props });
	return {
		target,
		instance,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

interface ScheduleCall {
	window: ScheduleWindowDraft;
	expectedRevision?: number;
	expectedBatchId?: string;
	options?: { silent?: boolean };
}

interface SectionFixture {
	id: string;
	label: string;
	flags: { dirty: boolean; saving: boolean };
	saves: number;
	undos: number;
	schedulable: boolean;
	scheduleReady: boolean;
	scheduleError: Error | null;
	scheduleCalls: ScheduleCall[];
	eligibility: DirtySectionSaveEligibility | null;
	timing: DirtySectionSaveTiming | undefined;
	pendingDraft: boolean | undefined;
}

/** Register a fixture section whose dirty/saving state the test controls. */
function makeSection(
	id: string,
	label: string,
	options: {
		schedulable?: boolean;
		eligibility?: DirtySectionSaveEligibility;
		timing?: DirtySectionSaveTiming;
		pendingDraft?: boolean;
	} = {}
): SectionFixture {
	const fixture: SectionFixture = {
		id,
		label,
		flags: { dirty: true, saving: false },
		saves: 0,
		undos: 0,
		schedulable: options.schedulable ?? false,
		scheduleReady: true,
		scheduleError: null,
		scheduleCalls: [],
		eligibility: options.eligibility ?? null,
		timing: options.timing,
		pendingDraft: options.pendingDraft
	};
	publish(fixture);
	return fixture;
}

/**
 * The bar tracks section state through the registered closures. A plain test
 * closure has no signals to track, so changing a flag re-registers the entry
 * (idempotent by id) to re-emit the registry store and re-run the bar's
 * derived view — the same path a real section's state change takes.
 */
function publish(fixture: SectionFixture) {
	const schedule: Pick<DirtySectionEntry, 'schedule' | 'scheduleReady'> = fixture.schedulable
		? {
				scheduleReady: () => fixture.schedulable && fixture.scheduleReady,
				schedule: async (
					window: ScheduleWindowDraft,
					expectedRevision?: number,
					expectedBatchId?: string,
					options?: { silent?: boolean }
				) => {
					fixture.scheduleCalls.push({ window, expectedRevision, expectedBatchId, options });
					if (fixture.scheduleError) throw fixture.scheduleError;
					fixture.flags.dirty = false;
					publish(fixture);
				}
			}
		: {};
	dirtySections.register({
		id: fixture.id,
		label: fixture.label,
		isDirty: () => fixture.flags.dirty,
		saving: () => fixture.flags.saving,
		save: async () => {
			fixture.saves += 1;
			// A full immediate save makes the real section clean; a section with
			// a pending draft intentionally stays dirty. Re-registering re-emits
			// the registry because this plain fixture has no signals.
			if (!fixture.pendingDraft) {
				fixture.flags.dirty = false;
				publish(fixture);
			}
		},
		undo: () => {
			fixture.undos += 1;
		},
		...(fixture.eligibility ? { saveEligibility: () => fixture.eligibility! } : {}),
		...(fixture.timing ? { saveTiming: () => fixture.timing! } : {}),
		...(fixture.pendingDraft === undefined ? {} : { hasPendingDraft: () => fixture.pendingDraft! }),
		...schedule
	});
}

function barElement(): Element | null {
	return document.querySelector('[data-carbon-floating-action-bar]');
}

function barButtons(bar: Element): string[] {
	return Array.from(bar.querySelectorAll('button')).map(
		(button) => button.textContent?.trim() ?? ''
	);
}

function findButton(bar: Element | null, label: string): HTMLButtonElement | undefined {
	if (!bar) return undefined;
	return Array.from(bar.querySelectorAll<HTMLButtonElement>('button')).find(
		(button) => button.textContent?.trim() === label
	);
}

function announcement(): string {
	return barElement()?.querySelector('[role="status"]')?.textContent ?? '';
}

/**
 * Watch the single status region and keep every distinct text it shows, so a
 * test can assert what a screen reader would have heard over time rather than
 * inspecting when a timer was armed.
 */
function recordAnnouncements() {
	const seen: string[] = [];
	const read = () => {
		const text = announcement();
		if (text !== seen.at(-1)) seen.push(text);
	};
	read();
	const observer = new MutationObserver(read);
	const region = barElement()?.querySelector('[role="status"]');
	if (region) observer.observe(region, { childList: true, characterData: true, subtree: true });
	return {
		seen,
		stop() {
			read();
			observer.disconnect();
		}
	};
}

function captureToasts() {
	const originalSuccess = toast.success;
	const originalError = toast.error;
	const successes: string[] = [];
	const errors: string[] = [];
	toast.success = ((message: unknown) => {
		successes.push(String(message));
	}) as typeof toast.success;
	toast.error = ((message: unknown) => {
		errors.push(String(message));
	}) as typeof toast.error;
	return {
		successes,
		errors,
		restore() {
			toast.success = originalSuccess;
			toast.error = originalError;
		}
	};
}

test('CarbonFloatingActionBar renders nothing while no section is dirty', async () => {
	const ui = mountUi(CarbonFloatingActionBar);
	try {
		await flush(0);
		assert.equal(barElement(), null);
	} finally {
		ui.unmount();
	}
});

test('public-demo mode with a clean server keeps the focus anchor quiet and mounts no bar', async () => {
	demoMode = true;
	const ui = mountUi(CarbonFloatingActionBar);
	try {
		await flush(0);
		const anchor = document.querySelector('[data-schedule-focus-anchor="bar"]');
		assert.ok(anchor, 'the persistent focus anchor is still mounted');
		assert.doesNotMatch(
			anchor.textContent ?? '',
			/unsaved changes/i,
			'a clean demo session never claims unsaved changes'
		);
		assert.equal(
			anchor.getAttribute('aria-label'),
			null,
			'a clean demo session exposes no unsaved-changes label'
		);
		assert.equal(barElement(), null, 'a clean demo session mounts no action bar');
	} finally {
		demoMode = false;
		ui.unmount();
	}
});

test('production mode with a clean server keeps the labelled anchor and no bar', async () => {
	demoMode = false;
	const ui = mountUi(CarbonFloatingActionBar);
	try {
		await flush(0);
		const anchor = document.querySelector('[data-schedule-focus-anchor="bar"]');
		assert.ok(anchor, 'the persistent focus anchor is mounted');
		assert.equal(
			(anchor.textContent ?? '').trim(),
			'Unsaved changes',
			'production keeps the existing focus-target label'
		);
		assert.equal(anchor.getAttribute('aria-label'), null);
		assert.equal(barElement(), null, 'an empty registry still mounts no action bar');
	} finally {
		ui.unmount();
	}
});

test('public-demo mode with a dirty section keeps the bar clear of the demo banner', async () => {
	demoMode = true;
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar, 'a dirty section still opens the bar in demo mode');
		assert.match((bar.textContent ?? '').replace(/\s+/g, ' '), /Unsaved changes/);
		const anchor = document.querySelector('[data-schedule-focus-anchor="bar"]');
		assert.match(
			anchor?.textContent ?? '',
			/Unsaved changes/,
			'a dirty demo session keeps the focus-target label'
		);
		assert.equal(
			bar.parentElement?.classList.contains('mb-[var(--carbon-bottom-inset,0px)]'),
			true,
			'the bottom layer keeps the demo banner inset rule'
		);
	} finally {
		demoMode = false;
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('the bar publishes a clearance marker for narrow toast stacking', async () => {
	const section = makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		assert.equal(
			document.documentElement.getAttribute('data-carbon-floating-bar-visible'),
			'true',
			'the toaster can detect that the bar owns the bottom band'
		);
		assert.notEqual(
			document.documentElement.style.getPropertyValue('--carbon-floating-bar-clearance'),
			'',
			'the bar exposes how far the toast viewport must rise'
		);

		// The published token is the bar's own measured footprint, not a
		// constant: at 390x844 the bar's top edge is 140px above the bottom.
		const host = barElement();
		assert.ok(host instanceof HTMLElement);
		const originalInnerHeight = window.innerHeight;
		try {
			Object.defineProperty(window, 'innerHeight', { configurable: true, value: 844 });
			host.getBoundingClientRect = () =>
				({ top: 704, bottom: 844, left: 0, right: 390, width: 390, height: 140 }) as DOMRect;
			window.dispatchEvent(new Event('resize'));
			await flush(0);
			assert.equal(
				document.documentElement.style.getPropertyValue('--carbon-floating-bar-clearance'),
				'140px',
				'the token equals the measured bar height at 390x844'
			);

			Object.defineProperty(window, 'innerHeight', { configurable: true, value: 700 });
			host.getBoundingClientRect = () =>
				({ top: 620, bottom: 700, left: 0, right: 390, width: 390, height: 80 }) as DOMRect;
			window.dispatchEvent(new Event('resize'));
			await flush(0);
			assert.equal(
				document.documentElement.style.getPropertyValue('--carbon-floating-bar-clearance'),
				'80px',
				'a shorter bar republishes a smaller clearance'
			);
		} finally {
			Object.defineProperty(window, 'innerHeight', {
				configurable: true,
				value: originalInnerHeight
			});
		}

		section.flags.dirty = false;
		publish(section);
		await flush(0);
		assert.equal(
			document.documentElement.getAttribute('data-carbon-floating-bar-visible'),
			null,
			'a clean section releases the toast band'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('one dirty section renders a labeled chip and a Save/Undo pair', async () => {
	const section = makeSection('overview', 'Server Settings');
	const selected: string[] = [];
	const ui = mountUi(CarbonFloatingActionBar, {
		onSelectSection: (id: string) => selected.push(id)
	});
	try {
		await flush(0);
		const bar = barElement();
		assert.ok(bar, 'the bar appears for a dirty section');
		assert.equal(bar?.getAttribute('aria-label'), 'Unsaved changes');
		assert.deepEqual(barButtons(bar), ['Server Settings', 'Undo', 'Save']);
		assert.match(announcement(), /Server Settings has unsaved changes\./);

		findButton(bar, 'Server Settings')?.click();
		await flush(0);
		assert.deepEqual(selected, ['overview'], 'the chip deep-links to the section tab');

		findButton(bar, 'Save')?.click();
		await flush(0);
		assert.equal(section.saves, 1, 'Save runs the section save');
		assert.equal(barElement(), null, 'the fully saved section releases the bar');

		// Model a later edit so Undo is available again; the real section would
		// re-register its dirty state through its own reactive field.
		section.flags.dirty = true;
		publish(section);
		await flush(0);
		findButton(barElement(), 'Undo')?.click();
		await flush(0);
		assert.equal(section.undos, 1, 'Undo reverts the section snapshot');
		assert.match(announcement(), /Reverted unsaved changes in 1 section\./);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('several dirty sections list chips and save all sequentially', async () => {
	const order: string[] = [];
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	// Replace the first entry with a slow save: a parallel run would finish
	// configuration before settings, a sequential run never does.
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			await new Promise((resolve) => setTimeout(resolve, 10));
			order.push('settings');
			settings.flags.dirty = false;
			publish(settings);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			order.push('configuration');
			configuration.flags.dirty = false;
			publish(configuration);
		},
		undo: () => {
			configuration.undos += 1;
		}
	});
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	const toasts = captureToasts();
	try {
		await flush(0);
		const bar = barElement();
		assert.ok(bar);
		assert.match(bar?.textContent ?? '', /Unsaved changes/);
		assert.match(bar?.textContent ?? '', /2\s*sections/);
		assert.deepEqual(barButtons(bar), [
			'Server Settings',
			'Server Configuration',
			'Undo all',
			'Save all'
		]);

		findButton(bar, 'Save all')?.click();
		await flush(150);
		assert.deepEqual(order, ['settings', 'configuration'], 'saves run one after another');
		assert.deepEqual(toasts.successes, ['Saved 2 sections.']);
		assert.equal(barElement(), null, 'both fully saved sections release the bar');

		// A later edit brings both sections back for the Undo-all path.
		settings.flags.dirty = true;
		configuration.flags.dirty = true;
		publish(settings);
		publish(configuration);
		await flush(0);
		findButton(barElement(), 'Undo all')?.click();
		await flush(0);
		assert.equal(settings.undos, 1);
		assert.equal(configuration.undos, 1);
		assert.equal(toasts.successes.at(-1), 'Reverted unsaved changes in 2 sections.');
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('a failed save reports the aggregate and keeps the failed section dirty', async () => {
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			configuration.saves += 1;
			throw new Error('403: permission denied');
		},
		undo: () => {
			configuration.undos += 1;
		}
	});
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		findButton(barElement(), 'Save all')?.click();
		await flush(0);
		assert.match(
			announcement(),
			/Saved Server Settings\. Server Configuration failed: 403: permission denied/
		);
		assert.equal(
			barElement()?.querySelectorAll('button').length,
			3,
			'the bar stays for the failed section only'
		);
		assert.deepEqual(barButtons(barElement()!), ['Server Configuration', 'Undo', 'Save']);
		assert.equal(settings.saves, 1);
		assert.equal(configuration.saves, 1, 'the failed save was attempted once');
	} finally {
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('a tagged save refusal keeps the interceptor toast as the only visible message', async () => {
	const settings = makeSection('overview', 'Server Settings');
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
			throw Object.assign(
				new Error(
					'server srv-1 is not confirmed stopped; routing changes that recreate the container require a confirmed stop'
				),
				{ __rpcToasted: true }
			);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		findButton(barElement(), 'Save')?.click();
		await flush();

		assert.deepEqual(toasts.errors, [], 'the bar does not duplicate the interceptor toast');
		assert.match(announcement(), /require a confirmed stop/);
		assert.ok(barElement(), 'the refused section stays dirty and keeps the bar');
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('an untagged save failure still produces exactly one aggregate toast', async () => {
	const settings = makeSection('overview', 'Server Settings');
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
			throw new Error('routing write failed');
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		findButton(barElement(), 'Save')?.click();
		await flush();

		assert.deepEqual(toasts.errors, ['Server Settings failed: routing write failed']);
		assert.match(announcement(), /routing write failed/);
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('undo is disabled with a tooltip while a save is in flight and save skips it', async () => {
	const section = makeSection('overview', 'Server Settings');
	section.flags.saving = true;
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		const bar = barElement();
		const undo = findButton(bar, 'Undo');
		assert.ok(undo);
		assert.equal(undo.disabled, true, 'undo cannot race the in-flight save');
		assert.match(undo.title, /save in flight/i);

		findButton(bar, 'Save')?.click();
		await flush(0);
		assert.equal(section.saves, 0, 'an in-flight section is skipped, not double-submitted');

		section.flags.saving = false;
		publish(section);
		await flush(0);
		assert.equal(findButton(barElement(), 'Undo')?.disabled, false);
		findButton(barElement(), 'Undo')?.click();
		await flush(0);
		assert.equal(section.undos, 1);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('duplicate registration is idempotent by id', async () => {
	makeSection('configuration', 'Server Configuration');
	makeSection('configuration', 'Server Configuration (renamed)');
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		const bar = barElement();
		assert.ok(bar);
		assert.deepEqual(barButtons(bar), ['Server Configuration (renamed)', 'Undo', 'Save']);
		assert.match(announcement(), /Server Configuration \(renamed\) has unsaved changes\./);
	} finally {
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('unregistering a section drops it from the bar and the gate', async () => {
	const section = makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		assert.ok(barElement(), 'the section is listed while registered');

		section.flags.dirty = false;
		publish(section);
		await flush(0);
		assert.equal(barElement(), null, 'a clean section is not listed');

		section.flags.dirty = true;
		publish(section);
		await flush(0);
		assert.ok(barElement());

		dirtySections.unregister('overview');
		await flush(0);
		assert.equal(barElement(), null, 'a dead section can never gate an action again');
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('refusals shake the bar through the registry counter and re-fire', async () => {
	makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		assert.equal(barElement()?.getAttribute('data-shake'), null, 'no shake before a refusal');

		dirtySections.requestShake();
		await flush();
		assert.equal(barElement()?.getAttribute('data-shake'), 'true');

		dirtySections.requestShake();
		await flush();
		assert.equal(
			barElement()?.getAttribute('data-shake'),
			'true',
			'a repeated refusal re-fires the shake'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('a refusal moves focus to the bar, and focus inside it is kept', async () => {
	makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		const bar = barElement();
		assert.ok(bar);
		assert.equal(bar?.getAttribute('tabindex'), '-1', 'the bar is programmatically focusable');

		dirtySections.requestShake();
		await flush();
		assert.equal(document.activeElement, bar, 'focus lands on the bar after a refusal');

		// A repeat refusal while the user works inside the bar must not steal
		// focus away from the control they are on.
		const chip = findButton(bar, 'Server Settings');
		chip?.focus();
		assert.equal(document.activeElement, chip);
		dirtySections.requestShake();
		await flush();
		assert.equal(
			document.activeElement,
			findButton(barElement(), 'Server Settings'),
			'focus inside the bar is not stolen'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('focusing the skip anchor never reflows and a following click still lands', async () => {
	makeSection('overview', 'Server Settings');
	const selected: string[] = [];
	const ui = mountUi(CarbonFloatingActionBar, {
		onSelectSection: (id: string) => selected.push(id)
	});
	try {
		await flush(0);
		const anchor = document.querySelector<HTMLElement>('[data-schedule-focus-anchor="bar"]');
		const chip = findButton(barElement(), 'Server Settings');
		assert.ok(anchor, 'the persistent focus anchor is mounted');
		assert.ok(chip, 'the chip is mounted');

		const idle = getComputedStyle(anchor);
		const chipBox = chip.getBoundingClientRect().toJSON();
		assert.equal(idle.position, 'fixed', 'the idle anchor is out of flow');
		assert.equal(idle.pointerEvents, 'none', 'the idle anchor cannot intercept clicks');

		anchor.focus();
		await flush(20);
		// Happy DOM caches the computed style from the idle read above; toggling a
		// class forces the same recalc a browser performs on focus.
		anchor.classList.toggle('focus-style-refresh');
		anchor.classList.toggle('focus-style-refresh');
		const focused = getComputedStyle(anchor);
		assert.equal(document.activeElement, anchor, 'the anchor receives programmatic focus');
		assert.equal(focused.position, 'fixed', 'focus keeps the anchor out of flow');
		assert.equal(focused.display, idle.display, 'focus does not change the flow mode');
		assert.equal(focused.pointerEvents, 'none', 'the focused anchor still cannot swallow a click');
		assert.notEqual(focused.clipPath, 'inset(50%)', 'the focused anchor is not clipped');
		assert.ok(parseFloat(focused.minHeight) > 1, 'the focused anchor has a visible box');
		assert.equal(focused.outlineStyle, 'solid', 'the focused anchor is still visibly ringed');
		assert.deepEqual(
			chip.getBoundingClientRect().toJSON(),
			chipBox,
			'focusing the anchor leaves the surrounding control in place'
		);

		// A pointer sequence on the next control must reach it, not the anchor.
		const pointer = (type: string) =>
			typeof PointerEvent === 'function'
				? new PointerEvent(type, { bubbles: true })
				: new MouseEvent(type, { bubbles: true });
		chip.dispatchEvent(pointer('pointerdown'));
		chip.dispatchEvent(pointer('pointerup'));
		chip.click();
		assert.deepEqual(selected, ['overview'], 'the following click lands on the chip');
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

// Happy DOM does not always evaluate max()/calc() against custom properties.
// Resolve the expression the way a browser would so the assertions stay strict
// and numeric instead of silently summing both sides of max().
function resolvePxLength(value: string): number {
	const resolved = value.replace(/max\(([^()]*)\)/g, (_match, terms: string) => {
		const values = terms.split(',').map((term) => resolvePxLength(term));
		return `${Math.max(...values)}px`;
	});
	return [...resolved.matchAll(/(-?\d+(?:\.\d+)?)px/g)].reduce(
		(sum, term) => sum + Number(term[1]),
		0
	);
}

test('the focused anchor clears the mobile toast band instead of painting over it', async () => {
	makeSection('overview', 'Server Settings');
	// Happy DOM resolves media queries against its viewport, which defaults to
	// desktop width. Exercise the phone breakpoint the fix targets.
	const happyDom = (
		window as unknown as {
			happyDOM?: { setViewport?: (size: { width: number; height: number }) => void };
		}
	).happyDOM;
	happyDom?.setViewport?.({ width: 390, height: 844 });
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		const anchor = document.querySelector<HTMLElement>('[data-schedule-focus-anchor="bar"]');
		assert.ok(anchor, 'the persistent focus anchor is mounted');

		// The bar is gone in this state (it closed after Add to scheduled batch),
		// so the chip must reserve the toast band on its own.
		document.documentElement.style.setProperty('--carbon-floating-bar-clearance', '0px');

		anchor.focus();
		await flush(20);
		// Force the post-focus recalc Happy DOM caches away, as in the test above.
		anchor.classList.toggle('focus-style-refresh');
		anchor.classList.toggle('focus-style-refresh');
		const focused = getComputedStyle(anchor);

		// Raising the chip above the toast hid the toast text in OSS-551. The fix
		// is geometric: keep the 2px ring at its 2px offset, but place the whole
		// chip above Sonner's mobile band. Happy DOM has no layout engine, so the
		// box is reconstructed from the resolved fixed offset, the chip's minimum
		// height and the outline's outer extent. The mobile reservation is 112px:
		// the tallest observed toast is the 89px two-line unsaved-change validation
		// message, plus a 12px edge gap and the 4px ring extent (105px), rounded up
		// to 112px with 7px slack. The 68px two-line and 48px one-line bands are
		// shorter and covered by the same reservation.
		assert.equal(focused.outlineStyle, 'solid', 'the focus ring is painted');
		assert.equal(focused.outlineWidth, '2px', 'the focus ring keeps its 2px weight');
		assert.equal(focused.outlineOffset, '2px', 'the focus ring keeps its 2px offset');
		assert.equal(focused.overflow, 'visible', 'the ring is not clipped by the anchor box');

		const viewport = { width: 390, height: 844 };
		const toastBands = {
			tallest: {
				left: 12,
				top: viewport.height - 12 - 89,
				right: 378,
				bottom: viewport.height - 12
			},
			twoLine: {
				left: 12,
				top: viewport.height - 12 - 68,
				right: 378,
				bottom: viewport.height - 12
			},
			oneLine: {
				left: 12,
				top: viewport.height - 12 - 48,
				right: 378,
				bottom: viewport.height - 12
			}
		};
		assert.deepEqual(toastBands.tallest, { left: 12, top: 743, right: 378, bottom: 832 });
		assert.deepEqual(toastBands.twoLine, { left: 12, top: 764, right: 378, bottom: 832 });
		assert.deepEqual(toastBands.oneLine, { left: 12, top: 784, right: 378, bottom: 832 });

		const px = (value: string) =>
			[...value.matchAll(/(-?\d+(?:\.\d+)?)px/g)].reduce((sum, term) => sum + Number(term[1]), 0);
		const bottomOffset = px(focused.bottom);
		assert.equal(
			resolvePxLength(focused.bottom),
			112,
			`with no demo inset the reservation is the 112px mobile toast band (${focused.bottom})`
		);
		const chipHeight = parseFloat(focused.minHeight);
		const ringExtent = parseFloat(focused.outlineWidth) + parseFloat(focused.outlineOffset);
		const ring = {
			top: viewport.height - bottomOffset - chipHeight - ringExtent,
			bottom: viewport.height - bottomOffset + ringExtent
		};
		assert.equal(ring.bottom, 736, 'the ring bottom sits 112px above the toast baseline');

		assert.ok(
			ring.top >= 0 && ring.bottom <= viewport.height,
			`the outer ring stays inside the viewport (${ring.top}..${ring.bottom})`
		);
		const verticalOverlap = (
			a: { top: number; bottom: number },
			b: { top: number; bottom: number }
		) => Math.max(0, Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top));
		for (const [label, toast] of [
			['tallest 89px', toastBands.tallest],
			['two-line 68px', toastBands.twoLine],
			['one-line 48px', toastBands.oneLine]
		] as const) {
			assert.ok(
				ring.bottom <= toast.top,
				`the chip sits entirely above the ${label} toast band (${ring.bottom} <= ${toast.top})`
			);
			assert.equal(
				verticalOverlap(ring, toast),
				0,
				`the focused chip does not intersect the ${label} toast box`
			);
		}
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		happyDom?.setViewport?.({ width: 1024, height: 768 });
	}
});

test('the demo bottom inset lifts the focused anchor above the toast band', async () => {
	makeSection('overview', 'Server Settings');
	const happyDom = (
		window as unknown as {
			happyDOM?: { setViewport?: (size: { width: number; height: number }) => void };
		}
	).happyDOM;
	happyDom?.setViewport?.({ width: 390, height: 844 });
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	const viewport = { width: 390, height: 844 };
	try {
		await flush(0);
		const anchor = document.querySelector<HTMLElement>('[data-schedule-focus-anchor="bar"]');
		assert.ok(anchor, 'the persistent focus anchor is mounted');

		// Public-demo state: the bar is gone (clearance 0), but the fixed demo
		// banner publishes a 49px bottom inset and Sonner lifts the toast band
		// by it. The chip has to reserve whichever of the two is larger.
		document.documentElement.style.setProperty('--carbon-floating-bar-clearance', '0px');
		document.documentElement.style.setProperty('--carbon-bottom-inset', '49px');

		anchor.focus();
		await flush(20);
		anchor.classList.toggle('focus-style-refresh');
		anchor.classList.toggle('focus-style-refresh');
		const focused = getComputedStyle(anchor);

		// sonner.svelte lifts the band to max(clearance, inset) + 12px. The tallest
		// observed toast is the 89px two-line unsaved-change validation message,
		// occupying 694..783 in this inset state; the demo toast ('Reverted unsaved
		// changes in 1 section.') is a 68px two-line band at 715..783 and the
		// one-line success copy is 48px at 735..783. The chip must clear all three.
		const tallestToast = {
			left: 12,
			top: viewport.height - 49 - 12 - 89,
			right: 378,
			bottom: viewport.height - 49 - 12
		};
		const twoLineToast = {
			left: 12,
			top: viewport.height - 49 - 12 - 68,
			right: 378,
			bottom: viewport.height - 49 - 12
		};
		const oneLineToast = {
			left: 12,
			top: viewport.height - 49 - 12 - 48,
			right: 378,
			bottom: viewport.height - 49 - 12
		};
		assert.deepEqual(tallestToast, { left: 12, top: 694, right: 378, bottom: 783 });
		assert.deepEqual(twoLineToast, { left: 12, top: 715, right: 378, bottom: 783 });
		assert.deepEqual(oneLineToast, { left: 12, top: 735, right: 378, bottom: 783 });

		assert.equal(focused.outlineStyle, 'solid', 'the focus ring is painted');
		assert.equal(focused.outlineWidth, '2px', 'the focus ring keeps its 2px weight');
		assert.equal(focused.outlineOffset, '2px', 'the focus ring keeps its 2px offset');
		const ringExtent = parseFloat(focused.outlineWidth) + parseFloat(focused.outlineOffset);
		assert.equal(ringExtent, 4, 'the ring extends 4px beyond the chip box');

		const bottomOffset = resolvePxLength(focused.bottom);
		assert.equal(
			bottomOffset,
			161,
			`the demo inset plus the reserved 112px resolves to 161px (${focused.bottom})`
		);
		const chipHeight = parseFloat(focused.minHeight);
		const ring = {
			top: viewport.height - bottomOffset - chipHeight - ringExtent,
			bottom: viewport.height - bottomOffset + ringExtent
		};
		assert.equal(ring.bottom, 687, 'the ring bottom sits 49 + 112px above the toast baseline');
		assert.ok(
			ring.top >= 0 && ring.bottom <= viewport.height,
			`the outer ring stays inside the viewport (${ring.top}..${ring.bottom})`
		);
		const verticalOverlap = (
			a: { top: number; bottom: number },
			b: { top: number; bottom: number }
		) => Math.max(0, Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top));
		for (const [label, toast] of [
			['tallest 89px', tallestToast],
			['two-line 68px', twoLineToast],
			['one-line 48px', oneLineToast]
		] as const) {
			assert.ok(
				ring.bottom <= toast.top,
				`the chip sits entirely above the ${label} toast band (${ring.bottom} <= ${toast.top})`
			);
			assert.equal(
				verticalOverlap(ring, toast),
				0,
				`the focused chip does not intersect the ${label} toast box`
			);
		}

		// With the bar still mounted its 120px clearance wins over the 49px inset
		// under max() semantics, so the reservation is 120 + 112 rather than the
		// sum of all three tokens.
		document.documentElement.style.setProperty('--carbon-floating-bar-clearance', '120px');
		anchor.classList.toggle('focus-style-refresh');
		anchor.classList.toggle('focus-style-refresh');
		const withBar = getComputedStyle(anchor);
		const barBottomOffset = resolvePxLength(withBar.bottom);
		assert.equal(
			barBottomOffset,
			232,
			`max(clearance, inset) plus the 112px band wins over their sum (${withBar.bottom})`
		);
		const barRing = {
			top: viewport.height - barBottomOffset - chipHeight - ringExtent,
			bottom: viewport.height - barBottomOffset + ringExtent
		};
		for (const [label, toast] of [
			['tallest 89px', tallestToast],
			['two-line 68px', twoLineToast],
			['one-line 48px', oneLineToast]
		] as const) {
			assert.ok(
				barRing.bottom <= toast.top,
				`the chip stays above the ${label} toast band while the bar is mounted (${barRing.bottom} <= ${toast.top})`
			);
			assert.equal(
				verticalOverlap(barRing, toast),
				0,
				`the chip clears the ${label} toast band in both bar states`
			);
		}
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		document.documentElement.style.removeProperty('--carbon-floating-bar-clearance');
		document.documentElement.style.removeProperty('--carbon-bottom-inset');
		happyDom?.setViewport?.({ width: 1024, height: 768 });
	}
});

test('save all does not count a section whose schedulable draft intentionally remains', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	// Overview saved its immediate metadata but still holds a runtime draft that
	// only the typed schedule can send. It must not inflate the aggregate count.
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
		},
		undo: () => {
			settings.undos += 1;
		},
		hasPendingSchedule: () => true
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Save all')?.click();
		await flush(100);

		assert.equal(settings.saves, 1, 'the safe metadata save still ran');
		assert.equal(configuration.saves, 1, 'the configuration save ran');
		assert.equal(
			announcement(),
			'Saved Server Configuration.',
			'the pending runtime draft is not reported as a fully saved section'
		);
		assert.deepEqual(toasts.successes, [], 'no misleading Saved 2 sections aggregate');
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a server change during the last section save does not announce stale success', async () => {
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	const successToasts: string[] = [];
	const originalSuccess = toast.success;
	toast.success = ((message: unknown) => {
		successToasts.push(String(message));
	}) as typeof toast.success;

	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			await new Promise((resolve) => setTimeout(resolve, 10));
			configuration.saves += 1;
			// The route switches servers while the final section's save is in
			// flight, after the loop's pre-entry guard has already run.
			ui.$set({ serverId: 'srv-b' });
			await new Promise((resolve) => setTimeout(resolve, 0));
		},
		undo: () => {
			configuration.undos += 1;
		}
	});

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: CarbonFloatingActionBar as never,
		target,
		props: { serverId: 'srv-a', onSelectSection: () => {} }
	});

	try {
		await flush(0);
		findButton(barElement(), 'Save all')?.click();
		await flush(150);

		assert.equal(settings.saves, 1, 'the first section saved against server A');
		assert.equal(configuration.saves, 1, 'the final section save was attempted against server A');
		assert.equal(
			announcement(),
			'Save all stopped because the server changed.',
			'the post-save guard notices the route change after the final entry'
		);
		assert.deepEqual(
			successToasts,
			[],
			'the bar does not toast a completed batch for the previous server'
		);
	} finally {
		toast.success = originalSuccess;
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.$destroy();
		target.remove();
	}
});

test('save all stops when the server changes mid-batch', async () => {
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			await new Promise((resolve) => setTimeout(resolve, 10));
			settings.saves += 1;
			// The route switched to another server while this save was in flight.
			ui.$set({ serverId: 'srv-b' });
			await new Promise((resolve) => setTimeout(resolve, 0));
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			configuration.saves += 1;
		},
		undo: () => {
			configuration.undos += 1;
		}
	});

	const target = document.createElement('div');
	document.body.appendChild(target);
	const ui = createClassComponent({
		component: CarbonFloatingActionBar as never,
		target,
		props: { serverId: 'srv-a', onSelectSection: () => {} }
	});

	try {
		await flush(0);
		findButton(barElement(), 'Save all')?.click();
		await flush(150);

		assert.equal(settings.saves, 1, 'the first section saved against server A');
		assert.equal(
			configuration.saves,
			0,
			'sections after the server change must not be saved against server B with A values'
		);
		assert.equal(
			announcement(),
			'Save all stopped because the server changed.',
			'the bar says why the remaining sections were skipped'
		);
	} finally {
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.$destroy();
		target.remove();
	}
});

test('save all skips a section that became clean while the run is in flight', async () => {
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	// The chip's own save completing mid-run is modeled by the slow settings
	// save clearing configuration's dirty flag; configuration's save mirrors
	// the real contract and throws when asked to save with no changes.
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			await new Promise((resolve) => setTimeout(resolve, 10));
			settings.saves += 1;
			settings.flags.dirty = false;
			publish(settings);
			configuration.flags.dirty = false;
			publish(configuration);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			if (!configuration.flags.dirty) throw new Error('No changes to save');
			configuration.saves += 1;
		},
		undo: () => {
			configuration.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush(0);
		findButton(barElement(), 'Save all')?.click();
		await flush(150);
		assert.equal(configuration.saves, 0, 'the clean section was skipped, not re-saved');
		assert.deepEqual(toasts.errors, [], 'no spurious double error toast');
		assert.equal(barElement(), null, 'both clean sections release the bar');
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('save all does not count a section that gained a newer edit while a later save resolves', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration');
	let releaseConfiguration!: () => void;
	const configurationGate = new Promise<void>((resolve) => {
		releaseConfiguration = resolve;
	});
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
			settings.flags.dirty = false;
			publish(settings);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			configuration.saves += 1;
			await configurationGate;
			configuration.flags.dirty = false;
			publish(configuration);
		},
		undo: () => {
			configuration.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Save all')?.click();
		await flush(20);
		assert.equal(settings.saves, 1, 'the first section saved cleanly');
		assert.equal(configuration.saves, 1, 'the later section is still waiting on its save');

		// A newer valid edit arrives after Overview's own save resolved but while
		// the later Configuration save is unresolved.
		settings.flags.dirty = true;
		publish(settings);
		releaseConfiguration();
		await flush(120);

		const text = announcement();
		assert.match(text, /Saved Server Configuration\./, 'the fully saved section is still named');
		assert.doesNotMatch(text, /Saved 2 sections/, 'the newer edit is not counted as fully saved');
		assert.match(
			text,
			/Server Settings: earlier fields saved; newer unsaved changes remain\./,
			'feedback keeps the retained valid draft visible'
		);
		assert.deepEqual(toasts.successes, [], 'no aggregate success toast overstates the batch');
	} finally {
		releaseConfiguration();
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('save all does not count a Configuration section that gained a newer edit while a later save resolves', async () => {
	setBatch(closedBatch());
	const configuration = makeSection('configuration', 'Server Configuration');
	const settings = makeSection('overview', 'Server Settings');
	let releaseSettings!: () => void;
	const settingsGate = new Promise<void>((resolve) => {
		releaseSettings = resolve;
	});
	dirtySections.register({
		id: configuration.id,
		label: configuration.label,
		isDirty: () => configuration.flags.dirty,
		saving: () => configuration.flags.saving,
		save: async () => {
			configuration.saves += 1;
			configuration.flags.dirty = false;
			publish(configuration);
		},
		undo: () => {
			configuration.undos += 1;
		}
	});
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
			await settingsGate;
			settings.flags.dirty = false;
			publish(settings);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Save all')?.click();
		await flush(20);
		assert.equal(configuration.saves, 1, 'Configuration saved first and became clean');
		assert.equal(settings.saves, 1, 'the later Overview save is still unresolved');

		// A Configuration edit arrives while the later Overview save resolves.
		configuration.flags.dirty = true;
		publish(configuration);
		releaseSettings();
		await flush(120);

		const text = announcement();
		assert.match(text, /Saved Server Settings\./, 'the section still clean at the end is named');
		assert.doesNotMatch(text, /Saved 2 sections/, 'the Configuration edit is not counted as saved');
		assert.match(
			text,
			/Server Configuration: earlier fields saved; newer unsaved changes remain\./,
			'the retained Configuration draft is still reported'
		);
		assert.deepEqual(toasts.successes, [], 'no aggregate success toast overstates the batch');
	} finally {
		releaseSettings();
		toasts.restore();
		dirtySections.unregister('configuration');
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('an open scheduled batch alone never mounts the unsaved-changes bar', async () => {
	setBatch(openBatch());
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1' });
	try {
		await flush();
		assert.equal(barElement(), null, 'only unsaved edits may open the bar, not a staged batch');
	} finally {
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a closed batch offers Schedule changes and stages the reviewed window once', async () => {
	setBatch(closedBatch());
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.match(bar.textContent ?? '', /Unsaved changes/);
		assert.match(bar.textContent ?? '', /1\s*section/);
		assert.ok(findButton(bar, 'Schedule changes'), 'a closed batch can be created');
		assert.equal(findButton(bar, 'Add to scheduled batch'), undefined);

		findButton(bar, 'Schedule changes')?.click();
		await flush(120);
		const dialog = document.querySelector<HTMLElement>('[role="dialog"]');
		assert.ok(dialog, 'the schedule dialog opens');
		assert.match(dialog.textContent ?? '', /Schedule changes/);
		findButton(dialog, 'Schedule changes')?.click();
		await flush(200);

		assert.equal(
			configuration.scheduleCalls.length,
			1,
			'the eligible configuration is staged once'
		);
		assert.deepEqual(configuration.scheduleCalls[0].window, {
			choice: 'next_restart',
			applyAtUnix: 0,
			idleMinutes: 0
		});
		assert.equal(configuration.scheduleCalls[0].expectedRevision, 0);
		assert.equal(configuration.scheduleCalls[0].expectedBatchId, '');
		assert.deepEqual(configuration.scheduleCalls[0].options, { silent: true });
		assert.deepEqual(toasts.successes, ['Changes scheduled']);
		assert.equal(toasts.errors.length, 0);
	} finally {
		toasts.restore();
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a section nextRestartOnly eligibility marker locks the batch without a window policy', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Schedule the remaining changes for the next restart.',
			nextRestartOnly: true
		}
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const schedule = findButton(barElement(), 'Schedule for next restart');
		assert.ok(schedule, 'the registered schedule action is offered');
		assert.match(
			schedule.title,
			/apply only on the next restart/i,
			'the bar states the honest effect before opening the dialog'
		);
		schedule.click();
		await flush(120);
		const dialog = document.querySelector<HTMLElement>('[role="dialog"]');
		assert.ok(dialog, 'the schedule dialog opens');
		assert.ok(
			dialog.querySelector('[data-testid="runtime-window-note"]'),
			'the dialog is locked to the Next restart window'
		);
		assert.match(dialog.textContent ?? '', /next restart/i);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('an open batch offers Add to scheduled batch and appends only eligible edits', async () => {
	setBatch(openBatch({ batchId: 'batch-7', window: 3, idleMinutes: 12, revision: 4n }));
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	const settings = makeSection('overview', 'Server Settings');
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.ok(findButton(bar, 'Add to scheduled batch'), 'the open batch can take the edit');
		assert.equal(findButton(bar, 'Schedule changes'), undefined, 'a second batch is never offered');
		assert.ok(findButton(bar, 'Discard'));
		assert.ok(findButton(bar, 'Apply now'));

		const readsBefore = batchReadCount;
		const addButton = findButton(bar, 'Add to scheduled batch');
		addButton?.click();
		addButton?.click();
		await flush(150);

		assert.equal(configuration.scheduleCalls.length, 1, 'a double click submits the add once');
		assert.deepEqual(configuration.scheduleCalls[0].window, {
			choice: 'idle',
			applyAtUnix: 0,
			idleMinutes: 12
		});
		assert.equal(configuration.scheduleCalls[0].expectedRevision, 4);
		assert.equal(configuration.scheduleCalls[0].expectedBatchId, 'batch-7');
		assert.deepEqual(configuration.scheduleCalls[0].options, { silent: true });
		assert.equal(settings.scheduleCalls.length, 0, 'a non-schedulable section is not appended');
		assert.equal(settings.flags.dirty, true, 'unrelated edits stay unsaved');
		assert.equal(configuration.flags.dirty, false, 'the appended configuration is clean');
		assert.ok(barElement(), 'the bar stays for the unrelated dirty section');
		assert.equal(findButton(barElement(), 'Add to scheduled batch'), undefined);
		assert.ok(
			findButton(barElement(), 'Discard'),
			'one remaining section keeps the Discard wording'
		);
		assert.ok(
			findButton(barElement(), 'Apply now'),
			'one remaining section keeps the Apply now wording'
		);
		assert.equal(
			document.activeElement,
			document.querySelector('[data-schedule-focus-anchor="bar"]'),
			'a successful append lands focus on the persistent bar anchor'
		);
		assert.equal(
			batchReadCount,
			readsBefore + 1,
			'a successful append refreshes the authoritative batch once'
		);
		assert.deepEqual(toasts.successes, ['Added to the scheduled batch']);
		assert.equal(toasts.errors.length, 0);
	} finally {
		toasts.restore();
		dirtySections.unregister('configuration');
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a delayed append keeps focus on the action and ignores repeated activation', async () => {
	setBatch(openBatch({ batchId: 'batch-9', revision: 2n }));
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	let release: () => void = () => {};
	const gate = new Promise<void>((resolve) => {
		release = resolve;
	});
	let releaseRefresh: () => void = () => {};
	const refreshGate = new Promise<void>((resolve) => {
		releaseRefresh = resolve;
	});
	// Mirror the real section: staging flips saving true, which makes
	// scheduleReady false before the section becomes clean.
	function publishInFlight() {
		dirtySections.register({
			id: configuration.id,
			label: configuration.label,
			isDirty: () => configuration.flags.dirty,
			saving: () => configuration.flags.saving,
			save: async () => {},
			undo: () => {},
			scheduleReady: () => !configuration.flags.saving && configuration.flags.dirty,
			schedule: async (
				window: ScheduleWindowDraft,
				expectedRevision?: number,
				expectedBatchId?: string,
				options?: { silent?: boolean }
			) => {
				configuration.scheduleCalls.push({ window, expectedRevision, expectedBatchId, options });
				configuration.flags.saving = true;
				publishInFlight();
				await gate;
				configuration.flags.saving = false;
				publishInFlight();
				throw new Error('The scheduled batch changed since it was reviewed.');
			}
		});
	}
	publishInFlight();
	const toasts = captureToasts();
	const originalConsoleError = console.error;
	console.error = () => {};
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		// Gate the follow-up authoritative read so the test can inspect the
		// handoff window that used to unmount the busy action.
		batchRead = async () => {
			await refreshGate;
			return openBatch({ batchId: 'batch-9', revision: 2n });
		};
		const addButton = findButton(barElement(), 'Add to scheduled batch');
		assert.ok(addButton, 'the open batch offers the append action');
		addButton.focus();
		addButton.click();
		await flush(40);

		const busy = findButton(barElement(), 'Add to scheduled batch');
		assert.ok(busy, 'the action stays mounted while the section reports saving');
		assert.equal(busy.disabled, false, 'the append action stays focusable during its own request');
		assert.equal(
			busy.getAttribute('aria-disabled'),
			'true',
			'the busy action reports aria-disabled instead of the native disabled state'
		);
		assert.equal(busy.getAttribute('aria-busy'), 'true', 'the busy action says it is working');
		assert.equal(
			document.activeElement,
			busy,
			'a delayed append keeps keyboard focus on the action instead of document.body'
		);
		assert.equal(configuration.scheduleCalls.length, 1, 'the first activation submits once');

		for (const key of ['Enter', ' ']) {
			busy.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));
			busy.dispatchEvent(new KeyboardEvent('keyup', { key, bubbles: true, cancelable: true }));
		}
		// Happy DOM does not synthesize a click from Enter/Space; click the same
		// control to prove the pending guard rejects the activation a browser
		// would dispatch.
		busy.click();
		assert.equal(
			configuration.scheduleCalls.length,
			1,
			'Enter, Space or click while pending do not issue a second request'
		);

		release();
		await flush(40);

		const refreshing = findButton(barElement(), 'Add to scheduled batch');
		assert.ok(refreshing, 'the action stays mounted through the follow-up batch read');
		assert.equal(refreshing.disabled, false, 'the refreshing action stays focusable');
		assert.equal(
			refreshing.getAttribute('aria-disabled'),
			'true',
			'the refreshing action still reports aria-disabled'
		);
		assert.equal(
			refreshing.getAttribute('aria-busy'),
			'true',
			'the refreshing action still says it is working'
		);
		assert.equal(
			document.activeElement,
			refreshing,
			'a delayed append keeps focus on the action through the batch refresh instead of document.body'
		);

		releaseRefresh();
		await flush(150);

		const restored = findButton(barElement(), 'Add to scheduled batch');
		assert.ok(restored, 'the action remains available after the refusal');
		assert.equal(
			document.activeElement,
			restored,
			'a failed append restores focus to the action instead of the document body'
		);
		assert.equal(configuration.flags.dirty, true, 'the refused edits stay dirty');
		assert.deepEqual(toasts.errors, ['The scheduled batch changed since it was reviewed.']);
	} finally {
		releaseRefresh();
		console.error = originalConsoleError;
		toasts.restore();
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a pending batch keeps Discard and Apply now wording for several sections', async () => {
	setBatch(openBatch());
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.ok(findButton(bar, 'Discard'), 'the discard label does not change with the count');
		assert.ok(
			findButton(bar, 'Apply now'),
			'the immediate-apply label does not change with the count'
		);
		assert.equal(findButton(bar, 'Discard all'), undefined);
		assert.equal(findButton(bar, 'Apply all now'), undefined);
		assert.equal(findButton(bar, 'Undo all'), undefined);
		assert.equal(findButton(bar, 'Save all'), undefined);

		findButton(bar, 'Apply now')?.click();
		await flush(100);
		assert.equal(settings.saves, 1, 'Apply now saves the current dirty sections');
		assert.equal(configuration.saves, 1);
		assert.equal(configuration.scheduleCalls.length, 0, 'Apply now does not stage into the batch');
		assert.deepEqual(toasts.successes, ['Saved 2 sections.']);
		assert.equal(toasts.errors.length, 0);

		// Both sections are clean after Apply now; a later edit brings the bar
		// back for the Discard path.
		settings.flags.dirty = true;
		configuration.flags.dirty = true;
		publish(settings);
		publish(configuration);
		await flush(0);
		findButton(barElement(), 'Discard')?.click();
		await flush(0);
		assert.equal(settings.undos, 1, 'Discard reverts every current dirty section');
		assert.equal(configuration.undos, 1);
		assert.equal(
			toasts.successes.at(-1),
			'Reverted unsaved changes in 2 sections.',
			'the bar owns one discard message'
		);
	} finally {
		toasts.restore();
		dirtySections.unregister('configuration');
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a stale add refreshes once, preserves edits, then uses the replacement read', async () => {
	setBatch(openBatch({ batchId: 'batch-A', revision: 0n }));
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	configuration.scheduleError = new Error('The scheduled batch changed since it was reviewed.');
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const readsBefore = batchReadCount;
		// Another surface replaces A with B after this bar read A. The local
		// click still carries A, so the backend refuses the stale identity.
		batchRead = async () =>
			openBatch({ batchId: 'batch-B', window: 3, idleMinutes: 9, revision: 2n });
		findButton(barElement(), 'Add to scheduled batch')?.click();
		await flush(150);

		assert.equal(
			configuration.scheduleCalls.length,
			1,
			'a refused add is not retried automatically'
		);
		assert.equal(configuration.scheduleCalls[0].expectedBatchId, 'batch-A');
		assert.equal(configuration.scheduleCalls[0].expectedRevision, 0);
		assert.equal(configuration.flags.dirty, true, 'a failure keeps the unsaved edits');
		assert.ok(barElement(), 'the bar remains available after the refusal');
		assert.ok(findButton(barElement(), 'Add to scheduled batch'));
		assert.deepEqual(toasts.errors, ['The scheduled batch changed since it was reviewed.']);
		assert.equal(toasts.successes.length, 0);
		assert.equal(
			batchReadCount,
			readsBefore + 1,
			'the replacement batch is refreshed exactly once'
		);

		// The refresh made B the reviewed batch. A second click must carry B's
		// actual window, id and revision instead of the stale A identity.
		configuration.scheduleError = null;
		findButton(barElement(), 'Add to scheduled batch')?.click();
		await flush(150);
		assert.equal(configuration.scheduleCalls.length, 2);
		assert.equal(configuration.scheduleCalls[1].expectedBatchId, 'batch-B');
		assert.equal(configuration.scheduleCalls[1].expectedRevision, 2);
		assert.deepEqual(configuration.scheduleCalls[1].window, {
			choice: 'idle',
			applyAtUnix: 0,
			idleMinutes: 9
		});
		assert.deepEqual(toasts.successes, ['Added to the scheduled batch']);
	} finally {
		toasts.restore();
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a tagged refusal leaves the interceptor toast as the only visible message', async () => {
	setBatch(openBatch());
	const configuration = makeSection('configuration', 'Server Configuration', { schedulable: true });
	configuration.scheduleError = Object.assign(
		new Error('The scheduled batch changed since it was reviewed.'),
		{ __rpcToasted: true }
	);
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Add to scheduled batch')?.click();
		await flush(150);
		assert.equal(toasts.errors.length, 0, 'the bar does not duplicate the interceptor toast');
		assert.match(announcement(), /changed since it was reviewed/);
		assert.equal(configuration.flags.dirty, true);
	} finally {
		toasts.restore();
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('legacy and unknown batch states never offer a create or append action', async () => {
	setBatch(openBatch({ legacyCron: true }));
	makeSection('configuration', 'Server Configuration', { schedulable: true });
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.equal(findButton(bar, 'Add to scheduled batch'), undefined, 'legacy cannot take an add');
		assert.equal(
			findButton(bar, 'Schedule changes'),
			undefined,
			'legacy never starts a second batch'
		);
		assert.ok(findButton(bar, 'Discard'), 'the unrelated bar actions still work');
		assert.ok(findButton(bar, 'Apply now'));
	} finally {
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}

	setBatch(async () => {
		throw new Error('batch read unavailable');
	});
	makeSection('configuration', 'Server Configuration', { schedulable: true });
	const originalConsoleError = console.error;
	console.error = () => {};
	const failedUi = mountUi(CarbonFloatingActionBar, {
		serverId: 'srv-1',
		onSelectSection: () => {}
	});
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.ok(bar.querySelector('[role="alert"]'), 'the unknown state is visible');
		assert.ok(findButton(bar, 'Retry'), 'the unknown state can be retried');
		assert.equal(findButton(bar, 'Add to scheduled batch'), undefined);
		assert.equal(findButton(bar, 'Schedule changes'), undefined);
	} finally {
		console.error = originalConsoleError;
		dirtySections.unregister('configuration');
		failedUi.unmount();
		resetScheduledBatch();
	}
});

test('a batch read in flight does not offer a create or append action yet', async () => {
	let resolveRead: (batch: FakeBatch) => void = () => {};
	setBatch(
		() =>
			new Promise<FakeBatch>((resolve) => {
				resolveRead = resolve;
			})
	);
	makeSection('configuration', 'Server Configuration', { schedulable: true });
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush(20);
		assert.ok(barElement(), 'the dirty bar still renders while the batch read settles');
		assert.equal(findButton(barElement(), 'Add to scheduled batch'), undefined);
		assert.equal(findButton(barElement(), 'Schedule changes'), undefined);

		resolveRead(closedBatch());
		await flush();
		assert.ok(
			findButton(barElement(), 'Schedule changes'),
			'a settled closed read offers creation'
		);
	} finally {
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a mixed immediate and restart draft exposes both timing groups without hover', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Schedule the remaining changes for the next restart.',
			nextRestartOnly: true
		},
		timing: {
			immediate: ['Server Name', 'Description'],
			restart: ['Memory', 'Minecraft Version']
		}
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const timing = bar.querySelector<HTMLElement>('[data-change-timing="overview"]');
		assert.ok(timing, 'the timing line is rendered for the section with a field plan');
		assert.equal(timing.title, '', 'the timing is visible without a hover-only title');
		assert.match(timing.textContent ?? '', /Saves now: Server Name, Description\./);
		assert.match(timing.textContent ?? '', /Restart required: Memory, Minecraft Version\./);
		assert.ok(findButton(bar, 'Save now'), 'the immediate subset has its own explicit label');
		assert.ok(
			findButton(bar, 'Schedule for next restart'),
			'the restart group names its scheduling action'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a restart-only plan disables Save instead of presenting an immediate save', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Runtime changes can only wait for the next restart.',
			nextRestartOnly: true
		},
		timing: { immediate: [], restart: ['Memory'] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.equal(findButton(bar, 'Save now'), undefined);
		const save = findButton(bar, 'Save');
		assert.ok(save, 'the disabled immediate action keeps its plain label');
		assert.equal(save.disabled, true, 'no immediate field is presented as available');
		assert.ok(findButton(bar, 'Schedule for next restart'));
		assert.match(
			bar.querySelector('[data-change-timing="overview"]')?.textContent ?? '',
			/Restart required: Memory\./
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a failed schedule read is stated honestly without hiding the field timing', async () => {
	setBatch(async () => {
		throw new Error('batch read unavailable');
	});
	makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Schedule the remaining changes for the next restart.',
			nextRestartOnly: true
		},
		timing: { immediate: ['Description'], restart: ['Memory'] }
	});
	const originalConsoleError = console.error;
	console.error = () => {};
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.match(
			bar.querySelector('[data-change-timing="overview"]')?.textContent ?? '',
			/Restart required: Memory\./,
			'the plan timing stays visible while the batch read is down'
		);
		assert.match(
			bar.querySelector('[data-timing-schedule="unavailable"]')?.textContent ?? '',
			/Schedule data is unavailable\. Retry scheduled changes/
		);
		assert.equal(findButton(bar, 'Schedule for next restart'), undefined);
		assert.ok(findButton(bar, 'Save now'), 'the immediate save remains available');
	} finally {
		console.error = originalConsoleError;
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a loading schedule read says it is loading instead of implying availability', async () => {
	setBatch(
		() =>
			new Promise<FakeBatch>(() => {
				// Keep the read unsettled for the duration of the assertion.
			})
	);
	makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: { canSave: true, partial: true, reason: 'Schedule Memory for next restart.' },
		timing: { immediate: ['Description'], restart: ['Memory'] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush(20);
		const bar = barElement();
		assert.ok(bar);
		assert.match(
			bar.querySelector('[data-timing-schedule="loading"]')?.textContent ?? '',
			/Schedule data is still loading/
		);
		assert.equal(findButton(bar, 'Schedule for next restart'), undefined);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a restart-only edit is spoken once the field plan settles', async () => {
	setBatch(closedBatch());
	const section = makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Schedule the remaining changes for the next restart.',
			nextRestartOnly: true
		},
		timing: { immediate: ['Description'], restart: [] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		assert.doesNotMatch(
			announcement(),
			/Saves now|Restart required/,
			'the first thing heard is the section count, not a plan'
		);

		section.eligibility = {
			canSave: false,
			partial: true,
			reason: 'Runtime changes can only wait for the next restart.',
			nextRestartOnly: true
		};
		section.timing = { immediate: [], restart: ['Memory'] };
		publish(section);
		await flush(900);

		assert.match(
			announcement(),
			/Server Settings: Restart required Memory\./,
			'the restart-only edit is spoken with its field name'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('typing a plan speaks the settled sentence once and never the intermediate ones', async () => {
	setBatch(closedBatch());
	const section = makeSection('overview', 'Server Settings', {
		timing: { immediate: ['Description'], restart: [] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	const heard = recordAnnouncements();
	try {
		await flush();
		for (const field of ['Description a', 'Description ab', 'Description abc']) {
			section.timing = { immediate: [field], restart: [] };
			publish(section);
			await flush(120);
		}

		await flush(300);
		assert.doesNotMatch(
			announcement(),
			/Saves now Description abc\./,
			'the plan waits for a quiet window before speaking'
		);
		assert.ok(
			!heard.seen.some((text) => /Saves now Description a\./.test(text)),
			'the single-character plan never reaches the live region'
		);
		assert.ok(
			!heard.seen.some((text) => /Saves now Description ab\./.test(text)),
			'an intermediate plan never reaches the live region'
		);

		await flush(500);
		heard.stop();
		assert.match(announcement(), /Saves now Description abc\./);
		assert.equal(
			heard.seen.filter((text) => /Saves now Description abc\./.test(text)).length,
			1,
			'the final plan is spoken exactly once'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a fresh action result survives a pending plan change until the plan changes again', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings', {
		timing: { immediate: ['Description'], restart: [] },
		pendingDraft: true
	});
	makeSection('configuration', 'Server Configuration');
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		settings.timing = { immediate: ['Description', 'Server Name'], restart: [] };
		publish(settings);
		await flush(100);
		assert.doesNotMatch(announcement(), /Saves now/, 'the changed plan is still settling');

		findButton(barElement(), 'Save all')?.click();
		await flush(100);
		assert.equal(announcement(), 'Saved Server Configuration.');

		await flush(700);
		assert.equal(
			announcement(),
			'Saved Server Configuration.',
			'the settled plan does not overwrite the action result'
		);

		settings.timing = { immediate: ['Description', 'Server Name', 'Port'], restart: [] };
		publish(settings);
		await flush(900);
		assert.match(
			announcement(),
			/Server Settings: Saves now Description, Server Name, Port\./,
			'a later plan change may speak again'
		);
	} finally {
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('the loading schedule state is spoken once and not repeated by typing', async () => {
	setBatch(
		() =>
			new Promise<FakeBatch>(() => {
				// Keep the read unsettled so the loading state persists.
			})
	);
	const section = makeSection('overview', 'Server Settings', {
		schedulable: true,
		timing: { immediate: ['Description'], restart: [] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	const heard = recordAnnouncements();
	try {
		await flush(20);
		// The plan gains a restart field while the read is still in flight; that
		// is when the visible loading copy appears and needs one spoken form.
		section.timing = { immediate: ['Description'], restart: ['Memory'] };
		publish(section);
		await flush(20);
		assert.doesNotMatch(
			announcement(),
			/Schedule data is still loading/,
			'the unresolved read is not spoken on the first frame'
		);
		await flush(900);
		assert.match(announcement(), /Schedule data is still loading/);

		section.timing = { immediate: ['Description a'], restart: ['Memory'] };
		publish(section);
		await flush(900);
		heard.stop();
		assert.equal(
			heard.seen.filter((text) => /Schedule data is still loading/.test(text)).length,
			1,
			'the unresolved read is not re-announced on every edit'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a fully blank draft never speaks a plan', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		timing: { immediate: [], restart: [] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	const heard = recordAnnouncements();
	try {
		await flush(900);
		heard.stop();
		assert.doesNotMatch(
			announcement(),
			/Saves now|Restart required|Needs server stopped|Fix before saving/,
			'a blank draft leaves the live region to the section count'
		);
		assert.ok(
			!heard.seen.some((text) =>
				/Saves now|Restart required|Needs server stopped|Fix before saving/.test(text)
			),
			'a blank draft produces no timing sentence'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a stop-only draft is named as needing a stopped server without hover', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Stop the server to apply Port, Max Players. They are kept in this draft.'
		},
		timing: { immediate: [], restart: [], blocked: ['Port', 'Max Players'] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const timing = bar.querySelector<HTMLElement>('[data-change-timing="overview"]');
		assert.ok(timing, 'a stop-only plan still renders a visible timing line');
		assert.equal(timing.title, '', 'the stop-only group is plain visible text');
		assert.match(timing.textContent ?? '', /Needs server stopped: Port, Max Players\./);
		assert.doesNotMatch(timing.textContent ?? '', /Restart required:/);
		assert.doesNotMatch(timing.textContent ?? '', /Saves now:/);
		assert.equal(
			findButton(bar, 'Schedule for next restart'),
			undefined,
			'a stop-only draft has no schedule action'
		);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('an invalid draft is named as needing a fix before saving', async () => {
	setBatch(closedBatch());
	makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Enter a server name before scheduling.'
		},
		timing: { immediate: [], restart: [], invalid: ['Server Name'] }
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const timing = bar.querySelector<HTMLElement>('[data-change-timing="overview"]');
		assert.ok(timing, 'an invalid draft still renders a visible timing line');
		assert.match(timing.textContent ?? '', /Fix before saving: Server Name\./);
		assert.doesNotMatch(timing.textContent ?? '', /Restart required:/);
		assert.doesNotMatch(timing.textContent ?? '', /Needs server stopped:/);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a not-schedule-ready section still shows its valid restart fields', async () => {
	setBatch(closedBatch());
	const fixture = makeSection('overview', 'Server Settings', {
		schedulable: true,
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Enter a server name before scheduling.',
			nextRestartOnly: true
		},
		// The section filters its own invalid fields out of the restart group;
		// a valid Memory draft stays visible while a sibling withholds the
		// schedule action.
		timing: { immediate: [], restart: ['Memory'] }
	});
	fixture.scheduleReady = false;
	publish(fixture);
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const timing = bar.querySelector<HTMLElement>('[data-change-timing="overview"]');
		assert.ok(timing, 'a valid restart field renders while the schedule action is withheld');
		assert.match(timing.textContent ?? '', /Restart required: Memory\./);
		assert.equal(findButton(bar, 'Schedule for next restart'), undefined);
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('a partial same-section save is labelled Save now and is not counted as whole', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Schedule the remaining changes for the next restart.'
		},
		pendingDraft: true
	});
	const configuration = makeSection('configuration', 'Server Configuration');
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const save = findButton(bar, 'Save now');
		assert.ok(save, 'the bar names the safe subset instead of a whole-section save');
		assert.equal(save.disabled, false);
		assert.match(save.title, /Schedule the remaining changes for the next restart/);

		save.click();
		await flush(100);
		assert.equal(settings.saves, 1, 'the safe metadata save ran');
		assert.equal(configuration.saves, 1, 'the whole configuration save ran');
		assert.doesNotMatch(
			announcement(),
			/Saved 2 sections/,
			'the still-dirty Overview draft is not claimed as fully saved'
		);
		assert.doesNotMatch(
			announcement(),
			/Some changes still need another action/,
			'the announcement uses only the precise section reasons'
		);
		assert.match(announcement(), /Server Settings: Schedule the remaining changes/);
		assert.equal(toasts.successes.length, 0, 'no aggregate success overstates the partial save');
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('an invalid-only section disables Save with the validation reason, not a stop blanket', async () => {
	const settings = makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: false,
			partial: true,
			reason: 'Enter a server name before saving.'
		}
	});
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const save = findButton(bar, 'Save');
		assert.ok(save);
		assert.equal(save.disabled, true, 'no immediate subset is offered');
		assert.equal(save.title, 'Enter a server name before saving.');
		assert.doesNotMatch(save.title, /stop|schedule/i, 'the title does not guess another blocker');

		save.click();
		await flush(0);
		assert.equal(settings.saves, 0, 'a disabled Save cannot start a request');
	} finally {
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('a pending batch labels a partial immediate save Apply available and never stages', async () => {
	setBatch(openBatch({ batchId: 'batch-keep', revision: 6n }));
	const settings = makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Enter a server name before saving.'
		},
		pendingDraft: true
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const readsBefore = batchReadCount;
		const bar = barElement();
		assert.ok(bar);
		const apply = findButton(bar, 'Apply available');
		assert.ok(apply, 'a partial action never claims the whole draft is applied');
		assert.equal(findButton(bar, 'Apply now'), undefined);
		apply.click();
		await flush(100);

		assert.equal(settings.saves, 1);
		assert.equal(settings.scheduleCalls.length, 0, 'Apply never stages into the reviewed batch');
		assert.equal(batchReadCount, readsBefore, 'Apply never mutates or reloads the pending batch');
		assert.match(announcement(), /Enter a server name before saving/);
		assert.equal(toasts.errors.length, 0);
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('Save is disabled while another section save is in flight', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings');
	settings.flags.saving = true;
	publish(settings);
	const configuration = makeSection('configuration', 'Server Configuration');
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		const save = findButton(bar, 'Save all');
		assert.ok(save);
		assert.equal(save.disabled, true, 'a busy section blocks the aggregate save');
		assert.match(save.title, /save in flight/i);
		save.click();
		await flush(0);
		assert.equal(settings.saves, 0, 'the in-flight section is not double-submitted');
		assert.equal(configuration.saves, 0, 'the aggregate run never starts while busy');
	} finally {
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('a section that becomes unsavable after the click is skipped with its live reason', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings');
	const configuration = makeSection('configuration', 'Server Configuration', {
		eligibility: { canSave: true, partial: false, reason: '' }
	});
	// The first save invalidates the second section's live draft after the
	// operator clicked Save all. The bar must re-read the section decision
	// before starting that request.
	dirtySections.register({
		id: settings.id,
		label: settings.label,
		isDirty: () => settings.flags.dirty,
		saving: () => settings.flags.saving,
		save: async () => {
			settings.saves += 1;
			configuration.eligibility = {
				canSave: false,
				partial: true,
				reason: 'Enter a server name before saving.'
			};
			publish(configuration);
		},
		undo: () => {
			settings.undos += 1;
		}
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Save all')?.click();
		await flush(120);

		assert.equal(settings.saves, 1, 'the first section saved');
		assert.equal(configuration.saves, 0, 'the now-unsavable section is not submitted');
		assert.match(announcement(), /Server Configuration: Enter a server name before saving/);
		assert.equal(toasts.errors.length, 0);
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		dirtySections.unregister('configuration');
		ui.unmount();
	}
});

test('a saved section with a stop-only leftover is not counted as saved', async () => {
	setBatch(closedBatch());
	const settings = makeSection('overview', 'Server Settings', {
		eligibility: {
			canSave: true,
			partial: true,
			reason: 'Stop the server to apply Port. It is kept in this draft.'
		},
		pendingDraft: true
	});
	const toasts = captureToasts();
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		findButton(barElement(), 'Save now')?.click();
		await flush(100);

		assert.equal(settings.saves, 1);
		assert.doesNotMatch(
			announcement(),
			/^Saved Server Settings\.$/,
			'no whole-section success claim'
		);
		assert.match(announcement(), /Stop the server to apply Port/);
		assert.equal(toasts.successes.length, 0);
	} finally {
		toasts.restore();
		dirtySections.unregister('overview');
		ui.unmount();
	}
});

test('metadata stays saveable when the scheduled-batch read failed', async () => {
	setBatch(async () => {
		throw new Error('batch read unavailable');
	});
	const settings = makeSection('overview', 'Server Settings', {
		eligibility: { canSave: true, partial: false, reason: '' }
	});
	const toasts = captureToasts();
	const originalConsoleError = console.error;
	console.error = () => {};
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		const bar = barElement();
		assert.ok(bar);
		assert.ok(bar.querySelector('[role="alert"]'), 'the batch read failure stays visible');
		const save = findButton(bar, 'Save');
		assert.ok(save, 'metadata does not become unsavable when the schedule store is down');
		assert.equal(save.disabled, false);
		save.click();
		await flush(80);
		assert.equal(settings.saves, 1, 'the immediate save is independent of the batch read');
	} finally {
		console.error = originalConsoleError;
		toasts.restore();
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
	}
});

test('the raised Carbon layer keeps wide and narrow layout hooks in both themes', async () => {
	const source = readFileSync(new URL('./CarbonFloatingActionBar.svelte', import.meta.url), 'utf8');
	for (const token of [
		'bg-popover',
		'border-input',
		'shadow-[var(--carbon-shadow-raised)]',
		'pb-[max(var(--carbon-space-3),env(safe-area-inset-bottom))]',
		'sm:w-max',
		'sm:max-w-[min(48rem,calc(100vw-1.5rem))]',
		'flex-col',
		'sm:flex-row',
		'sm:items-center',
		'sm:justify-end',
		'w-full',
		'sm:w-auto',
		'min-h-10',
		'focus-ring'
	]) {
		assert.ok(source.includes(token), `${token} is part of the responsive raised layer`);
	}
	assert.match(source, /aria-label="Sections with unsaved changes"/);
	assert.match(source, /aria-label="Unsaved changes actions"/);
	assert.doesNotMatch(source, /#[0-9a-fA-F]{3,8}\b/, 'the bar uses theme tokens only');

	const previousTheme = document.documentElement.dataset.theme;
	setBatch(openBatch());
	makeSection('configuration', 'Server Configuration', { schedulable: true });
	makeSection('overview', 'Server Settings');
	const ui = mountUi(CarbonFloatingActionBar, { serverId: 'srv-1', onSelectSection: () => {} });
	try {
		await flush();
		for (const theme of ['light', 'dark'] as const) {
			document.documentElement.dataset.theme = theme;
			await flush(0);
			const bar = barElement();
			assert.ok(bar, `the raised bar renders in ${theme}`);
			assert.ok(findButton(bar, 'Add to scheduled batch'), `append remains reachable in ${theme}`);
			assert.ok(findButton(bar, 'Discard'), `discard remains reachable in ${theme}`);
			assert.ok(findButton(bar, 'Apply now'), `apply remains reachable in ${theme}`);
		}
	} finally {
		dirtySections.unregister('configuration');
		dirtySections.unregister('overview');
		ui.unmount();
		resetScheduledBatch();
		if (previousTheme === undefined) delete document.documentElement.dataset.theme;
		else document.documentElement.dataset.theme = previousTheme;
	}
});
