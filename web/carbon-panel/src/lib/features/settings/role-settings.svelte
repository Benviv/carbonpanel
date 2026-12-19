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
	import { onMount, tick } from 'svelte';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonDataTable,
		CarbonModal,
		CarbonTag,
		CarbonTextInput,
		CarbonTile
	} from '$lib/components/carbon';
	import { canCreateRoles, canUpdateRoles, canDeleteRoles } from '$lib/stores/auth';

	import { toast } from 'svelte-sonner';
	import {
		Plus,
		Trash2,
		Edit,
		Loader2,
		Check,
		X,
		ShieldAlert,
		KeyRound,
		Shield,
		Target,
		Save
	} from '@lucide/svelte';
	import { create } from '@bufbuild/protobuf';
	import { rpcClient } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import type { Role, Permission } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { ScopeableObject, ResourceActions } from '$lib/proto/carbonpanel/v1/role_pb';
	import {
		CreateRoleRequestSchema,
		DeleteRoleRequestSchema,
		GetPermissionMatrixRequestSchema,
		UpdatePermissionsRequestSchema
	} from '$lib/proto/carbonpanel/v1/role_pb';

	interface Props {
		/** Seeded read-only identities in the public demo; false in production. */
		demoMode?: boolean;
	}

	let { demoMode = isPublicDemoSession() }: Props = $props();

	type PermSection = 'global' | 'scoped';

	let roles = $state<Role[]>([]);
	let resourceActions = $state<ResourceActions[]>([]);
	let permissionMatrix = $state<Record<string, Permission[]>>({});
	let availableObjects = $state<ScopeableObject[]>([]);
	let loading = $state(true);
	let canCreate = $derived($canCreateRoles);
	let canUpdate = $derived($canUpdateRoles);
	let canDelete = $derived($canDeleteRoles);

	let showCreateDialog = $state(false);
	let showPermissionsDialog = $state(false);
	let editingRole = $state<Role | null>(null);
	let editingPermissions = $state<Record<string, boolean>>({});
	let savingPermissions = $state(false);
	let activeSection = $state<PermSection>('global');
	let roleSettingsRoot = $state<HTMLDivElement | null>(null);
	let createDialogTrigger = $state<HTMLElement | null>(null);
	let permissionsDialogTrigger = $state<HTMLElement | null>(null);

	// Scoped permissions state
	let scopedPermissions = $state<
		{ resource: string; action: string; objectId: string; objectName: string }[]
	>([]);
	let scopedResource = $state('');

	let newRoleForm = $state({
		name: '',
		description: '',
		isDefault: false
	});
	let roleNameError = $state('');

	function resetCreateForm() {
		newRoleForm = { name: '', description: '', isDefault: false };
		roleNameError = '';
	}

	function closeCreateDialog() {
		showCreateDialog = false;
		resetCreateForm();
	}

	const navItems: { id: PermSection; label: string; icon: typeof Shield }[] = [
		{ id: 'global', label: 'Global Permissions', icon: Shield },
		{ id: 'scoped', label: 'Scoped Permissions', icon: Target }
	];

	function focusSectionTab(index: number) {
		const item = navItems[index];
		if (!item) return;
		activeSection = item.id;
		tick().then(() => {
			document.getElementById(`role-perm-tab-${item.id}`)?.focus();
		});
	}

	function handleTabKeydown(event: KeyboardEvent, index: number) {
		// The tablist is horizontal below md and vertical from md up, so accept
		// arrow keys on either axis rather than tying behaviour to a viewport.
		const keys = ['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', 'Home', 'End'];
		if (!keys.includes(event.key)) return;
		event.preventDefault();
		let next: number;
		if (event.key === 'ArrowRight' || event.key === 'ArrowDown')
			next = (index + 1) % navItems.length;
		else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp')
			next = (index - 1 + navItems.length) % navItems.length;
		else if (event.key === 'Home') next = 0;
		else next = navItems.length - 1;
		focusSectionTab(next);
	}

	// Native checkboxes expose the mixed state through the DOM property; the
	// action keeps it in sync when the resource's action count changes.
	function setIndeterminate(node: HTMLInputElement, value: boolean) {
		node.indeterminate = value;
		return {
			update(next: boolean) {
				node.indeterminate = next;
			}
		};
	}

	function focusRoleEditTrigger(roleId: string) {
		const buttons = roleSettingsRoot?.querySelectorAll<HTMLElement>('[data-role-edit]') ?? [];
		for (const button of buttons) {
			if (button.dataset.roleEdit === roleId) {
				button.focus();
				return;
			}
		}
		roleSettingsRoot?.querySelector<HTMLElement>('[data-role-create]')?.focus();
	}

	let scopeableResources = $derived([...new Set(availableObjects.map((o) => o.resource))]);

	// Map resource → scope source (e.g., "files" → "servers")
	let scopeSourceMap = $derived.by(() => {
		const map: Record<string, string> = {};
		for (const obj of availableObjects) {
			if (obj.scopeSource && !map[obj.resource]) {
				map[obj.resource] = obj.scopeSource;
			}
		}
		return map;
	});

	let scopedResourceActions = $derived(
		scopedResource
			? (resourceActions.find((ra) => ra.resource === scopedResource)?.actions ?? [])
			: []
	);

	let filteredObjects = $derived(
		scopedResource ? availableObjects.filter((o) => o.resource === scopedResource) : []
	);

	let totalPermCount = $derived(Object.values(editingPermissions).filter(Boolean).length);

	let scopedCount = $derived(scopedPermissions.length);

	let allActions = $derived([...new Set(resourceActions.flatMap((ra) => ra.actions))].sort());

	function hasFullAccess(roleName: string): boolean {
		const perms = permissionMatrix[roleName] || [];
		return perms.some((p) => p.resource === '*' && p.action === '*');
	}

	function formatResourceName(resource: string): string {
		return resource.replace(/_/g, ' ');
	}

	function getResourcePermCount(resource: string): number {
		const ra = resourceActions.find((r) => r.resource === resource);
		if (!ra) return 0;
		return ra.actions.filter((act) => editingPermissions[`${resource}:${act}`]).length;
	}

	async function loadRoles() {
		loading = true;
		try {
			const matrixRequest = create(GetPermissionMatrixRequestSchema, { includeObjects: true });
			const [rolesResponse, matrixResponse] = await Promise.all([
				rpcClient.role.listRoles({}),
				rpcClient.role.getPermissionMatrix(matrixRequest)
			]);
			roles = rolesResponse.roles;
			resourceActions = matrixResponse.resourceActions;
			availableObjects = matrixResponse.availableObjects;

			const matrix: Record<string, Permission[]> = {};
			for (const [roleName, rolePerms] of Object.entries(matrixResponse.rolePermissions)) {
				matrix[roleName] = rolePerms.permissions;
			}
			permissionMatrix = matrix;
		} catch (error: unknown) {
			toast.error('Failed to load roles');
			console.error(error);
		} finally {
			loading = false;
		}
	}

	async function createRole() {
		if (!newRoleForm.name) {
			roleNameError = 'Role name is required';
			toast.error('Role name is required');
			return;
		}
		roleNameError = '';

		try {
			const request = create(CreateRoleRequestSchema, {
				name: newRoleForm.name,
				description: newRoleForm.description,
				isDefault: newRoleForm.isDefault
			});
			await rpcClient.role.createRole(request);

			toast.success('Role created');
			showCreateDialog = false;
			resetCreateForm();
			await loadRoles();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to create role');
		}
	}

	let pendingDelete = $state<Role | null>(null);
	let confirmOpen = $state(false);

	async function deleteRole(role: Role) {
		if (role.isSystem) {
			toast.error('Cannot delete system roles');
			return;
		}
		pendingDelete = role;
		confirmOpen = true;
	}

	async function confirmDeleteRole() {
		const role = pendingDelete;
		if (!role) return;
		try {
			const request = create(DeleteRoleRequestSchema, { id: role.id });
			await rpcClient.role.deleteRole(request);

			toast.success('Role deleted');
			await loadRoles();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to delete role');
		} finally {
			pendingDelete = null;
		}
	}

	function openPermissionsDialog(role: Role) {
		editingRole = role;
		activeSection = 'global';
		scopedResource = '';

		const permMap: Record<string, boolean> = {};
		const scoped: typeof scopedPermissions = [];
		const rolePerms = permissionMatrix[role.name] || [];

		for (const perm of rolePerms) {
			if (perm.resource === '*' && perm.action === '*') {
				for (const ra of resourceActions) {
					for (const act of ra.actions) {
						permMap[`${ra.resource}:${act}`] = true;
					}
				}
			} else if (perm.objectId && perm.objectId !== '*') {
				const obj = availableObjects.find((o) => o.id === perm.objectId);
				scoped.push({
					resource: perm.resource,
					action: perm.action,
					objectId: perm.objectId,
					objectName: obj?.name || perm.objectId
				});
			} else {
				permMap[`${perm.resource}:${perm.action}`] = true;
			}
		}
		editingPermissions = permMap;
		scopedPermissions = scoped;
		showPermissionsDialog = true;
	}

	async function savePermissions() {
		if (!editingRole) return;
		const savedRoleId = editingRole.id;
		savingPermissions = true;

		const permissions: { resource: string; action: string; objectId: string }[] = [];

		for (const [key, enabled] of Object.entries(editingPermissions)) {
			if (enabled) {
				const [resource, action] = key.split(':');
				permissions.push({ resource, action, objectId: '*' });
			}
		}

		for (const sp of scopedPermissions) {
			permissions.push({
				resource: sp.resource,
				action: sp.action,
				objectId: sp.objectId
			});
		}

		try {
			const request = create(UpdatePermissionsRequestSchema, {
				roleName: editingRole.name,
				permissions
			});
			await rpcClient.role.updatePermissions(request);

			toast.success('Permissions updated');
			showPermissionsDialog = false;
			editingRole = null;
			await loadRoles();
			// The refreshed table replaced the trigger that opened the dialog.
			// Return focus to the equivalent edit action rather than <body>.
			await tick();
			focusRoleEditTrigger(savedRoleId);
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to update permissions');
		} finally {
			savingPermissions = false;
		}
	}

	function togglePermission(key: string) {
		editingPermissions = {
			...editingPermissions,
			[key]: !editingPermissions[key]
		};
	}

	function toggleResourceAll(resource: string) {
		const ra = resourceActions.find((r) => r.resource === resource);
		if (!ra) return;
		const allEnabled = ra.actions.every((act) => editingPermissions[`${resource}:${act}`]);
		const updated = { ...editingPermissions };
		for (const act of ra.actions) {
			updated[`${resource}:${act}`] = !allEnabled;
		}
		editingPermissions = updated;
	}

	function isResourceAllChecked(resource: string): boolean {
		const ra = resourceActions.find((r) => r.resource === resource);
		if (!ra) return false;
		return ra.actions.every((act) => editingPermissions[`${resource}:${act}`]);
	}

	function isResourceIndeterminate(resource: string): boolean {
		const ra = resourceActions.find((r) => r.resource === resource);
		if (!ra) return false;
		const checked = ra.actions.filter((act) => editingPermissions[`${resource}:${act}`]).length;
		return checked > 0 && checked < ra.actions.length;
	}

	function isScopedChecked(resource: string, action: string, objectId: string): boolean {
		return scopedPermissions.some(
			(sp) => sp.resource === resource && sp.action === action && sp.objectId === objectId
		);
	}

	function toggleScopedPermission(
		resource: string,
		action: string,
		objectId: string,
		objectName: string
	) {
		const index = scopedPermissions.findIndex(
			(sp) => sp.resource === resource && sp.action === action && sp.objectId === objectId
		);
		if (index >= 0) {
			scopedPermissions = scopedPermissions.filter((_, i) => i !== index);
		} else {
			scopedPermissions = [...scopedPermissions, { resource, action, objectId, objectName }];
		}
	}

	onMount(() => {
		loadRoles();
	});
