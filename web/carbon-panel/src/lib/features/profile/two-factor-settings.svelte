<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount, tick } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { Check, Copy, Download, ExternalLink, ShieldCheck, ShieldOff } from '@lucide/svelte';
	import {
		CarbonButton,
		CarbonErrorState,
		CarbonInlineLoading,
		CarbonModal,
		CarbonTag,
		CarbonTextInput
	} from '$lib/components/carbon';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { formatRpcError } from '$lib/api/rpc-error';
	import { otpauthQrDataUrl } from '$lib/utils/otpauth-qr';
	import { Code, ConnectError } from '@connectrpc/connect';
	import type { GetTwoFactorStatusResponse } from '$lib/proto/carbonpanel/v1/auth_pb';

	interface Props {
		/** The signed-in account's provider; only local accounts have a password to protect. */
		authProvider: string;
		username: string;
	}

	let { authProvider, username }: Props = $props();

	// Few enough that the user should make new codes before running out.
	const LOW_RECOVERY_CODES = 3;

	let isLocalAccount = $derived(!authProvider || authProvider === 'local');

	let status = $state<GetTwoFactorStatusResponse | null>(null);
	let loading = $state(true);
	let loadError = $state<string | null>(null);

	type Dialog = 'enable' | 'disable' | 'regenerate' | null;
	type EnableStep = 'password' | 'setup' | 'codes';
	let dialog = $state<Dialog>(null);
	let dialogOpen = $state(false);
	let enableStep = $state<EnableStep>('password');
	let busy = $state(false);
	let formError = $state('');

	let password = $state('');
	let code = $state('');
	let useRecoveryCode = $state(false);
	let secret = $state('');
	let otpauthUri = $state('');
	let accountName = $state('');
	let issuer = $state('');
	let recoveryCodes = $state<string[]>([]);
	let codesSaved = $state(false);
	let secretCopied = $state(false);
	// Set once the server accepted a change, so closing the dialog reloads status.
	let statusChanged = false;

	let groupedSecret = $derived(secret.match(/.{1,4}/g)?.join(' ') ?? '');
	let qrDataUrl = $derived(otpauthQrDataUrl(otpauthUri));
	let heading = $state<HTMLElement | null>(null);
	let showingCodes = $derived(
		(dialog === 'enable' && enableStep === 'codes') ||
			(dialog === 'regenerate' && recoveryCodes.length > 0)
	);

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

	// The server's messages are short lower-case phrases; lead with a capital.
	function errorText(err: unknown, fallback: string): string {
		const text = formatRpcError(err, fallback);
		return text.charAt(0).toUpperCase() + text.slice(1);
	}

	function resetForm() {
		password = '';
		code = '';
		useRecoveryCode = false;
		secret = '';
		otpauthUri = '';
		accountName = '';
		issuer = '';
		recoveryCodes = [];
		codesSaved = false;
		secretCopied = false;
		formError = '';
		busy = false;
	}

	function open(next: Exclude<Dialog, null>) {
		resetForm();
		enableStep = 'password';
		dialog = next;
		dialogOpen = true;
	}

	// CarbonModal calls onclose only for its own close paths (Escape, backdrop,
	// close button), so the dialog's buttons run the same cleanup here.
	function close() {
		if (!beforeClose()) return;
		dialogOpen = false;
		handleClosed();
	}

	function handleClosed() {
		const changed = statusChanged;
		statusChanged = false;
		dialog = null;
		resetForm();
		if (changed) void reloadAfterChange();
	}

	// A change swaps the section's buttons, so the one that opened the dialog
	// is gone and the dialog cannot return focus to it. Give focus to the
	// section heading instead, unless the user has already moved on.
	async function reloadAfterChange() {
		await loadStatus();
		await tick();
		const active = document.activeElement;
		if (!active || active === document.body) heading?.focus();
	}

	// Recovery codes are shown once. Keep the dialog open until the user says
	// they saved them, and never while a request is in flight.
	function beforeClose(): boolean {
		if (busy) return false;
		return !showingCodes || codesSaved;
	}

	async function beginEnrollment(event: SubmitEvent) {
		event.preventDefault();
		if (!password) return;
		busy = true;
		formError = '';
		try {
			const resp = await rpcClient.auth.beginTwoFactorEnrollment({ password }, silentCallOptions);
			secret = resp.secret;
			otpauthUri = resp.otpauthUri;
			accountName = resp.accountName;
			issuer = resp.issuer;
			password = '';
			enableStep = 'setup';
		} catch (err) {
			formError = errorText(err, 'Two-factor setup could not start.');
		} finally {
			busy = false;
		}
	}

	async function confirmEnrollment(event: SubmitEvent) {
		event.preventDefault();
		if (!code.trim()) return;
		busy = true;
		formError = '';
		try {
			const resp = await rpcClient.auth.confirmTwoFactorEnrollment(
				{ totpCode: code.trim() },
				silentCallOptions
			);
			recoveryCodes = resp.recoveryCodes;
			statusChanged = true;
			code = '';
			enableStep = 'codes';
			toast.success('Two-factor authentication is on');
		} catch (err) {
			code = '';
			formError = errorText(err, 'Two-factor authentication could not be turned on.');
			// The pending secret expired, or the state changed in another tab:
			// start again from the password.
			if (err instanceof ConnectError && err.code === Code.FailedPrecondition) {
				secret = '';
				otpauthUri = '';
				enableStep = 'password';
			}
		} finally {
			busy = false;
		}
	}

	async function disable(event: SubmitEvent) {
		event.preventDefault();
		if (!password || !code.trim()) return;
		busy = true;
		formError = '';
		try {
			await rpcClient.auth.disableTwoFactor(
				{
					password,
					totpCode: useRecoveryCode ? '' : code.trim(),
					recoveryCode: useRecoveryCode ? code.trim() : ''
				},
				silentCallOptions
			);
			toast.success('Two-factor authentication is off');
			statusChanged = true;
			busy = false;
			close();
		} catch (err) {
			code = '';
			formError = errorText(err, 'Two-factor authentication could not be turned off.');
			busy = false;
		}
	}

	async function regenerate(event: SubmitEvent) {
		event.preventDefault();
		if (!password || !code.trim()) return;
		busy = true;
		formError = '';
		try {
			const resp = await rpcClient.auth.regenerateRecoveryCodes(
				{
					password,
					totpCode: code.trim()
				},
				silentCallOptions
			);
			recoveryCodes = resp.recoveryCodes;
			statusChanged = true;
			password = '';
			code = '';
			toast.success('New recovery codes created');
		} catch (err) {
			code = '';
			formError = errorText(err, 'New recovery codes could not be created.');
		} finally {
			busy = false;
		}
	}

	async function copyText(text: string, label: string) {
		try {
			await navigator.clipboard.writeText(text);
			toast.success(`${label} copied`);
			return true;
		} catch {
			toast.error(`${label} could not be copied`);
			return false;
		}
	}

	async function copySecret() {
		if (await copyText(secret, 'Secret')) {
			secretCopied = true;
			setTimeout(() => (secretCopied = false), 2000);
		}
	}

	function recoveryCodesText(): string {
		return [
			`Carbon Panel recovery codes for ${username}`,
			'Each code signs in once when your authenticator app is unavailable.',
			'',
			...recoveryCodes,
			''
		].join('\n');
	}

	function downloadCodes() {
		const blob = new Blob([recoveryCodesText()], { type: 'text/plain' });
		const url = URL.createObjectURL(blob);
		const link = document.createElement('a');
		link.href = url;
		link.download = 'carbon-panel-recovery-codes.txt';
		document.body.appendChild(link);
		link.click();
		link.remove();
		URL.revokeObjectURL(url);
	}

	let dialogTitle = $derived.by(() => {
		if (dialog === 'disable') return 'Turn off two-factor authentication';
		if (dialog === 'regenerate')
			return recoveryCodes.length ? 'Save your new recovery codes' : 'New recovery codes';
		if (enableStep === 'codes') return 'Save your recovery codes';
		return 'Turn on two-factor authentication';
	});

	let dialogDescription = $derived.by(() => {
		if (dialog === 'disable')
			return 'Sign-in will need only your password. Confirm with your password and a code.';
		if (dialog === 'regenerate')
			return recoveryCodes.length
				? 'Your earlier recovery codes no longer work. These are shown once.'
				: 'Your earlier recovery codes stop working once new ones are created.';
		if (enableStep === 'password') return 'Confirm your password to start.';
		if (enableStep === 'setup') return 'Add this account to your authenticator app.';
		return 'Each code signs in once if you lose your authenticator. They are shown once.';
	});
