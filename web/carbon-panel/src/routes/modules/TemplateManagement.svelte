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
		CarbonSelect,
		CarbonInlineLoading,
		CarbonConfirm
	} from '$lib/components/carbon';
	import DynamicIcon from '$lib/components/ui/DynamicIcon.svelte';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { toast } from 'svelte-sonner';
	import type { ModuleTemplate } from '$lib/proto/carbonpanel/v1/module_pb';
	import { ModuleTemplateType } from '$lib/proto/carbonpanel/v1/module_pb';
	import { Plus, Trash2, Settings, RefreshCw, Layers } from '@lucide/svelte';
	import ModuleTemplateCreateDialog from '$lib/components/server-ui/ModuleTemplateCreateDialog.svelte';
	import { onMount } from 'svelte';
	import { SvelteSet } from 'svelte/reactivity';

	interface Props {
		demoMode?: boolean;
	}
	let { demoMode = isPublicDemoSession() }: Props = $props();
	const CREATE_TEMPLATE_REFUSAL = 'Creating module templates is not available in the public demo.';

	let templates = $state<ModuleTemplate[]>([]);
	let loading = $state(true);

	// Dialog state
	let createDialogOpen = $state(false);
	let editDialogOpen = $state(false);
	let selectedTemplate = $state<ModuleTemplate | null>(null);

	onMount(() => {
		loadTemplates();
	});

	async function loadTemplates(silent = false) {
		try {
			if (!silent) loading = true;
			const response = await rpcClient.module.listModuleTemplates({});
			templates = response.templates;
		} catch (error) {
			if (!silent && !wasRpcErrorToasted(error)) toast.error('Failed to load module templates');
		} finally {
			if (!silent) loading = false;
		}
	}

	let pendingDelete = $state<ModuleTemplate | null>(null);
	let confirmOpen = $state(false);

	async function handleDeleteTemplate(template: ModuleTemplate) {
		pendingDelete = template;
		confirmOpen = true;
	}

	async function confirmDeleteTemplate() {
		const template = pendingDelete;
		if (!template) return;
		try {
			await rpcClient.module.deleteModuleTemplate({ id: template.id });
			toast.success(`Template "${template.name}" deleted`);
			await loadTemplates(true);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					`Failed to delete template: ${error instanceof Error ? error.message : 'Unknown error'}`
				);
			}
		} finally {
			pendingDelete = null;
		}
	}

	function openEditDialog(template: ModuleTemplate) {
		selectedTemplate = template;
		editDialogOpen = true;
	}

	let categories = $derived.by(() => {
		const cats = new SvelteSet<string>();
		templates.forEach((t) => {
			if (t.category) cats.add(t.category);
		});
		return Array.from(cats).sort();
	});

	let selectedCategory = $state<string>('');

	let filteredTemplates = $derived.by(() => {
		if (!selectedCategory) return templates;
		return templates.filter((t) => t.category === selectedCategory);
	});
</script>