</script>

<div bind:this={roleSettingsRoot} class="space-y-4">
	{#if demoMode}
		<div
			role="status"
			data-demo-readonly="roles"
			class="flex gap-3 rounded-none border border-border bg-card p-4 text-muted-foreground"
		>
			<Shield class="mt-0.5 h-4 w-4 shrink-0 text-accent-text" />
			<p class="text-xs leading-relaxed">
				Roles and permissions are seeded synthetic demo records. Creating, editing, deleting, or
				reassigning roles is not available in the public demo.
			</p>
		</div>
	{/if}
	<div class="flex items-center justify-between">
		<p class="text-sm text-muted-foreground">
			{#if demoMode}
				Read-only synthetic roles and their permissions
			{:else}
				Manage roles and their permissions
			{/if}
		</p>
		{#if canCreate}
			<CarbonButton
				data-role-create
				disabled={demoMode}
				title={demoMode ? 'Not available in the public demo' : undefined}
				onclick={(event: MouseEvent) => {
					if (demoMode) return;
					createDialogTrigger = event.currentTarget as HTMLElement;
					roleNameError = '';
					showCreateDialog = true;
				}}
			>
				<Plus class="h-4 w-4" />
				Create Role
			</CarbonButton>
		{/if}
	</div>

	{#if loading}
		<CarbonTile class="rounded-none !border-border !bg-card !p-0">
			<div class="flex items-center justify-center px-5 py-16">
				<div class="space-y-3 text-center">
					<Loader2 class="mx-auto h-8 w-8 animate-spin text-accent-text" />
					<div class="text-muted-foreground">Loading roles…</div>
				</div>
			</div>
		</CarbonTile>
	{:else}
		<CarbonDataTable>
			{#snippet header()}
				<tr class="border-b border-border">
					<th
						scope="col"
						class="px-4 py-3 text-left text-xs font-semibold tracking-wider uppercase"
					>
						Name
					</th>
					<th
						scope="col"
						class="px-4 py-3 text-left text-xs font-semibold tracking-wider uppercase"
					>
						Description
					</th>
					<th
						scope="col"
						class="px-4 py-3 text-left text-xs font-semibold tracking-wider uppercase"
					>
						Type
					</th>
					<th
						scope="col"
						class="px-4 py-3 text-left text-xs font-semibold tracking-wider uppercase"
					>
						Default
					</th>
					<th
						scope="col"
						class="px-4 py-3 text-left text-xs font-semibold tracking-wider uppercase"
					>
						Permissions
					</th>
					{#if canDelete}
						<th
							scope="col"
							class="px-4 py-3 text-right text-xs font-semibold tracking-wider uppercase"
						>
							Actions
						</th>
					{/if}
				</tr>
			{/snippet}
			{#each roles as role (role.id)}
				<tr class="border-b border-border last:border-0 hover:bg-secondary">
					<td class="max-w-[160px] px-4 py-3 font-medium whitespace-nowrap">
						<span class="block truncate" title={role.name}>{role.name}</span>
					</td>
					<td class="max-w-[240px] px-4 py-3 whitespace-nowrap text-muted-foreground">
						<span class="block truncate" title={role.description || ''}>
							{role.description || '-'}
						</span>
					</td>
					<td class="px-4 py-3">
						{#if role.isSystem}
							<CarbonTag type="cool-gray" size="sm">System</CarbonTag>
						{:else}
							<CarbonTag type="gray" size="sm">Custom</CarbonTag>
						{/if}
					</td>
					<td class="relative px-4 py-3">
						{#if role.isDefault}
							<Check class="h-4 w-4 text-success-text" />
							<span class="sr-only">Default</span>
						{:else}
							<X class="h-4 w-4 text-muted-foreground" />
							<span class="sr-only">Not default</span>
						{/if}
					</td>
					<td class="px-4 py-3 whitespace-nowrap">
						{#if hasFullAccess(role.name)}
							<CarbonTag type="red" size="sm">Full Access</CarbonTag>
						{:else if canUpdate}
							<CarbonButton
								size="sm"
								kind="tertiary"
								data-role-edit={role.id}
								disabled={demoMode}
								title={demoMode ? 'Not available in the public demo' : undefined}
								onclick={(event: MouseEvent) => {
									if (demoMode) return;
									permissionsDialogTrigger = event.currentTarget as HTMLElement;
									openPermissionsDialog(role);
								}}
							>
								<Edit class="h-3 w-3" />
								Edit ({role.permissions?.length || 0})
							</CarbonButton>
						{:else}
							<span class="text-sm text-muted-foreground">
								{role.permissions?.length || 0} permissions
							</span>
						{/if}
					</td>
					{#if canDelete}
						<td class="px-4 py-3 text-right whitespace-nowrap">
							{#if !role.isSystem}
								<CarbonButton
									size="sm"
									kind="tertiary"
									onclick={() => deleteRole(role)}
									disabled={demoMode}
									aria-label={`Delete role ${role.name}`}
									title={demoMode ? 'Not available in the public demo' : 'Delete role'}
								>
									<Trash2 class="h-4 w-4" />
								</CarbonButton>
							{/if}
						</td>
					{/if}
				</tr>
			{/each}
		</CarbonDataTable>
	{/if}
</div>

<!-- Create Role Dialog -->
<CarbonModal
	bind:open={showCreateDialog}
	title="Create New Role"
	description="Create a custom role with specific permissions."
	restoreFocusTo={createDialogTrigger}
	onclose={closeCreateDialog}
>
	<div class="space-y-4">
		<CarbonTextInput
			id="role-name"
			label="Role Name"
			type="text"
			bind:value={newRoleForm.name}
			placeholder="e.g., moderator"
			error={roleNameError}
			required
			oninput={() => (roleNameError = '')}
		/>
		<CarbonTextInput
			id="role-desc"
			label="Description"
			type="text"
			bind:value={newRoleForm.description}
			placeholder="What this role is for"
		/>
		<div class="flex items-center gap-2">
			<input
				id="role-default"
				type="checkbox"
				class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
				bind:checked={newRoleForm.isDefault}
			/>
			<label for="role-default" class="font-sans text-sm text-foreground">
				Assign to new users by default
			</label>
		</div>
	</div>

	{#snippet footer()}
		<div class="flex w-full items-center justify-end gap-2 p-4">
			<CarbonButton kind="secondary" onclick={closeCreateDialog}>Cancel</CarbonButton>
			<CarbonButton kind="primary" onclick={createRole}>Create role</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>

<!-- Permissions Editor - Full-size Dialog with Sidebar -->
<CarbonModal
	bind:open={showPermissionsDialog}
	title={editingRole ? `Permissions for ${editingRole.name}` : 'Role permissions'}
	description="Edit global and scoped role permissions."
	size="full"
	bare
	restoreFocusTo={permissionsDialogTrigger}
>
	<div class="flex h-full min-h-0 flex-col md:flex-row">
		<!-- Sidebar: full-width compact bar below md, fixed column from md up -->
		<div
			class="flex w-full shrink-0 flex-col border-b bg-muted/30 md:w-64 md:border-r md:border-b-0"
		>
			<!-- Sidebar Header -->
			<div class="border-b p-3 md:p-6">
				<div class="flex items-center gap-3">
					<div
						class="flex h-8 w-8 items-center justify-center rounded-none bg-primary/10 md:h-12 md:w-12"
					>
						<KeyRound class="h-4 w-4 text-accent-text md:h-6 md:w-6" />
					</div>
					<div class="min-w-0 flex-1">
						<h3 class="truncate font-semibold">{editingRole?.name}</h3>
						<p class="mt-0.5 text-xs text-muted-foreground">
							{editingRole?.isSystem ? 'System role' : 'Custom role'}
						</p>
					</div>
				</div>
			</div>

			<!-- Navigation: horizontal below md, vertical list from md up -->
			<div
				role="tablist"
				aria-label="Permission sections"
				class="flex gap-1 overflow-x-auto p-2 md:block md:flex-1 md:space-y-1 md:p-4"
			>
				{#each navItems as item, index (item.id)}
					{@const Icon = item.icon}
					<button
						type="button"
						role="tab"
						id={`role-perm-tab-${item.id}`}
						aria-selected={activeSection === item.id}
						aria-controls={`role-perm-panel-${item.id}`}
						tabindex={activeSection === item.id ? 0 : -1}
						onclick={() => (activeSection = item.id)}
						onkeydown={(event) => handleTabKeydown(event, index)}
						class="focus-ring flex min-w-0 flex-1 items-center justify-center gap-2 rounded-none px-3 py-2 text-left transition-colors md:w-full md:flex-none md:justify-start md:gap-3 md:px-4 md:py-3 {activeSection ===
						item.id
							? 'bg-primary text-primary-foreground'
							: 'text-muted-foreground hover:bg-muted hover:text-foreground'}"
					>
						<Icon class="hidden h-5 w-5 md:block" />
						<span class="min-w-0 truncate font-medium md:flex-1">{item.label}</span>
						{#if item.id === 'global'}
							<span class="text-xs opacity-75">{totalPermCount}</span>
						{:else if item.id === 'scoped'}
							<span class="text-xs opacity-75">{scopedCount}</span>
						{/if}
					</button>
				{/each}
			</div>

			<!-- Sidebar Footer: explanatory copy is desktop-only to keep the matrix reachable on phones -->
			<div class="hidden border-t p-4 md:block">
				<div class="rounded-none bg-muted/50 p-4">
					<p class="mb-1 text-sm font-medium">Permission Model</p>
					<p class="text-xs text-muted-foreground">
						Global permissions apply to all objects. Scoped permissions target specific objects like
						individual servers.
					</p>
				</div>
			</div>
		</div>

		<!-- Main Content -->
		<div class="flex min-h-0 min-w-0 flex-1 flex-col">
			<!-- Content Header -->
			<div
				class="flex items-center justify-between gap-3 border-b bg-muted/30 px-4 py-4 md:px-8 md:py-6"
			>
				<div>
					<h2 class="text-xl font-semibold tracking-tight md:text-2xl">
						{#if activeSection === 'global'}Global Permissions
						{:else}Scoped Permissions
						{/if}
					</h2>
					<p class="mt-1 text-sm text-muted-foreground md:text-base">
						{#if activeSection === 'global'}Toggle access to resources and their actions
						{:else}Grant access to specific objects instead of all objects of a type
						{/if}
					</p>
				</div>
				<CarbonButton
					kind="ghost"
					size="sm"
					iconOnly
					onclick={() => (showPermissionsDialog = false)}
					aria-label="Close permissions editor"
					title="Close"
					class="h-10 w-10 shrink-0"
				>
					<X class="h-5 w-5" />
				</CarbonButton>
			</div>

			<!-- Scrollable Content Area -->
			<div class="min-h-0 flex-1 overflow-y-auto p-4 md:p-8">
				<div
					id="role-perm-panel-global"
					role="tabpanel"
					aria-labelledby="role-perm-tab-global"
					class="space-y-4"
					hidden={activeSection !== 'global'}
				>
					{#if activeSection === 'global'}
						<!-- Global Permissions Matrix -->
						<div class="overflow-x-auto rounded-none border border-border">
							<table class="w-full border-collapse text-left font-sans text-sm">
								<thead class="border-b border-border bg-secondary text-foreground">
									<tr>
										<th
											scope="col"
											class="sticky left-0 z-10 w-50 border-r border-border bg-secondary px-3 py-2.5 text-left text-xs font-semibold tracking-wider uppercase"
										>
											Resource
										</th>
										{#each allActions as action (action)}
											<th
												scope="col"
												class="px-3 py-2.5 text-center text-xs font-semibold tracking-wider uppercase"
											>
												<span class="capitalize">{action}</span>
											</th>
										{/each}
									</tr>
								</thead>
								<tbody class="divide-y divide-border bg-card">
									{#each resourceActions as ra (ra.resource)}
										{@const count = getResourcePermCount(ra.resource)}
										{@const total = ra.actions.length}
										<tr class="hover:bg-secondary">
											<td
												class="sticky left-0 z-10 border-r border-border bg-card px-3 py-2 font-medium"
											>
												<div class="flex items-center gap-2">
													<input
														type="checkbox"
														class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
														checked={isResourceAllChecked(ra.resource)}
														use:setIndeterminate={isResourceIndeterminate(ra.resource)}
														onchange={() => toggleResourceAll(ra.resource)}
														aria-label={`Select all ${formatResourceName(ra.resource)} permissions`}
													/>
													<span class="text-sm capitalize">{formatResourceName(ra.resource)}</span>
													{#if count > 0}
														<CarbonTag type="cool-gray" size="sm" class="ml-auto">
															{count}/{total}
														</CarbonTag>
													{/if}
												</div>
											</td>
											{#each allActions as action (action)}
												{@const key = `${ra.resource}:${action}`}
												{@const hasAction = ra.actions.includes(action)}
												{@const checked = hasAction && (editingPermissions[key] || false)}
												<td class="px-3 py-2 text-center">
													{#if hasAction}
														<div class="flex justify-center">
															<input
																type="checkbox"
																class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
																{checked}
																onchange={() => togglePermission(key)}
																aria-label={`${action} ${formatResourceName(ra.resource)} permission`}
															/>
														</div>
													{:else}
														<span class="text-muted-foreground/20">—</span>
													{/if}
												</td>
											{/each}
										</tr>
									{/each}
								</tbody>
							</table>
						</div>
					{/if}
				</div>
				<div
					id="role-perm-panel-scoped"
					role="tabpanel"
					aria-labelledby="role-perm-tab-scoped"
					class="space-y-4"
					hidden={activeSection !== 'scoped'}
				>
					{#if activeSection === 'scoped'}
						<!-- Scoped Permissions -->
						{#if scopeableResources.length === 0}
							<div
								class="flex flex-col items-center justify-center rounded-none border border-dashed py-16 text-center"
							>
								<Target class="mb-4 h-12 w-12 text-muted-foreground/50" />
								<h3 class="mb-1 font-medium">No scopeable resources</h3>
								<p class="max-w-sm text-sm text-muted-foreground">
									No objects exist yet to scope permissions to. Create resources like servers first.
								</p>
							</div>
						{:else}
							<div class="space-y-6">
								<!-- Resource type picker -->
								<div class="flex flex-wrap gap-2">
									{#each scopeableResources as res (res)}
										{@const objectCount = availableObjects.filter((o) => o.resource === res).length}
										{@const source = scopeSourceMap[res]}
										{@const isForeign = source && source !== res}
										<button
											onclick={() => (scopedResource = scopedResource === res ? '' : res)}
											class="inline-flex items-center gap-1.5 rounded-none px-4 py-2 text-sm font-medium capitalize transition-colors {scopedResource ===
											res
												? 'bg-primary text-primary-foreground'
												: 'bg-muted text-muted-foreground hover:bg-muted/80 hover:text-foreground'}"
										>
											{formatResourceName(res)}
											{#if isForeign}
												<span class="text-xs normal-case opacity-60">
													via {formatResourceName(source)}
												</span>
											{/if}
											<span class="text-xs opacity-75">({objectCount})</span>
										</button>
									{/each}
								</div>

								{#if scopedResource}
									{@const activeSource = scopeSourceMap[scopedResource]}
									{@const activeForeign = activeSource && activeSource !== scopedResource}
									{#if filteredObjects.length === 0}
										<div
											class="flex flex-col items-center justify-center rounded-none border border-dashed py-12 text-center"
										>
											<ShieldAlert class="mb-3 h-10 w-10 text-muted-foreground/50" />
											<h3 class="mb-1 font-medium">
												No {formatResourceName(activeForeign ? activeSource : scopedResource)}
											</h3>
											<p class="text-sm text-muted-foreground">
												{#if activeForeign}
													No {formatResourceName(activeSource)} exist to scope {formatResourceName(
														scopedResource
													)} permissions.
												{:else}
													No {formatResourceName(scopedResource)} exist yet to scope permissions to.
												{/if}
											</p>
										</div>
									{:else}
										<div class="overflow-x-auto rounded-none border border-border">
											<table class="w-full border-collapse text-left font-sans text-sm">
												<thead class="border-b border-border bg-secondary text-foreground">
													<tr>
														<th
															scope="col"
															class="sticky left-0 z-10 w-50 border-r border-border bg-secondary px-3 py-2.5 text-left text-xs font-semibold tracking-wider uppercase"
														>
															<span class="capitalize">
																{formatResourceName(activeForeign ? activeSource : scopedResource)}
															</span>
															{#if activeForeign}
																<div class="text-xs font-normal text-muted-foreground normal-case">
																	scoping {formatResourceName(scopedResource)}
																</div>
															{/if}
														</th>
														{#each scopedResourceActions as action (action)}
															{@const coveredByGlobal =
																editingPermissions[`${scopedResource}:${action}`] || false}
															<th
																scope="col"
																class="px-3 py-2.5 text-center text-xs font-semibold tracking-wider uppercase"
															>
																<span class="capitalize {coveredByGlobal ? 'opacity-50' : ''}">
																	{action}
																</span>
																{#if coveredByGlobal}
																	<div class="text-xs font-normal text-muted-foreground">
																		(global)
																	</div>
																{/if}
															</th>
														{/each}
													</tr>
												</thead>
												<tbody class="divide-y divide-border bg-card">
													{#each filteredObjects as obj (obj.id)}
														<tr class="hover:bg-secondary">
															<td
																class="sticky left-0 z-10 border-r border-border bg-card px-3 py-2 font-medium"
															>
																<span class="text-sm">{obj.name}</span>
															</td>
															{#each scopedResourceActions as action (action)}
																{@const coveredByGlobal =
																	editingPermissions[`${scopedResource}:${action}`] || false}
																{@const checked = isScopedChecked(scopedResource, action, obj.id)}
																<td class="px-3 py-2 text-center">
																	<div
																		class="flex justify-center {coveredByGlobal
																			? 'opacity-40'
																			: ''}"
																	>
																		<input
																			type="checkbox"
																			class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary disabled:cursor-not-allowed disabled:opacity-50"
																			checked={checked || coveredByGlobal}
																			disabled={coveredByGlobal}
																			onchange={() =>
																				toggleScopedPermission(
																					scopedResource,
																					action,
																					obj.id,
																					obj.name
																				)}
																			aria-label={`${action} ${obj.name} permission`}
																		/>
																	</div>
																</td>
															{/each}
														</tr>
													{/each}
												</tbody>
											</table>
										</div>
									{/if}
								{:else}
									<div
										class="flex flex-col items-center justify-center rounded-none border border-dashed py-12 text-center"
									>
										<Target class="mb-3 h-10 w-10 text-muted-foreground/50" />
										<p class="text-sm text-muted-foreground">
											Select a resource type above to manage scoped permissions
										</p>
									</div>
								{/if}
							</div>
						{/if}
					{/if}
				</div>
			</div>

			<!-- Footer -->
			<div
				class="flex flex-wrap items-center justify-end gap-3 border-t bg-muted/30 px-4 py-4 md:px-8 md:py-5"
			>
				<CarbonButton
					kind="tertiary"
					onclick={() => (showPermissionsDialog = false)}
					class="h-11 px-6"
				>
					Cancel
				</CarbonButton>
				<CarbonButton onclick={savePermissions} disabled={savingPermissions} class="h-11 px-8">
					{#if savingPermissions}
						<Loader2 class="h-4 w-4 animate-spin" />
						Saving…
					{:else}
						<Save class="h-4 w-4" />
						Save permissions
					{/if}
				</CarbonButton>
			</div>
		</div>
	</div>
</CarbonModal>
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete role?"
	message="Users with this role lose its permissions. This cannot be undone."
	confirmLabel="Delete role"
	danger
	onconfirm={confirmDeleteRole}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
