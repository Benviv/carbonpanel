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
	import { authStore, currentUser } from '$lib/stores/auth';
	import {
		CarbonButton,
		CarbonTile,
		CarbonTag,
		CarbonDataTable,
		CarbonModal,
		CarbonTextInput,
		CarbonSelect,
		CarbonInlineLoading,
		CarbonConfirm,
		CarbonErrorState,
		CarbonPageHeader
	} from '$lib/components/carbon';
	import CredentialUnavailableNotice from '$lib/components/carbon/CredentialUnavailableNotice.svelte';
	import { toast } from 'svelte-sonner';
	import {
		User,
		Key,
		Loader2,
		Mail,
		Calendar,
		Clock,
		Shield,
		Activity,
		Plus,
		Trash2,
		Copy,
		Check,
		AlertTriangle,
		KeyRound
	} from '@lucide/svelte';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { onMount } from 'svelte';
	import type { ApiToken } from '$lib/proto/carbonpanel/v1/auth_pb';
	import TwoFactorSettings from '$lib/features/profile/two-factor-settings.svelte';

	const demoMode = isPublicDemoSession();
	let user = $derived($currentUser);
	let passwordForm = $state({
		oldPassword: '',
		newPassword: '',
		confirmPassword: ''
	});
	let saving = $state(false);

	// API Tokens state
	let apiTokens = $state<ApiToken[]>([]);
	let loadingTokens = $state(false);
	let tokensError = $state<string | null>(null);
	let showCreateTokenDialog = $state(false);
	let creatingToken = $state(false);
	let newTokenForm = $state({ name: '', expiresInDays: '' as string });
	let createdToken = $state<string | null>(null);
	let copied = $state(false);
	let deletingTokenId = $state<string | null>(null);

	let primaryRole = $derived(user?.roles?.[0] ?? 'user');

	function getRoleTagType(role: string): 'blue' | 'purple' | 'cyan' | 'green' | 'gray' {
		const r = (role || '').toLowerCase();
		if (r === 'admin' || r === 'superadmin') return 'purple';
		if (r === 'operator' || r === 'mod') return 'blue';
		if (r === 'user') return 'cyan';
		return 'gray';
	}

	let memberSince = $derived(
		user?.createdAt
			? new Date(Number(user.createdAt.seconds) * 1000).toLocaleDateString(undefined, {
					year: 'numeric',
					month: 'long',
					day: 'numeric'
				})
			: 'Not recorded'
	);

	let lastActive = $derived(
		user?.lastLogin
			? new Date(Number(user.lastLogin.seconds) * 1000).toLocaleString(undefined, {
					year: 'numeric',
					month: 'short',
					day: 'numeric',
					hour: '2-digit',
					minute: '2-digit'
				})
			: null
	);

	let providerLabel = $derived((user?.authProvider || 'local').toUpperCase());

	onMount(() => {
		loadTokens();
	});

	async function loadTokens() {
		loadingTokens = true;
		tokensError = null;
		try {
			const resp = await rpcClient.auth.listAPITokens({}, silentCallOptions);
			apiTokens = resp.apiTokens;
		} catch (err) {
			tokensError = err instanceof Error ? err.message : 'Failed to load API tokens';
		} finally {
			loadingTokens = false;
		}
	}

	async function createToken() {
		if (!newTokenForm.name.trim()) {
			toast.error('Token name is required');
			return;
		}

		creatingToken = true;
		try {
			const days = newTokenForm.expiresInDays ? parseInt(newTokenForm.expiresInDays) : undefined;
			const resp = await rpcClient.auth.createAPIToken({
				name: newTokenForm.name.trim(),
				expiresInDays: days
			});
			createdToken = resp.plaintextToken;
			toast.success('API token created');
			await loadTokens();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to create API token');
		} finally {
			creatingToken = false;
		}
	}

	let pendingDeleteToken = $state<ApiToken | null>(null);
	let confirmDeleteOpen = $state(false);

	async function deleteToken(token: ApiToken) {
		pendingDeleteToken = token;
		confirmDeleteOpen = true;
	}

	async function confirmDeleteToken() {
		const token = pendingDeleteToken;
		if (!token) return;
		const id = token.id;
		deletingTokenId = id;
		try {
			await rpcClient.auth.deleteAPIToken({ id });
			toast.success('API token revoked');
			await loadTokens();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to revoke API token');
		} finally {
			deletingTokenId = null;
			pendingDeleteToken = null;
		}
	}

	async function copyToken() {
		if (!createdToken) return;
		try {
			await navigator.clipboard.writeText(createdToken);
			copied = true;
			toast.success('Token copied to clipboard');
			setTimeout(() => {
				copied = false;
			}, 2000);
		} catch {
			toast.error('Failed to copy token');
		}
	}

	function closeCreateDialog() {
		showCreateTokenDialog = false;
		createdToken = null;
		copied = false;
		newTokenForm = { name: '', expiresInDays: '' };
	}

	function formatTimestamp(ts: { seconds: bigint } | undefined): string {
		if (!ts) return 'Never';
		return new Date(Number(ts.seconds) * 1000).toLocaleDateString(undefined, {
			year: 'numeric',
			month: 'short',
			day: 'numeric'
		});
	}

	function isExpired(ts: { seconds: bigint } | undefined): boolean {
		if (!ts) return false;
		return new Date(Number(ts.seconds) * 1000) < new Date();
	}

	async function changePassword() {
		if (!passwordForm.oldPassword || !passwordForm.newPassword) {
			toast.error('Fill in all fields');
			return;
		}

		if (passwordForm.newPassword !== passwordForm.confirmPassword) {
			toast.error('New passwords do not match');
			return;
		}

		if (passwordForm.newPassword.length < 12) {
			toast.error('New password must be at least 12 characters');
			return;
		}

		saving = true;
		try {
			await authStore.changePassword(passwordForm.oldPassword, passwordForm.newPassword);
			toast.success('Password changed');
			passwordForm = {
				oldPassword: '',
				newPassword: '',
				confirmPassword: ''
			};
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to change password');
		} finally {
			saving = false;
		}
	}
