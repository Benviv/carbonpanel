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
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { inlineRpcMessage } from '$lib/api/rpc-error';
	import { toast } from 'svelte-sonner';
	import { Alert, AlertDescription } from '$lib/components/ui/alert';
	import {
		Card,
		CardContent,
		CardDescription,
		CardHeader,
		CardTitle
	} from '$lib/components/ui/card';
	import { Badge } from '$lib/components/ui/badge';
	import {
		Loader2,
		Globe,
		Save,
		Copy,
		AlertCircle,
		CheckCircle2,
		XCircle,
		CalendarClock
	} from '@lucide/svelte';
	import { copyToClipboard as copyText } from '$lib/utils/clipboard';
	import { dirtySections } from '$lib/stores/dirty-sections.svelte';
	import { refreshScheduledBatch, scheduledBatch } from '$lib/stores/scheduled-batch';
	import { revealAboveFloatingBar } from '$lib/features/servers/floating-bar-clearance';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import { ServerStatus } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { GetServerRoutingResponse, ProxyRoute } from '$lib/proto/carbonpanel/v1/proxy_pb';
	import { CarbonButton, CarbonSpinner, CarbonTextInput } from '$lib/components/carbon';
	import ServerTabPanel from '$lib/components/server-ui/ServerTabPanel.svelte';

	let {
		server,
		active,
		router: routingInfo = $bindable(null)
	}: { server: Server; active?: boolean; router?: GetServerRoutingResponse | null } = $props();

	let loading = $state(true);
	let saving = $state(false);
	let hostname = $state('');
	let originalHostname = $state('');
	let hasChanges = $derived(hostname !== originalHostname);
	let allRoutes = $state<ProxyRoute[]>([]);
	// A server refusal (for example a conflict the route list has not caught up
	// with) is separate from the local validation. The effective error below is
	// derived from both, so a late route list re-checks the current input
	// without leaving a stale field error or an enabled save behind.
	let hostnameServerError = $state('');
	let hostnameValidationError = $derived(validateHostnameValue(hostname));
	let hostnameError = $derived(hostnameServerError || hostnameValidationError);
	let initialized = $state(false);
	let previousServerId = $state(server.id);
	// Read and save ownership: a completion for the previous server must not
	// repaint or clear the state of the server the panel now shows.
	let routingRead = 0;
	let routesRead = 0;
	let saveAttempt = 0;

	// A mode change (enable or disable) recreates the container. A hostname
	// rename does not, provided the existing listener stays assigned; without a
	// stored listener the backend resolves a default, which is also a listener
	// change. The browser always asks the backend to enforce the stop guard, so
	// this derived value only decides what the section may offer.
	let confirmedStopped = $derived(server.status === ServerStatus.STOPPED);
	let recreatesContainer = $derived(
		hasChanges &&
			(originalHostname === '' ||
				hostname === '' ||
				(hostname !== '' && !routingInfo?.proxyListenerId))
	);
	let stagedBatchOpen = $derived($scheduledBatch.serverId === server.id && $scheduledBatch.open);
	let scheduleRequired = $derived(recreatesContainer && !confirmedStopped && stagedBatchOpen);
	let stagedRoutingItem = $derived(
		stagedBatchOpen ? $scheduledBatch.items.find((item) => item.kind === 'routing') : undefined
	);
	let modeSaveBlockedReason = $derived(
		recreatesContainer && !confirmedStopped && !stagedBatchOpen
			? 'Stop the server before saving: it recreates the container. Add another change to the scheduled batch to schedule this routing change instead.'
			: ''
	);
	let hostnameInvalid = $derived(hostnameValidationError !== '');
	let saveReady = $derived(
		hasChanges && !hostnameInvalid && hostnameError === '' && modeSaveBlockedReason === ''
	);
	// The decisive refusal reason belongs beside the Routing heading/actions, not
	// only under the field: the shared Unsaved changes bar can cover the lower
	// form on a narrow screen. The same element is the input's description.
	let saveBlockedReason = $derived(hostnameError || modeSaveBlockedReason);

	onMount(() => {
		if (server && !initialized) {
			initialized = true;
			loadRoutingInfo();
			loadAllRoutes();
		}
	});

	// Reset state when server changes
	$effect(() => {
		if (server.id !== previousServerId) {
			previousServerId = server.id;
			// Reset state variables
			loading = true;
			saving = false;
			routingInfo = null;
			hostname = '';
			originalHostname = '';
			allRoutes = [];
			hostnameServerError = '';
			initialized = false;
			loadRoutingInfo();
		}
	});

	$effect(() => {
		if (server && !initialized && active) {
			initialized = true;
			loadRoutingInfo();
			loadAllRoutes();
		}
	});

	async function loadRoutingInfo(preserveDirty = false) {
		const requestedId = server.id;
		const generation = ++routingRead;
		try {
			loading = true;
			const response = await rpcClient.proxy.getServerRouting({ serverId: requestedId });
			if (server.id !== requestedId || generation !== routingRead) return;
			routingInfo = response;
			const next = response.proxyHostname || '';
			if (preserveDirty && hostname !== originalHostname) {
				// Keep the user's in-flight edit; only move the baseline when the
				// section is clean so a concurrent edit stays dirty (OSS-464).
				originalHostname = next;
			} else {
				hostname = next;
				originalHostname = next;
			}
		} catch (_e) {
			if (server.id !== requestedId || generation !== routingRead) return;
			toast.error('Failed to load routing information');
		} finally {
			if (server.id === requestedId && generation === routingRead) loading = false;
		}
	}

	async function loadAllRoutes() {
		const generation = ++routesRead;
		try {
			const response = await rpcClient.proxy.getProxyRoutes({});
			if (generation !== routesRead) return;
			allRoutes = response.routes;
		} catch (_e) {
			// Not critical
		}
	}

	function validateHostnameValue(value: string): string {
		if (!value) return '';

		// Basic hostname validation
		const hostnameRegex =
			/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$/i;
		if (!hostnameRegex.test(value)) return 'Invalid hostname format';

		// Check for conflicts
		const conflict = allRoutes.find(
			(route) =>
				route.hostname.toLowerCase() === value.toLowerCase() && route.serverId !== server.id
		);
		if (conflict) return 'Hostname already in use by another server';

		return '';
	}

	function validateHostname(value: string) {
		// A user edit supersedes a server refusal; the current input and route
		// list decide again. The derived error keeps the field and the actions
		// from disagreeing when the route list changes later.
		hostnameServerError = '';
		return validateHostnameValue(value) === '';
	}

	/**
	 * Shared save path for the section button and the floating action bar
	 * (OSS-464). Keeps this section's own semantics: inline hostname
	 * validation, the conflict surfaced on the field, other failures toasted,
	 * and a reload of the authoritative routing state after success (the
	 * reload re-baselines `originalHostname`, so the section is clean the
	 * moment the save resolves). `rethrow` lets the bar aggregate failures —
	 * including a failed validation — while the buttons keep swallowing them.
	 * On any failure `originalHostname` never moves, so the section stays dirty.
	 */
	/**
	 * Stage a routing change that needs a container replacement into the open
	 * next-restart batch. The live route is not claimed here: the response only
	 * reports what the restart will apply. A refusal is shown as the backend
	 * stated it instead of a generic failure.
	 */
	async function scheduleRouting(rethrow = false): Promise<void> {
		if (!validateHostname(hostname)) {
			if (rethrow) throw new Error(hostnameError || 'Invalid hostname');
			return;
		}
		const batch = $scheduledBatch;
		if (!batch.open || batch.serverId !== server.id) {
			const reason =
				'No scheduled next-restart batch is open. Add another change to the scheduled batch first, then schedule this routing change.';
			hostnameServerError = reason;
			if (!rethrow) toast.error(reason);
			if (rethrow) throw new Error(reason);
			return;
		}

		const sent = hostname;
		const savedServerId = server.id;
		const attempt = ++saveAttempt;
		saving = true;
		try {
			await rpcClient.proxy.stageServerRouting({
				serverId: savedServerId,
				proxyHostname: sent,
				proxyListenerId: routingInfo?.proxyListenerId ?? '',
				expectedBatchId: batch.batchId,
				expectedBatchRevision: BigInt(batch.revision || 0)
			});
			await refreshScheduledBatch(savedServerId);
			if (server.id !== savedServerId) return;
			toast.success(
				'Routing change scheduled for the next restart. The live route is unchanged until then.'
			);
			// The live baseline did not move, so the draft returns to it. The
			// scheduled item is what carries the proposed hostname.
			hostname = originalHostname;
			hostnameServerError = '';
		} catch (error: unknown) {
			if (server.id !== savedServerId) return;
			const message = inlineRpcMessage(error, 'Failed to schedule the routing change');
			if (message.includes('Conflict') || message.includes('already in use')) {
				hostnameServerError = 'Hostname already in use by another server';
			} else if (!rethrow && !wasRpcErrorToasted(error)) {
				// The backend names the refusal (no open batch, stale batch, or
				// a listener it cannot bind); repeating that reason is the honest
				// report, not a made-up success.
				toast.error(message);
			}
			if (rethrow) throw error instanceof Error ? error : new Error(message);
		} finally {
			if (attempt === saveAttempt) saving = false;
		}
	}

	async function saveRouting(rethrow = false): Promise<void> {
		if (scheduleRequired) {
			return scheduleRouting(rethrow);
		}
		if (!validateHostname(hostname)) {
			if (rethrow) throw new Error(hostnameError || 'Invalid hostname');
			return;
		}
		if (modeSaveBlockedReason) {
			// When the bar owns the run it reports the aggregate failure; toasting
			// here as well would duplicate one refusal.
			if (!rethrow) toast.error(modeSaveBlockedReason);
			if (rethrow) throw new Error(modeSaveBlockedReason);
			return;
		}

		const sent = hostname;
		const savedServerId = server.id;
		const attempt = ++saveAttempt;
		saving = true;
		try {
			await rpcClient.proxy.updateServerRouting({
				serverId: savedServerId,
				proxyHostname: sent,
				// The backend recomputes the effective update and, when it would
				// recreate the container, requires its owning node to confirm a
				// stop. Sending this on every browser save closes the stale-client
				// window where a rename becomes a mode change server-side.
				requireStopped: true
			});
			// The operator may have moved to another server while the request
			// ran: this hostname baseline belongs to the server that sent it.
			if (server.id !== savedServerId) return;
			toast.success('Routing configuration saved');
			// Re-baseline to what was actually saved. If the user edited the
			// hostname during the in-flight RPC, keep that edit dirty instead of
			// silently discarding it.
			originalHostname = sent;
			// Refresh routing metadata; preserve a concurrent edit.
			await loadRoutingInfo(hostname !== sent);
			await loadAllRoutes();
		} catch (error: unknown) {
			// A stale failure belongs to the previous server: it must not write
			// this server's field error or toast against it.
			if (server.id !== savedServerId) return;
			const message = inlineRpcMessage(error, 'Failed to save routing configuration');
			if (message.includes('Conflict') || message.includes('already in use')) {
				// The refusal belongs to the hostname that was submitted. A newer
				// draft typed while the RPC ran is a different value: its own input
				// and the latest route list decide again, so a late AlreadyExists
				// reply must not leave the Save action blocked behind the old one.
				if (hostname === sent) {
					hostnameServerError = 'Hostname already in use by another server';
				}
			} else if (!rethrow && !wasRpcErrorToasted(error)) {
				// The RPC interceptor already surfaced an untagged failure once;
				// when the bar rethrows, its aggregate message is the single
				// report instead of a section copy plus the bar copy.
				toast.error(
					message.includes('confirmed stop') ||
						message.includes('recreate the container') ||
						message.includes('proxy listener')
						? message
						: 'Failed to save routing configuration'
				);
			}
			if (rethrow) {
				throw error instanceof Error ? error : new Error('Failed to save routing configuration');
			}
		} finally {
			// A stale completion must not clear a newer save's in-flight state.
			if (attempt === saveAttempt) saving = false;
		}
	}

	async function copyToClipboard(text: string) {
		const success = await copyText(text);
		if (success) {
			toast.success('Copied to clipboard');
		} else {
			toast.error('Failed to copy to clipboard');
		}
	}

	function getFullHostname() {
		if (hostname) return hostname;
		// An empty draft means "use the server-name default". Echoing the saved
		// hostname back (the backend's suggestion usually mirrors it) would make
		// an intentionally cleared field look unchanged and hide the mode switch.
		if (originalHostname) return defaultHostname();
		if (routingInfo?.suggestedHostname) return routingInfo.suggestedHostname;
		return defaultHostname();
	}

	function defaultHostname() {
		return `${server.name.toLowerCase().replace(/\s+/g, '-')}.minecraft.local`;
	}

	function revealActiveField() {
		if (document.activeElement?.id === 'hostname') {
			revealAboveFloatingBar(document.getElementById('hostname'));
		}
	}

	// The browser's own focus scroll runs after the focus event, so adjust on the
	// next frame instead of being immediately overwritten.
	function revealFocusedHostname() {
		requestAnimationFrame(() => revealAboveFloatingBar(document.getElementById('hostname')));
	}

	/**
	 * The refusal reason lives in the tab header, outside the form's scrollport.
	 * When it appears (or the bar mounts with it already on screen) the page
	 * itself has to scroll it clear; the inner-field reveal cannot move it.
	 */
	function revealBlockedReason() {
		revealAboveFloatingBar(document.getElementById('routing-save-reason'));
	}

	$effect(() => {
		if (!saveBlockedReason) return;
		const frame = requestAnimationFrame(revealBlockedReason);
		return () => cancelAnimationFrame(frame);
	});

	function getConnectionString() {
		const host = getFullHostname();
		const port = routingInfo?.listenPort || 25565;
		return port === 25565 ? host : `${host}:${port}`;
	}

	// OSS-464: the floating bar and the lifecycle gate read this section's
	// dirty state through the registry. Undo maps to the existing Cancel
	// behavior (revert to the loaded hostname, client-side only), and the
	// bar's save keeps this section's own semantics — see saveRouting.
	onMount(() => {
		dirtySections.register({
			id: 'routing',
			label: 'Routing',
			isDirty: () => hasChanges,
			save: () => saveRouting(true),
			undo: () => {
				hostname = originalHostname;
				hostnameServerError = '';
			},
			saving: () => saving,
			// Invalid names and active mode switches keep their draft; a valid
			// rename with the existing listener stays immediately eligible.
			saveReady: () => saveReady,
			// Expand the legacy boolean into the shared eligibility contract so the
			// bar labels a partial save and repeats the section's precise blocker
			// instead of guessing one.
			saveEligibility: () =>
				saveReady
					? { canSave: true, partial: false, reason: '' }
					: { canSave: false, partial: true, reason: saveBlockedReason }
		});
		return () => dirtySections.unregister('routing');
	});

	// The bar publishes its visibility and covered height on the root element.
	// React to that mount instead of guessing when the shared bar has laid out:
	// if the field is still focused, lift it clear before the next paint.
	onMount(() => {
		let frame = 0;
		const scheduleReveal = () => {
			cancelAnimationFrame(frame);
			frame = requestAnimationFrame(() => {
				revealActiveField();
				revealBlockedReason();
			});
		};
		const observer = new MutationObserver(scheduleReveal);
		observer.observe(document.documentElement, {
			attributes: true,
			attributeFilter: ['data-carbon-floating-bar-visible', 'style']
		});
		window.addEventListener('resize', scheduleReveal);
		return () => {
			observer.disconnect();
			window.removeEventListener('resize', scheduleReveal);
			cancelAnimationFrame(frame);
		};
	});