</script>

<section class="space-y-3 border-t border-border pt-4" aria-labelledby="two-factor-heading">
	<div class="flex items-center justify-between gap-3">
		<h3
			id="two-factor-heading"
			bind:this={heading}
			tabindex="-1"
			class="text-sm font-semibold text-foreground focus:outline-2 focus:outline-offset-2 focus:outline-ring"
		>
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
		{:else if status.enabled}
			<div class="flex flex-wrap gap-2">
				<CarbonButton kind="secondary" size="sm" onclick={() => open('regenerate')}>
					New recovery codes
				</CarbonButton>
				<CarbonButton
					kind="ghost"
					size="sm"
					class="text-destructive-text hover:bg-destructive/20"
					onclick={() => open('disable')}
				>
					<ShieldOff class="h-4 w-4" />
					Turn off
				</CarbonButton>
			</div>
		{:else}
			<CarbonButton size="sm" onclick={() => open('enable')}>
				<ShieldCheck class="h-4 w-4" />
				Turn on two-factor authentication
			</CarbonButton>
		{/if}
	{/if}
</section>

<CarbonModal
	bind:open={dialogOpen}
	title={dialogTitle}
	description={dialogDescription}
	hasFooter={false}
	size="md"
	{beforeClose}
	onclose={handleClosed}
