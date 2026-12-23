<!--
SPDX-License-Identifier: MIT AND MPL-2.0
This file includes DiscoPanel material under the MIT License,
Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
and still applies to that inherited material.
Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
If a copy of the MPL was not distributed with this file, You can obtain
one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import {
		CarbonButton,
		CarbonDataTable,
		CarbonTag,
		CarbonInlineLoading,
		CarbonConfirm,
		CarbonErrorState
	} from '$lib/components/carbon';
	import { rpcClient, silentCallOptions, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { toast } from 'svelte-sonner';
	import type { Module } from '$lib/proto/carbonpanel/v1/module_pb';
	import { ModuleStatus } from '$lib/proto/carbonpanel/v1/module_pb';
	import {
		moduleIdentityFromRecord,
		moduleStatusLabel
	} from '$lib/features/modules/module-identity';
	import {
		Loader2,
		Play,
		Square,
		RotateCw,
		Settings,
		Trash2,
		Terminal,
		Server,
		Package,
		RefreshCw
	} from '@lucide/svelte';
	import ModuleDialog from '$lib/components/server-ui/ModuleDialog.svelte';
	import ModuleLogsDialog from '$lib/components/server-ui/ModuleLogsDialog.svelte';
	import { onMount, onDestroy } from 'svelte';

	let modules = $state<Module[]>([]);
	let loading = $state(true);
	let loadError = $state<string | null>(null);
	let actionLoading = $state<string | null>(null);

	// Dialog state
	let editDialogOpen = $state(false);
	let logsDialogOpen = $state(false);
	let selectedModule = $state<Module | null>(null);

	let pollingInterval: ReturnType<typeof setInterval> | null = null;

	onMount(() => {
		loadModules();
		pollingInterval = setInterval(() => loadModules(true), 5000);
	});

	onDestroy(() => {
		if (pollingInterval) {
			clearInterval(pollingInterval);
		}
	});

	async function loadModules(silent = false) {
		try {
			if (!silent) {
				loading = true;
				loadError = null;
			}
			const response = await rpcClient.module.listModules(
				{},
				silent ? silentCallOptions : undefined
			);
			modules = response.modules;
		} catch (err) {
			if (!silent) {
				loadError = err instanceof Error ? err.message : 'Failed to load modules';
				// The RPC interceptor already toasted non-silent failures.
				if (!wasRpcErrorToasted(err)) {
					toast.error('Failed to load modules');
				}
			}
		} finally {
			if (!silent) loading = false;
		}
	}

	async function handleStartModule(module: Module) {
		actionLoading = module.id;
		try {
			await rpcClient.module.startModule({ id: module.id });
			toast.success(`Starting ${module.name}...`);
			await loadModules(true);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					`Failed to start module: ${error instanceof Error ? error.message : 'Unknown error'}`
				);
			}
		} finally {
			actionLoading = null;
		}
	}

	async function handleStopModule(module: Module) {
		actionLoading = module.id;
		try {
			await rpcClient.module.stopModule({ id: module.id });
			toast.success(`Stopping ${module.name}...`);
			await loadModules(true);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					`Failed to stop module: ${error instanceof Error ? error.message : 'Unknown error'}`
				);
			}
		} finally {
			actionLoading = null;
		}
	}

	async function handleRestartModule(module: Module) {
		actionLoading = module.id;
		try {
			await rpcClient.module.restartModule({ id: module.id });
			toast.success(`Restarting ${module.name}...`);
			await loadModules(true);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					`Failed to restart module: ${error instanceof Error ? error.message : 'Unknown error'}`
				);
			}
		} finally {
			actionLoading = null;
		}
	}

	let pendingDelete = $state<Module | null>(null);
	let confirmOpen = $state(false);

	async function handleDeleteModule(module: Module) {
		pendingDelete = module;
		confirmOpen = true;
	}

	async function confirmDeleteModule() {
		const module = pendingDelete;
		if (!module) return;
		actionLoading = module.id;
		try {
			await rpcClient.module.deleteModule({ id: module.id });
			toast.success(`Module "${module.name}" deleted`);
			await loadModules(true);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					`Failed to delete module: ${error instanceof Error ? error.message : 'Unknown error'}`
				);
			}
		} finally {
			actionLoading = null;
			pendingDelete = null;
		}
	}

	function openEditDialog(module: Module) {
		selectedModule = module;
		editDialogOpen = true;
	}

	function openLogsDialog(module: Module) {
		selectedModule = module;
		logsDialogOpen = true;
	}

	function getStatusTagType(status: ModuleStatus): 'green' | 'blue' | 'red' | 'gray' {
		switch (status) {
			case ModuleStatus.RUNNING:
				return 'green';
			case ModuleStatus.STARTING:
			case ModuleStatus.STOPPING:
			case ModuleStatus.CREATING:
				return 'blue';
			case ModuleStatus.ERROR:
				return 'red';
			default:
				return 'gray';
		}
	}