</script>

<ServerTabPanel
	title="Routing"
	description="Custom hostnames for players to reach this server"
	mode="form"
	reserveFloatingBar
	class="routing-tab-panel"
>
	{#snippet chip()}
		{#if hasChanges}
			<span class="font-mono text-xs whitespace-nowrap text-warning-text"> 1 unsaved change </span>
		{/if}
	{/snippet}
	{#snippet actions()}
		{#if routingInfo?.proxyEnabled}
			<CarbonButton
				kind="secondary"
				size="sm"
				onclick={() => {
					hostname = originalHostname;
					hostnameServerError = '';
				}}
				disabled={!hasChanges || saving}
			>
				Cancel
			</CarbonButton>
			<CarbonButton
				kind="primary"
				size="sm"
				onclick={() => (scheduleRequired ? scheduleRouting(false) : saveRouting(false))}
				disabled={!saveReady || saving}
				data-routing-schedule={scheduleRequired ? '' : undefined}
			>
				{#if saving}
					<Loader2 class="h-4 w-4 animate-spin" />
				{:else if scheduleRequired}
					<CalendarClock class="h-4 w-4" />
				{:else}
					<Save class="h-4 w-4" />
				{/if}
				{scheduleRequired ? 'Schedule for Next Restart' : 'Save Changes'}
			</CarbonButton>
		{/if}
		{#if saveBlockedReason}
			<!-- The reason stays in the tab header so the fixed save bar can never
			     cover the stop/validation decision on a narrow screen. -->
			<p
				id="routing-save-reason"
				data-routing-save-reason
				class="routing-save-reason"
				role={hostnameError ? undefined : 'status'}
				aria-live={hostnameError ? undefined : 'polite'}
			>
				<AlertCircle class="h-4 w-4 shrink-0" aria-hidden="true" />
				<span>{saveBlockedReason}</span>
			</p>
		{/if}
	{/snippet}
	<div class="p-4 sm:p-6">
		{#if loading}
			<div class="flex items-center justify-center py-8">
				<CarbonSpinner size="md" label="Loading" description="Loading routing…" />
			</div>
		{:else if !routingInfo?.proxyEnabled}
			<Alert>
				<AlertCircle class="h-4 w-4" />
				<AlertDescription>
					Proxy routing is not enabled. Enable it in your configuration file to use custom hostnames
					for your servers.
				</AlertDescription>
			</Alert>
		{:else}
			<div class="space-y-4">
				<!-- Status Card -->
				<Card>
					<CardHeader>
						<CardTitle class="flex items-center gap-2">
							<Globe class="h-5 w-5" />
							Current Routing Status
						</CardTitle>
						<CardDescription>How players can connect to your server</CardDescription>
					</CardHeader>
					<CardContent class="space-y-4">
						{#if routingInfo.currentRoute || routingInfo.proxyHostname}
							<div class="flex items-center gap-2">
								<Badge variant="default" class="gap-1">
									<CheckCircle2 class="h-3 w-3" />
									Active Route
								</Badge>
								<span class="text-sm text-muted-foreground">
									Players can connect using the hostname below
								</span>
							</div>
						{:else if server.status === ServerStatus.RUNNING}
							<div class="flex items-center gap-2">
								<Badge variant="secondary" class="gap-1">
									<AlertCircle class="h-3 w-3" />
									No Active Route
								</Badge>
								<span class="text-sm text-muted-foreground">
									Configure a hostname below to enable proxy routing
								</span>
							</div>
						{:else}
							<div class="flex items-center gap-2">
								<Badge variant="outline" class="gap-1">
									<XCircle class="h-3 w-3" />
									Server Offline
								</Badge>
								<span class="text-sm text-muted-foreground">
									Start the server to activate routing
								</span>
							</div>
						{/if}

						<div class="rounded-lg bg-muted p-4">
							<div class="flex items-center justify-between gap-3">
								<div class="min-w-0">
									<p class="mb-1 text-sm font-medium">Connection Address</p>
									<p class="font-mono text-lg break-all">{getConnectionString()}</p>
								</div>
								<CarbonButton
									kind="ghost"
									size="md"
									iconOnly
									class="shrink-0"
									aria-label="Copy connection address to clipboard"
									onclick={() => copyToClipboard(getConnectionString())}
								>
									<Copy class="h-4 w-4" />
								</CarbonButton>
							</div>
						</div>
					</CardContent>
				</Card>

				<!-- Configuration Card -->
				<Card>
					<CardHeader>
						<CardTitle>Hostname Configuration</CardTitle>
						<CardDescription>
							Set a custom hostname for players to connect to your server
						</CardDescription>
					</CardHeader>
					<CardContent class="space-y-4">
						{#if stagedRoutingItem}
							<Alert data-routing-scheduled>
								<CalendarClock class="h-4 w-4" />
								<AlertDescription>
									<p class="font-medium">Routing change scheduled</p>
									<p class="text-sm">
										{stagedRoutingItem.summary}. The live route stays unchanged until the next
										restart applies the scheduled batch.
									</p>
								</AlertDescription>
							</Alert>
						{/if}
						<div class="space-y-2">
							<CarbonTextInput
								id="hostname"
								label="Custom Hostname"
								type="text"
								bind:value={hostname}
								placeholder={getFullHostname()}
								aria-describedby={saveBlockedReason ? 'routing-save-reason' : undefined}
								onfocus={revealFocusedHostname}
								oninput={(e) => validateHostname(e.currentTarget.value)}
								error={hostnameError}
							/>
							{#if !hostnameError}
								{#if hostname}
									<p class="text-sm text-muted-foreground">
										Players will connect using: <span class="font-mono">
											{getConnectionString()}
										</span>
									</p>
								{:else}
									<p class="text-sm text-muted-foreground">
										Leave empty to use the default hostname based on your server name
									</p>
								{/if}
							{/if}
						</div>

						{#if routingInfo.baseUrl}
							<Alert>
								<AlertDescription>
									<p class="mb-1 font-medium">DNS Configuration Required</p>
									<p class="text-sm">
										Make sure to add a DNS record pointing <code class="font-mono">
											{getFullHostname()}
										</code> to your server's IP address.
									</p>
								</AlertDescription>
							</Alert>
						{/if}

						<div class="flex flex-wrap justify-end gap-2">
							<CarbonButton
								kind="secondary"
								size="md"
								onclick={() => {
									hostname = originalHostname;
									hostnameServerError = '';
								}}
								disabled={!hasChanges || saving}
							>
								Cancel
							</CarbonButton>
							<CarbonButton
								kind="primary"
								size="md"
								onclick={() => (scheduleRequired ? scheduleRouting(false) : saveRouting(false))}
								disabled={!saveReady || saving}
								data-routing-schedule={scheduleRequired ? '' : undefined}
							>
								{#if saving}
									<Loader2 class="h-4 w-4 animate-spin" />
								{:else if scheduleRequired}
									<CalendarClock class="h-4 w-4" />
								{:else}
									<Save class="h-4 w-4" />
								{/if}
								{scheduleRequired ? 'Schedule for Next Restart' : 'Save Changes'}
							</CarbonButton>
						</div>
					</CardContent>
				</Card>

				<!-- Other Servers Using Proxy -->
				{#if allRoutes.length > 0}
					<Card>
						<CardHeader>
							<CardTitle>Active Routes</CardTitle>
							<CardDescription>Other servers currently using proxy routing</CardDescription>
						</CardHeader>
						<CardContent>
							<div class="space-y-2">
								{#each allRoutes as route (route.serverId)}
									<div class="flex items-center justify-between gap-3 rounded-lg bg-muted/50 p-3">
										<div class="min-w-0">
											<p class="truncate font-mono text-sm" title={route.hostname}>
												{route.hostname}
											</p>
											<p class="text-xs text-muted-foreground">
												{route.serverId === server.id
													? '(This server)'
													: `Server: ${route.serverId.slice(0, 8)}…`}
											</p>
										</div>
										{#if route.active}
											<Badge variant="default" class="shrink-0 text-xs">Active</Badge>
										{:else}
											<Badge variant="outline" class="shrink-0 text-xs">Inactive</Badge>
										{/if}
									</div>
								{/each}
							</div>
						</CardContent>
					</Card>
				{/if}
			</div>
		{/if}
	</div>
</ServerTabPanel>

<style>
	/* The reason is part of the tab header, so the fixed Unsaved changes bar can
	   never cover the stop/validation decision on a narrow screen. */
	.routing-save-reason {
		display: flex;
		flex-basis: 100%;
		align-items: flex-start;
		gap: 0.5rem;
		font-size: 0.75rem;
		line-height: 1.25rem;
		color: var(--destructive-text);
		overflow-wrap: anywhere;
		text-align: left;
		scroll-margin-bottom: calc(var(--carbon-floating-bar-clearance, 0px) + 1rem);
	}

	/* The tab panel's reserveFloatingBar prop owns the body scroll-padding and
	   trailing spacer. This margin still lets the browser's own focus scroll
	   lift the field when the bar mounts between focus and the next frame. */
	:global(.routing-tab-panel #hostname) {
		scroll-margin-bottom: calc(var(--carbon-floating-bar-clearance, 0px) + 1rem);
	}
</style>
