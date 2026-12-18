<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount, tick } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { CalendarClock, Clock3, RefreshCcw, TriangleAlert } from '@lucide/svelte';
	import { CarbonButton, CarbonTag, CarbonTile } from '$lib/components/carbon';
	import ScheduleChangesDialog from '$lib/components/ScheduleChangesDialog.svelte';
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { inlineRpcMessage } from '$lib/api/rpc-error';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { subscribeScheduledBatchChanges } from '$lib/stores/scheduled-batch-events';
	import {
		loadScheduledBatch,
		refreshScheduledBatch,
		rescheduleScheduledBatch,
		scheduledBatch
	} from '$lib/stores/scheduled-batch';
	import {
		draftFromStoredWindow,
		scheduleWindowDetail,
		scheduleWindowHeadline,
		type ScheduleWindowDraft
	} from '$lib/features/servers/schedule-window';

	interface Props {
		serverId: string;
		/** Visible dashboard control that takes focus when the card disappears. */
		restoreFocusFallback?: HTMLElement | null;
	}

	let { serverId, restoreFocusFallback = null }: Props = $props();

	const kindLabels: Record<string, string> = {
		config: 'Configuration',
		mod: 'Mod',
		datapack: 'Datapack',
		file: 'File',
		modpack: 'Modpack',
		routing: 'Routing',
		module: 'Module',
		// OSS-510 stages ServerRuntimePatch fields (name and engine values) as
		// one typed runtime item; only Next restart can publish it.
		runtime: 'Runtime'
	};

	let batch = $derived($scheduledBatch);
	let active = $derived(batch.serverId === serverId && batch.open);
	let batchLoading = $derived(batch.serverId === serverId && batch.loading);
	let batchError = $derived(batch.serverId === serverId && batch.loaded && !!batch.error);
	let items = $derived(active ? batch.items : []);
	let legacyCron = $derived(active && batch.legacyCron);
	/**
	 * A reviewed batch that contains an OSS-510 runtime item (name or engine
	 * fields) can only publish on Next restart. Lock its window editor so a
	 * review cannot retarget it to idle/at_time.
	 */
	let nextRestartOnly = $derived(
		items.some((item) => item.kind === 'runtime' || item.kind === 'routing')
	);
	let reviewItems = $derived(
		items.map((item) => ({
			id: item.id,
			label: kindLabels[item.kind] ?? item.kind ?? 'Change',
			summary: item.summary
		}))
	);
	let currentWindow = $derived(
		draftFromStoredWindow(batch.window, batch.applyAtUnix, batch.idleMinutes)
	);
	let headline = $derived(legacyCron ? 'Legacy cron' : scheduleWindowHeadline(currentWindow));
	let detail = $derived(
		legacyCron
			? 'This batch uses an independent legacy cron trigger. Review or delete it before changing the window.'
			: scheduleWindowDetail(currentWindow)
	);

	let editOpen = $state(false);
	/** The Review trigger that opened the dialog, checked again on close. */
	let reviewTrigger = $state<HTMLElement | null>(null);

	function isFocusable(element: HTMLElement | null): boolean {
		return (
			!!element &&
			element.isConnected &&
			!(element as HTMLButtonElement).disabled &&
			element.getAttribute('aria-hidden') !== 'true' &&
			!element.closest('[hidden],[inert]')
		);
	}

	onMount(() => {
		void loadScheduledBatch(serverId);
		if (!isPublicDemoSession()) return;
		return subscribeScheduledBatchChanges((changedServerId) => {
			if (changedServerId === serverId) void loadScheduledBatch(serverId);
		});
	});

	let previousServerId = '';
	$effect(() => {
		if (serverId === previousServerId) return;
		previousServerId = serverId;
		void loadScheduledBatch(serverId);
	});

	/**
	 * Remove one staged item, or the whole batch with an empty id. The reviewed
	 * batch identity travels with the request, so a replacement batch is never
	 * silently retargeted. The dialog shows the thrown message inline.
	 */
	async function removeItem(itemId: string) {
		try {
			await rpcClient.config.discardUpdateBatch({
				serverId,
				itemId,
				expectedBatchId: batch.batchId,
				expectedBatchRevision: BigInt(batch.revision)
			});
			await refreshScheduledBatch(serverId);
			toast.success(itemId ? 'Scheduled change removed' : 'Scheduled batch deleted');
		} catch (error) {
			const message = inlineRpcMessage(
				error,
				itemId ? 'Failed to remove the scheduled change' : 'Failed to delete the scheduled batch'
			);
			if (!wasRpcErrorToasted(error)) toast.error(message);
			console.error(error);
			// A stale refusal must never leave the reviewed batch on screen as if
			// it still existed. Show the replacement (or empty state) instead.
			await refreshScheduledBatch(serverId).catch(() => {});
			throw new Error(message, { cause: error });
		}
	}

	function removeBatch() {
		return removeItem('');
	}

	async function saveSchedule(window: ScheduleWindowDraft) {
		try {
			// Defense in depth: the dialog hides the other choices, but a runtime
			// batch must never be retargeted even if a caller submits one.
			if (nextRestartOnly && window.choice !== 'next_restart') {
				throw new Error('Runtime and routing changes can only apply on the next restart.');
			}
			await rescheduleScheduledBatch(serverId, window, batch.batchId, batch.revision);
			toast.success('Schedule updated');
		} catch (error) {
			const message = inlineRpcMessage(error, 'The schedule could not be updated');
			if (!wasRpcErrorToasted(error)) toast.error(message);
			throw new Error(message, { cause: error });
		}
	}

	async function handleEditClose() {
		editOpen = false;
		// The Review trigger can disappear even while the batch is still open:
		// removing the last item hides the card, and a read error swaps the card
		// to its error branch. Test the trigger itself instead of the batch state
		// so either path lands on a visible dashboard heading, not the body.
		await tick();
		if (!isFocusable(reviewTrigger)) restoreFocusFallback?.focus();
	}
