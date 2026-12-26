<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { resolve } from '$app/paths';
	import {
		CarbonButton,
		CarbonTile,
		CarbonTag,
		CarbonSearch,
		CarbonSelect,
		CarbonModal,
		CarbonTextInput,
		CarbonInlineLoading,
		CarbonConfirm,
		CarbonPageHeader
	} from '$lib/components/carbon';
	import {
		Package,
		Plus,
		Boxes,
		Trash2,
		Copy,
		UploadCloud,
		Loader2,
		Calendar,
		Download,
		ChevronDown
	} from '@lucide/svelte';
	import {
		DropdownMenu,
		DropdownMenuContent,
		DropdownMenuItem,
		DropdownMenuTrigger
	} from '$lib/components/ui/dropdown-menu';
	import { toast } from 'svelte-sonner';
	import { CarbonErrorState } from '$lib/components/carbon';
	import { apiFetch } from '$lib/api/fetch';
	import { apiErrorMessage } from '$lib/api/response-error';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { actionErrorMessage } from '$lib/features/modpacks/studio/action-error';
	import type { PackSummary as ProtoPackSummary } from '$lib/proto/carbonpanel/v1/packwiz_pb';
	import {
		DEFAULT_EXPORT_OPTIONS,
		EXPORT_FORMATS,
		downloadPackExport,
		formatExportLabel,
		type PackExportFormat
	} from '$lib/features/modpacks/studio/export';

	interface PackSummary {
		id: string;
		name: string;
		author: string;
		version: string;
		mc_version: string;
		mod_loader: string;
		loader_version: string;
		mod_count: number;
		updated_at: string;
	}

	let packs = $state<PackSummary[]>([]);
	let loading = $state(true);
	let filterQuery = $state('');

	// Create Dialog State
	let createDialogOpen = $state(false);
	let creating = $state(false);
	let newName = $state('My Custom Pack');
	let newAuthor = $state('Admin');
	let newVersion = $state('1.0.0');
	let newMcVersion = $state('1.20.1');
	let newLoader = $state('fabric');
	let newLoaderVersion = $state('latest');
	let availableLoaderVersions = $state<string[]>(['latest']);
	let loadingLoaderVersions = $state(false);
	let exportingPack = $state<string | null>(null);

	// Import Dialog State
	let importDialogOpen = $state(false);
	let importing = $state(false);
	let importFile = $state<File | null>(null);
	let importFormat = $state<'auto' | 'mrpack' | 'curseforge' | 'packwiz'>('auto');
	let importName = $state('');

	const MC_VERSIONS = [
		'1.21.4',
		'1.21.1',
		'1.20.6',
		'1.20.4',
		'1.20.1',
		'1.19.4',
		'1.19.2',
		'1.18.2',
		'1.16.5',
		'1.12.2'
	];

	async function fetchLoaderVersions(loader: string, mcVer: string) {
		loadingLoaderVersions = true;
		try {
			const res = await apiFetch(
				`/api/v1/packwiz/loaders/${loader.toLowerCase()}/versions?game_version=${mcVer || ''}`
			);
			if (res.ok) {
				const data = await res.json();
				if (data.versions && data.versions.length > 0) {
					availableLoaderVersions = data.versions;
					if (!availableLoaderVersions.includes(newLoaderVersion)) {
						newLoaderVersion = 'latest';
					}
					return;
				}
			}
		} catch (err) {
			console.error('Failed to load loader versions:', err);
		} finally {
			loadingLoaderVersions = false;
		}
		availableLoaderVersions = ['latest'];
		newLoaderVersion = 'latest';
	}

	$effect(() => {
		if (newLoader && newMcVersion) {
			fetchLoaderVersions(newLoader, newMcVersion);
		}
	});

	async function exportPack(packId: string, format: PackExportFormat, packName: string) {
		exportingPack = `${packId}-${format}`;
		try {
			const result = await downloadPackExport(
				packId,
				packName,
				format,
				DEFAULT_EXPORT_OPTIONS,
				apiFetch
			);
			if (result.ok) {
				toast.success(`Exported ${formatExportLabel(format)}`);
			} else {
				throw new Error(result.message);
			}
		} catch (err) {
			console.error('Failed to export modpack:', err);
			toast.error(
				`Export failed: ${(err instanceof Error ? err.message : undefined) || 'Unauthorized or server error'}`
			);
		} finally {
			exportingPack = null;
		}
	}

	let loadError = $state('');

	function mapProtoPackSummary(summary: ProtoPackSummary): PackSummary {
		return {
			id: summary.id,
			name: summary.name,
			author: summary.author,
			version: summary.version,
			mc_version: summary.mcVersion,
			mod_loader: summary.modLoader,
			loader_version: summary.loaderVersion,
			mod_count: summary.modCount,
			updated_at: summary.updatedAt
		};
	}

	async function loadPacks() {
		loading = true;
		loadError = '';
		try {
			const response = await rpcClient.packwiz.listPacks({}, silentCallOptions);
			packs = response.packs.map(mapProtoPackSummary);
		} catch (err) {
			console.error('Failed to load packwiz projects:', err);
			loadError = actionErrorMessage(err, 'Failed to load custom modpack projects');
			toast.error('Failed to load custom modpack projects');
		} finally {
			loading = false;
		}
	}

	async function handleCreatePack() {
		if (!newName.trim()) {
			toast.error('Enter a pack name');
			return;
		}

		creating = true;
		try {
			const res = await apiFetch('/api/v1/packwiz/packs', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({
					name: newName.trim(),
					author: newAuthor.trim(),
					version: newVersion.trim(),
					mc_version: newMcVersion,
					mod_loader: newLoader,
					loader_version: newLoaderVersion.trim() || 'latest'
				})
			});

			if (!res.ok) throw new Error(await apiErrorMessage(res));
			const created = await res.json();
			toast.success(`Created modpack project "${created.name}"`);
			createDialogOpen = false;
			goto(resolve('/modpacks/studio/[id]', { id: created.id }));
		} catch (err) {
			console.error('Failed to create pack:', err);
			toast.error((err instanceof Error ? err.message : undefined) || 'Failed to create pack');
		} finally {
			creating = false;
		}
	}

	async function handleImportPack() {
		if (!importFile) {
			toast.error('Choose a file to import');
			return;
		}

		importing = true;
		try {
			const fd = new FormData();
			fd.append('file', importFile);
			if (importFormat !== 'auto') {
				fd.append('format', importFormat);
			}
			if (importName.trim()) {
				fd.append('name', importName.trim());
			}

			const res = await apiFetch('/api/v1/packwiz/packs/import', {
				method: 'POST',
				body: fd
			});

			if (!res.ok) throw new Error(await apiErrorMessage(res));

			const imported = await res.json();
			toast.success(`Imported "${imported.name}"`);
			importDialogOpen = false;
			importFile = null;
			importName = '';
			await loadPacks();
			goto(resolve('/modpacks/studio/[id]', { id: imported.id }));
		} catch (err) {
			console.error('Import failed:', err);
			toast.error((err instanceof Error ? err.message : undefined) || 'Failed to import modpack');
		} finally {
			importing = false;
		}
	}

	async function clonePack(pack: PackSummary) {
		try {
			const response = await rpcClient.packwiz.clonePack(
				{ packId: pack.id, name: `Copy of ${pack.name}` },
				silentCallOptions
			);
			if (!response.pack) throw new Error('Failed to duplicate pack');
			toast.success(`Duplicated "${pack.name}"`);
			await loadPacks();
			goto(resolve('/modpacks/studio/[id]', { id: response.pack.id }));
		} catch (err) {
			console.error('Clone failed:', err);
			toast.error(actionErrorMessage(err, 'Failed to duplicate pack'));
		}
	}

	let pendingDelete = $state<PackSummary | null>(null);
	let confirmOpen = $state(false);

	async function deletePack(pack: PackSummary) {
		pendingDelete = pack;
		confirmOpen = true;
	}

	async function confirmDeletePack() {
		const pack = pendingDelete;
		if (!pack) return;
		try {
			await rpcClient.packwiz.deletePack({ packId: pack.id }, silentCallOptions);
			toast.success(`Deleted modpack "${pack.name}"`);
			packs = packs.filter((p) => p.id !== pack.id);
		} catch (err) {
			console.error('Failed to delete pack:', err);
			toast.error(actionErrorMessage(err, 'Failed to delete modpack'));
		}
	}

	let filteredPacks = $derived(
		packs.filter((p) => {
			const q = filterQuery.toLowerCase().trim();
			if (!q) return true;
			return (
				p.name.toLowerCase().includes(q) ||
				p.mc_version.toLowerCase().includes(q) ||
				p.mod_loader.toLowerCase().includes(q) ||
				p.author.toLowerCase().includes(q)
			);
		})
	);

	onMount(() => {
		loadPacks();
	});
