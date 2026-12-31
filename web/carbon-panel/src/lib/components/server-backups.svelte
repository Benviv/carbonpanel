<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import {
		ListBackupsRequestSchema,
		CreateBackupRequestSchema,
		DeleteBackupRequestSchema,
		RestoreBackupRequestSchema,
		SetBackupLockedRequestSchema,
		type BackupRecord
	} from '$lib/proto/carbonpanel/v1/backup_pb';
	import { toast } from 'svelte-sonner';
	import { formatTimestamp } from '$lib/utils/format-time';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonErrorState,
		CarbonSpinner,
		CarbonTag
	} from '$lib/components/carbon';
	import { PANEL_TRANSPORT_KIND } from '$lib/api/panel-transport';
	import ServerTabPanel from '$lib/components/server-ui/ServerTabPanel.svelte';

	interface Props {
		server: Server;
		active?: boolean;
		/** Explicit override for embedding and tests; defaults to the transport kind. */
		readOnly?: boolean;
	}

	let { server, active = false, readOnly: readOnlyOverride }: Props = $props();
	// The public demo exposes a seeded read-back list only. Create, restore,
	// delete and lock remain typed Unavailable, so the controls stay hidden.
	const readOnly = readOnlyOverride ?? (PANEL_TRANSPORT_KIND as string) === 'public-demo';

	let backups = $state<BackupRecord[]>([]);
	let loading = $state(false);
	let loadError = $state<string | null>(null);
	let acting = $state<string | null>(null);
	// A response for the previous server must not replace the new server's list,
	// set its error state or terminate its loading indicator.
	let requestNumber = 0;
	let previousServerId = server.id;

	let pendingDelete = $state<BackupRecord | null>(null);
	let deleteConfirmOpen = $state(false);

	let pendingRestore = $state<BackupRecord | null>(null);
	let restoreConfirmOpen = $state(false);

	async function loadBackups() {
		const serverId = server.id;
		const requestToken = ++requestNumber;
		const isCurrent = () => requestToken === requestNumber && server.id === serverId;
		loading = true;
		loadError = null;
		try {
			const request = create(ListBackupsRequestSchema, { serverId, limit: 100 });
			const response = await rpcClient.backup.listBackups(request);
			if (!isCurrent()) return;
			backups = response.backups;
		} catch (error) {
			if (!isCurrent()) return;
			loadError = error instanceof Error ? error.message : 'Failed to load backups';
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					'Failed to load backups: ' + (error instanceof Error ? error.message : 'Unknown error')
				);
			}
		} finally {
			if (isCurrent()) loading = false;
		}
	}

	function promptDelete(backup: BackupRecord) {
		pendingDelete = backup;
		deleteConfirmOpen = true;
	}

	async function confirmDelete() {
		if (!pendingDelete) return;
		const id = pendingDelete.id;
		pendingDelete = null;
		await deleteBackup(id);
	}

	async function deleteBackup(id: string) {
		const serverId = server.id;
		acting = `delete:${id}`;
		try {
			await rpcClient.backup.deleteBackup(create(DeleteBackupRequestSchema, { id }));
			toast.success('Backup deleted');
			await loadBackups();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					'Failed to delete backup: ' + (error instanceof Error ? error.message : 'Unknown error')
				);
			}
			if (server.id === serverId) await loadBackups();
		} finally {
			acting = null;
		}
	}

	function promptRestore(backup: BackupRecord) {
		pendingRestore = backup;
		restoreConfirmOpen = true;
	}

	async function confirmRestore() {
		if (!pendingRestore) return;
		const id = pendingRestore.id;
		pendingRestore = null;
		await restoreBackup(id);
	}

	async function restoreBackup(id: string) {
		acting = `restore:${id}`;
		try {
			const response = await rpcClient.backup.restoreBackup(
				create(RestoreBackupRequestSchema, { id })
			);
			toast.success(response.message || 'Backup restored');
			await loadBackups();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					'Failed to restore backup: ' + (error instanceof Error ? error.message : 'Unknown error')
				);
			}
		} finally {
			acting = null;
		}
	}

	async function createBackupNow() {
		acting = 'create';
		try {
			const response = await rpcClient.backup.createBackup(
				create(CreateBackupRequestSchema, { serverId: server.id })
			);
			toast.success(response.message || 'Backup created');
			await loadBackups();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					'Failed to create backup: ' + (error instanceof Error ? error.message : 'Unknown error')
				);
			}
		} finally {
			acting = null;
		}
	}

	async function toggleLock(id: string, locked: boolean) {
		acting = `lock:${id}`;
		try {
			await rpcClient.backup.setBackupLocked(create(SetBackupLockedRequestSchema, { id, locked }));
			toast.success(locked ? 'Backup locked' : 'Backup unlocked');
			await loadBackups();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					'Failed to update lock: ' + (error instanceof Error ? error.message : 'Unknown error')
				);
			}
		} finally {
			acting = null;
		}
	}

	function formatBytes(n: bigint | number): string {
		const bytes = Number(n);
		if (bytes < 1024) return `${bytes} B`;
		const units = ['KB', 'MB', 'GB'];
		let v = bytes / 1024;
		let u = 0;
		while (v >= 1024 && u < units.length - 1) {
			v /= 1024;
			u++;
		}
		return `${v.toFixed(1)} ${units[u]}`;
	}

	$effect(() => {
		if (server.id !== previousServerId) {
			previousServerId = server.id;
			requestNumber += 1;
			backups = [];
			loadError = null;
			loading = active;
		}
		if (active) {
			loadBackups();
		}
	});
