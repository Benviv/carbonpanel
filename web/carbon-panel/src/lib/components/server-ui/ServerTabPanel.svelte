<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount, type Snippet } from 'svelte';
	import {
		revealAboveFloatingBar,
		watchFloatingBarClearance
	} from '$lib/features/servers/floating-bar-clearance';

	interface Props {
		title: string;
		description?: string;
		/** fill: lists/logs/tables grow and scroll inside. form: natural height, scroll if needed. */
		mode?: 'fill' | 'form';
		/** When false, skip .tab-fill (fullscreen console). */
		fill?: boolean;
		/**
		 * Reserve the floating save/undo bar's published height inside this form
		 * body and keep the focused field above it. Only the server-detail forms
		 * whose controls can sit under the bar opt in.
		 */
		reserveFloatingBar?: boolean;
		/**
		 * Let the panel size to its content below the md breakpoint instead of
		 * filling the remaining column. The serving page must also release its
		 * flex/min-height chain at that width so the page, not a nested
		 * scrollport, owns the scroll.
		 */
		narrowNatural?: boolean;
		chip?: Snippet;
		actions?: Snippet;
		toolbar?: Snippet;
		children?: Snippet;
		class?: string;
	}

	let {
		title,
		description = '',
		mode = 'fill',
		fill = true,
		reserveFloatingBar = false,
		narrowNatural = false,
		chip,
		actions,
		toolbar,
		children,
		class: className = ''
	}: Props = $props();

	let body = $state<HTMLDivElement | null>(null);

	onMount(() => {
		if (!reserveFloatingBar || !body) return;
		const container = body;
		let frame = 0;
		const revealActiveField = () => {
			cancelAnimationFrame(frame);
			frame = requestAnimationFrame(() => {
				const active = document.activeElement;
				if (active instanceof HTMLElement && container.contains(active)) {
					revealAboveFloatingBar(active);
				}
			});
		};
		container.addEventListener('focusin', revealActiveField);
		const stopWatchingBar = watchFloatingBarClearance(() => {
			const active = document.activeElement;
			return active instanceof HTMLElement && container.contains(active) ? active : null;
		}, revealAboveFloatingBar);
		return () => {
			container.removeEventListener('focusin', revealActiveField);
			cancelAnimationFrame(frame);
			stopWatchingBar();
		};
	});
</script>

<section
	data-server-tab-panel
	data-mode={mode}
	data-reserve-floating-bar={reserveFloatingBar ? 'true' : undefined}
	data-narrow-natural={narrowNatural ? 'true' : undefined}
	class="server-tab-panel {fill ? 'tab-fill' : ''} {reserveFloatingBar
		? 'server-tab-panel--reserve-floating-bar'
		: ''} {className}"
>
	<header class="server-tab-header">
		<div class="server-tab-header-copy">
			<div class="server-tab-title-row">
				<h2 class="server-tab-title">{title}</h2>
				{@render chip?.()}
			</div>
			{#if description}
				<p class="server-tab-description">{description}</p>
			{/if}
		</div>
		{#if actions}
			<div class="server-tab-actions">
				{@render actions()}
			</div>
		{/if}
	</header>
	{#if toolbar}
		<div class="server-tab-toolbar">
			{@render toolbar()}
		</div>
	{/if}
	<div class="server-tab-body server-tab-body--{mode}" bind:this={body}>
		{@render children?.()}
		{#if reserveFloatingBar && mode === 'form'}
			<div class="server-tab-bar-clearance" data-server-tab-bar-clearance aria-hidden="true"></div>
		{/if}
	</div>
</section>

<style>
	/*
	 * The fixed Unsaved changes bar overlays the end of a form scrollport and
	 * contributes no scroll extent. Reserve its published height at the end of
	 * the body so the last field can scroll clear, and pad the same amount into
	 * the scrollport's snap/into-view region. Both values track the shared
	 * --carbon-floating-bar-clearance token the bar maintains while mounted.
	 */
	.server-tab-panel--reserve-floating-bar .server-tab-body--form {
		scroll-padding-bottom: calc(var(--carbon-floating-bar-clearance, 0px) + var(--carbon-space-4));
	}

	.server-tab-bar-clearance {
		block-size: calc(var(--carbon-floating-bar-clearance, 0px) + var(--carbon-space-4));
	}

	/*
	 * On a phone the page already scrolls. A panel that keeps its fill policy
	 * there gets whatever height is left after the runtime cards, and its
	 * header and toolbar can consume all of it before the first row. Let the
	 * narrow panel size to its content so the page scroll reaches every row.
	 */
	@media (width < 48rem) {
		.server-tab-panel[data-narrow-natural] {
			flex: none;
			height: auto;
		}

		.server-tab-panel[data-narrow-natural] .server-tab-body {
			flex: none;
			overflow: visible;
		}
	}
</style>
