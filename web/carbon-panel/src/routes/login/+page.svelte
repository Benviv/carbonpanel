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
	import { formatRpcError } from '$lib/api/rpc-error';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { goto } from '$app/navigation';
	import { asset, resolve } from '$app/paths';
	import { create } from '@bufbuild/protobuf';
	import { theme } from '$lib/display-preferences.svelte';
	import { authStore } from '$lib/stores/auth';
	import { rpcClient } from '$lib/api/rpc-client';
	import { silentCallOptions } from '$lib/api/rpc-client';
	import { ValidateInviteRequestSchema } from '$lib/proto/carbonpanel/v1/auth_pb';
	import { CarbonButton, CarbonTextInput, CarbonTabs, CarbonTag } from '$lib/components/carbon';
	import CarbonInactiveTabPanels from '$lib/components/carbon/CarbonInactiveTabPanels.svelte';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { toast } from 'svelte-sonner';
	import { Loader2, AlertCircle, TicketCheck, KeyRound, Shield } from '@lucide/svelte';

	// The build-selected session seam is `production` in the ordinary Panel and
	// `public-demo` in the isolated synthetic build. The public demo has no
	// credential backend: its AuthService only answers status/session reads.
	// Do not render a form that can only fail, and never issue login, register,
	// invite or OIDC calls from this route.
	const publicDemo = isPublicDemoSession();

	let mode = $state<'login' | 'register'>('login');
	let username = $state('');
	let email = $state('');
	let password = $state('');
	let confirmPassword = $state('');
	let loading = $state(false);
	let error = $state('');
	let statusPending = $state(true);
	let errorBanner = $state<HTMLDivElement>();
	let recoveryTrigger = $state<HTMLButtonElement>();
	let recoveryPanel = $state<HTMLDivElement>();

	async function showError(message: string) {
		error = message;
		await tick();
		errorBanner?.focus();
	}

	async function toggleRecovery(open: boolean) {
		showRecovery = open;
		recoveryKey = '';
		error = '';
		await tick();
		if (open) recoveryPanel?.querySelector('input')?.focus();
		else recoveryTrigger?.focus();
	}
	let authStatus = $state({
		enabled: false,
		firstUserSetup: false,
		allowRegistration: false
	});
	let oidcEnabled = $state(false);
	let localAuthEnabled = $state(true);

	// Recovery state
	let showRecovery = $state(false);
	let recoveryKey = $state('');

	// Two-factor step: set after a correct password for an account with an
	// authenticator. No session exists until the code is verified.
	let secondFactorChallenge = $state('');
	let useRecoveryCode = $state(false);
	let secondFactorCode = $state('');
	let secondFactorForm = $state<HTMLFormElement>();

	// Invite state
	let inviteCode = $state('');
	let inviteValid = $state(false);
	let inviteRequiresPin = $state(false);
	let inviteDescription = $state('');
	let invitePin = $state('');

	onMount(() => {
		if (publicDemo) return;
		void initializeSignIn();
	});

	async function initializeSignIn() {
		// Defence in depth: even a direct call cannot make the demo route probe
		// or mutate real auth state.
		if (publicDemo) return;

		const urlParams = new URLSearchParams(window.location.search);

		// Canonical OIDC error states from the callback. Never render raw IdP text.
		const oidcError = urlParams.get('error');
		if (oidcError) {
			void showError(oidcErrorMessage(oidcError));
			window.history.replaceState({}, '', '/login');
		}

		// The callback returns a one-time exchange code. The session token is
		// fetched with POST and never appears in a URL, Referer or history entry.
		const exchangeCode = urlParams.get('code');
		if (exchangeCode) {
			loading = true;
			window.history.replaceState({}, '', '/login');
			await fetch('/api/v1/auth/oidc/exchange', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				credentials: 'same-origin',
				body: JSON.stringify({ code: exchangeCode })
			})
				.then(async (resp) => {
					if (!resp.ok) throw new Error('oidc_degraded');
					const body = (await resp.json()) as { token?: string };
					if (!body.token) throw new Error('oidc_degraded');
					authStore.setToken(body.token);
					return authStore.validateSession();
				})
				.then((valid) => {
					loading = false;
					if (valid) return goto(resolve('/'));
					return showError('Session validation failed. Try again.');
				})
				.catch(() => {
					loading = false;
					return showError('SSO sign-in could not be completed. Try again.');
				});
		}

		// Check for invite code in URL
		const invite = urlParams.get('invite');

		// If already authenticated, redirect to home
		if ($authStore.isAuthenticated) {
			goto(resolve('/'));
			return;
		}

		// Check auth status
		authStore.checkAuthStatus().then(async (status) => {
			authStatus = status;
			statusPending = false;
			oidcEnabled = $authStore.oidcEnabled;
			localAuthEnabled = $authStore.localAuthEnabled;

			// If auth is disabled and not first user setup, redirect to home
			if (!status.enabled && !status.firstUserSetup) {
				goto(resolve('/'));
				return;
			}

			// If first user setup, show registration
			if (status.firstUserSetup) {
				mode = 'register';
				return;
			}

			// Validate invite code if present
			if (invite) {
				try {
					const resp = await rpcClient.auth.validateInvite(
						create(ValidateInviteRequestSchema, { code: invite }),
						silentCallOptions
					);
					if (resp.valid) {
						inviteCode = invite;
						inviteValid = true;
						inviteRequiresPin = resp.requiresPin;
						inviteDescription = resp.description;
						mode = 'register';
					}
				} catch {
					// Invalid invite, just show normal login
				}
				window.history.replaceState({}, '', '/login');
			}
		});
	}

	function finishSignIn() {
		toast.success('Signed in');
		setTimeout(() => {
			goto(resolve('/'));
		}, 100);
	}

	async function handleLogin() {
		error = '';
		loading = true;

		try {
			const response = await authStore.login(username, password);
			if (response.secondFactorRequired) {
				password = '';
				await startSecondFactor(response.secondFactorChallenge);
				return;
			}
			finishSignIn();
		} catch (err: unknown) {
			await showError(formatRpcError(err, 'Invalid username or password'));
			loading = false;
		}
	}

	async function startSecondFactor(challenge: string) {
		secondFactorChallenge = challenge;
		useRecoveryCode = false;
		secondFactorCode = '';
		loading = false;
		await tick();
		secondFactorForm?.querySelector('input')?.focus();
	}

	function cancelSecondFactor(message = '') {
		secondFactorChallenge = '';
		secondFactorCode = '';
		useRecoveryCode = false;
		loading = false;
		error = message;
	}

	async function toggleRecoveryCode() {
		useRecoveryCode = !useRecoveryCode;
		secondFactorCode = '';
		error = '';
		await tick();
		secondFactorForm?.querySelector('input')?.focus();
	}

	async function handleSecondFactor(e: Event) {
		e.preventDefault();
		error = '';
		loading = true;
		const code = secondFactorCode.trim();
		try {
			await authStore.verifySecondFactor(
				secondFactorChallenge,
				useRecoveryCode ? { recoveryCode: code } : { totpCode: code }
			);
			finishSignIn();
		} catch (err: unknown) {
			// An expired or used-up step, a lockout or disabled local sign-in
			// cannot be retried with another code: go back to the password.
			if (
				err instanceof ConnectError &&
				(err.code === Code.FailedPrecondition || err.code === Code.ResourceExhausted)
			) {
				cancelSecondFactor();
				await showError(formatRpcError(err, 'Sign in again.'));
				return;
			}
			loading = false;
			// Only a refused code means the code was wrong. Any other failure, such
			// as an unreachable server, may not have checked it: keep the step and
			// the typed code so the user can try again.
			if (!(err instanceof ConnectError) || err.code !== Code.Unauthenticated) {
				await showError(formatRpcError(err, 'Sign-in could not be completed. Try again.'));
				return;
			}
			secondFactorCode = '';
			await showError(
				useRecoveryCode
					? 'That recovery code is not valid or has already been used.'
					: 'That code is not valid. Wait for a new code and try again.'
			);
		}
	}

	async function handleRegister() {
		error = '';

		if (password !== confirmPassword) {
			await showError('Passwords do not match');
			return;
		}

		if (password.length < 12) {
			await showError('Password must be at least 12 characters');
			return;
		}

		loading = true;

		try {
			await authStore.register(
				username,
				email,
				password,
				inviteValid ? inviteCode : undefined,
				inviteValid && inviteRequiresPin ? invitePin : undefined
			);
			toast.success(authStatus.firstUserSetup ? 'Admin account created' : 'Account created');
			setTimeout(() => {
				goto(resolve('/'));
			}, 100);
		} catch (err: unknown) {
			await showError(formatRpcError(err, 'Registration failed'));
			loading = false;
		}
	}

	async function handleOIDCLogin() {
		try {
			const response = await (
				await import('$lib/api/rpc-client')
			).rpcClient.auth.getOIDCLoginURL({});
			if (response.loginUrl) {
				window.location.href = response.loginUrl;
			}
		} catch (err: unknown) {
			await showError(formatRpcError(err, 'Failed to initiate SSO login'));
		}
	}

	async function handleRecovery() {
		error = '';
		loading = true;
		try {
			await authStore.useRecoveryKey(recoveryKey);
			toast.success('Panel reset to first-user setup');
			window.location.reload();
		} catch (err: unknown) {
			await showError(formatRpcError(err, 'Invalid recovery key'));
			loading = false;
		}
	}

	function handleSubmit(e: Event) {
		e.preventDefault();

		if (mode === 'login') {
			handleLogin();
		} else {
			handleRegister();
		}
	}

	let showAuthTabs = $derived((authStatus.allowRegistration || inviteValid) && localAuthEnabled);
	const authTabs = [
		{ id: 'login', label: 'Sign in' },
		{ id: 'register', label: 'Register' }
	];

	// Canonical, operator-safe messages for OIDC callback errors. Raw IdP error
	// descriptions and claim values are never rendered.
	const oidcErrorMessages: Record<string, string> = {
		invalid_state: 'The sign-in request expired or was already used. Try again.',
		expired_login: 'The sign-in request expired. Try again.',
		invalid_issuer: 'The identity provider did not match the configured issuer.',
		access_denied: 'Access was denied by the identity provider.',
		no_mapped_roles: 'This account has no mapped Carbon Panel role. Ask an administrator.',
		membership_check_failed: 'Could not verify group membership. Try again.',
		oidc_degraded: 'SSO is temporarily unavailable. A local administrator can still sign in.',
		locked_out: 'Too many sign-in attempts. Wait before retrying.',
		link_invalid: 'The link request expired or the session changed. Sign in locally to try again.',
		link_required: 'This identity requires an administrator to link it to an account.',
		role_conflict: 'A role conflict blocked sign-in. Ask an administrator to review role mapping.',
		account_disabled: 'This account is disabled.'
	};

	function oidcErrorMessage(code: string): string {
		return oidcErrorMessages[code] ?? 'SSO sign-in failed. Try again.';
	}
