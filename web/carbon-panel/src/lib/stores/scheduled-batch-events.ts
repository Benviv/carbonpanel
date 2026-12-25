// SPDX-License-Identifier: MPL-2.0

/**
 * Local invalidation seam for the shared scheduled-batch view.
 *
 * The public demo emits this after a lifecycle action publishes or closes a
 * reviewed batch, so the scheduled-update card and configuration form re-read
 * the authoritative state without a route remount. The ordinary build never
 * emits; subscribers keep their explicit loads and no behavior changes.
 */

export type ScheduledBatchChangeListener = (serverId: string) => void;

const listeners = new Set<ScheduledBatchChangeListener>();

export function subscribeScheduledBatchChanges(listener: ScheduledBatchChangeListener): () => void {
	listeners.add(listener);
	return () => listeners.delete(listener);
}

export function notifyScheduledBatchChanged(serverId: string): void {
	for (const listener of [...listeners]) {
		try {
			listener(serverId);
		} catch {
			// One stale view must not break the lifecycle result or other views.
		}
	}
}