</script>

{#if batchError}
	<CarbonTile class="scheduled-error" data-testid="scheduled-error" data-schedule-card>
		<div class="scheduled-error-head">
			<span class="scheduled-error-icon" aria-hidden="true">
				<TriangleAlert size={18} strokeWidth={1.5} />
			</span>
			<div class="min-w-0">
				<h2 class="scheduled-card-title">Scheduled update</h2>
				<p role="alert" class="scheduled-error-copy" data-testid="scheduled-error-copy">
					Could not read the scheduled changes. {batch.error}
				</p>
			</div>
		</div>
		<CarbonButton
			kind="secondary"
			size="sm"
			class="scheduled-error-retry"
			onclick={() => void loadScheduledBatch(serverId)}
		>
			<RefreshCcw class="h-3.5 w-3.5" aria-hidden="true" />
			Retry
		</CarbonButton>
	</CarbonTile>
{:else if active}
	<CarbonTile
		class="scheduled-update-card !border-warning/50"
		data-testid="scheduled-changes"
		data-schedule-card
		aria-labelledby="scheduled-update-heading"
	>
		<div class="scheduled-card-head">
			<div class="scheduled-card-title-row">
				<span class="scheduled-card-icon" aria-hidden="true">
					<CalendarClock size={18} strokeWidth={1.5} />
				</span>
				<div class="min-w-0">
					<h2 id="scheduled-update-heading" class="scheduled-card-title">Scheduled update</h2>
					<p class="scheduled-card-count" data-testid="scheduled-count">
						{items.length}
						{items.length === 1 ? 'change' : 'changes'} waiting. The live server is unchanged.
					</p>
				</div>
			</div>
			{#if legacyCron}
				<CarbonTag type="gray" size="sm">Legacy cron</CarbonTag>
			{:else}
				<CarbonTag type="blue" size="sm">Staged</CarbonTag>
			{/if}
		</div>

		<div class="scheduled-window">
			<p class="scheduled-window-label">
				<Clock3 class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
				<span>{legacyCron ? 'Legacy window' : 'Apply window'}</span>
			</p>
			<p class="scheduled-window-fact" data-testid="scheduled-window">{headline}</p>
			<p class="scheduled-window-detail">{detail}</p>
		</div>

		<div class="scheduled-card-actions">
			<CarbonButton
				kind="secondary"
				size="sm"
				class="scheduled-review-action"
				onclick={(event: MouseEvent) => {
					if (event.currentTarget instanceof HTMLElement) reviewTrigger = event.currentTarget;
					editOpen = true;
				}}
				disabled={batchLoading}
				aria-haspopup="dialog"
			>
				Review schedule
			</CarbonButton>
		</div>
	</CarbonTile>
{/if}

<!-- The editor is outside the card conditional: removing the last item closes
     the batch and hides the card, but the open dialog must survive to announce
     the empty result before focus moves to the visible dashboard heading. -->
<ScheduleChangesDialog
	bind:open={editOpen}
	mode="edit"
	items={reviewItems}
	itemCount={items.length}
	legacy={legacyCron}
	{nextRestartOnly}
	batchId={batch.batchId}
	initial={currentWindow}
	onremove={removeItem}
	onremovebatch={removeBatch}
	onsubmit={saveSchedule}
	onclose={handleEditClose}
/>

<style>
	:global(.scheduled-update-card) {
		display: flex;
		flex-direction: column;
		gap: 0;
		min-width: 0;
		padding: 0;
		height: 100%;
	}
	.scheduled-card-head {
		display: flex;
		flex-wrap: wrap;
		align-items: flex-start;
		justify-content: space-between;
		gap: 10px;
		padding: 16px;
		border-bottom: 1px solid var(--border);
	}
	.scheduled-card-title-row {
		display: flex;
		align-items: flex-start;
		gap: 10px;
		min-width: 0;
	}
	.scheduled-card-icon {
		display: grid;
		place-items: center;
		flex: 0 0 auto;
		width: 30px;
		height: 32px;
		background: var(--card);
		color: var(--accent-text);
	}
	.scheduled-card-title {
		margin: 0;
		font-size: 0.875rem;
		font-weight: 600;
		line-height: 1.3;
		color: var(--foreground);
	}
	.scheduled-card-count {
		margin: 3px 0 0;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--muted-foreground);
	}
	.scheduled-window {
		flex: 1;
		min-width: 0;
		padding: 14px 16px;
		background: var(--card);
		border-bottom: 1px solid var(--border);
	}
	.scheduled-window-label {
		display: flex;
		align-items: center;
		gap: 6px;
		margin: 0;
		font: 10px/1.5 var(--carbon-font-mono);
		letter-spacing: 0.02em;
		text-transform: uppercase;
		color: var(--muted-foreground);
	}
	.scheduled-window-fact {
		margin: 6px 0 0;
		font-size: 1.0625rem;
		font-weight: 600;
		line-height: 1.35;
		color: var(--foreground);
		overflow-wrap: anywhere;
	}
	.scheduled-window-detail {
		margin: 5px 0 0;
		font-size: 0.75rem;
		line-height: 1.55;
		color: var(--muted-foreground);
		overflow-wrap: anywhere;
	}
	.scheduled-card-actions {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 8px;
		padding: 12px 16px;
	}
	:global(.scheduled-review-action) {
		margin-left: auto;
	}
	:global(.scheduled-error) {
		display: flex;
		flex-direction: column;
		gap: 10px;
		min-width: 0;
		padding: 14px 16px;
		border-left: 2px solid var(--destructive);
	}
	.scheduled-error-head {
		display: flex;
		align-items: flex-start;
		gap: 10px;
		min-width: 0;
	}
	.scheduled-error-icon {
		display: grid;
		place-items: center;
		flex: 0 0 auto;
		width: 30px;
		height: 32px;
		color: var(--destructive-text);
	}
	.scheduled-error-copy {
		margin: 3px 0 0;
		min-width: 0;
		overflow-wrap: anywhere;
		font-size: 0.8125rem;
		color: var(--destructive-text);
	}
	:global(.scheduled-error-retry) {
		align-self: flex-start;
	}
	@media (max-width: 30rem) {
		.scheduled-card-head,
		.scheduled-window,
		.scheduled-card-actions {
			padding-inline: 12px;
		}
		:global(.scheduled-review-action) {
			margin-left: 0;
			width: 100%;
			justify-content: center;
		}
	}
</style>