</script>

<svelte:head>
	<title>{publicDemo ? 'Carbon Panel — Public demo' : 'Carbon Panel — Sign in'}</title>
</svelte:head>

<main
	data-testid="login-page"
	class="flex min-h-screen items-center justify-center rounded-none bg-background p-4 font-sans text-foreground"
>
	<div
		class="motion-scale-in w-full max-w-md rounded-none border border-border bg-card p-5 shadow-2xl sm:p-8"
	>
		<!-- Header -->
		<div class="mb-8 text-center">
			<div class="mb-2 flex items-center justify-center gap-3">
				<img
					src={asset($theme === 'dark' ? 'brand-mark-light.svg' : 'brand-mark-dark.svg')}
					alt=""
					class="h-8 w-8"
				/>
				<h1 class="text-2xl font-semibold tracking-wide text-foreground">Carbon Panel</h1>
			</div>
			{#if publicDemo}
				<p class="text-xs text-muted-foreground">Isolated synthetic demo session</p>
			{:else if authStatus.firstUserSetup}
				<p class="text-xs text-muted-foreground">Create the initial administrator account.</p>
			{:else}
				<p class="text-xs text-muted-foreground">Minecraft server management</p>
			{/if}
		</div>

		{#if publicDemo}
			<div data-testid="public-demo-login-notice" class="space-y-4">
				<div class="flex items-center justify-center gap-2">
					<CarbonTag data-demo-login-badge type="blue" size="sm" style="text-transform: none">
						Demo
					</CarbonTag>
					<span class="text-xs font-medium text-foreground">Public demo</span>
				</div>
				<p class="text-sm leading-relaxed text-muted-foreground">
					This is an isolated synthetic public demo. Sign-in is disabled, and no real account,
					controller, or Docker host is connected.
				</p>
				<p class="text-xs leading-relaxed text-muted-foreground">
					You are browsing sample servers as a demo operator. Everything here stays in this tab and
					resets when you reload.
				</p>
				<CarbonButton
					class="w-full justify-center rounded-none"
					data-testid="public-demo-login-continue"
					onclick={() => goto(resolve('/servers'))}
				>
					Return to the demo servers
				</CarbonButton>
			</div>
		{:else if secondFactorChallenge}
			<form
				bind:this={secondFactorForm}
				onsubmit={handleSecondFactor}
				class="motion-fade-in space-y-4"
				aria-labelledby="second-factor-heading"
				data-testid="auth-second-factor"
			>
				{#if error}
					{#key error}
						<div
							bind:this={errorBanner}
							tabindex="-1"
							role="alert"
							class="motion-rise-in mb-6 flex items-start gap-2.5 rounded-none border-l-4 border-destructive bg-destructive/10 p-4 text-xs text-destructive-text"
						>
							<AlertCircle class="mt-0.5 h-4 w-4 shrink-0" />
							<span>{error}</span>
						</div>
					{/key}
				{/if}
				<div class="space-y-1">
					<h2 id="second-factor-heading" class="text-sm font-semibold text-foreground">
						Two-factor authentication
					</h2>
					<p class="text-xs text-muted-foreground">
						{useRecoveryCode
							? 'Enter one of your recovery codes. Each code works once.'
							: 'Enter the 6-digit code from your authenticator app.'}
					</p>
				</div>
				{#if useRecoveryCode}
					<CarbonTextInput
						label="Recovery code"
						autocomplete="off"
						autocapitalize="characters"
						spellcheck="false"
						placeholder="XXXX-XXXX-XXXX-XXXX"
						data-testid="auth-second-factor-recovery-code"
						bind:value={secondFactorCode}
						required
						disabled={loading}
					/>
				{:else}
					<CarbonTextInput
						label="Authentication code"
						autocomplete="one-time-code"
						inputmode="numeric"
						pattern="[0-9 ]*"
						maxlength={7}
						placeholder="123456"
						data-testid="auth-second-factor-code"
						bind:value={secondFactorCode}
						required
						disabled={loading}
					/>
				{/if}
				<CarbonButton
					type="submit"
					class="w-full justify-center rounded-none"
					disabled={loading || !secondFactorCode.trim()}
					{loading}
				>
					{loading ? 'Verifying…' : 'Verify'}
				</CarbonButton>
				<div class="flex flex-wrap items-center justify-between gap-2">
					<button
						type="button"
						class="inline-flex min-h-6 cursor-pointer items-center rounded-none px-2 py-1 text-xs text-muted-foreground transition-colors hover:text-foreground"
						onclick={toggleRecoveryCode}
						disabled={loading}
					>
						{useRecoveryCode ? 'Use your authenticator app' : 'Use a recovery code'}
					</button>
					<button
						type="button"
						class="inline-flex min-h-6 cursor-pointer items-center rounded-none px-2 py-1 text-xs text-muted-foreground transition-colors hover:text-foreground"
						onclick={() => cancelSecondFactor()}
						disabled={loading}
					>
						Back to sign in
					</button>
				</div>
			</form>
		{:else}
			{#if error}
				{#key error}
					<div
						bind:this={errorBanner}
						tabindex="-1"
						role="alert"
						class="motion-rise-in mb-6 flex items-start gap-2.5 rounded-none border-l-4 border-destructive bg-destructive/10 p-4 text-xs text-destructive-text"
					>
						<AlertCircle class="mt-0.5 h-4 w-4 shrink-0" />
						<span>{error}</span>
					</div>
				{/key}
			{/if}

			{#if statusPending}
				<p role="status" class="text-sm text-muted-foreground">Checking sign-in options…</p>
			{:else if authStatus.firstUserSetup}
				<!-- First User Setup Form -->
				<form onsubmit={handleSubmit} class="space-y-4">
					<CarbonTextInput
						label="Admin username"
						autocomplete="username"
						placeholder="Choose admin username"
						data-testid="auth-bootstrap-username"
						bind:value={username}
						required
						disabled={loading}
					/>
					<CarbonTextInput
						type="email"
						autocomplete="email"
						label="Email (optional)"
						placeholder="admin@example.com"
						bind:value={email}
						disabled={loading}
					/>
					<CarbonTextInput
						revealable
						type="password"
						label="Password"
						autocomplete="new-password"
						placeholder="Minimum 12 characters"
						data-testid="auth-bootstrap-password"
						bind:value={password}
						required
						disabled={loading}
					/>
					<CarbonTextInput
						revealable
						type="password"
						label="Confirm password"
						autocomplete="new-password"
						placeholder="Repeat password"
						data-testid="auth-bootstrap-password-confirm"
						bind:value={confirmPassword}
						required
						disabled={loading}
					/>

					<div
						class="rounded-none border-l-4 border-primary bg-background p-3.5 text-xs text-muted-foreground"
					>
						{#if oidcEnabled}
							A local admin account is required for initial setup, even with SSO enabled, so the
							panel stays manageable if the identity provider is unavailable.
						{:else}
							This account will have full administrator permissions.
						{/if}
					</div>

					<CarbonButton
						type="submit"
						class="w-full justify-center rounded-none"
						disabled={loading}
						{loading}
					>
						{loading ? 'Creating admin account…' : 'Create admin account'}
					</CarbonButton>
				</form>
			{:else}
				{#if showAuthTabs}
					<CarbonTabs idPrefix="auth" tabs={authTabs} bind:selectedTab={mode} class="mb-6" />
					<CarbonInactiveTabPanels tabs={authTabs} selectedTab={mode} idPrefix="auth" />
				{/if}

				{#if mode === 'login'}
					<div
						role={showAuthTabs ? 'tabpanel' : undefined}
						id="auth-panel-login"
						aria-labelledby={showAuthTabs ? 'auth-tab-login' : undefined}
						class="focus-ring motion-fade-in space-y-4"
						tabindex={showAuthTabs ? 0 : undefined}
					>
						{#if localAuthEnabled}
							<form onsubmit={handleSubmit} class="space-y-4">
								<CarbonTextInput
									label="Username"
									autocomplete="username"
									placeholder="username"
									data-testid="auth-login-username"
									bind:value={username}
									required
									disabled={loading}
								/>
								<CarbonTextInput
									revealable
									type="password"
									label="Password"
									autocomplete="current-password"
									placeholder="••••••••"
									data-testid="auth-login-password"
									bind:value={password}
									required
									disabled={loading}
								/>
								<CarbonButton
									type="submit"
									class="w-full justify-center rounded-none"
									disabled={loading}
									{loading}
								>
									{loading ? 'Signing in…' : 'Sign in'}
								</CarbonButton>
							</form>
						{/if}

						{#if oidcEnabled}
							{#if localAuthEnabled}
								<div class="relative my-6 text-center">
									<div class="absolute inset-0 flex items-center">
										<div class="w-full border-t border-border"></div>
									</div>
									<span
										class="relative bg-card px-3 text-xs tracking-wider text-muted-foreground uppercase"
									>
										Or
									</span>
								</div>
							{/if}
							<CarbonButton
								kind={localAuthEnabled ? 'tertiary' : 'primary'}
								class="w-full justify-center rounded-none"
								onclick={handleOIDCLogin}
								disabled={loading}
							>
								<Shield class="h-4 w-4" />
								Sign in with SSO
							</CarbonButton>
						{/if}
					</div>
				{:else}
					<!-- Registration Form -->
					<div
						role={showAuthTabs ? 'tabpanel' : undefined}
						id="auth-panel-register"
						aria-labelledby={showAuthTabs ? 'auth-tab-register' : undefined}
						class="focus-ring"
						tabindex={showAuthTabs ? 0 : undefined}
					>
						<form onsubmit={handleSubmit} class="motion-fade-in space-y-4">
							{#if inviteValid && inviteDescription}
								<div
									class="flex items-center gap-2 rounded-none border-l-4 border-success bg-success/15 p-3 text-xs text-success-text"
								>
									<TicketCheck class="h-4 w-4 shrink-0" />
									<span>{inviteDescription}</span>
								</div>
							{/if}
							<CarbonTextInput
								label="Username"
								autocomplete="username"
								placeholder="Choose a username"
								bind:value={username}
								required
								disabled={loading}
							/>
							<CarbonTextInput
								type="email"
								autocomplete="email"
								label="Email (optional)"
								placeholder="your@email.com"
								bind:value={email}
								disabled={loading}
							/>
							<CarbonTextInput
								revealable
								type="password"
								label="Password"
								autocomplete="new-password"
								placeholder="Minimum 12 characters"
								bind:value={password}
								required
								disabled={loading}
							/>
							<CarbonTextInput
								revealable
								type="password"
								label="Confirm password"
								placeholder="Repeat password"
								bind:value={confirmPassword}
								required
								disabled={loading}
							/>
							{#if inviteValid && inviteRequiresPin}
								<CarbonTextInput
									revealable
									type="password"
									label="Invite PIN"
									autocomplete="off"
									placeholder="PIN"
									bind:value={invitePin}
									required
									disabled={loading}
								/>
							{/if}
							<CarbonButton
								type="submit"
								class="w-full justify-center rounded-none"
								disabled={loading}
							>
								{#if loading}
									<Loader2 class="h-4 w-4 animate-spin" />
									Creating account…
								{:else}
									Create account
								{/if}
							</CarbonButton>
						</form>
					</div>
				{/if}
			{/if}

			<!-- Recovery Drawer / Options -->
			{#if showRecovery}
				<div bind:this={recoveryPanel} class="mt-6 space-y-4 border-t border-border pt-6">
					<div
						class="rounded-none border-l-4 border-destructive bg-destructive/10 p-3.5 text-xs text-destructive-text"
					>
						<div class="mb-1 font-semibold">Warning: Destructive Reset</div>
						This will reset panel authentication and delete all users, sessions, and invites. Server files
						and data are preserved.
					</div>
					<CarbonTextInput
						revealable
						type="password"
						label="Recovery Key"
						autocomplete="off"
						placeholder="Paste the recovery key"
						bind:value={recoveryKey}
						disabled={loading}
					/>
					<div class="flex items-center gap-2">
						<CarbonButton
							kind="secondary"
							class="w-1/2 justify-center rounded-none"
							onclick={() => toggleRecovery(false)}
							disabled={loading}
						>
							Cancel
						</CarbonButton>
						<CarbonButton
							kind="danger"
							class="w-1/2 justify-center rounded-none"
							onclick={handleRecovery}
							disabled={loading || !recoveryKey}
						>
							{#if loading}
								<Loader2 class="h-4 w-4 animate-spin" />
								Resetting…
							{:else}
								Reset panel
							{/if}
						</CarbonButton>
					</div>
				</div>
			{:else if !statusPending && !authStatus.firstUserSetup}
				<div class="mt-6 border-t border-border pt-4 text-center">
					<button
						type="button"
						class="inline-flex min-h-6 cursor-pointer items-center gap-1.5 rounded-none px-2 py-1 text-xs text-muted-foreground transition-colors hover:text-foreground"
						bind:this={recoveryTrigger}
						onclick={() => toggleRecovery(true)}
					>
						<KeyRound class="h-3.5 w-3.5" />
						Lost access? Use a recovery key
					</button>
				</div>
			{/if}

			{#if $authStore.anonymousAccessEnabled}
				<div class="relative my-4 text-center">
					<div class="absolute inset-0 flex items-center">
						<div class="w-full border-t border-border"></div>
					</div>
					<span
						class="relative bg-card px-3 text-xs tracking-wider text-muted-foreground uppercase"
					>
						Or
					</span>
				</div>
				<CarbonButton
					kind="ghost"
					class="w-full justify-center rounded-none"
					onclick={() => goto(resolve('/'))}
				>
					Continue as guest
				</CarbonButton>
			{/if}
		{/if}
	</div>
</main>
