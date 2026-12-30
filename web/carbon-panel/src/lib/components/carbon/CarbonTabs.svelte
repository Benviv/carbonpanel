<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { tick } from 'svelte';

	interface TabItem {
		id: string;
		label: string;
		badge?: string | number;
	}

	interface Props {
		tabs: TabItem[];
		selectedTab?: string;
		class?: string;
		/** Prefix for tab/panel element IDs; enables aria-controls wiring. */
		idPrefix?: string;
		/**
		 * Wrap tabs instead of scrolling them off-screen at narrow widths. The
		 * moving underline is omitted because it only describes a single row;
		 * the selected tab keeps its background and weight.
		 */
		wrap?: boolean;
		onselect?: (id: string) => void;
	}

	let {
		tabs = [],
		selectedTab = $bindable(tabs[0]?.id || ''),
		class: className = '',
		idPrefix,
		wrap = false,
		onselect
	}: Props = $props();

	let container = $state<HTMLDivElement | null>(null);
	let indicatorLeft = $state(0);
	let indicatorWidth = $state(0);
	let animateIndicator = $state(false);
	let pointerSelection: string | undefined;

	function measure() {
		if (!container) return;
		const buttons = container.querySelectorAll<HTMLButtonElement>('[data-tab]');
		const index = tabs.findIndex((tab) => tab.id === selectedTab);
		const button = buttons[index >= 0 ? index : 0];
		const isPointerSelection = pointerSelection === selectedTab;
		pointerSelection = undefined;
		if (!button) {
			indicatorWidth = 0;
			return;
		}
		const nextLeft = button.offsetLeft;
		const nextWidth = button.offsetWidth;
		if (nextLeft !== indicatorLeft || nextWidth !== indicatorWidth) {
			// Only the first geometry change for a pointer selection slides.
			// A duplicate measure must leave an in-flight transition alone.
			animateIndicator = isPointerSelection;
			indicatorLeft = nextLeft;
			indicatorWidth = nextWidth;
		}
		// Keep a selected tab visible after programmatic selection or resize,
		// without scrolling any ancestor or moving the page vertically.
		// offsetLeft is relative to the offset parent, not necessarily this scroll
		// container, so compare the tab's viewport rect with the container's
		// client area instead. A stale offset parent or transform used to leave a
		// deep-linked tab clipped at narrow widths.
		const containerRect = container.getBoundingClientRect();
		const buttonRect = button.getBoundingClientRect();
		const containerLeft = containerRect.left + container.clientLeft;
		const left = buttonRect.left - containerLeft;
		const right = buttonRect.right - containerLeft;
		if (left < 0) container.scrollLeft += left;
		else if (right > container.clientWidth) container.scrollLeft += right - container.clientWidth;
	}

	$effect(() => {
		// Re-run measurement when the tab list or selection changes.
		const _deps = [tabs, selectedTab];
		tick().then(() => requestAnimationFrame(measure));
	});

	$effect(() => {
		// The strip's width changes for reasons a window resize never reports:
		// the sidebar collapsing, a panel opening, a scrollbar appearing in an
		// ancestor. Measuring only on window resize left the indicator parked
		// under the previously selected tab after any of those. The observer
		// coalesces to one measurement per frame so the animation stays smooth.
		//
		// Tab widths also change without the container resizing: a late webfont
		// swap widens every label after the first measure. Observe the tabs too,
		// and re-measure once fonts finish loading, so a deep-linked tab does not
		// stay clipped until the operator clicks or resizes something.
		if (!container) return;
		const tabCount = tabs.length;
		let frame = 0;
		let cancelled = false;
		const schedule = () => {
			if (cancelled) return;
			cancelAnimationFrame(frame);
			frame = requestAnimationFrame(measure);
		};
		const observer = new ResizeObserver(schedule);
		observer.observe(container);
		const buttons = container.querySelectorAll<HTMLElement>('[data-tab]');
		for (let i = 0; i < tabCount && i < buttons.length; i++) observer.observe(buttons[i]);
		const fonts = (document as Document & { fonts?: FontFaceSet }).fonts;
		fonts?.ready.then(schedule).catch(() => {});
		return () => {
			cancelled = true;
			cancelAnimationFrame(frame);
			observer.disconnect();
		};
	});

	function selectTab(id: string, fromPointer = false) {
		pointerSelection = fromPointer && id !== selectedTab ? id : undefined;
		selectedTab = id;
		onselect?.(id);
	}

	// APG tablist keyboard support: arrows move selection and focus. The
	// handler lives on each tab, not on the tablist: the tablist itself is not
	// a focus stop, and an interactive role with a key handler would make the
	// compiler demand a tabindex that adds a second way into the tab set.
	// Moving from the focused tab also stays correct if focus was placed on an
	// inactive tab programmatically.
	function handleTabKeydown(event: KeyboardEvent, index: number) {
		if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
		const count = tabs.length;
		const current = tabs[index];
		if (!current || count === 0) return;
		event.preventDefault();
		let next: number;
		if (event.key === 'ArrowRight') next = (index + 1) % count;
		else if (event.key === 'ArrowLeft') next = (index - 1 + count) % count;
		else if (event.key === 'Home') next = 0;
		else next = count - 1;
		const target = tabs[next];
		if (!target) return;
		selectTab(target.id);
		container?.querySelectorAll<HTMLButtonElement>('[data-tab]')[next]?.focus();
	}
</script>

<div
	bind:this={container}
	role="tablist"
	aria-label="Sections"
	aria-orientation="horizontal"
	data-carbon-tabs
	class="scroll-strip relative flex items-center border-b border-border bg-background font-sans {wrap
		? 'flex-wrap'
		: ''} {className}"
>
	{#each tabs as tab, index (tab.id)}
		<button
			type="button"
			role="tab"
			id={idPrefix ? `${idPrefix}-tab-${tab.id}` : undefined}
			aria-controls={idPrefix ? `${idPrefix}-panel-${tab.id}` : undefined}
			aria-selected={selectedTab === tab.id}
			tabindex={selectedTab === tab.id ? 0 : -1}
			data-tab
			data-testid="tab-{tab.id}"
			onclick={(event) => selectTab(tab.id, event.detail > 0)}
			onkeydown={(event) => handleTabKeydown(event, index)}
			class="focus-ring relative z-10 flex h-[var(--carbon-control-md)] shrink-0 cursor-pointer items-center gap-2 border-b-2 border-transparent px-3 text-sm font-normal whitespace-nowrap transition-colors select-none {selectedTab ===
			tab.id
				? 'bg-card font-semibold text-foreground'
				: 'text-muted-foreground hover:bg-card hover:text-foreground'}"
		>
			<span>{tab.label}</span>
			{#if tab.badge !== undefined}
				<span class="bg-secondary px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
					{tab.badge}
				</span>
			{/if}
		</button>
	{/each}
	{#if indicatorWidth > 0 && !wrap}
		<!-- GPU-only motion: translateX + scaleX on a 1px base avoids transitioning
		     the layout `width` property, which is what made tab switches janky. -->
		<div
			class="pointer-events-none absolute bottom-0 left-0 z-20 h-0.5 w-px origin-left bg-primary {animateIndicator
				? 'transition-transform duration-[var(--motion-fast)] ease-[var(--ease-in-out-standard)]'
				: 'transition-none'}"
			style="transform: translateX({indicatorLeft}px) scaleX({indicatorWidth})"
		></div>
	{/if}
</div>