</script>

<svelte:head>
	<title>Profile - Carbon Panel</title>
</svelte:head>

<div
	class="flex-1 space-y-6 rounded-none font-sans text-foreground"
	data-testid="showcase-profile-content"
>
	{#if !user}
		<CarbonErrorState
			title="Failed to load profile"
			message="Account details could not be loaded. Retry, or sign in again if it persists."
			onretry={() => window.location.reload()}
		/>
	{:else}
		<!-- Header -->
		<CarbonPageHeader
			title={user.username}
			description={demoMode
				? 'Synthetic demo identity, account details, and security'
				: 'Manage account details, security, and API tokens'}
		>
			{#snippet tag()}
				<CarbonTag type={getRoleTagType(primaryRole)} size="md">{primaryRole}</CarbonTag>
			{/snippet}
		</CarbonPageHeader>

		<div class="grid gap-6 md:grid-cols-2">
			<!-- Account Information Tile -->
			<CarbonTile class="rounded-none">
				<div class="mb-4 flex items-center gap-3 border-b border-border pb-4">
					<div
						class="flex h-8 w-8 items-center justify-center rounded-none bg-secondary text-accent-text"
					>
						<User class="h-4 w-4" />
					</div>
					<div>
						<h2 class="text-base font-semibold text-foreground">Account information</h2>
						<p class="text-xs text-muted-foreground">Identity and profile configuration</p>
					</div>
				</div>

				<div class="space-y-3">
					<!-- Username -->
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<div class="flex items-center gap-2 text-xs text-muted-foreground">
							<User class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Username</span>
						</div>
						<span class="font-mono text-sm font-medium text-foreground">{user.username}</span>
					</div>

					<!-- Auth Provider -->
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<div class="flex items-center gap-2 text-xs text-muted-foreground">
							<Shield class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Auth provider</span>
						</div>
						<CarbonTag type="blue" size="sm">{providerLabel}</CarbonTag>
					</div>

					<!-- Email -->
					{#if user.email}
						<div
							class="flex items-center justify-between gap-3 rounded-none border border-border bg-background p-3"
						>
							<div class="flex shrink-0 items-center gap-2 text-xs text-muted-foreground">
								<Mail class="h-3.5 w-3.5 text-muted-foreground" />
								<span>Email</span>
							</div>
							<span class="truncate font-mono text-sm text-foreground" title={user.email ?? ''}>
								{user.email}
							</span>
						</div>
					{/if}

					<!-- Roles -->
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<div class="flex items-center gap-2 text-xs text-muted-foreground">
							<Shield class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Roles</span>
						</div>
						<div class="flex flex-wrap gap-1">
							{#each user.roles || [] as role (role)}
								<CarbonTag type={getRoleTagType(role)} size="sm">{role}</CarbonTag>
							{/each}
							{#if !user.roles?.length}
								<span class="text-xs text-muted-foreground">No roles</span>
							{/if}
						</div>
					</div>

					<!-- Member Since -->
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<div class="flex items-center gap-2 text-xs text-muted-foreground">
							<Calendar class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Member since</span>
						</div>
						<span class="text-xs text-muted-foreground">{memberSince}</span>
					</div>

					<!-- Last Active -->
					{#if lastActive}
						<div
							class="flex items-center justify-between rounded-none border border-border bg-background p-3"
						>
							<div class="flex items-center gap-2 text-xs text-muted-foreground">
								<Clock class="h-3.5 w-3.5 text-muted-foreground" />
								<span>Last active</span>
							</div>
							<span class="text-xs text-muted-foreground">{lastActive}</span>
						</div>
					{/if}

					<!-- Account Status -->
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<div class="flex items-center gap-2 text-xs text-muted-foreground">
							<Activity class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Account status</span>
						</div>
						<CarbonTag type={user.isActive ? 'green' : 'red'} size="sm">
							{user.isActive ? 'Active' : 'Inactive'}
						</CarbonTag>
					</div>
				</div>
			</CarbonTile>

			<!-- Security Tile -->
			<CarbonTile class="rounded-none">
				<div class="mb-4 flex items-center gap-3 border-b border-border pb-4">
					<div
						class="flex h-8 w-8 items-center justify-center rounded-none bg-secondary text-accent-text"
					>
						<Key class="h-4 w-4" />
					</div>
					<div>
						<h2 class="text-base font-semibold text-foreground">Security and password</h2>
						<p class="text-xs text-muted-foreground">Manage credentials and session access</p>
					</div>
				</div>

				<div class="space-y-4">
					<div
						class="flex items-center justify-between rounded-none border border-border bg-background p-3"
					>
						<span class="text-xs text-muted-foreground">Active session provider</span>
						<CarbonTag type="blue" size="sm">{demoMode ? 'PUBLIC DEMO' : providerLabel}</CarbonTag>
					</div>

					{#if demoMode}
						<CredentialUnavailableNotice />
					{:else if user.authProvider === 'local' || !user.authProvider}
						<div class="pt-2">
							<h3 class="mb-3 text-sm font-semibold text-foreground">Change password</h3>
							<form
								onsubmit={(e) => {
									e.preventDefault();
									changePassword();
								}}
								class="space-y-3"
							>
								<CarbonTextInput
									revealable
									type="password"
									label="Current password"
									autocomplete="current-password"
									bind:value={passwordForm.oldPassword}
									required
									disabled={saving}
								/>
								<CarbonTextInput
									revealable
									type="password"
									label="New password"
									autocomplete="new-password"
									placeholder="Minimum 12 characters"
									bind:value={passwordForm.newPassword}
									required
									disabled={saving}
								/>
								<CarbonTextInput
									revealable
									type="password"
									label="Confirm new password"
									autocomplete="new-password"
									placeholder="Repeat new password"
									bind:value={passwordForm.confirmPassword}
									required
									disabled={saving}
								/>
								<CarbonButton
									type="submit"
									disabled={saving}
									class="w-full justify-center rounded-none"
								>
									{#if saving}
										<Loader2 class="h-4 w-4 animate-spin" />
										Updating password…
									{:else}
										<Key class="h-4 w-4" />
										Update password
									{/if}
								</CarbonButton>
							</form>
						</div>
					{:else}
						<div
							class="rounded-none border border-dashed border-border bg-background p-4 text-center"
						>
							<Key class="mx-auto mb-2 h-6 w-6 text-muted-foreground" />
							<p class="text-xs text-muted-foreground">
								This account signs in through <span class="font-semibold text-foreground">
									{providerLabel}
								</span> SSO. Change the password in the identity provider.
							</p>
						</div>
					{/if}

					<TwoFactorSettings authProvider={user.authProvider} username={user.username} />
				</div>
			</CarbonTile>
		</div>

		<!-- API Tokens Table in Carbon Tile -->
		{#snippet tokenToolbar()}
			{#if !demoMode}
				<CarbonButton size="sm" class="rounded-none" onclick={() => (showCreateTokenDialog = true)}>
					<Plus class="h-3.5 w-3.5" />
					Create token
				</CarbonButton>
			{/if}
		{/snippet}

		{#snippet tokenHeader()}
			<tr>
				<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">Name</th>
				<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
					Created
				</th>
				<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
					Expires
				</th>
				<th scope="col" class="px-4 py-3 text-xs font-semibold tracking-wider uppercase">
					Last used
				</th>
				<th
					scope="col"
					class="w-20 px-4 py-3 text-right text-xs font-semibold tracking-wider uppercase"
				>
					Action
				</th>
			</tr>
		{/snippet}

		<CarbonTile class="overflow-hidden rounded-none p-0">
			<CarbonDataTable
				title="API tokens"
				description={demoMode
					? 'Synthetic demo session: API tokens are not available or created here'
					: "Programmatic bearer tokens that inherit this account's roles and permissions"}
				toolbar={tokenToolbar}
				header={tokenHeader}
				class="border-0"
			>
				{#if loadingTokens}
					<tr>
						<td colspan="5" class="py-12 text-center">
							<div class="flex items-center justify-center">
								<CarbonInlineLoading description="Loading API tokens…" />
							</div>
						</td>
					</tr>
				{:else if tokensError}
					<tr>
						<td colspan="5" class="p-4">
							<CarbonErrorState
								title="Failed to load API tokens"
								message={tokensError}
								onretry={loadTokens}
							/>
						</td>
					</tr>
				{:else if apiTokens.length === 0}
					<tr>
						<td colspan="5" class="py-12 text-center text-muted-foreground">
							<KeyRound class="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
							{#if demoMode}
								<p class="text-sm font-medium text-muted-foreground">
									API tokens are not available in the public demo
								</p>
								<p class="mt-1 text-xs text-muted-foreground">
									This synthetic session cannot create, list, or store API tokens, and no token or
									secret is exposed here.
								</p>
							{:else}
								<p class="text-sm font-medium text-muted-foreground">No API tokens</p>
								<p class="mt-1 text-xs text-muted-foreground">
									Create a token to call the Carbon Panel gRPC/Connect API.
								</p>
							{/if}
						</td>
					</tr>
				{:else}
					{#each apiTokens as token (token.id)}
						<tr class="transition-colors hover:bg-accent">
							<td class="max-w-[200px] px-4 py-3 font-medium text-foreground">
								<div class="flex items-center gap-2">
									<KeyRound class="h-3.5 w-3.5 shrink-0 text-accent-text" />
									<span class="truncate font-mono text-sm" title={token.name}>{token.name}</span>
								</div>
							</td>
							<td class="px-4 py-3 font-mono text-xs text-muted-foreground">
								{formatTimestamp(token.createdAt)}
							</td>
							<td class="px-4 py-3">
								{#if token.expiresAt}
									<CarbonTag type={isExpired(token.expiresAt) ? 'red' : 'gray'} size="sm">
										{isExpired(token.expiresAt) ? 'Expired' : formatTimestamp(token.expiresAt)}
									</CarbonTag>
								{:else}
									<CarbonTag type="gray" size="sm">Never</CarbonTag>
								{/if}
							</td>
							<td class="px-4 py-3 font-mono text-xs text-muted-foreground">
								{formatTimestamp(token.lastUsedAt)}
							</td>
							<td class="px-4 py-3 text-right">
								<CarbonButton
									kind="ghost"
									size="sm"
									iconOnly
									class="rounded-none text-destructive-text hover:bg-destructive/20"
									onclick={() => deleteToken(token)}
									disabled={deletingTokenId === token.id}
									title="Revoke token"
									aria-label="Revoke token"
								>
									{#if deletingTokenId === token.id}
										<Loader2 class="h-3.5 w-3.5 animate-spin" />
									{:else}
										<Trash2 class="h-3.5 w-3.5" />
									{/if}
								</CarbonButton>
							</td>
						</tr>
					{/each}
				{/if}
			</CarbonDataTable>
		</CarbonTile>
	{/if}
</div>

<!-- Create API Token Modal with Carbon Design System Fidelity -->
<CarbonModal
	bind:open={showCreateTokenDialog}
	title={createdToken ? 'Token created' : 'Create new API token'}
	description={createdToken
		? 'Copy your token now — it will not be displayed again'
		: 'For scripts and automation'}
	hasFooter={false}
	onclose={closeCreateDialog}
	size="3xl"
>
	{#if createdToken}
		<div class="space-y-4">
			<div
				class="space-y-2 rounded-none border-l-4 border-primary bg-primary/10 p-4 text-xs text-foreground"
			>
				<div class="flex items-center gap-2 font-semibold text-accent-text">
					<Check class="h-4 w-4" aria-hidden="true" />
					<span>Token</span>
				</div>
				<div class="relative mt-2">
					<div
						class="rounded-none border border-border bg-background p-3 pr-12 font-mono text-xs break-all text-success-text select-all"
					>
						{createdToken}
					</div>
					<button
						type="button"
						onclick={copyToken}
						class="absolute top-2 right-2 cursor-pointer rounded-none border border-border bg-card p-1.5 text-foreground transition-colors hover:bg-accent"
						title="Copy token"
						aria-label="Copy token"
					>
						{#if copied}
							<Check class="h-4 w-4 text-success-text" />
						{:else}
							<Copy class="h-4 w-4" />
						{/if}
					</button>
				</div>
			</div>

			<div
				class="flex items-start gap-2 rounded-none border-l-4 border-destructive bg-destructive/10 p-3 text-xs text-destructive-text"
			>
				<AlertTriangle class="mt-0.5 h-4 w-4 shrink-0" />
				<div>
					<p class="font-semibold">Save this token now</p>
					<p class="mt-0.5 text-muted-foreground">
						This token is shown once. Store it in a secrets manager or CI secret.
					</p>
				</div>
			</div>

			<div class="space-y-1.5 pt-2">
				<span class="text-xs font-semibold text-muted-foreground">Example usage</span>
				<pre
					class="overflow-x-auto rounded-none border border-border bg-background p-3 font-mono text-xs text-muted-foreground">curl {typeof window !==
					'undefined'
						? window.location.origin
						: ''}/carbonpanel.v1.UserService/ListUsers \
  -X POST \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer {createdToken}' \
  -d '{'{}'}'</pre>
			</div>

			<div class="flex items-center justify-end gap-3 border-t border-border pt-4">
				<CarbonButton kind="secondary" onclick={copyToken} class="rounded-none">
					{#if copied}
						<Check class="h-4 w-4" />
						Copied
					{:else}
						<Copy class="h-4 w-4" />
						Copy token
					{/if}
				</CarbonButton>
				<CarbonButton kind="primary" onclick={closeCreateDialog} class="rounded-none">
					Done
				</CarbonButton>
			</div>
		</div>
	{:else}
		<div class="space-y-4">
			<CarbonTextInput
				label="Token name *"
				placeholder="e.g. CI deployment, monitoring bot"
				bind:value={newTokenForm.name}
				disabled={creatingToken}
				helperText="Shown in the token list"
			/>

			<CarbonSelect
				label="Expiration duration"
				bind:value={newTokenForm.expiresInDays}
				disabled={creatingToken}
				helperText={newTokenForm.expiresInDays
					? `Token will expire after ${newTokenForm.expiresInDays} days`
					: 'Token will never expire unless revoked'}
			>
				<option value="">No expiration</option>
				<option value="7">7 days</option>
				<option value="30">30 days</option>
				<option value="90">90 days</option>
				<option value="365">1 year</option>
			</CarbonSelect>

			<div
				class="space-y-1 rounded-none border-l-4 border-primary bg-background p-3 text-xs text-muted-foreground"
			>
				<p class="font-semibold text-foreground">Security note:</p>
				<p>
					This token inherits all roles and permissions from this account ({user?.username}). Treat
					it like a password.
				</p>
			</div>

			<div class="flex items-center justify-end gap-3 border-t border-border pt-4">
				<CarbonButton
					kind="secondary"
					onclick={closeCreateDialog}
					disabled={creatingToken}
					class="rounded-none"
				>
					Cancel
				</CarbonButton>
				<CarbonButton
					kind="primary"
					onclick={createToken}
					disabled={creatingToken || !newTokenForm.name.trim()}
					class="rounded-none"
				>
					{#if creatingToken}
						<Loader2 class="h-4 w-4 animate-spin" />
						Creating…
					{:else}
						<KeyRound class="h-4 w-4" />
						Create token
					{/if}
				</CarbonButton>
			</div>
		</div>
	{/if}
</CarbonModal>
<CarbonConfirm
	bind:open={confirmDeleteOpen}
	title="Revoke API token?"
	message="Any automation using this token stops working immediately."
	confirmLabel="Revoke token"
	danger
	onconfirm={confirmDeleteToken}
	onclose={() => (pendingDeleteToken = null)}
>
	{#snippet details()}
		{#if pendingDeleteToken}{pendingDeleteToken.name}{/if}
	{/snippet}
</CarbonConfirm>