<div class="space-y-4 rounded-none font-sans text-foreground">
	{#snippet templateToolbar()}
		<div class="flex flex-wrap items-center gap-2">
			<div class="w-36">
				<CarbonSelect bind:value={selectedCategory}>
					<option value="">All Categories</option>
					{#each categories as cat (cat)}
						<option value={cat}>{cat}</option>
					{/each}
				</CarbonSelect>
			</div>

			<CarbonButton
				kind="tertiary"
				size="sm"
				class="rounded-none"
				onclick={() => loadTemplates()}
				disabled={loading}
				title="Refresh templates"
			>
				<RefreshCw class={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
				Refresh
			</CarbonButton>

			{#if demoMode}
				<p class="font-sans text-xs text-muted-foreground" data-demo-create-template-refusal>
					{CREATE_TEMPLATE_REFUSAL}
				</p>
			{:else}
				<CarbonButton
					kind="primary"
					size="sm"
					class="rounded-none"
					onclick={() => (createDialogOpen = true)}
				>
					<Plus class="h-4 w-4" />
					Create Template
				</CarbonButton>
			{/if}
		</div>
	{/snippet}

	{#snippet templateHeader()}
		<tr>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
				Template Name
			</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Type</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Category</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
				Docker Image
			</th>
			<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
				Description
			</th>
			<th scope="col" class="px-4 py-3 text-right text-xs font-semibold tracking-wider uppercase">
				Actions
			</th>
		</tr>
	{/snippet}

	<CarbonDataTable
		title="Module Templates"
		description="Blueprints for provisioning containerized services, monitoring sidecars, and proxies"
		toolbar={templateToolbar}
		header={templateHeader}
		class="rounded-none"
	>
		{#if loading && templates.length === 0}
			<tr>
				<td colspan="6" class="py-16 text-center">
					<div class="flex items-center justify-center">
						<CarbonInlineLoading description="Loading templates..." />
					</div>
				</td>
			</tr>
		{:else if filteredTemplates.length === 0}
			<tr>
				<td colspan="6" class="py-16 text-center text-muted-foreground">
					<Layers class="mx-auto mb-3 h-10 w-10 text-muted-foreground" />
					<p class="text-sm font-semibold text-foreground">No module templates found</p>
					<p class="mt-1 text-xs text-muted-foreground">
						{demoMode ? CREATE_TEMPLATE_REFUSAL : 'Create a custom module blueprint.'}
					</p>
					{#if !demoMode}
						<div class="mt-4">
							<CarbonButton
								size="sm"
								class="rounded-none"
								onclick={() => (createDialogOpen = true)}
							>
								<Plus class="h-4 w-4" />
								Create Template
							</CarbonButton>
						</div>
					{/if}
				</td>
			</tr>
		{:else}
			{#each filteredTemplates as template (template.name)}
				<tr class="transition-colors hover:bg-accent">
					<td class="max-w-[240px] px-4 py-3 font-medium whitespace-nowrap text-foreground">
						<div class="flex items-center gap-2.5">
							<div
								class="flex h-7 w-7 shrink-0 items-center justify-center rounded-none border border-border bg-background text-accent-text"
							>
								<DynamicIcon
									name={template.icon}
									class="h-4 w-4 text-accent-text"
									fallback="Package"
								/>
							</div>
							<span class="min-w-0 flex-1 truncate text-sm font-semibold" title={template.name}>
								{template.name}
							</span>
						</div>
					</td>

					<td class="px-4 py-3 whitespace-nowrap">
						{#if template.type === ModuleTemplateType.BUILTIN}
							<CarbonTag type="blue" size="sm">Built-in</CarbonTag>
						{:else}
							<CarbonTag type="purple" size="sm">Custom</CarbonTag>
						{/if}
					</td>

					<td class="max-w-[160px] truncate px-4 py-3 whitespace-nowrap">
						{#if template.category}
							<CarbonTag type="gray" size="sm">{template.category}</CarbonTag>
						{:else}
							<span class="font-mono text-xs text-muted-foreground">-</span>
						{/if}
					</td>

					<td
						class="max-w-[180px] truncate px-4 py-3 font-mono text-xs text-muted-foreground"
						title={template.dockerImage}
					>
						{template.dockerImage}
					</td>

					<td
						class="max-w-[240px] truncate px-4 py-3 text-xs text-muted-foreground"
						title={template.description}
					>
						{template.description || 'No description provided'}
					</td>

					<td class="px-4 py-3 text-right whitespace-nowrap">
						<div class="flex items-center justify-end gap-1 whitespace-nowrap">
							{#if template.type === ModuleTemplateType.CUSTOM}
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-muted-foreground hover:text-foreground"
									onclick={() => openEditDialog(template)}
									title="Edit template"
									aria-label="Edit template"
								>
									<Settings class="h-3.5 w-3.5" />
								</CarbonButton>
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-destructive-text hover:bg-destructive/20"
									onclick={() => handleDeleteTemplate(template)}
									title="Delete template"
									aria-label="Delete template"
								>
									<Trash2 class="h-3.5 w-3.5" />
								</CarbonButton>
							{:else}
								<CarbonTag type="gray" size="sm">Read-only</CarbonTag>
							{/if}
						</div>
					</td>
				</tr>
			{/each}
		{/if}
	</CarbonDataTable>
</div>

<ModuleTemplateCreateDialog
	bind:open={createDialogOpen}
	mode="create"
	onSuccess={() => loadTemplates(true)}
/>

{#if selectedTemplate}
	<ModuleTemplateCreateDialog
		bind:open={editDialogOpen}
		mode="edit"
		template={selectedTemplate}
		onSuccess={() => loadTemplates(true)}
	/>
{/if}
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete template?"
	message="This cannot be undone and will not affect existing instances."
	confirmLabel="Delete Template"
	danger
	onconfirm={confirmDeleteTemplate}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
