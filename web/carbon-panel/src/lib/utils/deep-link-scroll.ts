// SPDX-License-Identifier: MPL-2.0
//
// OSS-547: keep a deep-linked tab panel aligned with the app scrollport while
// its async content settles. The panel grows after the first frame (the Players
// roster in particular), so a one-shot scroll stops short. Content *above* the
// panel can also grow asynchronously; that moves the panel without resizing its
// own box, so observing the panel alone misses it. This helper owns the
// observer, a scrollport-geometry sampler, the settle timer and the user-scroll
// cancellation, and returns one teardown function the effect can run on
// component teardown or SPA navigation. A detached panel never scrolls the
// scroller: its queued callbacks can still fire after a tab switch or route
// change.

export interface DeepLinkScrollOptions {
	panel: HTMLElement;
	scroller: HTMLElement | null;
	/** Whether the deep-linked tab is still the active one. */
	isActive: () => boolean;
	/** Injected for tests; defaults to the platform constructor when present. */
	resizeObserver?: typeof ResizeObserver | null;
	/** How long content must stay quiet before the helper stops. */
	settleMs?: number;
	/** How often to sample the scrollport geometry. */
	pollMs?: number;
	/** Keep sampling at least this long so slow first content still re-aligns. */
	minTrackMs?: number;
	/** Hard cap on how long the helper keeps sampling geometry. */
	maxTrackMs?: number;
}

/** Keys that scroll the focused scrollport; other keys must not cancel tracking. */
const SCROLL_KEYS = new Set([
	'End',
	'PageDown',
	'PageUp',
	'Home',
	'ArrowDown',
	'ArrowUp',
	' ',
	'Spacebar'
]);

/** True for text-entry targets where Home/End and friends move a caret, not the scroller. */
function isEditableTarget(target: EventTarget | null): boolean {
	if (!(target instanceof Element)) return false;
	if (target.closest('input, textarea, select')) return true;
	return target.closest('[contenteditable]:not([contenteditable="false"])') !== null;
}

/** True for controls that activate on Space instead of scrolling the scrollport. */
function activatesOnSpace(target: EventTarget | null): boolean {
	if (!(target instanceof Element)) return false;
	return (
		target.closest(
			'button, summary, input[type="button"], input[type="submit"], input[type="reset"], input[type="checkbox"], input[type="radio"], [role="button"]'
		) !== null
	);
}

/** Align `panel` with the top of `scroller` and track its growth until settled. */
export function trackDeepLinkPanel({
	panel,
	scroller,
	isActive,
	resizeObserver,
	settleMs = 150,
	pollMs = 100,
	minTrackMs = 1000,
	maxTrackMs = 4000
}: DeepLinkScrollOptions): () => void {
	let stopped = false;
	let observer: ResizeObserver | null = null;
	let pollTimer: ReturnType<typeof setInterval> | undefined;

	// Modified combos (browser shortcuts, word-wise extents) are not plain
	// scrolling; leave them to the platform and keep tracking. A key a closer
	// handler already consumed never scrolled the scrollport, and Home/End in an
	// editable field or Space on a button act on that control instead
	// (OSS-547). Only a genuine scroller PageDown, Shift+Space or similar key
	// should stop alignment; never focus or preventDefault here.
	function onKeyDown(event: KeyboardEvent) {
		if (event.defaultPrevented) return;
		if (event.ctrlKey || event.metaKey || event.altKey) return;
		if (!SCROLL_KEYS.has(event.key)) return;
		if (isEditableTarget(event.target)) return;
		if ((event.key === ' ' || event.key === 'Spacebar') && activatesOnSpace(event.target)) return;
		stop();
	}

	const stop = () => {
		if (stopped) return;
		stopped = true;
		observer?.disconnect();
		observer = null;
		if (pollTimer !== undefined) {
			clearInterval(pollTimer);
			pollTimer = undefined;
		}
		scroller?.removeEventListener('wheel', stop);
		scroller?.removeEventListener('touchmove', stop);
		scroller?.removeEventListener('keydown', onKeyDown);
	};

	const align = () => {
		if (stopped || !isActive() || !panel.isConnected) return;
		if (scroller?.contains(panel)) {
			const margin = Number.parseFloat(getComputedStyle(panel).scrollMarginTop) || 0;
			const top =
				panel.getBoundingClientRect().top -
				scroller.getBoundingClientRect().top +
				scroller.scrollTop -
				margin;
			scroller.scrollTo({ top: Math.max(0, top) });
		} else {
			panel.scrollIntoView({ block: 'start' });
		}
	};

	align();

	if (!scroller?.contains(panel)) return stop;

	// Scrollport-relative geometry. The offset uses `scrollTop` so it is stable
	// across our own scrolls and plain user scrolling: only content moving above
	// the panel (or the scrollport's content growing) changes this key. The
	// panel's own downward growth does not move its top, so Console's internal
	// log scroller cannot trigger page realignment here.
	const geometry = () => {
		const offset = Math.round(
			panel.getBoundingClientRect().top - scroller.getBoundingClientRect().top + scroller.scrollTop
		);
		return `${scroller.scrollHeight}:${offset}`;
	};

	let lastGeometry = geometry();
	const startedAt = Date.now();
	let lastChangeAt = startedAt;

	const Observer =
		resizeObserver === undefined
			? typeof ResizeObserver === 'undefined'
				? null
				: ResizeObserver
			: resizeObserver;
	if (Observer) {
		observer = new Observer(() => {
			if (stopped || !panel.isConnected) {
				stop();
				return;
			}
			align();
			lastChangeAt = Date.now();
		});
		observer.observe(panel);
	}

	pollTimer = setInterval(() => {
		if (stopped) return;
		if (!panel.isConnected || !isActive()) {
			stop();
			return;
		}
		const now = Date.now();
		if (now - startedAt >= maxTrackMs) {
			stop();
			return;
		}
		const next = geometry();
		if (next !== lastGeometry) {
			lastGeometry = next;
			lastChangeAt = now;
			align();
			return;
		}
		if (now - startedAt >= minTrackMs && now - lastChangeAt >= settleMs) stop();
	}, pollMs);

	// Never fight a user who starts scrolling before the content settles,
	// whether they scroll with a wheel, touch or the keyboard.
	scroller.addEventListener('wheel', stop, { passive: true });
	scroller.addEventListener('touchmove', stop, { passive: true });
	scroller.addEventListener('keydown', onKeyDown, { passive: true });

	return stop;
}
