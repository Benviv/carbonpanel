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
	import { Button } from '$lib/components/ui/button';
	import { Card, CardContent } from '$lib/components/ui/card';
	import { Badge } from '$lib/components/ui/badge';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonErrorState,
		CarbonSpinner,
		CarbonTag
	} from '$lib/components/carbon';
	import ServerTabPanel from '$lib/components/server-ui/ServerTabPanel.svelte';
	import { rpcClient, silentCallOptions, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { PANEL_TRANSPORT_KIND } from '$lib/api/panel-transport';
	import { toast } from 'svelte-sonner';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { Module, ModuleTemplate } from '$lib/proto/carbonpanel/v1/module_pb';
	import { ModuleStatus } from '$lib/proto/carbonpanel/v1/module_pb';
	import {
		moduleIdentityFromRecord,
		moduleStatusLabel
	} from '$lib/features/modules/module-identity';
	import { getEventTypeLabel } from '$lib/utils/events';
	import {
		Loader2,
		Plus,
		Play,
		Square,
		RotateCw,
		Settings,
		Trash2,
		Terminal,
		Cpu,
		ExternalLink,
		Package,
		RefreshCw,
		Puzzle,
		Link,
		Zap,
		Info
	} from '@lucide/svelte';
	import ModuleDialog from './ModuleDialog.svelte';
	import ModuleLogsDialog from './ModuleLogsDialog.svelte';
	import ModuleTemplateCreateDialog from './ModuleTemplateCreateDialog.svelte';

	interface Props {
		server: Server;
		active?: boolean;
	}

	let { server, active = false }: Props = $props();

	let modules = $state<Module[]>([]);
	let templates = $state<ModuleTemplate[]>([]);
	let loading = $state(true);
	let loadError = $state('');
	let actionLoading = $state<string | null>(null);
	// Public demo modules are seeded read-back rows; lifecycle controls and
	// template edits remain typed Unavailable.
	const readOnly = (PANEL_TRANSPORT_KIND as string) === 'public-demo';
	let aliasValues = $state<Record<string, Record<string, string>>>({});

	// Dialog state
	let createDialogOpen = $state(false);
	let editDialogOpen = $state(false);
	let logsDialogOpen = $state(false);
	let templateCreateDialogOpen = $state(false);
	let selectedModule = $state<Module | null>(null);

	let hasLoaded = false;
	let previousServerId = $state(server.id);
	let pollingInterval: ReturnType<typeof setInterval> | null = null;
	// Only the newest listing for the still-selected server may touch the view.
	// A slow failure for the previous server must not set loadError after a
	// switch or clear the new server's loading state.
	let requestNumber = 0;
	// The non-silent request that owns the full-tab spinner. A silent poll can
	// become the newest request while a non-silent load is in flight; without
	// recording ownership here the silenced load would skip its `finally` and
	// strand `loading` on top of the fresher rows.
	let loadingRequest = 0;

	function releaseLoading(request: number) {
		if (loadingRequest !== request) return;
		loadingRequest = 0;
		loading = false;
	}

	// Reset state when server changes
	$effect(() => {
		if (server.id !== previousServerId) {
			previousServerId = server.id;
			requestNumber += 1;
			loadingRequest = 0;
			modules = [];
			templates = [];
			aliasValues = {};
			loading = true;
			loadError = '';
			hasLoaded = false;
			if (pollingInterval) {
				clearInterval(pollingInterval);
				pollingInterval = null;
			}
		}
	});

	$effect(() => {
		if (active && !hasLoaded) {
			hasLoaded = true;
			loadModules();
			loadTemplates();
			// Start polling
			pollingInterval = setInterval(() => loadModules(true), 5000);
		} else if (!active && pollingInterval) {
			clearInterval(pollingInterval);
			pollingInterval = null;
		}

		return () => {
			if (pollingInterval) {
				clearInterval(pollingInterval);
				pollingInterval = null;
			}
		};
	});

	async function loadModules(silent = false) {
		const serverId = server.id;
		const request = ++requestNumber;
		const isCurrent = () => request === requestNumber && server.id === serverId;
		try {
			if (!silent) {
				loadingRequest = request;
				loading = true;
				loadError = '';
			}
			const response = await rpcClient.module.listModules(
				{ serverId },
				silent ? silentCallOptions : undefined
			);
			if (!isCurrent()) return;
			modules = response.modules;
			modules.forEach((m) => loadAliases(m.id));
			// A current silent result is the freshest data for this view: release
			// the spinner even if the superseded non-silent load never returns.
			if (silent && loadingRequest !== 0) releaseLoading(loadingRequest);
		} catch (error) {
			if (!silent && isCurrent()) {
				loadError = error instanceof Error ? error.message : 'Failed to load modules';
				if (!wasRpcErrorToasted(error)) toast.error('Failed to load modules');
			}
		} finally {
			// Ownership, not recency, ends the spinner: a stale non-silent load
			// must release it when no newer non-silent load has claimed it.
			if (!silent) releaseLoading(request);
		}
	}

	async function loadTemplates() {
		try {
			const response = await rpcClient.module.listModuleTemplates({});
			templates = response.templates;
		} catch (error) {
			if (!wasRpcErrorToasted(error)) toast.error('Failed to load module templates');
		}
	}

	async function loadAliases(moduleId: string) {
		const serverId = server.id;
		try {
			const response = await rpcClient.module.getResolvedAliases(
				{ serverId, moduleId },
				silentCallOptions
			);
			if (server.id !== serverId) return;
			aliasValues = { ...aliasValues, [moduleId]: response.aliases };
		} catch {
			/* ignore */
		}
	}

	function resolve(input: string, moduleId: string): string {
		const vals = aliasValues[moduleId] ?? {};
		return input.replace(/\{\{[^}]+\}\}/g, (match) => vals[match] ?? match);
	}

	async function handleStartModule(module: Module) {
		actionLoading = module.id;
		try {
			await rpcClient.module.startModule({ id: module.id });
			toast.success(`Starting ${module.name}...`);
			await loadModules();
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
			await loadModules();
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
			await loadModules();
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
			await loadModules();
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

	function getStatusBadgeVariant(
		status: ModuleStatus
	): 'default' | 'secondary' | 'destructive' | 'outline' {
		switch (status) {
			case ModuleStatus.RUNNING:
				return 'default';
			case ModuleStatus.STARTING:
			case ModuleStatus.STOPPING:
			case ModuleStatus.CREATING:
				return 'secondary';
			case ModuleStatus.ERROR:
				return 'destructive';
			default:
				return 'outline';
		}
	}

	function getDependencyName(moduleId: string): string {
		const dep = modules.find((m) => m.id === moduleId);
		return dep?.name || moduleId.slice(0, 8);
	}

	function hasAdvancedConfig(module: Module): boolean {
		return (
			(module.dependencies?.length ?? 0) > 0 ||
			(module.eventHooks?.length ?? 0) > 0 ||
			Object.keys(module.metadata ?? {}).length > 0
		);
	}

	function handleModuleCreated() {
		loadModules();
		// Poll more frequently after creation to catch status transitions
		setTimeout(() => loadModules(true), 1000);
		setTimeout(() => loadModules(true), 3000);
	}

	function handleModuleUpdated() {
		loadModules();
	}

	function handleTemplateCreated() {
		loadTemplates();
	}
</script>

<ServerTabPanel title="Server Modules" description="Companion services attached to this server">
	{#snippet actions()}
		{#if readOnly}
			<CarbonTag type="gray" size="sm">Read-only demo</CarbonTag>
		{/if}
		<CarbonButton
			kind="ghost"
			size="sm"
			iconOnly
			onclick={() => loadModules()}
			disabled={loading}
			aria-label="Refresh modules"
		>
			{#if loading}
				<Loader2 class="h-4 w-4 animate-spin" />
			{:else}
				<RefreshCw class="h-4 w-4" />
			{/if}
		</CarbonButton>
		{#if !readOnly}
			<CarbonButton kind="secondary" size="sm" onclick={() => (templateCreateDialogOpen = true)}>
				<Puzzle class="h-4 w-4" />
				Create Template
			</CarbonButton>
			<CarbonButton
				kind="primary"
				size="sm"
				onclick={() => (createDialogOpen = true)}
				disabled={templates.length === 0}
			>
				<Plus class="h-4 w-4" />
				Add Module
			</CarbonButton>
		{/if}
	{/snippet}
	<div class="min-h-0 flex-1 overflow-auto p-4">
		{#if loading}
			<div class="flex items-center justify-center py-8">
				<CarbonSpinner size="md" label="Loading" description="Loading modules..." />
			</div>
		{:else if loadError}
			<div class="p-6">
				<CarbonErrorState
					title="Couldn't load modules"
					message={loadError}
					retryLabel="Retry"
					onretry={() => loadModules()}
				/>
			</div>
		{:else if modules.length === 0}
			<div class="flex flex-col items-center justify-center py-12 text-muted-foreground">
				<Package class="mb-4 h-12 w-12" />
				<p>No modules attached to this server</p>
				{#if readOnly}
					<p class="mt-2 text-sm">No seeded demo modules exist for this server.</p>
				{:else}
					<p class="mt-2 text-sm">Add a module to extend server functionality</p>
					{#if templates.length > 0}
						<Button class="mt-4" onclick={() => (createDialogOpen = true)}>
							<Plus class="mr-2 h-4 w-4" />
							Add Module
						</Button>
					{:else}
						<p class="mt-4 text-xs text-muted-foreground/60">No module templates available</p>
					{/if}
				{/if}
			</div>
		{:else}
			<div class="grid grid-cols-1 gap-4 lg:grid-cols-2">
				{#each modules as module (module.id)}
					{@const isLoading = actionLoading === module.id}
					{@const identity = moduleIdentityFromRecord(module)}
					<Card
						class="group relative overflow-hidden border shadow-sm transition-all hover:shadow-md"
					>
						<div
							class="absolute top-0 right-0 left-0 h-1 {module.status === ModuleStatus.RUNNING
								? 'bg-green-500'
								: module.status === ModuleStatus.ERROR
									? 'bg-red-500'
									: 'bg-gray-300'}"
						></div>
						<CardContent class="p-4">
							<div class="mb-3 flex items-start justify-between">
								<div class="min-w-0 flex-1">
									<div class="mb-1 flex items-center gap-2">
										<h3 class="truncate font-semibold">{module.name}</h3>
										<Badge variant={getStatusBadgeVariant(identity.status)} class="text-xs">
											{moduleStatusLabel(identity.status)}
										</Badge>
									</div>
									{#if identity.shortContainerId}
										<p
											class="mb-1 font-mono text-[11px] text-muted-foreground"
											title={identity.containerId}
											data-testid="module-container-id"
										>
											{identity.shortContainerId}
										</p>
									{/if}
									<p class="truncate text-sm text-muted-foreground">
										{module.templateName}{#if module.createdByUsername}
											<span class="ml-2 text-muted-foreground/60">
												by {module.createdByUsername}
											</span>
										{/if}
									</p>
								</div>
								<div class="ml-2 flex items-center gap-1">
									{#if readOnly}
										<CarbonTag type="gray" size="sm">Seeded</CarbonTag>
									{:else if module.status === ModuleStatus.STOPPED}
										<Button
											size="icon"
											variant="ghost"
											onclick={() => handleStartModule(module)}
											disabled={isLoading}
											title="Start module"
											aria-label="Start module"
											class="h-8 w-8"
										>
											{#if isLoading}
												<Loader2 class="h-4 w-4 animate-spin" />
											{:else}
												<Play class="h-4 w-4 text-green-500" />
											{/if}
										</Button>
									{:else if module.status === ModuleStatus.RUNNING}
										<Button
											size="icon"
											variant="ghost"
											onclick={() => handleStopModule(module)}
											disabled={isLoading}
											title="Stop module"
											aria-label="Stop module"
											class="h-8 w-8"
										>
											{#if isLoading}
												<Loader2 class="h-4 w-4 animate-spin" />
											{:else}
												<Square class="h-4 w-4 text-red-500" />
											{/if}
										</Button>
										<Button
											size="icon"
											variant="ghost"
											onclick={() => handleRestartModule(module)}
											disabled={isLoading}
											title="Restart module"
											aria-label="Restart module"
											class="h-8 w-8"
										>
											<RotateCw class="h-4 w-4" />
										</Button>
									{:else if module.status === ModuleStatus.STARTING || module.status === ModuleStatus.STOPPING || module.status === ModuleStatus.CREATING}
										<Button
											size="icon"
											variant="ghost"
											disabled
											class="h-8 w-8"
											aria-label="Module updating"
										>
											<Loader2 class="h-4 w-4 animate-spin" />
										</Button>
									{:else if module.status === ModuleStatus.ERROR}
										<Button
											size="icon"
											variant="ghost"
											onclick={() => handleStartModule(module)}
											disabled={isLoading}
											title="Start module"
											aria-label="Start module"
											class="h-8 w-8"
										>
											{#if isLoading}
												<Loader2 class="h-4 w-4 animate-spin" />
											{:else}
												<Play class="h-4 w-4 text-green-500" />
											{/if}
										</Button>
									{/if}
								</div>
							</div>

							<div class="mb-3 space-y-1 text-xs">
								{#if module.ports?.length}
									<div class="flex flex-wrap gap-1.5">
										{#each module.ports as port (port.name)}
											<Badge variant="outline" class="px-1.5 py-0 font-mono text-xs">
												{port.name || 'Port'}: {port.hostPort || '?'}→{port.containerPort}/{(
													port.protocol || 'tcp'
												).toUpperCase()}
											</Badge>
										{/each}
									</div>
								{:else}
									<span class="text-muted-foreground">No ports</span>
								{/if}
								{#if module.status === ModuleStatus.RUNNING && module.memoryUsage > 0}
									<div class="flex items-center gap-3 text-muted-foreground">
										<span>
											<Cpu class="mr-1 inline h-3 w-3" />{module.memoryUsage.toFixed(0)} MB
										</span>
										<span>CPU: {module.cpuPercent.toFixed(1)}%</span>
									</div>
								{/if}
							</div>

							{#if module.accessUrls?.length}
								<div class="mb-3 space-y-1">
									{#each module.accessUrls as url (url)}
										{@const resolved = resolve(url, module.id)}
										<div class="flex items-center gap-2 rounded bg-muted/50 p-2">
											<ExternalLink class="h-3 w-3 shrink-0 text-muted-foreground" />
											<!-- eslint-disable svelte/no-navigation-without-resolve -- external URL -->
											<a
												href={resolved}
												target="_blank"
												rel="noopener noreferrer"
												class="truncate font-mono text-xs text-primary hover:underline"
											>
												{resolved}
											</a>
											<!-- eslint-enable svelte/no-navigation-without-resolve -->
										</div>
									{/each}
								</div>
							{/if}

							<!-- Advanced Configuration Summary -->
							{#if hasAdvancedConfig(module)}
								<div class="mb-3 space-y-1.5 text-xs">
									{#if module.dependencies && module.dependencies.length > 0}
										<div class="flex items-center gap-1.5 text-muted-foreground">
											<Link class="h-3 w-3" />
											<span>Depends on:</span>
											<span class="text-foreground">
												{module.dependencies.map((d) => getDependencyName(d.moduleId)).join(', ')}
											</span>
										</div>
									{/if}
									{#if module.eventHooks && module.eventHooks.length > 0}
										<div class="flex items-center gap-1.5 text-muted-foreground">
											<Zap class="h-3 w-3" />
											<span>
												{module.eventHooks.length} hook{module.eventHooks.length > 1 ? 's' : ''}
											</span>
											<span class="text-muted-foreground/60">
												({module.eventHooks.map((h) => getEventTypeLabel(h.event)).join(', ')})
											</span>
										</div>
									{/if}
									{#if module.metadata && Object.keys(module.metadata).length > 0}
										<div class="space-y-0.5">
											{#each Object.entries(module.metadata) as [key, value] (key)}
												<div class="flex items-center gap-1.5 text-muted-foreground">
													<Info class="h-3 w-3 shrink-0" />
													<span class="font-medium">{key}:</span>
													<span class="truncate text-foreground">{resolve(value, module.id)}</span>
												</div>
											{/each}
										</div>
									{/if}
								</div>
							{/if}

							<div class="flex items-center justify-between border-t pt-2">
								<div class="flex items-center gap-1">
									{#if module.autoStart}
										<Badge variant="secondary" class="px-1.5 py-0 text-xs">Auto-start</Badge>
									{/if}
									{#if module.followServerLifecycle}
										<Badge variant="secondary" class="px-1.5 py-0 text-xs">Follows server</Badge>
									{/if}
									{#if module.detached}
										<Badge variant="secondary" class="px-1.5 py-0 text-xs">Detached</Badge>
									{/if}
								</div>
								<div class="flex items-center gap-1">
									{#if !readOnly}
										<Button
											size="icon"
											variant="ghost"
											onclick={() => openLogsDialog(module)}
											title="View logs"
											class="h-7 w-7"
										>
											<Terminal class="h-3.5 w-3.5" />
										</Button>
										<Button
											size="icon"
											variant="ghost"
											onclick={() => openEditDialog(module)}
											title="Edit module"
											class="h-7 w-7"
										>
											<Settings class="h-3.5 w-3.5" />
										</Button>
										<Button
											size="icon"
											variant="ghost"
											onclick={() => handleDeleteModule(module)}
											disabled={isLoading}
											title="Delete module"
											class="h-7 w-7 text-destructive hover:text-destructive"
										>
											<Trash2 class="h-3.5 w-3.5" />
										</Button>
									{/if}
								</div>
							</div>
						</CardContent>
					</Card>
				{/each}
			</div>
		{/if}
	</div>
</ServerTabPanel>

<ModuleDialog
	bind:open={createDialogOpen}
	mode="create"
	{server}
	{templates}
	onSuccess={handleModuleCreated}
	onTemplateDeleted={loadTemplates}
/>

{#if selectedModule}
	<ModuleDialog
		bind:open={editDialogOpen}
		mode="edit"
		module={selectedModule}
		onSuccess={handleModuleUpdated}
	/>

	<ModuleLogsDialog bind:open={logsDialogOpen} module={selectedModule} />
{/if}

<ModuleTemplateCreateDialog
	bind:open={templateCreateDialogOpen}
	onSuccess={handleTemplateCreated}
/>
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
