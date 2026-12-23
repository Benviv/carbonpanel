// SPDX-License-Identifier: MPL-2.0

/**
 * One reactive view of a server's open staged batch for the whole server view.
 *
 * The configuration form, the floating action bar and Overview all read this
 * store instead of keeping private copies. A stage, discard or schedule edit
 * refreshes it once, so the bar can stop offering "Schedule changes" as soon
 * as the batch exists and Overview can show the same items.
 */

import { writable } from 'svelte/store';
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import { ConfigApplyWindow } from '$lib/proto/carbonpanel/v1/config_pb';
import type { ScheduleWindowDraft } from '$lib/features/servers/schedule-window';

export interface ScheduledBatchItem {
	id: string;
	kind: string;
	action: string;
	summary: string;
}

export interface ScheduledBatchState {
	serverId: string;
	loaded: boolean;
	loading: boolean;
	open: boolean;
	batchId: string;
	window: 'next_restart' | 'at_time' | 'idle';
	applyAtUnix: number;
	idleMinutes: number;
	revision: number;
	legacyCron: boolean;
	items: ScheduledBatchItem[];
	error: string | null;
}

const emptyState = (serverId = ''): ScheduledBatchState => ({
	serverId,
	loaded: false,
	loading: false,
	open: false,
	batchId: '',
	window: 'next_restart',
	applyAtUnix: 0,
	idleMinutes: 0,
	revision: 0,
	legacyCron: false,
	items: [],
	error: null
});

const state = writable<ScheduledBatchState>(emptyState());
let generation = 0;
let currentServerId = '';

interface ScheduledBatchRead {
	serverId: string;
	generation: number;
	promise: Promise<void>;
}

let inFlight: ScheduledBatchRead | null = null;

export const scheduledBatch = {
	subscribe: state.subscribe
};

function protoWindow(window: ConfigApplyWindow): 'next_restart' | 'at_time' | 'idle' {
	if (window === ConfigApplyWindow.AT_TIME) return 'at_time';
	if (window === ConfigApplyWindow.IDLE) return 'idle';
	return 'next_restart';
}

function protoWindowFor(draft: ScheduleWindowDraft): ConfigApplyWindow {
	if (draft.choice === 'at_time') return ConfigApplyWindow.AT_TIME;
	if (draft.choice === 'idle') return ConfigApplyWindow.IDLE;
	return ConfigApplyWindow.NEXT_RESTART;
}

/** Move to another server without allowing either server's read to leak. */
function moveToServer(serverId: string): void {
	if (currentServerId === serverId) return;
	currentServerId = serverId;
	generation += 1;
	inFlight = null;
}

/** Clear any previous server's view before its replacement read settles. */
export function resetScheduledBatch(serverId = ''): void {
	currentServerId = serverId;
	generation += 1;
	inFlight = null;
	state.set(emptyState(serverId));
}

function startScheduledBatchRead(serverId: string): Promise<void> {
	const read = ++generation;
	const request = Promise.resolve()
		.then(() => rpcClient.config.getUpdateBatch({ serverId }))
		.then(
			(batch) => {
				if (read !== generation || serverId !== currentServerId) return;
				if (inFlight === record) inFlight = null;
				state.set({
					serverId,
					loaded: true,
					loading: false,
					open: batch.open,
					batchId: batch.batchId ?? '',
					window: protoWindow(batch.window),
					applyAtUnix: Number(batch.applyAtUnix ?? 0n),
					idleMinutes: batch.idleMinutes ?? 0,
					revision: Number(batch.revision ?? 0n),
					legacyCron: batch.legacyCron ?? false,
					items: (batch.items ?? []).map((item) => ({
						id: item.id,
						kind: item.kind,
						action: item.action,
						summary: item.summary
					})),
					error: null
				});
			},
			(error) => {
				if (read !== generation || serverId !== currentServerId) return;
				if (inFlight === record) inFlight = null;
				console.error(error);
				state.update((current) => ({
					...current,
					serverId,
					loaded: true,
					loading: false,
					error: error instanceof Error ? error.message : 'Failed to read scheduled changes'
				}));
			}
		);

	// Publish only after registering the request. Svelte subscribers run
	// synchronously, so a subscriber may ask for the same current read while
	// this one is still in flight.
	const record = { serverId, generation: read, promise: request };
	inFlight = record;
	state.update((current) =>
		current.serverId === serverId
			? { ...current, loading: true, error: null }
			: { ...emptyState(serverId), loading: true }
	);
	return request;
}

/** Load the current server's batch, sharing an overlapping read. */
export function loadScheduledBatch(serverId: string): Promise<void> {
	if (!serverId) {
		resetScheduledBatch();
		return Promise.resolve();
	}
	moveToServer(serverId);
	if (inFlight && inFlight.serverId === serverId && inFlight.generation === generation) {
		return inFlight.promise;
	}
	return startScheduledBatchRead(serverId);
}

/** Start a fresh authoritative read, including after a mutation. */
export function refreshScheduledBatch(serverId: string): Promise<void> {
	if (!serverId) {
		resetScheduledBatch();
		return Promise.resolve();
	}
	moveToServer(serverId);
	return startScheduledBatchRead(serverId);
}

/**
 * Change the apply window of the open batch. The expected batch id and revision
 * come from the read that the operator reviewed; a stale one is refused by the
 * backend instead of silently overwriting or retargeting a replacement batch.
 */
export async function rescheduleScheduledBatch(
	serverId: string,
	draft: ScheduleWindowDraft,
	expectedBatchId: string,
	expectedRevision: number
): Promise<void> {
	try {
		await rpcClient.config.updateServerConfig(
			{
				serverId,
				updates: {},
				updateBatchWindow: true,
				window: protoWindowFor(draft),
				applyAtUnix: draft.choice === 'at_time' ? BigInt(draft.applyAtUnix) : 0n,
				idleMinutes: draft.choice === 'idle' ? draft.idleMinutes : 0,
				expectedBatchId,
				expectedBatchRevision: BigInt(expectedRevision || 0)
			},
			// The edit dialog shows the refusal inline; a silent RPC would
			// otherwise duplicate the same message as a toast.
			silentCallOptions
		);
	} finally {
		// A refusal must leave the authoritative window on screen too.
		await refreshScheduledBatch(serverId).catch(() => {});
	}
}
