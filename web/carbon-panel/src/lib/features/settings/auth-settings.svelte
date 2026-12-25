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
	import { replaceState } from '$app/navigation';
	import { resolve } from '$app/paths';
	import { page } from '$app/state';
	import { create } from '@bufbuild/protobuf';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { authStore, canUpdateSettings } from '$lib/stores/auth';
	import { toast } from 'svelte-sonner';
	import { UpdateAuthSettingsRequestSchema } from '$lib/proto/carbonpanel/v1/auth_pb';
	import type { GetAuthConfigResponse } from '$lib/proto/carbonpanel/v1/auth_pb';
	import { Shield, Loader2, Check, X, Save, KeyRound, Globe } from '@lucide/svelte';
	import {
		CarbonAccordion,
		CarbonAccordionItem,
		CarbonButton,
		CarbonInlineLoading,
		CarbonTag,
		CarbonTextInput,
		CarbonTile
	} from '$lib/components/carbon';

	interface Props {
		/** The public demo has a synthetic session and no editable auth config. */
		demoMode?: boolean;
	}

	let { demoMode = isPublicDemoSession() }: Props = $props();

	let loading = $state(true);
	let saving = $state(false);
	let config = $state<GetAuthConfigResponse | null>(null);
	let startingOIDCLink = $state(false);
	let oidcLinkResult = $state('');
	let oidcLinkError = $state('');

	// Editable form state
	let localAuthEnabled = $state(true);
	let allowRegistration = $state(false);
	let anonymousAccess = $state(false);
	// Text, not a controlled number: "1." must stay on screen long enough to become "1.5".
	let sessionTimeoutText = $state('24');

	let configYamlOpen = $state(false);
	let dockerComposeOpen = $state(false);
	let envVarsOpen = $state(false);

	const oidcEnvironmentVariables = [
		'CARBONPANEL_AUTH_OIDC_ENABLED',
		'CARBONPANEL_AUTH_OIDC_ISSUER_URI',
		'CARBONPANEL_AUTH_OIDC_CLIENT_ID',
		'CARBONPANEL_AUTH_OIDC_CLIENT_SECRET',
		'CARBONPANEL_AUTH_OIDC_REDIRECT_URL',
		'CARBONPANEL_AUTH_OIDC_SCOPES',
		'CARBONPANEL_AUTH_OIDC_ROLE_CLAIM'
	];

	$effect(() => {
		if (configYamlOpen) {
			dockerComposeOpen = false;
			envVarsOpen = false;
		}
	});
	$effect(() => {
		if (dockerComposeOpen) {
			configYamlOpen = false;
			envVarsOpen = false;
		}
	});
	$effect(() => {
		if (envVarsOpen) {
			configYamlOpen = false;
			dockerComposeOpen = false;
		}
	});

	let canEdit = $derived($canUpdateSettings);

	// Match the backend contract (internal/auth ErrSessionTimeoutMin): the
	// server rejects timeouts below 300 seconds with InvalidArgument.
	const sessionTimeoutMinSeconds = 300;
	// Hours are shown to four decimals, so derive the minimum at the same
	// precision; the 300-second boundary must satisfy the field's own min.
	const sessionTimeoutMinHours = Math.round((sessionTimeoutMinSeconds / 3600) * 10000) / 10000;

	let parsedSessionHours = $derived.by(() => {
		// The number input binds a number (or null/undefined when cleared), so
		// stringify before trimming; trimming a raw number throws.
		const text = String(sessionTimeoutText ?? '').trim();
		if (text === '') return null;
		const hours = Number(text);
		return Number.isFinite(hours) ? hours : null;
	});
	let sessionTimeoutError = $derived.by(() => {
		if (parsedSessionHours === null) return 'Enter the timeout in hours';
		// Compare the raw typed hours with the displayed minimum. Comparing only
		// rounded seconds would accept values below the advertised min (0.0832
		// rounds to 300s) while the native range check still rejects them.
		if (parsedSessionHours < sessionTimeoutMinHours) {
			return 'Session timeout must be at least 5 minutes';
		}
		return '';
	});

	let hasChanges = $derived(
		config != null &&
			(localAuthEnabled !== config.localAuthEnabled ||
				allowRegistration !== config.allowRegistration ||
				anonymousAccess !== config.anonymousAccess ||
				(parsedSessionHours !== null &&
					Math.round(parsedSessionHours * 3600) !== config.sessionTimeout))
	);

	function setSessionTimeoutFromSeconds(seconds: number) {
		// Four decimals keep sub-hour server values round-tripping through the
		// field (302s -> 0.0839h, 300s -> 0.0833h) while whole hours stay whole.
		const hours = Math.round((seconds / 3600) * 10000) / 10000;
		sessionTimeoutText = String(hours);
	}

	async function loadConfig() {
		loading = true;
		try {
			const response = await rpcClient.auth.getAuthConfig({});
			config = response;
			localAuthEnabled = response.localAuthEnabled;
			allowRegistration = response.allowRegistration;
			anonymousAccess = response.anonymousAccess;
			setSessionTimeoutFromSeconds(response.sessionTimeout);
		} catch (error) {
			console.error('Failed to load auth config:', error);
		} finally {
			loading = false;
		}
	}

	async function saveSettings() {
		if (!config) return;
		if (parsedSessionHours === null) {
			toast.error('Enter the timeout in hours');
			return;
		}
		if (sessionTimeoutError !== '') {
			toast.error(sessionTimeoutError);
			return;
		}
		saving = true;
		try {
			const req = create(UpdateAuthSettingsRequestSchema, {});

			if (localAuthEnabled !== config.localAuthEnabled) {
				req.localAuthEnabled = localAuthEnabled;
			}
			if (allowRegistration !== config.allowRegistration) {
				req.allowRegistration = allowRegistration;
			}
			if (anonymousAccess !== config.anonymousAccess) {
				req.anonymousAccess = anonymousAccess;
			}
			const newTimeout = Math.round(parsedSessionHours * 3600);
			if (newTimeout !== config.sessionTimeout) {
				req.sessionTimeout = newTimeout;
			}

			const response = await rpcClient.auth.updateAuthSettings(req);
			if (response.config) {
				config = response.config;
				localAuthEnabled = response.config.localAuthEnabled;
				allowRegistration = response.config.allowRegistration;
				anonymousAccess = response.config.anonymousAccess;
				setSessionTimeoutFromSeconds(response.config.sessionTimeout);
			}
			toast.success('Authentication settings updated');
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to update settings');
		} finally {
			saving = false;
		}
	}

	async function beginOIDCLink() {
		if (!$authStore.canLinkOidc || !config?.oidcEnabled || startingOIDCLink) return;
		startingOIDCLink = true;
		oidcLinkError = '';
		const sessionRevision = authStore.getSessionRevision();
		try {
			const { linkToken } = await rpcClient.user.beginOIDCLink({}, silentCallOptions);
			if (sessionRevision !== authStore.getSessionRevision()) {
				startingOIDCLink = false;
				return;
			}
			if (!linkToken) throw new Error('OIDC link intent missing');
			const query = new URLSearchParams({ link_token: linkToken });
			window.location.assign(`/api/v1/auth/oidc/login?${query}`);
		} catch (error) {
			startingOIDCLink = false;
			if (sessionRevision !== authStore.getSessionRevision()) return;
			oidcLinkError =
				error instanceof ConnectError && error.code === Code.PermissionDenied
					? 'Sign in locally as an administrator to link your SSO account.'
					: 'Could not start SSO linking. Refresh the page and try again.';
		}
	}

	function oidcLinkErrorMessage(code: string): string {
		switch (code) {
			case 'access_denied':
				return 'The identity provider denied access. Try again with the account you want to link.';
			case 'link_invalid':
				return 'The link request expired or your local session changed. Start a new link request.';
			case 'link_required':
				return 'This SSO identity is already associated with an account.';
			case 'role_conflict':
				return 'A role conflict blocked linking. Review your SSO role mapping and try again.';
			default:
				return 'Could not link your SSO account. Try again.';
		}
	}

	onMount(() => {
		if (demoMode) {
			// Avoid an auth-config RPC that can only fail in the public demo.
			loading = false;
			return;
		}
		const url = new URL(window.location.href);
		const result = url.searchParams.get('oidc_link');
		if (result !== null) {
			if (result === 'success') {
				oidcLinkResult = 'SSO is linked to this account. You can now sign in with SSO.';
			} else {
				oidcLinkError = oidcLinkErrorMessage(result);
			}
			url.searchParams.delete('oidc_link');
			// eslint-disable-next-line svelte/no-navigation-without-resolve -- preserve the resolved settings route, query and fragment
			replaceState(`${resolve('/settings')}${url.search}${url.hash}`, page.state);
		}
		loadConfig();
	});
