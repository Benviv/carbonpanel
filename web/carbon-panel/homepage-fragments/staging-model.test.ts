// SPDX-License-Identifier: MPL-2.0
import { describe, expect, test } from 'bun:test';
import {
	scheduleWindowDetail,
	scheduleWindowHeadline,
	type ScheduleWindowDraft
} from '$lib/features/servers/schedule-window';
import {
	applyBatch,
	chunks,
	defaultDraftViewDistance,
	defaultLiveViewDistance,
	sampleChange,
	sampleViewDistances,
	stageBatch,
	windowError,
	windowReached
} from './staging-model';

const next: ScheduleWindowDraft = { choice: 'next_restart', applyAtUnix: 0, idleMinutes: 0 };

describe('homepage scheduling sample', () => {
	test('the default scenario is one typed configuration edit', () => {
		expect(defaultLiveViewDistance).toBe(10);
		expect(defaultDraftViewDistance).toBe(12);
		const change = sampleChange(defaultDraftViewDistance, defaultLiveViewDistance);
		expect(change).toMatchObject({
			id: 'view-distance',
			kind: 'config',
			section: 'Server Configuration',
			summary: 'View distance',
			before: '10 chunks',
			after: '12 chunks'
		});
		// No-op and untyped values never become a change.
		expect(sampleChange(10, 10)).toBeUndefined();
		expect(sampleChange(11, 10)).toBeUndefined();
		for (const distance of sampleViewDistances) {
			expect(chunks(distance)).toBe(`${distance} chunks`);
		}
	});

	test('staging captures a snapshot; apply publishes only that batch', () => {
		const change = sampleChange(12, 10)!;
		const window: ScheduleWindowDraft = {
			choice: 'idle',
			applyAtUnix: 0,
			idleMinutes: 15
		};
		const batch = stageBatch([change], { ...window });
		change.value = 32;
		change.after = '32 chunks';
		window.idleMinutes = 30;
		expect(batch.items[0].after).toBe('12 chunks');
		expect(batch.window.idleMinutes).toBe(15);
		expect(applyBatch(10, batch)).toBe(12);
		expect(applyBatch(10, { ...batch, items: [] })).toBe(10);
	});

	test('empty batches and unsupported windows cannot be staged', () => {
		expect(() => stageBatch([], next)).toThrow();
		for (const choice of ['', 'cron', 'apply_now']) {
			const error = windowError({ ...next, choice } as unknown as ScheduleWindowDraft);
			expect(error).toBe('Choose an apply window.');
		}
		for (const applyAtUnix of [0, -1, NaN]) {
			expect(windowError({ choice: 'at_time', applyAtUnix, idleMinutes: 0 })).toBeTruthy();
		}
		for (const idleMinutes of [0, -1, 1.5, NaN]) {
			expect(windowError({ choice: 'idle', applyAtUnix: 0, idleMinutes })).toBeTruthy();
		}
		expect(
			windowError(
				{ choice: 'at_time', applyAtUnix: Date.parse('2030-01-01T00:00Z') / 1000, idleMinutes: 0 },
				Date.parse('2029-01-01')
			)
		).toBe('');
	});

	test('each simulated apply window has to be reached before it can publish', () => {
		const batch = stageBatch([sampleChange(12, 10)!], next);
		const simulation = {
			players: 2,
			emptyMinutes: 0,
			now: Date.parse('2029-01-01'),
			restart: false
		};
		expect(windowReached(batch, simulation)).toBe(false);
		expect(windowReached(batch, { ...simulation, restart: true })).toBe(true);

		const idleBatch = stageBatch([sampleChange(12, 10)!], {
			choice: 'idle',
			applyAtUnix: 0,
			idleMinutes: 15
		});
		expect(windowReached(idleBatch, { ...simulation, emptyMinutes: 15 })).toBe(false);
		expect(windowReached(idleBatch, { ...simulation, players: 0, emptyMinutes: 14 })).toBe(false);
		expect(windowReached(idleBatch, { ...simulation, players: 0, emptyMinutes: 15 })).toBe(true);

		const at = Math.floor((Date.now() + 3600000) / 1000) * 1000;
		const timedBatch = stageBatch([sampleChange(12, 10)!], {
			choice: 'at_time',
			applyAtUnix: Math.floor(at / 1000),
			idleMinutes: 0
		});
		expect(windowReached(timedBatch, { ...simulation, now: at - 1 })).toBe(false);
		expect(windowReached(timedBatch, { ...simulation, now: at })).toBe(true);
	});

	test('the card labels come from the typed scheduling helpers', () => {
		expect(scheduleWindowHeadline(next)).toBe('Next restart');
		expect(scheduleWindowDetail(next)).toBe('Applies with the next start or restart.');
		expect(scheduleWindowHeadline({ choice: 'idle', applyAtUnix: 0, idleMinutes: 15 })).toBe(
			'When empty'
		);
		expect(scheduleWindowDetail({ choice: 'idle', applyAtUnix: 0, idleMinutes: 15 })).toContain(
			'15 idle minutes'
		);
	});
});
