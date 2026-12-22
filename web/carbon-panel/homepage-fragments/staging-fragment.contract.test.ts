// SPDX-License-Identifier: MPL-2.0
// Contract checks for the homepage staging sample. The review found the old
// fragment still showed a removed Add changes builder and a Review/Stage/Apply
// rail, so these assertions keep the embedded sample on the current workflow:
// one normal surface edit, Unsaved changes / Schedule changes, the typed window
// chooser, and the Scheduled update card with Review schedule.
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';

const read = (path: string): string =>
	readFileSync(new URL(path, import.meta.url), 'utf8').replace(/\r\n/g, '\n');

const fragment = read('./StagingFragment.svelte');
const flat = fragment.replace(/\s+/g, ' ');
const model = read('./staging-model.ts');
const styles = read('./styles.css');

describe('homepage staging sample contract', () => {
	test('the sample follows the current scheduling workflow', () => {
		for (const label of [
			'Unsaved changes',
			'Schedule changes',
			'Scheduled update',
			'Review schedule',
			'The live server is unchanged.',
			'Changes applied',
			'Apply window',
			'Server Configuration',
			'View distance'
		]) {
			expect(flat).toContain(label);
		}
		// The removed pre-unified builder and rail must not come back.
		for (const legacy of [
			'Add changes',
			'Add config change',
			'batch-steps',
			'Review changes',
			'Stage {items',
			'Revise batch'
		]) {
			expect(fragment).not.toContain(legacy);
		}
	});

	test('only the typed scheduling windows are offered', () => {
		for (const window of ['Next restart', 'When empty', 'Pick a time']) {
			expect(fragment).toContain(window);
		}
		expect(fragment).toMatch(/from '\$lib\/features\/servers\/schedule-window'/);
		expect(fragment).toContain('scheduleWindowHeadline');
		expect(fragment).toContain('scheduleWindowDetail');
		expect(fragment).toContain('role="radiogroup"');
		expect(fragment).toContain('type="datetime-local"');
		expect(fragment).toContain('type="number"');
		// No claim of a live apply path outside the typed windows.
		expect(fragment).not.toContain('Apply now');
		expect(fragment).not.toContain('cron');
		expect(fragment).not.toContain('Skip while running');
	});

	test('the window chooser keeps its fields without a duplicate summary strip', () => {
		expect(fragment).not.toContain('schedule-summary');
		expect(flat).not.toContain('not yet applied');
		// The selected radio and contextual fields still carry the choice.
		expect(fragment).toContain('bind:group={choice}');
		expect(fragment).toContain('Minutes with nobody online');
		expect(fragment).toContain('Local date and time');
		expect(fragment).toContain('A player joining resets the wait.');
		expect(flat).toContain("The panel's timezone is used for this picker.");
	});

	test('the pending card matches the live order and warning edge', () => {
		const card = flat.indexOf('data-testid="sample-scheduled-update"');
		const configuration = flat.indexOf('class="settings-surface"');
		expect(card).toBeGreaterThan(0);
		expect(configuration).toBeGreaterThan(card);
		expect(fragment).toContain('class="sample-card pending"');
		expect(styles).toMatch(
			/\.sample-card\.pending\s*\{[^}]*border: 1px solid color-mix\(in srgb, var\(--warning\) 50%, transparent\)/s
		);
		// The warning edge must not tint the neutral card interior.
		expect(styles).not.toMatch(/\.sample-card\.pending\s*\{[^}]*background/s);
	});

	test('the editable setting is labelled as a sample restriction', () => {
		expect(flat).toContain('This example shows one setting.');
		expect(flat).toContain('In Carbon Panel, you can add other changes to the same batch.');
		expect(fragment).not.toContain('Sample locked');
		// Do not claim the live application disables edits after scheduling.
		expect(fragment).not.toMatch(/live[^.]*locked/i);
	});

	test('the schedule form has one accessible submit action', () => {
		expect(fragment.match(/type="submit"/g)).toHaveLength(1);
		expect(fragment).toContain('id="sample-schedule-form"');
		expect(fragment).toContain('form="sample-schedule-form"');
	});

	test('sample data never reaches application services', () => {
		for (const source of [fragment, model]) {
			expect(source).not.toMatch(/\$lib\/(api|stores)\//);
			expect(source).not.toMatch(/rpcClient|svelte-sonner/);
		}
		expect(model).toContain('No provider or server is contacted.');
	});

	test('the interaction keeps dialog, status and focus semantics', () => {
		for (const contract of [
			'role="dialog"',
			'aria-modal="true"',
			'aria-labelledby="sample-dialog-title"',
			'aria-haspopup="dialog"',
			'role="alert"',
			'role="status"',
			'tabindex="-1"',
			'onkeydown={dialogKeydown}',
			'restoreDialogFocus',
			'aria-label="Unsaved changes"',
			'aria-label="Unsaved changes actions"'
		]) {
			expect(fragment).toContain(contract);
		}
		// Save is visibly unavailable on a running server; scheduling is the path.
		expect(fragment).toContain('not confirmed stopped');
	});

	test('the contained sample stays compact and responsive', () => {
		expect(fragment).toContain('class="settings-surface"');
		expect(fragment).toContain('class="runtime-strip"');
		expect(fragment).toContain('class="dialog-card"');
		expect(fragment).toContain('data-testid="sample-scheduled-update"');
		expect(fragment).toContain('Simulate');
		expect(fragment).not.toContain('class="batch-sources"');
	});
});
