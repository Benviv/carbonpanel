<!--
SPDX-License-Identifier: MPL-2.0
Public-demo banner. Only the demo build aliases to this component.

The banner is fixed so it stays visible on every route. It also publishes the
height it occupies as `--carbon-bottom-inset` on the document; the shared shell
reserves that band under its scrolling main column. That keeps wizard and form
actions out from under the banner without hiding it.
-->
<script lang="ts">
	import { onMount } from 'svelte';
	import CarbonButton from '$lib/components/carbon/CarbonButton.svelte';
	import CarbonTag from '$lib/components/carbon/CarbonTag.svelte';
	import { getPublicDemoProperties } from './runtime';
	import { resetPublicDemo } from './reset';

	const properties = getPublicDemoProperties();
	const source =
		properties.sourceRevision.length > 12
			? properties.sourceRevision.slice(0, 12)
			: properties.sourceRevision;

	// A conservative band until the banner has been measured. The narrow banner
	// is a single row; the wide variant adds two text lines. Measuring on mount
	// replaces this with the exact height.
	const INITIAL_INSET_PX = 112;

	let resetting = $state(false);
	let banner = $state<HTMLElement | null>(null);

	function publishInset() {
		if (typeof document === 'undefined') return;
		// Reserve the banner's height *and* the gap below it (the wide variant is
		// inset from the viewport bottom), so no fixed-banner pixel can overlap
		// the scrolling column.
		const rect = banner?.getBoundingClientRect();
		const bottomGap = rect ? Math.max(0, window.innerHeight - rect.bottom) : 0;
		const measured = rect ? Math.ceil(rect.height + bottomGap) : 0;
		const inset = measured > 0 ? measured : INITIAL_INSET_PX;
		document.documentElement.style.setProperty('--carbon-bottom-inset', `${inset}px`);
	}

	if (typeof document !== 'undefined') {
		document.documentElement.style.setProperty('--carbon-bottom-inset', `${INITIAL_INSET_PX}px`);
	}

	onMount(() => {
		publishInset();
		const observer =
			typeof ResizeObserver === 'function' ? new ResizeObserver(() => publishInset()) : null;
		if (observer && banner) observer.observe(banner);
		const onResize = () => publishInset();
		window.addEventListener('resize', onResize);
		return () => {
			observer?.disconnect();
			window.removeEventListener('resize', onResize);
			document.documentElement.style.removeProperty('--carbon-bottom-inset');
		};
	});

	function handleReset() {
		resetting = true;
		resetPublicDemo();
	}
</script>

<aside
	bind:this={banner}
	aria-label="Public demo"
	data-demo-banner
	class="fixed right-0 bottom-0 left-0 z-50 border-t border-border bg-background p-2 shadow-[var(--carbon-shadow-overlay)] sm:right-3 sm:bottom-3 sm:left-auto sm:w-80 sm:border sm:p-3"
>
	<div class="flex items-start justify-between gap-3">
		<div class="flex items-center gap-2">
			<CarbonTag data-demo-badge type="blue" size="sm" style="text-transform: none">Demo</CarbonTag>
			<span class="font-mono text-xs text-muted-foreground">synthetic session</span>
		</div>
		<CarbonButton
			data-demo-reset
			kind="tertiary"
			size="sm"
			loading={resetting}
			onclick={handleReset}
		>
			Reset demo
		</CarbonButton>
	</div>
	<p class="mt-2 hidden text-xs leading-snug text-muted-foreground sm:block">
		Servers, players and infrastructure are simulated in this tab. No real controller or Docker host
		is connected.
	</p>
	<p class="mt-1 hidden font-mono text-[11px] text-muted-foreground sm:block">Source {source}</p>
</aside>

<style>
	/* While edits are pending, the save bar's clearance already includes the banner. */
	:global(html:not([data-carbon-floating-bar-visible]) .carbon-toaster[data-sonner-toaster]) {
		--offset-bottom: calc(var(--carbon-bottom-inset, 0px) + var(--carbon-space-5)) !important;
		--mobile-offset-bottom: calc(
			var(--carbon-bottom-inset, 0px) + max(var(--carbon-space-3), env(safe-area-inset-bottom))
		) !important;
	}
</style>
