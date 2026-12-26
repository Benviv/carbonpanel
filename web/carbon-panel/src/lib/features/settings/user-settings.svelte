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
	import { onMount } from 'svelte';
	import { authStore, canCreateUsers, canUpdateUsers, canDeleteUsers } from '$lib/stores/auth';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonDataTable,
		CarbonInlineLoading,
		CarbonModal,
		CarbonSelect,
		CarbonTag,
		CarbonTextInput,
		CarbonTile
	} from '$lib/components/carbon';
	import { toast } from 'svelte-sonner';
	import {
		Users,
		UserPlus,
		Trash2,
		Edit,
		Loader2,
		TicketPlus,
		Copy,
		Check,
		Link,
		Shield,
		Clock,
		Lock,
		Save,
		KeyRound,
		Mail,
		UserCog,
		ShieldOff
	} from '@lucide/svelte';
	import { create } from '@bufbuild/protobuf';
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import type { User, Role } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { RegistrationInvite } from '$lib/proto/carbonpanel/v1/auth_pb';
	import {
		CreateUserRequestSchema,
		UpdateUserRequestSchema,
		DeleteUserRequestSchema,
		ResetUserTwoFactorRequestSchema
	} from '$lib/proto/carbonpanel/v1/user_pb';
	import {
		CreateInviteRequestSchema,
		DeleteInviteRequestSchema
	} from '$lib/proto/carbonpanel/v1/auth_pb';
	import { getRoleBadgeVariant } from '$lib/utils/role-colors';

	type CarbonTagType =
		| 'blue'
		| 'green'
		| 'red'
		| 'purple'
		| 'cyan'
		| 'teal'
		| 'magenta'
		| 'yellow'
		| 'gray'
		| 'warm-gray'
		| 'cool-gray';

	interface Props {
		/**
		 * The public demo uses seeded, read-only identities. Defaulting to the
		 * compile-time session keeps the ordinary panel free of demo branches.
		 */
		demoMode?: boolean;
	}

	let { demoMode = isPublicDemoSession() }: Props = $props();

	let users = $state<User[]>([]);
	let availableRoles = $state<Role[]>([]);
	let loading = $state(true);
	let canCreate = $derived($canCreateUsers);
	let canUpdate = $derived($canUpdateUsers);
	let canDelete = $derived($canDeleteUsers);
	let showCreateDialog = $state(false);
	let showEditDialog = $state(false);
	let editingUser = $state<User | null>(null);

	let newUserForm = $state({
		username: '',
		email: '',
		password: '',
		roles: [] as string[]
	});

	let editUserForm = $state({
		email: '',
		roles: [] as string[],
		isActive: true
	});

	// Invite state
	let invites = $state<RegistrationInvite[]>([]);
	let invitesLoading = $state(false);
	let showCreateInviteDialog = $state(false);
	let creatingInvite = $state(false);

	let newInviteForm = $state({
		description: '',
		roles: [] as string[],
		// Text, not a controlled number: a partial entry must not be rewritten.
		maxUses: '',
		pin: '',
		expiresValue: '',
		expiresUnit: 'hours' as 'hours' | 'days' | 'weeks'
	});

	function getInviteStatus(invite: RegistrationInvite): 'active' | 'expired' | 'exhausted' {
		if (invite.expiresAt && new Date(Number(invite.expiresAt.seconds) * 1000) < new Date())
			return 'expired';
		if (invite.maxUses > 0 && invite.useCount >= invite.maxUses) return 'exhausted';
		return 'active';
	}

	function getStatusTagType(status: 'active' | 'expired' | 'exhausted'): CarbonTagType {
		if (status === 'active') return 'green';
		if (status === 'expired') return 'gray';
		return 'red';
	}

	// The shared role badge hash keeps the same deterministic color family as the
	// other settings surfaces; CarbonTag owns the actual palette.
	function getRoleTagType(roleName: string): CarbonTagType {
		const variant = getRoleBadgeVariant(roleName);
		if (variant === 'default') return 'blue';
		if (variant === 'destructive') return 'red';
		if (variant === 'secondary') return 'gray';
		return 'cool-gray';
	}

	async function loadUsers() {
		loading = true;
		try {
			const [usersResponse, rolesResponse] = await Promise.all([
				rpcClient.user.listUsers({}),
				rpcClient.role.listRoles({})
			]);
			users = usersResponse.users;
			availableRoles = rolesResponse.roles;
		} catch (error: unknown) {
			toast.error('Failed to load users');
			console.error(error);
		} finally {
			loading = false;
		}
	}

	async function fetchRoles() {
		try {
			const resp = await rpcClient.role.listRoles({});
			availableRoles = resp.roles;
		} catch (error: unknown) {
			console.error('Failed to fetch roles:', error);
		}
	}

	async function loadInvites() {
		if (demoMode) {
			// Invite creation is intentionally outside the public-demo boundary,
			// so do not call an RPC that can only fail.
			invites = [];
			invitesLoading = false;
			return;
		}
		invitesLoading = true;
		try {
			const resp = await rpcClient.auth.listInvites({});
			invites = resp.invites;
		} catch {
			// User may not have permission
		} finally {
			invitesLoading = false;
		}
	}

	async function createUser() {
		if (!newUserForm.username || !newUserForm.password) {
			toast.error('Username and password are required');
			return;
		}

		if (newUserForm.password.length < 12) {
			toast.error('Password must be at least 12 characters');
			return;
		}

		try {
			const request = create(CreateUserRequestSchema, {
				username: newUserForm.username,
				email: newUserForm.email,
				password: newUserForm.password,
				roles: newUserForm.roles
			});
			await rpcClient.user.createUser(request);

			toast.success('User created');
			showCreateDialog = false;
			newUserForm = {
				username: '',
				email: '',
				password: '',
				roles: []
			};
			await loadUsers();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to create user');
		}
	}

	async function updateUser() {
		if (!editingUser) return;

		try {
			const request = create(UpdateUserRequestSchema, {
				id: editingUser.id,
				email: editUserForm.email || undefined,
				localRolesUpdate: { roles: editUserForm.roles },
				isActive: editUserForm.isActive
			});
			await rpcClient.user.updateUser(request);

			toast.success('User updated');
			showEditDialog = false;
			editingUser = null;
			await loadUsers();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to update user');
		}
	}

	let pendingDelete = $state<User | null>(null);
	let confirmOpen = $state(false);

	async function deleteUser(user: User) {
		pendingDelete = user;
		confirmOpen = true;
	}

	let pendingTwoFactorReset = $state<User | null>(null);
	let resetTwoFactorOpen = $state(false);
	// One reset at a time: while it runs, the confirmation cannot be sent again
	// and no other reset can open, so its cleanup cannot close a later one.
	let resettingTwoFactor = $state(false);
	let root = $state<HTMLElement | null>(null);

	function resetTwoFactor(user: User) {
		if (demoMode || resettingTwoFactor) return;
		pendingTwoFactorReset = user;
		resetTwoFactorOpen = true;
	}

	async function confirmResetTwoFactor() {
		const user = pendingTwoFactorReset;
		if (!user || resettingTwoFactor) return;
		resettingTwoFactor = true;
		try {
			const request = create(ResetUserTwoFactorRequestSchema, { id: user.id });
			await rpcClient.user.resetUserTwoFactor(request);
			toast.success(`Two-factor authentication reset for ${user.username}`);
			// Show the committed result even if the reload below fails.
			users = users.map((u) => (u.id === user.id ? { ...u, twoFactorEnabled: false } : u));
			const focusTarget = focusTargetAfterReset(user.username);
			await loadUsers();
			restoreFocusAfterReset(focusTarget);
		} catch (error: unknown) {
			if (!wasRpcErrorToasted(error)) {
				toast.error(
					error instanceof Error ? error.message : 'Failed to reset two-factor authentication'
				);
			}
		} finally {
			resettingTwoFactor = false;
			if (pendingTwoFactorReset === user) pendingTwoFactorReset = null;
		}
	}

	// A successful reset reloads the table, replacing its buttons, including
	// the Reset button the confirmation would return focus to. Before the
	// reload, decide where focus belongs: the same account's Edit button if
	// focus is still with the confirmation (or nowhere), or the button the
	// administrator moved to if it is in a user row, which the reload
	// replaces (their labels name the user, so they are unique). Returns that
	// button's label, or null when focus is elsewhere, such as the invite
	// list, and will survive the reload.
	function focusTargetAfterReset(username: string): string | null {
		const active = document.activeElement;
		if (!active || active === document.body || active.closest('[role="dialog"]')) {
			return `Edit ${username}`;
		}
		return active.closest('tr[data-user-row]') ? active.getAttribute('aria-label') : null;
	}

	// Runs after the confirmation has closed. Svelte makes a closing dialog
	// inert, so focus is then on the page body unless the user has moved it.
	// Cancelling keeps the dialog's own return to the Reset button.
	function restoreFocusAfterReset(label: string | null) {
		if (!label) return;
		setTimeout(() => {
			const active = document.activeElement;
			if (active && active !== document.body) return;
			Array.from(
				root?.querySelectorAll<HTMLButtonElement>('tr[data-user-row] button[aria-label]') ?? []
			)
				.find((button) => button.getAttribute('aria-label') === label)
				?.focus();
		}, 0);
	}

	async function confirmDeleteUser() {
		const user = pendingDelete;
		if (!user) return;
		try {
			const request = create(DeleteUserRequestSchema, { id: user.id });
			await rpcClient.user.deleteUser(request);

			toast.success('User deleted');
			await loadUsers();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to delete user');
		} finally {
			pendingDelete = null;
		}
	}

	async function createInvite() {
		creatingInvite = true;
		try {
			const unitMultipliers = { hours: 1, days: 24, weeks: 168 };
			const expiresValue = parseInviteNumber(newInviteForm.expiresValue);
			const maxUses = parseInviteNumber(newInviteForm.maxUses) ?? 0;
			const expiresInHours = expiresValue
				? expiresValue * unitMultipliers[newInviteForm.expiresUnit]
				: undefined;
			const req = create(CreateInviteRequestSchema, {
				description: newInviteForm.description,
				roles: newInviteForm.roles,
				maxUses,
				pin: newInviteForm.pin || undefined,
				expiresInHours
			});
			const resp = await rpcClient.auth.createInvite(req);
			if (resp.invite) {
				invites = [resp.invite, ...invites];
				const url = `${window.location.origin}/login?invite=${resp.invite.code}`;
				await navigator.clipboard.writeText(url);
				toast.success('Invite created and URL copied to clipboard');
			}
			showCreateInviteDialog = false;
			newInviteForm = {
				description: '',
				roles: [],
				maxUses: '',
				pin: '',
				expiresValue: '',
				expiresUnit: 'hours'
			};
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to create invite');
		} finally {
			creatingInvite = false;
		}
	}

	async function copyInviteUrl(code: string) {
		const url = `${window.location.origin}/login?invite=${code}`;
		await navigator.clipboard.writeText(url);
		toast.success('Invite URL copied to clipboard');
	}

	async function deleteInvite(id: string) {
		try {
			await rpcClient.auth.deleteInvite(create(DeleteInviteRequestSchema, { id }));
			invites = invites.filter((i) => i.id !== id);
			toast.success('Invite revoked');
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to revoke invite');
		}
	}

	function openEditDialog(user: User) {
		fetchRoles();
		editingUser = user;
		editUserForm = {
			email: user.email || '',
			roles: [...user.localRoles],
			isActive: user.isActive
		};
		showEditDialog = true;
	}

	function toggleRole(form: { roles: string[] }, roleName: string) {
		const idx = form.roles.indexOf(roleName);
		if (idx >= 0) {
			form.roles = form.roles.filter((r) => r !== roleName);
		} else {
			form.roles = [...form.roles, roleName];
		}
	}

	function toggleInviteRole(roleName: string) {
		if (newInviteForm.roles.includes(roleName)) {
			newInviteForm.roles = newInviteForm.roles.filter((r) => r !== roleName);
		} else {
			newInviteForm.roles = [...newInviteForm.roles, roleName];
		}
	}

	function formatDate(dateString: string) {
		return new Date(dateString).toLocaleDateString('en-US', {
			year: 'numeric',
			month: 'short',
			day: 'numeric',
			hour: '2-digit',
			minute: '2-digit'
		});
	}

	// Number inputs are bound through CarbonTextInput, whose native type=number
	// binding may hand back a number even though the prop is text. Normalize so a
	// cleared field is empty and non-numeric input cannot reach the request.
	function parseInviteNumber(value: unknown): number | null {
		const text = String(value ?? '').trim();
		if (text === '') return null;
		const parsed = Number(text);
		return Number.isFinite(parsed) ? parsed : null;
	}

	let inviteRoleNames = $derived(
		availableRoles.filter((r) => r.name !== 'anonymous').map((r) => r.name)
	);

	onMount(() => {
		loadUsers();
		loadInvites();
	});