</script>

<div class="space-y-4 rounded-none font-sans text-foreground">
	{#snippet activeToolbar()}
		<CarbonButton
			kind="tertiary"
			size="sm"
			class="rounded-none"
			onclick={() => loadModules()}
			disabled={loading}
			title="Refresh active modules"
		>
			<RefreshCw class={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
			Refresh
		</CarbonButton>
	{/snippet}

	{#snippet activeHeader()}
		<tr>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
				Module / Server
			</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Template</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Status</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Memory</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">CPU</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
				Auto-Start
			</th>
			<th scope="col" class="px-4 py-3 text-right text-xs font-semibold tracking-wider uppercase">
				Actions
			</th>
		</tr>
	{/snippet}

	<CarbonDataTable
		title="Active Instances"
		description="Sidecar modules and containerized services running across all servers"
		toolbar={activeToolbar}
		header={activeHeader}
		class="rounded-none"
	>
		{#if loadError && modules.length === 0}
			<tr>
				<td colspan="7" class="p-4">
					<CarbonErrorState
						title="Failed to load modules"
						message={loadError}
						onretry={() => loadModules()}
					/>
				</td>
			</tr>
		{:else if loading && modules.length === 0}
			<tr>
				<td colspan="7" class="py-16 text-center">
					<div class="flex items-center justify-center">
						<CarbonInlineLoading description="Loading active modules..." />
					</div>
				</td>
			</tr>
		{:else if modules.length === 0}
			<tr>
				<td colspan="7" class="py-16 text-center text-muted-foreground">
					<Package class="mx-auto mb-3 h-10 w-10 text-muted-foreground" />
					<p class="text-sm font-semibold text-foreground">No active module instances</p>
					<p class="mt-1 text-xs text-muted-foreground">
						Attach modules to a Minecraft server to provision sidecar containers.
					</p>
				</td>
			</tr>
		{:else}
			{#each modules as module (module.id)}
				{@const isLoading = actionLoading === module.id}
				{@const identity = moduleIdentityFromRecord(module)}
				<tr class="transition-colors hover:bg-accent">
					<td class="max-w-[240px] px-4 py-3">
						<div class="space-y-0.5">
							<div class="flex items-center gap-2 text-sm font-semibold text-foreground">
								<span class="min-w-0 flex-1 truncate" title={module.name}>{module.name}</span>
							</div>
							<div class="flex items-center gap-1.5 font-mono text-xs text-muted-foreground">
								<Server class="h-3 w-3 shrink-0 text-accent-text" />
								<span class="min-w-0 flex-1 truncate" title={module.serverName || module.serverId}>
									{module.serverName || module.serverId}
								</span>
							</div>
						</div>
					</td>

					<td
						class="max-w-[180px] truncate px-4 py-3 font-mono text-xs whitespace-nowrap text-muted-foreground"
						title={module.templateName}
					>
						{module.templateName}
					</td>

					<td class="px-4 py-3 whitespace-nowrap">
						<div class="space-y-1">
							<CarbonTag type={getStatusTagType(identity.status)} size="sm">
								{moduleStatusLabel(identity.status)}
							</CarbonTag>
							{#if identity.shortContainerId}
								<div
									class="font-mono text-[11px] text-muted-foreground"
									title={identity.containerId}
									data-testid="module-container-id"
								>
									{identity.shortContainerId}
								</div>
							{/if}
						</div>
					</td>

					<td class="px-4 py-3 font-mono text-xs whitespace-nowrap text-muted-foreground">
						{#if module.status === ModuleStatus.RUNNING && module.memoryUsage > 0}
							{module.memoryUsage.toFixed(0)} MB
						{:else}
							-
						{/if}
					</td>

					<td class="px-4 py-3 font-mono text-xs whitespace-nowrap text-muted-foreground">
						{#if module.status === ModuleStatus.RUNNING}
							{module.cpuPercent.toFixed(1)}%
						{:else}
							-
						{/if}
					</td>

					<td class="px-4 py-3 whitespace-nowrap">
						{#if module.autoStart}
							<CarbonTag type="blue" size="sm">Enabled</CarbonTag>
						{:else}
							<span class="font-mono text-xs text-muted-foreground">Disabled</span>
						{/if}
					</td>

					<td class="px-4 py-3 text-right whitespace-nowrap">
						<div class="flex items-center justify-end gap-1 whitespace-nowrap">
							<!-- Start / Stop / Restart Control -->
							{#if module.status === ModuleStatus.STOPPED}
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-success hover:bg-success/20"
									onclick={() => handleStartModule(module)}
									disabled={isLoading}
									title="Start module"
									aria-label="Start module"
								>
									{#if isLoading}
										<Loader2 class="h-3.5 w-3.5 animate-spin" />
									{:else}
										<Play class="h-3.5 w-3.5" />
									{/if}
								</CarbonButton>
							{:else if module.status === ModuleStatus.RUNNING}
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-destructive hover:bg-destructive/20"
									onclick={() => handleStopModule(module)}
									disabled={isLoading}
									title="Stop module"
									aria-label="Stop module"
								>
									{#if isLoading}
										<Loader2 class="h-3.5 w-3.5 animate-spin" />
									{:else}
										<Square class="h-3.5 w-3.5" />
									{/if}
								</CarbonButton>
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-muted-foreground hover:text-foreground"
									onclick={() => handleRestartModule(module)}
									disabled={isLoading}
									title="Restart module"
									aria-label="Restart module"
								>
									<RotateCw class="h-3.5 w-3.5" />
								</CarbonButton>
							{:else if module.status === ModuleStatus.STARTING || module.status === ModuleStatus.STOPPING || module.status === ModuleStatus.CREATING}
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									disabled
									class="rounded-none"
									aria-label="Module status loading"
								>
									<Loader2 class="h-3.5 w-3.5 animate-spin text-accent-text" />
								</CarbonButton>
							{:else if module.status === ModuleStatus.ERROR}
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-success hover:bg-success/20"
									onclick={() => handleStartModule(module)}
									disabled={isLoading}
									title="Retry start"
									aria-label="Retry start"
								>
									{#if isLoading}
										<Loader2 class="h-3.5 w-3.5 animate-spin" />
									{:else}
										<Play class="h-3.5 w-3.5" />
									{/if}
								</CarbonButton>
							{/if}

							<!-- Logs -->
							<CarbonButton
								kind="ghost"
								size="sm"
								iconOnly
								class="rounded-none text-muted-foreground hover:text-foreground"
								onclick={() => openLogsDialog(module)}
								title="View logs"
								aria-label="View logs"
							>
								<Terminal class="h-3.5 w-3.5" />
							</CarbonButton>

							<!-- Edit -->
							<CarbonButton
								kind="ghost"
								size="sm"
								iconOnly
								class="rounded-none text-muted-foreground hover:text-foreground"
								onclick={() => openEditDialog(module)}
								title="Edit module"
								aria-label="Edit module"
							>
								<Settings class="h-3.5 w-3.5" />
							</CarbonButton>

							<!-- Delete -->
							<CarbonButton
								kind="ghost"
								size="sm"
								iconOnly
								class="rounded-none text-destructive hover:bg-destructive/20"
								onclick={() => handleDeleteModule(module)}
								disabled={isLoading}
								title="Delete module"
								aria-label="Delete module"
							>
								<Trash2 class="h-3.5 w-3.5" />
							</CarbonButton>
						</div>
					</td>
				</tr>
			{/each}
		{/if}
	</CarbonDataTable>
</div>

{#if selectedModule}
	<ModuleDialog
		bind:open={editDialogOpen}
		mode="edit"
		module={selectedModule}
		onSuccess={() => loadModules(true)}
	/>

	<ModuleLogsDialog bind:open={logsDialogOpen} module={selectedModule} />
{/if}
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete module?"
	message="This will stop and remove the container and all module data."
	confirmLabel="Delete Module"
	danger
	onconfirm={confirmDeleteModule}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