</script>

<svelte:head>
	<title>Modpack Studio - Carbon Panel</title>
</svelte:head>

<div
	class="h-full flex-1 space-y-6 rounded-none font-sans text-foreground"
	data-testid="showcase-studio-content"
>
	<!-- Top Bar -->
	<CarbonPageHeader
		title="Modpack Studio"
		description="Workspace for custom modpacks: create, import (.mrpack, CurseForge, Packwiz), edit overrides, and deploy."
	>
		{#snippet tag()}
			<CarbonTag type="cyan" size="sm">PACKWIZ ENGINE</CarbonTag>
		{/snippet}
		{#snippet actions()}
			<CarbonButton kind="ghost" size="md" class="whitespace-nowrap" href={resolve('/modpacks')}>
				<Boxes class="h-4 w-4" />
				Browse Modpacks
			</CarbonButton>

			<CarbonButton
				kind="secondary"
				size="md"
				class="whitespace-nowrap"
				onclick={() => (importDialogOpen = true)}
			>
				<UploadCloud class="h-4 w-4" />
				Import Modpack
			</CarbonButton>

			<CarbonButton
				kind="primary"
				size="md"
				class="whitespace-nowrap"
				onclick={() => (createDialogOpen = true)}
			>
				<Plus class="h-4 w-4" />
				Create Modpack
			</CarbonButton>
		{/snippet}
	</CarbonPageHeader>

	<!-- Search & Summary Bar -->
	<div class="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
		<div class="w-full sm:w-72">
			<CarbonSearch
				placeholder="Search modpack projects..."
				bind:value={filterQuery}
				size="sm"
				onkeydown={(e) => e.key === 'Escape' && (filterQuery = '')}
			/>
		</div>
		<p class="font-mono text-xs text-muted-foreground">
			SHOWING {filteredPacks.length} OF {packs.length} PROJECTS
		</p>
	</div>

	<!-- Projects Grid -->
	{#if loading}
		<div class="flex items-center justify-center py-24">
			<CarbonInlineLoading description="Loading modpack projects..." />
		</div>
	{:else if loadError}
		<CarbonErrorState
			title="Failed to load modpack projects"
			message={loadError}
			onretry={loadPacks}
		/>
	{:else if filteredPacks.length === 0}
		<div class="space-y-4 rounded-none border border-dashed border-border bg-card p-16 text-center">
			<div
				class="mx-auto flex h-12 w-12 items-center justify-center rounded-none border border-border bg-background text-accent-text"
			>
				<Boxes class="h-6 w-6" />
			</div>
			<div class="space-y-1">
				<h3 class="text-base font-semibold text-foreground">No Modpack Projects Found</h3>
				<p class="mx-auto max-w-sm text-xs text-muted-foreground">
					Create a custom modpack or import a Modrinth (.mrpack), CurseForge (.zip), or Packwiz
					archive.
				</p>
			</div>
			<div class="flex flex-wrap items-center justify-center gap-3 pt-2">
				<CarbonButton
					kind="secondary"
					size="md"
					class="whitespace-nowrap"
					onclick={() => (importDialogOpen = true)}
				>
					<UploadCloud class="h-4 w-4" />
					Import Modpack
				</CarbonButton>
				<CarbonButton
					kind="primary"
					size="md"
					class="whitespace-nowrap"
					onclick={() => (createDialogOpen = true)}
				>
					<Plus class="h-4 w-4" />
					Create Modpack
				</CarbonButton>
			</div>
		</div>
	{:else}
		<div
			class="motion-stagger-fade grid grid-cols-1 gap-6 lg:grid-cols-2 xl:grid-cols-3 [&>*]:min-w-0"
		>
			{#each filteredPacks as pack (pack.id)}
				<CarbonTile
					class="group flex flex-col justify-between rounded-none border-border p-5 transition-colors hover:border-foreground/30"
				>
					<div class="space-y-3">
						<!-- Tile Header -->
						<div class="flex flex-wrap items-start justify-between gap-3">
							<div class="min-w-0 flex-1 space-y-1">
								<h3 class="truncate text-lg font-semibold">
									<a
										href={resolve('/modpacks/studio/[id]', { id: pack.id })}
										class="text-foreground transition-colors hover:text-accent-text"
									>
										{pack.name}
									</a>
								</h3>
								<p class="truncate text-xs text-muted-foreground">
									v{pack.version} · by {pack.author || 'Admin'}
								</p>
							</div>

							<div class="flex shrink-0 items-center gap-1">
								<CarbonTag type="blue" size="sm">
									{pack.mod_loader}
								</CarbonTag>
								<CarbonTag type="gray" size="sm">
									MC {pack.mc_version}
								</CarbonTag>
							</div>
						</div>

						<!-- Metadata summary -->
						<div
							class="flex items-center justify-between border-y border-border py-2 text-xs text-muted-foreground"
						>
							<span class="flex items-center gap-1.5 font-mono">
								<Package class="h-3.5 w-3.5 text-accent-text" />
								<strong class="text-foreground">{pack.mod_count}</strong>
								{pack.mod_count === 1 ? 'mod' : 'mods'}
							</span>
							<span class="flex items-center gap-1 font-mono text-xs text-muted-foreground">
								<Calendar class="h-3 w-3" />
								{new Date(pack.updated_at).toLocaleDateString()}
							</span>
						</div>
					</div>

					<!-- Tile Footer Actions -->
					<div
						class="mt-4 flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3"
					>
						<div class="flex flex-wrap items-center gap-1">
							<CarbonButton
								kind="ghost"
								size="sm"
								iconOnly
								class="text-muted-foreground hover:text-foreground"
								onclick={() => clonePack(pack)}
								title="Duplicate / Clone modpack"
								aria-label="Duplicate modpack"
							>
								<Copy class="h-3.5 w-3.5" />
							</CarbonButton>
							<CarbonButton
								kind="ghost"
								size="sm"
								iconOnly
								class="text-destructive-text hover:bg-destructive/20"
								onclick={() => deletePack(pack)}
								title="Delete modpack"
								aria-label="Delete modpack"
							>
								<Trash2 class="h-3.5 w-3.5" />
							</CarbonButton>
						</div>

						<div class="flex flex-wrap items-center justify-end gap-1.5">
							<DropdownMenu>
								<DropdownMenuTrigger>
									{#snippet child({ props })}
										<button
											type="button"
											{...props}
											disabled={exportingPack !== null}
											aria-label={`Export ${pack.name}`}
											class="flex h-8 cursor-pointer items-center gap-1.5 rounded-none border border-border bg-transparent px-2 font-sans text-xs text-muted-foreground transition-colors hover:border-input hover:text-foreground disabled:opacity-50"
										>
											<Download class="h-3.5 w-3.5" />
											Export
											<ChevronDown class="h-3 w-3" />
										</button>
									{/snippet}
								</DropdownMenuTrigger>
								<DropdownMenuContent
									align="end"
									class="rounded-none border border-border bg-background p-1 text-foreground"
								>
									{#each EXPORT_FORMATS as f (f.id)}
										<DropdownMenuItem
											class="flex cursor-pointer flex-col items-start gap-0.5 rounded-none px-3 py-2 text-xs text-foreground hover:bg-accent"
											onclick={() => exportPack(pack.id, f.id, pack.name)}
											title={f.hint}
										>
											<span class="font-semibold">{f.label}</span>
											<span class="text-muted-foreground">{f.hint}</span>
										</DropdownMenuItem>
									{/each}
								</DropdownMenuContent>
							</DropdownMenu>

							<CarbonButton
								kind="primary"
								size="sm"
								class="h-8 text-xs"
								onclick={() => goto(resolve('/modpacks/studio/[id]', { id: pack.id }))}
							>
								Open Studio
							</CarbonButton>
						</div>
					</div>
				</CarbonTile>
			{/each}
		</div>
	{/if}
</div>

<!-- Create Dialog with Carbon Design System Fidelity -->
<CarbonModal
	bind:open={createDialogOpen}
	title="Create Modpack"
	description="Create a Packwiz workspace."
	hasFooter={false}
	size="lg"
>
	<div class="space-y-4">
		<CarbonTextInput
			label="Modpack Name *"
			placeholder="e.g. Odyssey SMP"
			bind:value={newName}
			disabled={creating}
		/>

		<div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
			<CarbonTextInput
				label="Author"
				placeholder="Admin"
				bind:value={newAuthor}
				disabled={creating}
			/>
			<CarbonTextInput
				label="Initial Version"
				placeholder="1.0.0"
				bind:value={newVersion}
				disabled={creating}
			/>
		</div>

		<div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
			<CarbonSelect label="Minecraft Version" bind:value={newMcVersion} disabled={creating}>
				{#each MC_VERSIONS as v (v)}
					<option value={v}>{v}</option>
				{/each}
			</CarbonSelect>

			<CarbonSelect label="Mod Loader" bind:value={newLoader} disabled={creating}>
				<option value="fabric">Fabric</option>
				<option value="neoforge">NeoForge</option>
				<option value="forge">Forge</option>
				<option value="quilt">Quilt</option>
			</CarbonSelect>
		</div>

		<CarbonSelect
			label="Loader Version"
			bind:value={newLoaderVersion}
			disabled={creating}
			helperText={loadingLoaderVersions ? 'Fetching compatible loader versions...' : undefined}
		>
			{#each availableLoaderVersions as v (v)}
				<option value={v}>{v}</option>
			{/each}
		</CarbonSelect>

		<div class="flex items-center justify-end gap-3 border-t border-border pt-4">
			<CarbonButton kind="secondary" onclick={() => (createDialogOpen = false)} disabled={creating}>
				Cancel
			</CarbonButton>
			<CarbonButton
				kind="primary"
				onclick={handleCreatePack}
				disabled={creating || !newName.trim()}
			>
				{#if creating}
					<Loader2 class="h-4 w-4 animate-spin" />
					Creating...
				{:else}
					Create Modpack
				{/if}
			</CarbonButton>
		</div>
	</div>
</CarbonModal>

<!-- Import Dialog with Carbon Design System Fidelity -->
<CarbonModal
	bind:open={importDialogOpen}
	title="Import Modpack"
	description="Import a Modrinth (.mrpack), CurseForge (.zip), or Packwiz archive"
	hasFooter={false}
	size="lg"
>
	<div class="space-y-4">
		<div class="space-y-1.5">
			<label class="text-xs font-normal tracking-[0.32px] text-muted-foreground">
				Modpack Archive File (.mrpack or .zip) *
			</label>
			<input
				type="file"
				accept=".mrpack,.zip"
				onchange={(e) => {
					const target = e.target as HTMLInputElement;
					if (target.files && target.files.length > 0) {
						importFile = target.files[0];
						if (!importName && importFile.name) {
							importName = importFile.name.replace(/\.(mrpack|zip)$/i, '');
						}
					}
				}}
				class="w-full rounded-none border border-border bg-card p-2.5 text-xs text-foreground focus:border-primary focus:outline-none"
			/>
		</div>

		<CarbonSelect label="Format Detection" bind:value={importFormat} disabled={importing}>
			<option value="auto">Auto-detect from file</option>
			<option value="mrpack">Modrinth (.mrpack)</option>
			<option value="curseforge">CurseForge (.zip manifest)</option>
			<option value="packwiz">Native Packwiz (.zip)</option>
		</CarbonSelect>

		<CarbonTextInput
			label="Project Name Override (Optional)"
			placeholder="Leave blank to use metadata name"
			bind:value={importName}
			disabled={importing}
		/>

		<div class="flex items-center justify-end gap-3 border-t border-border pt-4">
			<CarbonButton
				kind="secondary"
				onclick={() => (importDialogOpen = false)}
				disabled={importing}
			>
				Cancel
			</CarbonButton>
			<CarbonButton kind="primary" onclick={handleImportPack} disabled={importing || !importFile}>
				{#if importing}
					<Loader2 class="h-4 w-4 animate-spin" />
					Importing...
				{:else}
					Import Modpack
				{/if}
			</CarbonButton>
		</div>
	</div>
</CarbonModal>
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete modpack project?"
	message="The project, overrides, and local metadata are removed. This cannot be undone."
	confirmLabel="Delete Project"
	danger
	onconfirm={confirmDeletePack}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