</script>

<ServerTabPanel
	title="Backups"
	description={readOnly
		? 'Seeded backup records in a read-only demo. Restore, lock and backup actions are unavailable.'
		: 'Scheduled and on-demand archives with restore and sticky locks'}
>
	{#snippet actions()}
		{#if readOnly}
			<CarbonTag type="gray" size="sm">Read-only demo</CarbonTag>
		{:else}
			<CarbonButton
				kind="primary"
				size="sm"
				onclick={createBackupNow}
				disabled={acting !== null || loading}
			>
				{acting === 'create' ? 'Backing up…' : 'Back up now'}
			</CarbonButton>
		{/if}
		<CarbonButton kind="secondary" size="sm" onclick={loadBackups} disabled={loading}>
			{loading ? 'Loading…' : 'Refresh'}
		</CarbonButton>
	{/snippet}

	<div class="min-h-0 flex-1 overflow-auto px-6 pb-6">
		{#if loadError && backups.length === 0}
			<CarbonErrorState title="Failed to load backups" message={loadError} onretry={loadBackups} />
		{:else if loading}
			<div class="flex items-center justify-center py-8">
				<CarbonSpinner size="md" label="Loading" description="Loading backups…" />
			</div>
		{:else if backups.length === 0}
			<p class="py-8 text-center font-mono text-xs text-muted-foreground">
				{#if readOnly}
					No seeded backups exist for this demo server.
				{:else}
					No backups yet. Back up now or create a scheduled backup task.
				{/if}
			</p>
		{/if}
		<!-- Keep the confirmation's focus target alive while its refresh hides the table. -->
		{#if backups.length > 0 && (!loading || deleteConfirmOpen)}
			<div
				class="overflow-x-auto"
				hidden={loading}
				tabindex={readOnly ? 0 : undefined}
				role={readOnly ? 'region' : undefined}
				aria-label={readOnly ? 'Seeded backups; scroll horizontally for every column' : undefined}
			>
				<table class="w-full text-xs {readOnly ? 'min-w-[36rem]' : ''}" aria-label="Server backups">
					<thead>
						<tr class="border-b border-border text-left text-muted-foreground">
							<th scope="col" class="py-2 pr-4 font-medium">Name</th>
							<th scope="col" class="py-2 pr-4 font-medium">Created</th>
							<th scope="col" class="py-2 pr-4 font-medium">Size</th>
							<th scope="col" class="py-2 pr-4 font-medium">Status</th>
							<th scope="col" class="py-2 font-medium">Actions</th>
						</tr>
					</thead>
					<tbody>
						{#each backups as backup (backup.id)}
							<tr class="border-b border-border font-mono text-foreground">
								<td class="max-w-[220px] truncate py-2 pr-4" title={backup.name}>
									{backup.name}{#if backup.locked}
										<span class="ml-2 border border-warning/50 px-1 text-xs text-warning-text">
											LOCKED
										</span>
									{/if}
								</td>
								<td class="py-2 pr-4 whitespace-nowrap">{formatTimestamp(backup.createdAt)}</td>
								<td class="py-2 pr-4">{formatBytes(backup.sizeBytes)}</td>
								<td class="py-2 pr-4">{backup.status}</td>
								<td class="flex flex-wrap gap-2 py-2">
									{#if readOnly}
										<span class="text-muted-foreground">Seeded archive</span>
									{:else}
										<button
											type="button"
											class="h-7 rounded-none bg-secondary px-3 text-foreground transition-colors hover:bg-[var(--button-secondary-hover)] disabled:opacity-50"
											disabled={acting !== null || backup.status === 'deleting'}
											onclick={() => promptRestore(backup)}
										>
											{acting === `restore:${backup.id}` ? '…' : 'Restore'}
										</button>
										<button
											type="button"
											class="h-7 rounded-none bg-secondary px-3 text-foreground transition-colors hover:bg-[var(--button-secondary-hover)] disabled:opacity-50"
											disabled={acting !== null || backup.status === 'deleting'}
											onclick={() => toggleLock(backup.id, !backup.locked)}
										>
											{acting === `lock:${backup.id}` ? '…' : backup.locked ? 'Unlock' : 'Lock'}
										</button>
										<button
											type="button"
											class="h-7 rounded-none bg-secondary px-3 whitespace-nowrap text-foreground transition-colors hover:bg-[var(--button-secondary-hover)] disabled:opacity-50"
											disabled={acting !== null || backup.locked}
											onclick={() => promptDelete(backup)}
										>
											{acting === `delete:${backup.id}`
												? '…'
												: backup.status === 'deleting'
													? 'Retry delete'
													: 'Delete'}
										</button>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		{/if}
	</div>
</ServerTabPanel>

<CarbonConfirm
	bind:open={restoreConfirmOpen}
	title="Restore backup?"
	message="Restoring overwrites server data with this archive. The server container will be stopped and restarted if it was running."
	confirmLabel="Restore backup"
	danger
	onconfirm={confirmRestore}
	onclose={() => (pendingRestore = null)}
>
	{#snippet details()}
		{#if pendingRestore}{pendingRestore.name}{/if}
	{/snippet}
</CarbonConfirm>

<CarbonConfirm
	bind:open={deleteConfirmOpen}
	title="Delete backup?"
	message="The backup archive will be permanently deleted. This cannot be undone."
	confirmLabel="Delete backup"
	danger
	onconfirm={confirmDelete}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