>
	<div class="space-y-4" data-testid="two-factor-dialog">
		{#if formError}
			<p
				class="rounded-none border-l-4 border-destructive bg-destructive/10 p-3 text-xs text-destructive-text"
				role="alert"
			>
				{formError}
			</p>
		{/if}

		{#if showingCodes}
			<ol
				class="grid grid-cols-1 gap-2 rounded-none border border-border bg-background p-3 font-mono text-sm sm:grid-cols-2"
				aria-label="Recovery codes"
				data-testid="two-factor-recovery-codes"
			>
				{#each recoveryCodes as recoveryCode (recoveryCode)}
					<li class="select-all">{recoveryCode}</li>
				{/each}
			</ol>
			<div class="flex flex-wrap gap-2">
				<CarbonButton
					kind="secondary"
					size="sm"
					onclick={() => copyText(recoveryCodes.join('\n'), 'Recovery codes')}
				>
					<Copy class="h-4 w-4" />
					Copy codes
				</CarbonButton>
				<CarbonButton kind="secondary" size="sm" onclick={downloadCodes}>
					<Download class="h-4 w-4" />
					Download
				</CarbonButton>
			</div>
			{#if dialog === 'enable'}
				<p class="text-xs text-muted-foreground">
					Your other sessions were signed out. This browser stays signed in.
				</p>
			{/if}
			<label class="flex cursor-pointer items-start gap-2 text-sm text-foreground">
				<input
					type="checkbox"
					class="mt-0.5 h-4 w-4 accent-primary"
					bind:checked={codesSaved}
					data-testid="two-factor-codes-saved"
				/>
				<span>I have saved these recovery codes somewhere safe</span>
			</label>
			<div class="flex justify-end border-t border-border pt-4">
				<CarbonButton disabled={!codesSaved} onclick={close}>Done</CarbonButton>
			</div>
		{:else if dialog === 'enable' && enableStep === 'password'}
			<form class="space-y-4" onsubmit={beginEnrollment}>
				<CarbonTextInput
					revealable
					type="password"
					label="Current password"
					autocomplete="current-password"
					bind:value={password}
					required
					disabled={busy}
					data-testid="two-factor-password"
				/>
				<div class="flex justify-end gap-3 border-t border-border pt-4">
					<CarbonButton kind="secondary" onclick={close} disabled={busy}>Cancel</CarbonButton>
					<CarbonButton type="submit" disabled={busy || !password} loading={busy}>
						Continue
					</CarbonButton>
				</div>
			</form>
		{:else if dialog === 'enable' && enableStep === 'setup'}
			<form class="space-y-4" onsubmit={confirmEnrollment}>
				<ol class="list-decimal space-y-1 pl-5 text-xs text-muted-foreground">
					<li>In your authenticator app, add an account.</li>
					<li>
						Scan the QR code, enter the key below as a time-based key, or open the link on this
						device.
					</li>
					<li>Type the 6-digit code the app shows.</li>
				</ol>
				{#if qrDataUrl}
					<img
						src={qrDataUrl}
						alt="QR code for adding this account to an authenticator app"
						width="176"
						height="176"
						class="mx-auto block border border-border"
						data-testid="two-factor-qr"
					/>
				{/if}
				<div class="space-y-1.5">
					<span class="text-xs font-semibold text-muted-foreground" id="two-factor-secret-label">
						Setup key for {accountName || username}{issuer ? ` (${issuer})` : ''}
					</span>
					<div class="relative">
						<p
							class="rounded-none border border-border bg-background p-3 pr-12 font-mono text-sm break-words text-foreground select-all"
							aria-labelledby="two-factor-secret-label"
							data-testid="two-factor-secret"
						>
							{groupedSecret}
						</p>
						<button
							type="button"
							onclick={copySecret}
							class="absolute top-2 right-2 cursor-pointer rounded-none border border-border bg-card p-1.5 text-foreground transition-colors hover:bg-accent"
							title="Copy setup key"
							aria-label="Copy setup key"
						>
							{#if secretCopied}
								<Check class="h-4 w-4 text-success-text" />
							{:else}
								<Copy class="h-4 w-4" />
							{/if}
						</button>
					</div>
					<!-- eslint-disable svelte/no-navigation-without-resolve -- otpauth: URI for the authenticator app, not an app route -->
					<a
						href={otpauthUri}
						class="inline-flex items-center gap-1 text-xs text-accent-text underline-offset-2 hover:underline"
						data-testid="two-factor-otpauth-link"
					>
						<ExternalLink class="h-3.5 w-3.5" />
						Open in authenticator app
					</a>
					<!-- eslint-enable svelte/no-navigation-without-resolve -->
				</div>
				<CarbonTextInput
					label="Authentication code"
					autocomplete="one-time-code"
					inputmode="numeric"
					pattern="[0-9 ]*"
					maxlength={7}
					placeholder="123456"
					bind:value={code}
					required
					disabled={busy}
					data-testid="two-factor-code"
				/>
				<div class="flex justify-end gap-3 border-t border-border pt-4">
					<CarbonButton kind="secondary" onclick={close} disabled={busy}>Cancel</CarbonButton>
					<CarbonButton type="submit" disabled={busy || !code.trim()} loading={busy}>
						Turn on
					</CarbonButton>
				</div>
			</form>
		{:else if dialog === 'disable' || dialog === 'regenerate'}
			<form class="space-y-4" onsubmit={dialog === 'disable' ? disable : regenerate}>
				<CarbonTextInput
					revealable
					type="password"
					label="Current password"
					autocomplete="current-password"
					bind:value={password}
					required
					disabled={busy}
					data-testid="two-factor-password"
				/>
				{#if useRecoveryCode}
					<CarbonTextInput
						label="Recovery code"
						autocomplete="off"
						autocapitalize="characters"
						spellcheck="false"
						placeholder="XXXX-XXXX-XXXX-XXXX"
						bind:value={code}
						required
						disabled={busy}
						data-testid="two-factor-recovery-code"
					/>
				{:else}
					<CarbonTextInput
						label="Authentication code"
						autocomplete="one-time-code"
						inputmode="numeric"
						pattern="[0-9 ]*"
						maxlength={7}
						placeholder="123456"
						bind:value={code}
						required
						disabled={busy}
						data-testid="two-factor-code"
					/>
				{/if}
				{#if dialog === 'disable'}
					<button
						type="button"
						class="inline-flex min-h-6 cursor-pointer items-center rounded-none px-0 py-1 text-xs text-muted-foreground transition-colors hover:text-foreground"
						onclick={() => {
							useRecoveryCode = !useRecoveryCode;
							code = '';
							formError = '';
						}}
						disabled={busy}
					>
						{useRecoveryCode ? 'Use your authenticator app' : 'Use a recovery code'}
					</button>
				{/if}
				<div class="flex justify-end gap-3 border-t border-border pt-4">
					<CarbonButton kind="secondary" onclick={close} disabled={busy}>Cancel</CarbonButton>
					<CarbonButton
						type="submit"
						kind={dialog === 'disable' ? 'danger' : 'primary'}
						disabled={busy || !password || !code.trim()}
						loading={busy}
					>
						{dialog === 'disable' ? 'Turn off' : 'Create new codes'}
					</CarbonButton>
				</div>
			</form>
		{/if}
	</div>
</CarbonModal>