</script>

<div class="space-y-4" bind:this={root}>
	{#if demoMode}
		<div
			role="status"
			data-demo-readonly="users"
			class="flex gap-3 rounded-none border border-border bg-card p-4 text-muted-foreground"
		>
			<Shield class="mt-0.5 h-4 w-4 shrink-0 text-accent-text" />
			<p class="text-xs leading-relaxed">
				Users are seeded synthetic demo accounts. Account creation, invites, enrollment, role
				changes, and deletion are not available in the public demo.
			</p>
		</div>
	{/if}
	<div class="flex flex-wrap items-center justify-between gap-3">
		<p class="text-sm text-muted-foreground">
			{#if demoMode}
				Read-only synthetic users, role assignments, and invite availability
			{:else}
				Manage user accounts, role assignments, and invite links
			{/if}
		</p>
		<div class="flex flex-wrap items-center gap-2">
			{#if canCreate}
				<CarbonButton
					kind="tertiary"
					disabled={demoMode}
					title={demoMode ? 'Not available in the public demo' : undefined}
					onclick={() => {
						if (demoMode) return;
						fetchRoles();
						showCreateInviteDialog = true;
					}}
				>
					<TicketPlus class="h-4 w-4" />
					Create Invite
				</CarbonButton>
				<CarbonButton
					disabled={demoMode}
					title={demoMode ? 'Not available in the public demo' : undefined}
					onclick={() => {
						if (demoMode) return;
						fetchRoles();
						showCreateDialog = true;
					}}
				>
					<UserPlus class="h-4 w-4" />
					Add User
				</CarbonButton>
			{/if}
		</div>
	</div>

	<!-- An explicit minmax(0,1fr) base track (grid-cols-1) keeps one tile's
	     min-content width, such as a long invite description, from setting
	     the shared column's minimum and panning the page at narrow widths.
	     Items also carry min-w-0. The xl declaration is left as-is so the
	     desktop rendering does not change. -->
	<div class="grid min-w-0 grid-cols-1 gap-6 xl:grid-cols-[1fr,380px]">
		<!-- User Table -->
		{#if loading}
			<CarbonTile class="min-w-0 rounded-none !border-border !bg-card !p-0">
				<div class="flex items-center justify-center px-5 py-16">
					<CarbonInlineLoading description="Loading users…" />
				</div>
			</CarbonTile>
		{:else if users.length === 0}
			<CarbonTile class="min-w-0 rounded-none !border-border !bg-card !p-0">
				<div class="flex flex-col items-center justify-center gap-4 px-5 py-16 text-center">
					<div
						class="flex h-12 w-12 items-center justify-center border border-border bg-background"
					>
						<Users class="h-6 w-6 text-muted-foreground" />
					</div>
					<p class="font-sans text-sm text-muted-foreground">No users found</p>
				</div>
			</CarbonTile>
		{:else}
			<!-- min-w-0 lets the 1fr grid track shrink below the table's min-content
			     width so CarbonDataTable's own overflow-x-auto scroller owns the
			     horizontal overflow instead of the page. -->
			<CarbonDataTable class="min-w-0">
				{#snippet header()}
					<tr>
						<th scope="col" class="px-3 py-2">Username</th>
						<th scope="col" class="px-3 py-2">Email</th>
						<th scope="col" class="px-3 py-2">Provider</th>
						<th scope="col" class="px-3 py-2">Roles</th>
						<th scope="col" class="px-3 py-2">Status</th>
						<th scope="col" class="px-3 py-2">Two-factor</th>
						<th scope="col" class="px-3 py-2">Created</th>
						{#if canUpdate || canDelete}
							<th scope="col" class="px-3 py-2 text-right">Actions</th>
						{/if}
					</tr>
				{/snippet}

				{#each users as user (user.id)}
					<tr data-user-row>
						<td class="max-w-[160px] px-3 py-2 font-medium whitespace-nowrap">
							<span class="block truncate" title={user.username}>{user.username}</span>
						</td>
						<td class="max-w-[200px] px-3 py-2 whitespace-nowrap">
							<span class="block truncate" title={user.email || ''}>{user.email || '-'}</span>
						</td>
						<td class="px-3 py-2">
							<CarbonTag type="cool-gray" size="sm">{user.authProvider || 'local'}</CarbonTag>
						</td>
						<td class="px-3 py-2">
							<div class="flex flex-wrap gap-1">
								{#each user.roles || [] as role (role)}
									<CarbonTag type={getRoleTagType(role)} size="sm">{role}</CarbonTag>
								{/each}
								{#if !user.roles?.length}
									<span class="text-sm text-muted-foreground">None</span>
								{/if}
							</div>
						</td>
						<td class="px-3 py-2">
							{#if user.isActive}
								<CarbonTag type="green" size="sm">Active</CarbonTag>
							{:else}
								<CarbonTag type="red" size="sm">Inactive</CarbonTag>
							{/if}
						</td>
						<td class="px-3 py-2">
							{#if user.twoFactorEnabled}
								<div class="flex items-center gap-2 whitespace-nowrap">
									<CarbonTag type="green" size="sm">On</CarbonTag>
									<!-- Admins turn off their own factor from the profile, with a code. -->
									{#if !demoMode && canUpdate && user.id !== $authStore.user?.id}
										<CarbonButton
											size="sm"
											kind="ghost"
											aria-label={`Reset two-factor authentication for ${user.username}`}
											title="Reset two-factor authentication"
											disabled={resettingTwoFactor}
											onclick={() => resetTwoFactor(user)}
										>
											<ShieldOff class="h-4 w-4" />
											Reset
										</CarbonButton>
									{/if}
								</div>
							{:else}
								<CarbonTag type="gray" size="sm">Off</CarbonTag>
							{/if}
						</td>
						<td class="px-3 py-2 text-sm whitespace-nowrap text-muted-foreground">
							{user.createdAt
								? formatDate(new Date(Number(user.createdAt.seconds) * 1000).toISOString())
								: 'Unknown'}
						</td>
						{#if canUpdate || canDelete}
							<td class="px-3 py-2 text-right whitespace-nowrap">
								<div class="flex justify-end gap-2 whitespace-nowrap">
									{#if canUpdate}
										<CarbonButton
											size="sm"
											kind="tertiary"
											aria-label={`Edit ${user.username}`}
											disabled={demoMode}
											title={demoMode ? 'Not available in the public demo' : undefined}
											onclick={() => {
												if (demoMode) return;
												openEditDialog(user);
											}}
										>
											<Edit class="h-4 w-4" />
										</CarbonButton>
									{/if}
									{#if canDelete}
										<CarbonButton
											size="sm"
											kind="tertiary"
											aria-label={`Delete ${user.username}`}
											onclick={() => {
												if (demoMode) return;
												deleteUser(user);
											}}
											disabled={demoMode || user.id === $authStore.user?.id}
											title={demoMode ? 'Not available in the public demo' : undefined}
										>
											<Trash2 class="h-4 w-4" />
										</CarbonButton>
									{/if}
								</div>
							</td>
						{/if}
					</tr>
				{/each}
			</CarbonDataTable>
		{/if}

		<!-- Invite Links Card -->
		<CarbonTile class="min-w-0 rounded-none !border-border !bg-card !p-0">
			<div class="min-w-0 border-b border-border px-5 py-4">
				<div class="flex items-center gap-3">
					<div
						class="flex h-10 w-10 shrink-0 items-center justify-center border border-border bg-background"
					>
						<TicketPlus class="h-5 w-5 text-accent-text" />
					</div>
					<div class="min-w-0">
						<h2 class="font-sans text-base font-semibold text-foreground">Invite Links</h2>
						<p class="mt-0.5 font-sans text-xs text-muted-foreground">
							Controlled registration via shareable URLs
						</p>
					</div>
				</div>
			</div>
			<div class="p-5">
				{#if demoMode}
					<div
						role="status"
						class="rounded-none border border-dashed border-border bg-card p-6 text-center"
					>
						<TicketPlus class="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
						<p class="text-sm text-muted-foreground">
							Invite links and controlled registration are not available in the public demo.
						</p>
					</div>
				{:else if invitesLoading}
					<div class="flex items-center justify-center py-8">
						<CarbonInlineLoading description="Loading invites…" />
					</div>
				{:else if invites.length === 0}
					<div class="rounded-none border border-dashed border-border bg-card p-6 text-center">
						<TicketPlus class="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
						<p class="text-sm text-muted-foreground">
							No invite links yet. Create one to allow controlled registration.
						</p>
					</div>
				{:else}
					<div class="space-y-2">
						{#each invites as invite (invite.id)}
							{@const status = getInviteStatus(invite)}
							<div class="min-w-0 rounded-none border border-border bg-card p-3">
								<div class="flex min-w-0 items-center justify-between gap-2">
									<div class="flex min-w-0 items-center gap-2">
										<span class="min-w-0 truncate text-sm font-medium text-foreground">
											{invite.description || 'Untitled'}
										</span>
										<CarbonTag type={getStatusTagType(status)} size="sm">
											{status}
										</CarbonTag>
										{#if invite.hasPin}
											<CarbonTag type="cool-gray" size="sm">PIN</CarbonTag>
										{/if}
									</div>
									<div class="flex shrink-0 items-center gap-0.5">
										<CarbonButton
											kind="ghost"
											size="sm"
											iconOnly
											class="h-7 w-7"
											onclick={() => copyInviteUrl(invite.code)}
											title="Copy invite URL"
											aria-label="Copy invite URL"
										>
											<Copy class="h-3.5 w-3.5" />
										</CarbonButton>
										{#if canDelete}
											<CarbonButton
												kind="ghost"
												size="sm"
												iconOnly
												class="h-7 w-7 text-destructive-text hover:text-destructive-text"
												onclick={() => deleteInvite(invite.id)}
												title="Revoke invite"
												aria-label="Revoke invite"
											>
												<Trash2 class="h-3.5 w-3.5" />
											</CarbonButton>
										{/if}
									</div>
								</div>
								<div class="mt-1 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
									<span>
										{invite.useCount}{invite.maxUses > 0 ? `/${invite.maxUses}` : '/\u221e'} uses
									</span>
									{#if invite.roles && invite.roles.length > 0}
										<span class="text-muted-foreground/50">|</span>
										<span>{invite.roles.join(', ')}</span>
									{/if}
									{#if invite.expiresAt}
										<span class="text-muted-foreground/50">|</span>
										<span>
											{new Date(Number(invite.expiresAt.seconds) * 1000).toLocaleDateString()}
										</span>
									{/if}
								</div>
							</div>
						{/each}
					</div>
				{/if}
			</div>
		</CarbonTile>
	</div>
</div>

<!-- Create User Dialog -->
<CarbonModal
	bind:open={showCreateDialog}
	title="Create User"
	description="Add a local user account."
	size="3xl"
>
	<div class="grid gap-6 md:grid-cols-[220px,1fr]">
		<!-- Sidebar -->
		<aside class="space-y-4 rounded-none border border-border bg-muted/30 p-4">
			<div class="flex items-center gap-3">
				<div class="flex h-12 w-12 items-center justify-center border border-border bg-background">
					<UserPlus class="h-6 w-6 text-accent-text" />
				</div>
				<div class="min-w-0 flex-1">
					<h3 class="font-sans font-semibold text-foreground">New User</h3>
					<p class="mt-0.5 text-xs text-muted-foreground">Local account</p>
				</div>
			</div>

			<div class="space-y-3">
				<div class="flex items-start gap-3 text-sm">
					<KeyRound class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">Creates a local account with password authentication.</p>
				</div>
				<div class="flex items-start gap-3 text-sm">
					<Shield class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">Assign roles to control what the user can access.</p>
				</div>
				<div class="flex items-start gap-3 text-sm">
					<Mail class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">Email is optional and used for display purposes only.</p>
				</div>
			</div>

			<div class="border-t border-border pt-3">
				<p class="mb-1 text-sm font-medium text-foreground">Password policy</p>
				<p class="text-xs text-muted-foreground">
					Passwords must be at least 12 characters. The user can change their password later.
				</p>
			</div>
		</aside>

		<!-- Main Content -->
		<div class="space-y-4">
			<CarbonTextInput
				id="new-username"
				label="Username"
				type="text"
				autocomplete="off"
				bind:value={newUserForm.username}
				placeholder="username"
				required
				class="[&_input]:bg-background"
			/>
			<CarbonTextInput
				id="new-email"
				label="Email (optional)"
				type="email"
				autocomplete="off"
				bind:value={newUserForm.email}
				placeholder="user@example.com"
				class="[&_input]:bg-background"
			/>
			<CarbonTextInput
				id="new-password"
				label="Password"
				type="password"
				autocomplete="new-password"
				bind:value={newUserForm.password}
				placeholder="Minimum 12 characters"
				required
				class="[&_input]:bg-background"
			/>
			<div class="space-y-2">
				<p class="text-sm font-medium text-foreground">Roles</p>
				<div class="flex flex-wrap gap-2" role="group" aria-label="Roles">
					{#each availableRoles as role (role.id)}
						<CarbonButton
							size="sm"
							kind={newUserForm.roles.includes(role.name) ? 'primary' : 'tertiary'}
							aria-pressed={newUserForm.roles.includes(role.name)}
							onclick={() => toggleRole(newUserForm, role.name)}
						>
							{#if newUserForm.roles.includes(role.name)}
								<Check class="h-3 w-3" />
							{/if}
							{role.name}
						</CarbonButton>
					{/each}
				</div>
			</div>
		</div>
	</div>

	{#snippet footer()}
		<div class="flex items-center justify-end gap-3 p-4">
			<CarbonButton kind="tertiary" onclick={() => (showCreateDialog = false)}>Cancel</CarbonButton>
			<CarbonButton onclick={createUser}>
				<UserPlus class="h-4 w-4" />
				Create User
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>

<!-- Edit User Dialog -->
<CarbonModal
	bind:open={showEditDialog}
	title="Edit User"
	description="Update account details and permissions"
	size="3xl"
>
	<div class="grid gap-6 md:grid-cols-[220px,1fr]">
		<!-- Sidebar -->
		<aside class="space-y-4 rounded-none border border-border bg-muted/30 p-4">
			<div class="flex items-center gap-3">
				<div class="flex h-12 w-12 items-center justify-center border border-border bg-background">
					<UserCog class="h-6 w-6 text-accent-text" />
				</div>
				<div class="min-w-0 flex-1">
					<h3 class="truncate font-sans font-semibold text-foreground">
						{editingUser?.username ?? 'User'}
					</h3>
					<p class="mt-0.5 text-xs text-muted-foreground capitalize">
						{editingUser?.authProvider || 'local'} account
					</p>
				</div>
			</div>

			{#if editingUser}
				<div class="space-y-3">
					<div class="flex items-start gap-3 text-sm">
						<Shield class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
						<div>
							<p class="text-muted-foreground">Current roles</p>
							<div class="mt-1 flex flex-wrap gap-1">
								{#each editingUser.roles || [] as role (role)}
									<CarbonTag type={getRoleTagType(role)} size="sm">{role}</CarbonTag>
								{/each}
								{#if !editingUser.roles?.length}
									<span class="text-xs text-muted-foreground">None</span>
								{/if}
							</div>
						</div>
					</div>
					<div class="flex items-start gap-3 text-sm">
						<Clock class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
						<div>
							<p class="text-muted-foreground">Created</p>
							<p class="mt-0.5 text-xs">
								{editingUser.createdAt
									? formatDate(new Date(Number(editingUser.createdAt.seconds) * 1000).toISOString())
									: 'Unknown'}
							</p>
						</div>
					</div>
				</div>
			{/if}

			<div class="border-t border-border pt-3">
				<p class="mb-1 text-sm font-medium text-foreground">User management</p>
				<p class="text-xs text-muted-foreground">
					Changes to roles and status take effect immediately. The username cannot be changed.
				</p>
			</div>
		</aside>

		<!-- Main Content -->
		<div class="space-y-4">
			{#if editingUser}
				<CarbonTextInput
					id="edit-username"
					label="Username"
					value={editingUser.username}
					disabled
					class="[&_input]:bg-secondary"
				/>
				<CarbonTextInput
					id="edit-email"
					label="Email"
					type="email"
					bind:value={editUserForm.email}
					placeholder="user@example.com"
					class="[&_input]:bg-background"
				/>
				<div class="space-y-2">
					<div class="flex items-center gap-2">
						<Shield class="h-4 w-4 text-muted-foreground" />
						<p class="text-sm font-medium text-foreground">Local roles</p>
					</div>
					<div class="flex flex-wrap gap-2" role="group" aria-label="Local roles">
						{#each availableRoles as role (role.id)}
							<CarbonButton
								size="sm"
								kind={editUserForm.roles.includes(role.name) ? 'primary' : 'tertiary'}
								aria-pressed={editUserForm.roles.includes(role.name)}
								onclick={() => toggleRole(editUserForm, role.name)}
							>
								{#if editUserForm.roles.includes(role.name)}
									<Check class="h-3 w-3" />
								{/if}
								{role.name}
							</CarbonButton>
						{/each}
					</div>
				</div>
				{#if editingUser.oidcRoles.length}
					<div class="space-y-2" role="group" aria-labelledby="edit-user-oidc-roles">
						<p id="edit-user-oidc-roles" class="text-sm font-medium text-foreground">
							Identity provider roles
						</p>
						<div class="flex flex-wrap gap-1">
							{#each editingUser.oidcRoles as role (role)}
								<CarbonTag type={getRoleTagType(role)} size="sm">{role}</CarbonTag>
							{/each}
						</div>
					</div>
				{/if}
				<div
					class="flex items-center justify-between rounded-none border border-border bg-card p-4"
				>
					<div class="space-y-0.5">
						<label for="edit-active" class="font-sans text-sm text-foreground">
							Account active
						</label>
						<p class="text-xs text-muted-foreground">Inactive accounts cannot log in</p>
					</div>
					<input
						id="edit-active"
						type="checkbox"
						class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
						checked={editUserForm.isActive}
						onchange={(e) => (editUserForm.isActive = e.currentTarget.checked)}
					/>
				</div>
			{/if}
		</div>
	</div>

	{#snippet footer()}
		<div class="flex items-center justify-end gap-3 p-4">
			<CarbonButton kind="tertiary" onclick={() => (showEditDialog = false)}>Cancel</CarbonButton>
			<CarbonButton onclick={updateUser}>
				<Save class="h-4 w-4" />
				Save Changes
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>

<!-- Create Invite Dialog -->
<CarbonModal
	bind:open={showCreateInviteDialog}
	title="Create Invite"
	description="Configure invite settings and restrictions"
	size="3xl"
>
	<div class="grid gap-6 md:grid-cols-[220px,1fr]">
		<!-- Sidebar -->
		<aside class="space-y-4 rounded-none border border-border bg-muted/30 p-4">
			<!-- Sidebar Header -->
			<div class="flex items-center gap-3">
				<div class="flex h-12 w-12 items-center justify-center border border-border bg-background">
					<TicketPlus class="h-6 w-6 text-accent-text" />
				</div>
				<div class="min-w-0 flex-1">
					<h3 class="font-sans font-semibold text-foreground">New Invite</h3>
					<p class="mt-0.5 text-xs text-muted-foreground">Registration link</p>
				</div>
			</div>

			<!-- Info -->
			<div class="space-y-3">
				<div class="flex items-start gap-3 text-sm">
					<Link class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">
						Generates a unique URL that allows someone to register an account.
					</p>
				</div>
				<div class="flex items-start gap-3 text-sm">
					<Shield class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">
						Assigned roles are applied automatically on registration.
					</p>
				</div>
				<div class="flex items-start gap-3 text-sm">
					<Lock class="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
					<p class="text-muted-foreground">Optional PIN adds an extra layer of protection.</p>
				</div>
			</div>

			<!-- Sidebar Footer -->
			<div class="border-t border-border pt-3">
				<p class="mb-1 text-sm font-medium text-foreground">How it works</p>
				<p class="text-xs text-muted-foreground">
					After creation, the invite URL is copied to the clipboard. Share it with the invitee.
				</p>
			</div>
		</aside>

		<!-- Main Content -->
		<div class="space-y-4">
			<CarbonTextInput
				id="invite-desc"
				label="Description"
				bind:value={newInviteForm.description}
				placeholder="e.g. For server admins"
				disabled={creatingInvite}
				class="[&_input]:bg-background"
			/>

			<div class="space-y-2">
				<p class="text-sm font-medium text-foreground">Roles</p>
				<p class="text-xs text-muted-foreground">
					Assigned on registration. If none selected, default roles are used.
				</p>
				<div class="mt-1 flex flex-wrap gap-2" role="group" aria-label="Invite roles">
					{#each inviteRoleNames as role (role)}
						<CarbonButton
							size="sm"
							kind={newInviteForm.roles.includes(role) ? 'primary' : 'tertiary'}
							aria-pressed={newInviteForm.roles.includes(role)}
							onclick={() => toggleInviteRole(role)}
							disabled={creatingInvite}
						>
							{#if newInviteForm.roles.includes(role)}
								<Check class="h-3 w-3" />
							{/if}
							{role}
						</CarbonButton>
					{/each}
				</div>
			</div>

			<div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
				<CarbonTextInput
					id="invite-max-uses"
					label="Max Uses"
					type="number"
					min={1}
					bind:value={newInviteForm.maxUses}
					placeholder="Unlimited"
					disabled={creatingInvite}
					class="[&_input]:bg-background"
				/>
				<div class="grid grid-cols-[1fr,100px] gap-2">
					<CarbonTextInput
						id="invite-expires-value"
						label="Expiration"
						type="number"
						min={1}
						class="min-w-0 [&_input]:bg-background"
						bind:value={newInviteForm.expiresValue}
						placeholder="Never"
						disabled={creatingInvite}
					/>
					<CarbonSelect
						id="invite-expires-unit"
						label="Unit"
						value={newInviteForm.expiresUnit}
						onchange={(event) => {
							newInviteForm.expiresUnit = event.currentTarget.value as 'hours' | 'days' | 'weeks';
						}}
						class="min-w-0"
						disabled={creatingInvite || !newInviteForm.expiresValue}
					>
						<option value="hours">Hours</option>
						<option value="days">Days</option>
						<option value="weeks">Weeks</option>
					</CarbonSelect>
				</div>
			</div>

			<div class="space-y-2">
				<CarbonTextInput
					id="invite-pin"
					label="PIN Protection"
					type="password"
					bind:value={newInviteForm.pin}
					placeholder="Optional"
					disabled={creatingInvite}
					helperText="If set, users must enter this PIN to use the invite."
					class="[&_input]:bg-background"
				/>
			</div>
		</div>
	</div>

	{#snippet footer()}
		<div class="flex items-center justify-end gap-3 p-4">
			<CarbonButton
				kind="tertiary"
				onclick={() => (showCreateInviteDialog = false)}
				disabled={creatingInvite}
			>
				Cancel
			</CarbonButton>
			<CarbonButton onclick={createInvite} disabled={creatingInvite}>
				{#if creatingInvite}
					<Loader2 class="h-4 w-4 animate-spin" />
					Creating…
				{:else}
					<TicketPlus class="h-4 w-4" />
					Create and copy URL
				{/if}
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>
<CarbonConfirm
	bind:open={resetTwoFactorOpen}
	title="Reset two-factor authentication?"
	message="Their authenticator and recovery codes stop working and their sessions end. They sign in with only their password until they turn it on again."
	confirmLabel="Reset two-factor"
	danger
	confirming={resettingTwoFactor}
	onconfirm={confirmResetTwoFactor}
	onclose={() => (pendingTwoFactorReset = null)}
>
	{#snippet details()}
		{#if pendingTwoFactorReset}{pendingTwoFactorReset.username}{/if}
	{/snippet}
</CarbonConfirm>
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete user?"
	message="Their sessions end and the account is removed. This cannot be undone."
	confirmLabel="Delete user"
	danger
	onconfirm={confirmDeleteUser}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.username}{/if}
	{/snippet}
</CarbonConfirm>
