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
	import '../app.css';
	import CarbonShell from '$lib/components/carbon/CarbonShell.svelte';
	import CarbonSpinner from '$lib/components/carbon/CarbonSpinner.svelte';
	import { displayPreferences } from '$lib/display-preferences.svelte';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import { resolve as resolvePath } from '$app/paths';
	import { get } from 'svelte/store';
	import { serverInventory } from '$lib/stores/servers';
	import { authStore } from '$lib/stores/auth';
	import { onMount } from 'svelte';
	import { onNavigate } from '$app/navigation';
	import { Toaster } from '$lib/components/ui/sonner';
	import GlobalLoading from '$lib/components/global-loading.svelte';
	import * as Tooltip from '$lib/components/ui/tooltip/index.js';
	import { prefersReducedMotion } from '$lib/motion';
	import { settleViewTransition } from '$lib/view-transition';
	import { preparePanelSession } from '$lib/api/panel-session';
	import PublicDemoBanner from '$lib/api/panel-demo-banner.svelte';

	let { children } = $props();

	let loading = $state(true);

	let activeViewTransition: ViewTransition | null = null;

	// Animate only client-side route changes. Resolve after SvelteKit updates the
	// DOM so the browser captures the correct new view; skip and interrupt
	// animation for users who request reduced motion or navigate again.
	onNavigate(() => {
		if (!document.startViewTransition || prefersReducedMotion()) {
			activeViewTransition?.skipTransition();
			activeViewTransition = null;
			return;
		}

		activeViewTransition?.skipTransition();

		let finishTransition!: () => void;
		const updated = new Promise<void>((resolve) => {
			finishTransition = resolve;
		});
		const next = document.startViewTransition(() => updated);
		activeViewTransition = next;
		settleViewTransition(next, () => {
			if (activeViewTransition === next) {
				activeViewTransition = null;
			}
		});
		return () => finishTransition();
	});

	async function initialize() {
		try {
			// Build-selected: production resolves immediately; the demo seeds a
			// synthetic session and local network guard before any auth guard runs.
			await preparePanelSession();
			const authStatus = await authStore.checkAuthStatus();
			loading = false;

			let shouldFetch = true;
			if (authStatus.enabled) {
				if (authStatus.firstUserSetup) {
					goto(resolvePath('/login'));
					shouldFetch = false;
				} else {
					const isValid = await authStore.validateSession();
					if (!isValid) {
						// If anonymous access is enabled, allow browsing without login
						const state = get(authStore);
						if (!state.anonymousAccessEnabled) {
							goto(resolvePath('/login'));
							shouldFetch = false;
						}
					}
				}
			}

			if (!shouldFetch || page.url.pathname === '/login') {
				return;
			}
		} catch (err) {
			// Never reject the mount lifecycle: that would skip cleanup and leak
			// the polling interval.
			console.debug(`Carbon Panel caught a polling error: ${err}`);
			loading = false;
		}
	}

	onMount(() => {
		displayPreferences.hydrate();
		const stopWatching = displayPreferences.watchSystemTheme();
		initialize();
		return stopWatching;
	});

	$effect(() => {
		if (loading) return;
		const auth = $authStore;
		if (
			page.url.pathname === '/login' ||
			auth.isLoading ||
			// Only an unauthenticated first-user setup resets inventory. A stale
			// setup flag on an authenticated session must not discard the list
			// refresh that the route change just started.
			(auth.firstUserSetup && !auth.isAuthenticated) ||
			((auth.localAuthEnabled || auth.oidcEnabled) &&
				!auth.isAuthenticated &&
				!auth.anonymousAccessEnabled)
		) {
			serverInventory.reset();
			return;
		}
		void serverInventory
			.refresh()
			.catch((error) => console.debug('Inventory hydration failed:', error));
		return serverInventory.watch();
	});
</script>

<svelte:head>
	<title>Carbon Panel - Minecraft Server Management</title>
</svelte:head>

<!--
	Global Tooltip.Provider.

	`Tooltip.Root` reads the tooltip context via `getContext`, which THROWS
	`Context "Tooltip.Provider" not found` when no provider is an ancestor. The
	only provider in the tree lived inside the shadcn sidebar provider, so any
	`Tooltip.Root` rendered outside the sidebar threw during render.

	server-console.svelte uses `Tooltip.Root`, and the server detail page uses
	the Carbon shell rather than the shadcn sidebar, so it had no provider. The
	throw aborted Svelte's whole effect-flush batch: the tab indicator still
	moved to "Console" while the panel below kept rendering the previous tab.
	That is precisely the long-reported "Console tab is selected but shows the
	Settings panel" defect.

	Providing it at the layout root fixes the class of bug, not just this one
	instance. The sidebar provider nests its own inside this one and still wins
	for its subtree.
-->
<Tooltip.Provider>
	<Toaster />
	<GlobalLoading />
	<PublicDemoBanner />

	{#if page.url.pathname === '/login'}
		{@render children?.()}
	{:else if loading}
		<!--
			Boot screen mirrors CarbonShell's chrome so the swap cannot jump: a
			48px (h-12) placeholder bar with the same bottom border stands in for
			the fixed header, and the spinner centers in the remaining column.
			role="status" + sr-only text keep exactly one live announcement; the
			spinner itself is presentational.
		-->
		<div class="flex min-h-dvh flex-col bg-background" role="status">
			<div class="h-12 shrink-0 border-b border-border" aria-hidden="true"></div>
			<div class="flex flex-1 items-center justify-center">
				<span class="text-primary" aria-hidden="true">
					<CarbonSpinner
						size="lg"
						label="Loading Carbon Panel"
						description="Loading Carbon Panel..."
					/>
				</span>
			</div>
			<span class="sr-only">Loading Carbon Panel…</span>
		</div>
	{:else}
		<CarbonShell>
			{@render children?.()}
		</CarbonShell>
	{/if}
</Tooltip.Provider>
