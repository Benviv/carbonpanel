// SPDX-License-Identifier: MPL-2.0
// Illustrative, browser-local changes. No provider or server is contacted.
//
// The homepage sample mirrors the typed 2.2 scheduling surface: one configuration
// edit moves from Unsaved changes, through the Schedule changes window chooser,
// to the Scheduled update card. Only the three windows the scheduler publishes
// (next restart, idle, at a chosen time) are offered.
import type { ScheduleWindowDraft } from '$lib/features/servers/schedule-window';

export type SampleChange = {
	id: 'view-distance';
	kind: 'config';
	section: 'Server Configuration';
	summary: 'View distance';
	/** Whole chunks, matching the server setting the sample edits. */
	value: number;
	before: string;
	after: string;
};

export type SampleBatch = { items: SampleChange[]; window: ScheduleWindowDraft };

export const sampleViewDistances = [8, 10, 12, 16] as const;
export const defaultLiveViewDistance = 10;
export const defaultDraftViewDistance = 12;

export function chunks(value: number): string {
	return `${value} chunks`;
}

/** One sample configuration change, or undefined when the value is a no-op. */
export function sampleChange(
	value: number,
	live: number = defaultLiveViewDistance
): SampleChange | undefined {
	if (!sampleViewDistances.includes(value as (typeof sampleViewDistances)[number]))
		return undefined;
	if (value === live) return undefined;
	return {
		id: 'view-distance',
		kind: 'config',
		section: 'Server Configuration',
		summary: 'View distance',
		value,
		before: chunks(live),
		after: chunks(value)
	};
}

/** Validate only the window choices the scheduler actually publishes. */
export function windowError(window: ScheduleWindowDraft, now = Date.now()): string {
	if (!['next_restart', 'at_time', 'idle'].includes(window.choice)) {
		return 'Choose an apply window.';
	}
	if (
		window.choice === 'at_time' &&
		(!Number.isFinite(window.applyAtUnix) || window.applyAtUnix * 1000 <= now)
	) {
		return 'Choose a date and time in the future.';
	}
	if (
		window.choice === 'idle' &&
		(!Number.isInteger(window.idleMinutes) || window.idleMinutes < 1)
	) {
		return 'Choose at least one whole minute with nobody online.';
	}
	return '';
}

/** Stage an immutable snapshot; later editor changes must not retarget it. */
export function stageBatch(items: SampleChange[], window: ScheduleWindowDraft): SampleBatch {
	if (!items.length) throw new Error('Make a sample edit before scheduling.');
	const error = windowError(window);
	if (error) throw new Error(error);
	return { items: items.map((item) => ({ ...item })), window: { ...window } };
}

export function applyBatch(live: number, batch: SampleBatch): number {
	// Publish exactly the reviewed snapshot, never an uncommitted editor value.
	return batch.items[0]?.value ?? live;
}

export type WindowSimulation = {
	players: number;
	emptyMinutes: number;
	now: number;
	restart: boolean;
};

export function windowReached(batch: SampleBatch, simulation: WindowSimulation): boolean {
	if (batch.window.choice === 'next_restart') return simulation.restart;
	if (batch.window.choice === 'idle') {
		return simulation.players === 0 && simulation.emptyMinutes >= batch.window.idleMinutes;
	}
	return batch.window.choice === 'at_time' && simulation.now >= batch.window.applyAtUnix * 1000;
}