</script>

{#if oidcLinkResult}
	<p role="status" class="border border-border bg-card px-4 py-3 text-sm text-success-text">
		{oidcLinkResult}
	</p>
{/if}
{#if oidcLinkError}
	<p role="alert" class="border border-border bg-card px-4 py-3 text-sm text-destructive-text">
		{oidcLinkError}
	</p>
{/if}

{#if demoMode}
	<CarbonTile class="rounded-none !border-border !bg-card !p-0">
		<div class="border-b border-border px-5 py-4">
			<div class="flex items-center gap-3">
				<div
					class="flex h-10 w-10 shrink-0 items-center justify-center border border-border bg-background"
				>
					<Shield class="h-5 w-5 text-accent-text" />
				</div>
				<div>
					<h2 class="font-sans text-base font-semibold text-foreground">Authentication Settings</h2>
					<p class="mt-0.5 font-sans text-xs text-muted-foreground">
						Synthetic public-demo session
					</p>
				</div>
			</div>
		</div>
		<div role="status" data-demo-readonly="auth" class="flex gap-3 p-5 text-muted-foreground">
			<Shield class="mt-0.5 h-4 w-4 shrink-0 text-accent-text" />
			<p class="text-sm leading-relaxed">
				Authentication settings are not available in the public demo. This visitor uses a synthetic
				signed-in session; local passwords, registration, invites, OIDC linking, recovery keys, and
				API tokens are not configured or accepted here.
			</p>
		</div>
	</CarbonTile>
{:else if loading}
	<div class="flex items-center justify-center py-16">
		<CarbonInlineLoading description="Loading authentication settings…" />
	</div>
{:else if config}
	<div class="grid gap-6 lg:grid-cols-2">
		<CarbonTile class="rounded-none !border-border !bg-card !p-0">
			<div class="border-b border-border px-5 py-4">
				<div class="flex items-center gap-3">
					<div
						class="flex h-10 w-10 shrink-0 items-center justify-center border border-border bg-background"
					>
						<Shield class="h-5 w-5 text-accent-text" />
					</div>
					<div>
						<h2 class="font-sans text-base font-semibold text-foreground">
							Authentication Settings
						</h2>
						<p class="mt-0.5 font-sans text-xs text-muted-foreground">
							Manage sign-in methods and access controls
						</p>
					</div>
				</div>
			</div>

			<div class="space-y-4 p-5">
				<div
					class="flex items-center justify-between rounded-none border border-border bg-card p-3"
				>
					<div class="space-y-0.5 pr-4">
						<p class="font-sans text-sm text-foreground">Local Authentication</p>
						<p class="text-xs text-muted-foreground">Username and password sign-in</p>
					</div>
					{#if canEdit}
						<input
							id="local-auth-enabled"
							type="checkbox"
							class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
							checked={localAuthEnabled}
							onchange={(e) => {
								localAuthEnabled = e.currentTarget.checked;
								if (!localAuthEnabled) allowRegistration = false;
							}}
							disabled={saving}
							aria-label="Local authentication"
						/>
					{:else if localAuthEnabled}
						<CarbonTag type="green" size="sm">
							<Check class="mr-1 h-3 w-3" /> Enabled
						</CarbonTag>
					{:else}
						<CarbonTag type="gray" size="sm">
							<X class="mr-1 h-3 w-3" /> Disabled
						</CarbonTag>
					{/if}
				</div>

				<div
					class="flex items-center justify-between rounded-none border border-border bg-card p-3 {!localAuthEnabled
						? 'opacity-50'
						: ''}"
				>
					<div class="space-y-0.5 pr-4">
						<p class="font-sans text-sm text-foreground">User Registration</p>
						<p class="text-xs text-muted-foreground">Allow new users to self-register</p>
					</div>
					{#if canEdit}
						<input
							id="allow-registration"
							type="checkbox"
							class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
							checked={allowRegistration}
							onchange={(e) => (allowRegistration = e.currentTarget.checked)}
							disabled={saving || !localAuthEnabled}
							aria-label="User registration"
						/>
					{:else if allowRegistration}
						<CarbonTag type="green" size="sm">
							<Check class="mr-1 h-3 w-3" /> Allowed
						</CarbonTag>
					{:else}
						<CarbonTag type="gray" size="sm">
							<X class="mr-1 h-3 w-3" /> Disabled
						</CarbonTag>
					{/if}
				</div>

				<div
					class="flex items-center justify-between rounded-none border border-border bg-card p-3"
				>
					<div class="space-y-0.5 pr-4">
						<p class="font-sans text-sm text-foreground">Anonymous Access</p>
						<p class="text-xs text-muted-foreground">Limited unauthenticated browsing</p>
					</div>
					{#if canEdit}
						<input
							id="anonymous-access"
							type="checkbox"
							class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
							checked={anonymousAccess}
							onchange={(e) => (anonymousAccess = e.currentTarget.checked)}
							disabled={saving}
							aria-label="Anonymous access"
						/>
					{:else if anonymousAccess}
						<CarbonTag type="green" size="sm">
							<Check class="mr-1 h-3 w-3" /> Enabled
						</CarbonTag>
					{:else}
						<CarbonTag type="gray" size="sm">
							<X class="mr-1 h-3 w-3" /> Disabled
						</CarbonTag>
					{/if}
				</div>

				<div
					class="flex items-center justify-between rounded-none border border-border bg-card p-3"
				>
					<div class="space-y-0.5">
						<label for="session-timeout-hours" class="font-sans text-sm text-foreground">
							Session timeout
						</label>
						<p class="text-xs text-muted-foreground">How long sessions remain valid</p>
					</div>
					{#if canEdit}
						<div class="flex items-center gap-2">
							<!-- step="any" keeps every four-decimal value at or above the
							     minimum step-valid; a fixed step marks 0.0839 (302s) as
							     stepMismatch and paints a false invalid border. -->
							<CarbonTextInput
								id="session-timeout-hours"
								type="number"
								min={sessionTimeoutMinHours}
								step="any"
								class="[&_input]:h-8 [&_input]:w-[7.5rem] [&_input]:bg-background"
								bind:value={sessionTimeoutText}
								error={sessionTimeoutError}
								disabled={saving}
							/>
							<span class="text-sm text-muted-foreground">hours</span>
						</div>
					{:else}
						<CarbonTag type="gray" size="sm">{sessionTimeoutText}h</CarbonTag>
					{/if}
				</div>

				{#if canEdit}
					<CarbonButton
						kind="primary"
						size="md"
						class="w-full justify-center"
						onclick={saveSettings}
						disabled={saving || !hasChanges || sessionTimeoutError !== ''}
					>
						{#if saving}
							<Loader2 class="h-4 w-4 animate-spin" />
							Saving…
						{:else}
							<Save class="h-4 w-4" />
							Save changes
						{/if}
					</CarbonButton>
				{/if}
			</div>
		</CarbonTile>

		<CarbonTile class="rounded-none !border-border !bg-card !p-0">
			<div class="border-b border-border px-5 py-4">
				<div class="flex flex-wrap items-start gap-3">
					<div
						class="flex h-10 w-10 shrink-0 items-center justify-center border border-border bg-background"
					>
						<KeyRound class="h-5 w-5 text-accent-text" />
					</div>
					<div class="min-w-0 flex-1">
						<div class="flex flex-wrap items-center gap-2">
							<h2 class="font-sans text-base font-semibold text-foreground">
								OIDC / Single Sign-On
							</h2>
							{#if config.oidcEnabled}
								<CarbonTag type="green" size="sm">
									<Check class="mr-1 h-3 w-3" /> Connected
								</CarbonTag>
							{/if}
						</div>
						<p class="mt-0.5 font-sans text-xs text-muted-foreground">
							External identity provider integration
						</p>
					</div>
				</div>
			</div>

			<div class="space-y-4 p-5">
				{#if config.oidcEnabled}
					{#if $authStore.canLinkOidc}
						<div class="space-y-3 border border-border bg-card p-3">
							<p class="text-sm text-muted-foreground">
								Sign in at your identity provider with the account you want to link.
							</p>
							<CarbonButton
								type="button"
								kind="secondary"
								size="sm"
								loading={startingOIDCLink}
								onclick={beginOIDCLink}
							>
								Link SSO account
							</CarbonButton>
						</div>
					{/if}
					<div class="grid gap-3">
						{#if config.oidcIssuerUri}
							<div class="rounded-none border border-border bg-card p-3">
								<p class="text-xs text-muted-foreground">Issuer URI</p>
								<p class="mt-0.5 font-mono text-sm break-all text-foreground">
									{config.oidcIssuerUri}
								</p>
							</div>
						{/if}

						{#if config.oidcClientId}
							<div class="rounded-none border border-border bg-card p-3">
								<p class="text-xs text-muted-foreground">Client ID</p>
								<p class="mt-0.5 font-mono text-sm break-all text-foreground">
									{config.oidcClientId}
								</p>
							</div>
						{/if}

						{#if config.oidcRedirectUrl}
							<div class="rounded-none border border-border bg-card p-3">
								<p class="text-xs text-muted-foreground">Redirect URL</p>
								<p class="mt-0.5 font-mono text-sm break-all text-foreground">
									{config.oidcRedirectUrl}
								</p>
							</div>
						{/if}

						{#if config.oidcScopes && config.oidcScopes.length > 0}
							<div class="rounded-none border border-border bg-card p-3">
								<p class="text-xs text-muted-foreground">Scopes</p>
								<div class="mt-1 flex flex-wrap gap-1.5">
									{#each config.oidcScopes as scope (scope)}
										<CarbonTag type="gray" size="sm">{scope}</CarbonTag>
									{/each}
								</div>
							</div>
						{/if}

						{#if config.oidcRoleClaim}
							<div class="rounded-none border border-border bg-card p-3">
								<p class="text-xs text-muted-foreground">Role Claim</p>
								<p class="mt-0.5 font-mono text-sm text-foreground">{config.oidcRoleClaim}</p>
							</div>
						{/if}
					</div>
				{:else}
					<div class="rounded-none border border-dashed border-border bg-card p-4 text-center">
						<Globe class="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
						<p class="text-sm text-muted-foreground">
							OIDC allows users to sign in with external identity providers like Keycloak, Authelia,
							Google, or any OpenID Connect compatible service.
						</p>
						<p class="mt-2 text-xs text-muted-foreground">
							OIDC must be configured outside the UI using one of the methods below.
						</p>
					</div>

					<CarbonAccordion>
						<CarbonAccordionItem title="config.yaml" bind:open={configYamlOpen}>
							<pre
								class="overflow-x-auto rounded-none bg-background p-3 font-mono text-xs text-muted-foreground"><code
									>auth:
  oidc:
    enabled: true
    issuer_uri: "https://your-provider/.well-known/openid-configuration"
    client_id: "carbon-panel"
    client_secret: "your-secret"
    redirect_url: "https://your-domain/api/v1/auth/oidc/callback"
    scopes: ["openid", "profile", "email", "groups"]
    role_claim: "groups"</code
								></pre>
						</CarbonAccordionItem>

						<CarbonAccordionItem title="Docker Compose" bind:open={dockerComposeOpen}>
							<pre
								class="overflow-x-auto rounded-none bg-background p-3 font-mono text-xs text-muted-foreground"><code
									>services:
  carbon-panel:
    environment:
      CARBONPANEL_AUTH_OIDC_ENABLED: "true"
      CARBONPANEL_AUTH_OIDC_ISSUER_URI: "https://..."
      CARBONPANEL_AUTH_OIDC_CLIENT_ID: "carbon-panel"
      CARBONPANEL_AUTH_OIDC_CLIENT_SECRET: "your-secret"
      CARBONPANEL_AUTH_OIDC_REDIRECT_URL: "https://..."
      CARBONPANEL_AUTH_OIDC_SCOPES: "openid,profile,email,groups"
      CARBONPANEL_AUTH_OIDC_ROLE_CLAIM: "groups"</code
								></pre>
						</CarbonAccordionItem>

						<CarbonAccordionItem title="Environment Variables" bind:open={envVarsOpen}>
							<ul class="min-w-0 space-y-1.5 font-mono text-xs text-muted-foreground">
								{#each oidcEnvironmentVariables as variable (variable)}
									<li class="min-w-0">
										<code
											class="block w-fit max-w-full bg-background px-1.5 py-0.5 [overflow-wrap:anywhere]"
										>
											{variable}
										</code>
									</li>
								{/each}
							</ul>
						</CarbonAccordionItem>
					</CarbonAccordion>

					<p class="text-xs text-muted-foreground">
						Provider examples are available in the <a
							href="https://docs.carbon-panel.app/introduction/"
							target="_blank"
							rel="noopener noreferrer"
							class="text-accent-text underline hover:text-[var(--tag-blue-text)]"
						>
							carbon-panel docs
						</a>.
					</p>
				{/if}
			</div>
		</CarbonTile>
	</div>
{/if}
