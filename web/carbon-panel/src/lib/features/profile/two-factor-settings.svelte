<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount } from 'svelte';
	import { CarbonErrorState, CarbonInlineLoading, CarbonTag } from '$lib/components/carbon';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { formatRpcError } from '$lib/api/rpc-error';
	import type { GetTwoFactorStatusResponse } from '$lib/proto/carbonpanel/v1/auth_pb';

	interface Props {
		/** The signed-in account's provider; only local accounts have a password to protect. */
		authProvider: string;
	}

	let { authProvider }: Props = $props();

	// Few enough that the user should make new codes before running out.
	const LOW_RECOVERY_CODES = 3;

	let isLocalAccount = $derived(!authProvider || authProvider === 'local');

	let status = $state<GetTwoFactorStatusResponse | null>(null);
	let loading = $state(true);
	let loadError = $state<string | null>(null);

	let enabledOn = $derived(
		status?.enabledAt
			? new Date(Number(status.enabledAt.seconds) * 1000).toLocaleDateString(undefined, {
					year: 'numeric',
					month: 'long',
					day: 'numeric'
				})
			: null
	);

	onMount(() => {
		// An account without a local password has nothing here to manage.
		if (isLocalAccount) void loadStatus();
	});

	async function loadStatus() {
		loading = true;
		loadError = null;
		try {
			status = await rpcClient.auth.getTwoFactorStatus({}, silentCallOptions);
		} catch (err) {
			loadError = formatRpcError(err, 'Two-factor status could not be loaded.');
		} finally {
			loading = false;
		}
	}
</script>

<section class="space-y-3 border-t border-border pt-4" aria-labelledby="two-factor-heading">
	<div class="flex items-center justify-between gap-3">
		<h3 id="two-factor-heading" class="text-sm font-semibold text-foreground">
			Two-factor authentication
		</h3>
		{#if status && isLocalAccount}
			<CarbonTag type={status.enabled ? 'green' : 'gray'} size="sm">
				{status.enabled ? 'On' : 'Off'}
			</CarbonTag>
		{/if}
	</div>

	{#if !isLocalAccount}
		<p class="text-xs text-muted-foreground" data-testid="two-factor-sso">
			This account signs in through single sign-on. Two-factor authentication is handled by your
			identity provider.
		</p>
	{:else if loading}
		<CarbonInlineLoading description="Loading two-factor status…" />
	{:else if loadError || !status}
		<CarbonErrorState
			title="Two-factor status unavailable"
			message={loadError ?? 'Two-factor status could not be loaded.'}
			onretry={loadStatus}
		/>
	{:else}
		<p class="text-xs text-muted-foreground">
			{#if status.enabled}
				Sign-in asks for a code from your authenticator app after your password{enabledOn
					? `. Turned on ${enabledOn}`
					: ''}.
			{:else}
				Ask for a code from an authenticator app after your password, so a stolen password alone
				cannot open this account.
			{/if}
		</p>

		{#if status.enabled}
			<div
				class="flex items-center justify-between rounded-none border border-border bg-background p-3"
			>
				<span class="text-xs text-muted-foreground">Recovery codes left</span>
				<CarbonTag
					type={status.recoveryCodesRemaining <= LOW_RECOVERY_CODES ? 'red' : 'gray'}
					size="sm"
				>
					{status.recoveryCodesRemaining}
				</CarbonTag>
			</div>
			{#if status.recoveryCodesRemaining <= LOW_RECOVERY_CODES}
				<p class="text-xs text-destructive-text" data-testid="two-factor-low-codes">
					{status.recoveryCodesRemaining === 0
						? 'No recovery codes left.'
						: `Only ${status.recoveryCodesRemaining} recovery ${status.recoveryCodesRemaining === 1 ? 'code' : 'codes'} left.`}
					Create new ones so you can still sign in without your authenticator.
				</p>
			{/if}
		{/if}

		{#if !status.canManage}
			<p class="text-xs text-muted-foreground" data-testid="two-factor-needs-password-session">
				Sign in with your password to change two-factor settings. Single sign-on sessions and API
				tokens cannot change them.
			</p>
		{/if}
	{/if}
</section>
