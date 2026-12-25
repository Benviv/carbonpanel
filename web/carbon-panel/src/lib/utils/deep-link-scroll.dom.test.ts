// SPDX-License-Identifier: MPL-2.0
//
// OSS-547: the Players deep link re-aligns #carbon-main while async tab content
// grows the panel. Teardown must remove every listener and observer, and a
// queued observer callback must never scroll for a panel that has already been
// detached by a tab switch or SPA navigation.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
import '../../../test/dom-setup.mjs';

const { trackDeepLinkPanel } = await import('./deep-link-scroll');

class FakeResizeObserver {
	static instances: FakeResizeObserver[] = [];
	observed: Element[] = [];
	disconnected = false;
	callback: ResizeObserverCallback;

	constructor(callback: ResizeObserverCallback) {
		this.callback = callback;
		FakeResizeObserver.instances.push(this);
	}

	observe(element: Element) {
		this.observed.push(element);
	}

	unobserve() {}

	disconnect() {
		this.disconnected = true;
	}

	trigger() {
		this.callback([], this as unknown as ResizeObserver);
	}
}

interface Fixture {
	scroller: HTMLElement;
	panel: HTMLElement;
	added: string[];
	removed: string[];
	scrolls: number[];
	observer: FakeResizeObserver;
	cleanup: () => void;
}

interface FixtureOptions {
	/** Lets a test grow the scrollport's content above the panel. */
	scrollHeight?: () => number;
	pollMs?: number;
	settleMs?: number;
	minTrackMs?: number;
	maxTrackMs?: number;
}

function mountFixture(options: FixtureOptions = {}): Fixture {
	const scroller = document.createElement('div');
	const panel = document.createElement('div');
	scroller.appendChild(panel);
	document.body.appendChild(scroller);
	if (options.scrollHeight) {
		Object.defineProperty(scroller, 'scrollHeight', {
			configurable: true,
			get: options.scrollHeight
		});
	}

	const added: string[] = [];
	const removed: string[] = [];
	const scrolls: number[] = [];
	const nativeAdd = scroller.addEventListener.bind(scroller);
	const nativeRemove = scroller.removeEventListener.bind(scroller);
	scroller.addEventListener = ((
		type: string,
		listener: EventListenerOrEventListenerObject,
		options?: AddEventListenerOptions
	) => {
		added.push(type);
		nativeAdd(type, listener, options);
	}) as typeof scroller.addEventListener;
	scroller.removeEventListener = ((
		type: string,
		listener: EventListenerOrEventListenerObject,
		options?: EventListenerOptions
	) => {
		removed.push(type);
		nativeRemove(type, listener, options);
	}) as typeof scroller.removeEventListener;
	scroller.scrollTo = ((options?: ScrollToOptions) => {
		scrolls.push(options?.top ?? 0);
	}) as typeof scroller.scrollTo;

	FakeResizeObserver.instances = [];
	const cleanup = trackDeepLinkPanel({
		panel,
		scroller,
		isActive: () => true,
		resizeObserver: FakeResizeObserver as unknown as typeof ResizeObserver,
		pollMs: options.pollMs ?? 100,
		settleMs: options.settleMs ?? 150,
		minTrackMs: options.minTrackMs ?? 1000,
		maxTrackMs: options.maxTrackMs ?? 4000
	});

	const observer = FakeResizeObserver.instances[0];
	assert.ok(observer, 'the helper observes the settled panel');
	return { scroller, panel, added, removed, scrolls, observer, cleanup };
}

afterEach(() => {
	document.body.replaceChildren();
});

test('teardown removes the scroll listeners and disconnects the observer', () => {
	const fixture = mountFixture();
	try {
		assert.deepEqual(fixture.added, ['wheel', 'touchmove', 'keydown']);
		assert.deepEqual(fixture.observer.observed, [fixture.panel]);

		fixture.cleanup();

		assert.deepEqual(fixture.removed.sort(), ['keydown', 'touchmove', 'wheel']);
		assert.equal(fixture.observer.disconnected, true, 'the observer stops tracking a closed panel');
	} finally {
		fixture.scroller.remove();
	}
});

test('a scrolling keydown stops tracking and removes the listeners', () => {
	for (const key of [
		'End',
		'PageDown',
		'PageUp',
		'Home',
		'ArrowDown',
		'ArrowUp',
		' ',
		'Spacebar'
	]) {
		const fixture = mountFixture();
		try {
			const before = fixture.scrolls.length;
			const event = new KeyboardEvent('keydown', { key, cancelable: true });
			fixture.scroller.dispatchEvent(event);

			assert.deepEqual(
				fixture.removed.sort(),
				['keydown', 'touchmove', 'wheel'],
				`'${key}' stops tracking and removes every listener`
			);
			assert.equal(event.defaultPrevented, false, 'the helper never prevents default scrolling');
			assert.equal(
				fixture.observer.disconnected,
				true,
				'the observer stops after a keyboard scroll'
			);

			fixture.observer.trigger();
			assert.equal(
				fixture.scrolls.length,
				before,
				'no realignment happens after the keyboard scroll'
			);
		} finally {
			fixture.cleanup();
			fixture.scroller.remove();
		}
	}
});

test('Shift+Space on the scrollport still stops tracking', () => {
	const fixture = mountFixture();
	try {
		const event = new KeyboardEvent('keydown', {
			key: ' ',
			shiftKey: true,
			cancelable: true
		});
		fixture.scroller.dispatchEvent(event);

		assert.deepEqual(
			fixture.removed.sort(),
			['keydown', 'touchmove', 'wheel'],
			'Shift+Space scrolls up and stops tracking'
		);
		assert.equal(event.defaultPrevented, false, 'the helper never prevents default scrolling');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('a keydown consumed by a descendant keeps tracking', () => {
	const fixture = mountFixture();
	try {
		const control = document.createElement('div');
		control.addEventListener('keydown', (event) => event.preventDefault());
		fixture.panel.appendChild(control);
		const before = fixture.scrolls.length;

		const event = new KeyboardEvent('keydown', {
			key: 'PageDown',
			cancelable: true,
			bubbles: true
		});
		control.dispatchEvent(event);

		assert.equal(event.defaultPrevented, true, 'the descendant consumed the key');
		assert.deepEqual(fixture.removed, [], 'a consumed key does not stop tracking');
		assert.equal(fixture.observer.disconnected, false, 'the observer keeps sampling geometry');

		fixture.observer.trigger();
		assert.ok(fixture.scrolls.length > before, 'alignment still runs after the consumed key');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('Home/End inside an editable descendant keeps tracking without moving focus', () => {
	const fixture = mountFixture();
	try {
		const input = document.createElement('input');
		fixture.panel.appendChild(input);
		input.focus();
		const focused = document.activeElement;
		const before = fixture.scrolls.length;

		for (const key of ['Home', 'End', 'ArrowDown', 'ArrowUp']) {
			const event = new KeyboardEvent('keydown', { key, cancelable: true, bubbles: true });
			input.dispatchEvent(event);
			assert.equal(event.defaultPrevented, false, `'${key}' is left to the editable field`);
		}

		assert.deepEqual(fixture.removed, [], 'editing keys do not stop tracking');
		assert.equal(fixture.observer.disconnected, false, 'the observer keeps sampling geometry');
		assert.equal(document.activeElement, focused, 'the helper does not move focus');

		fixture.observer.trigger();
		assert.ok(fixture.scrolls.length > before, 'alignment still runs after editing keys');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('Space on a button keeps tracking without moving focus', () => {
	const fixture = mountFixture();
	try {
		const button = document.createElement('button');
		button.type = 'button';
		fixture.panel.appendChild(button);
		button.focus();
		const focused = document.activeElement;
		const before = fixture.scrolls.length;

		for (const key of [' ', 'Spacebar']) {
			const event = new KeyboardEvent('keydown', { key, cancelable: true, bubbles: true });
			button.dispatchEvent(event);
			assert.equal(event.defaultPrevented, false, `'${key}' is left to the button`);
		}

		assert.deepEqual(fixture.removed, [], 'Space activation does not stop tracking');
		assert.equal(fixture.observer.disconnected, false, 'the observer keeps sampling geometry');
		assert.equal(document.activeElement, focused, 'the helper does not move focus');

		fixture.observer.trigger();
		assert.ok(fixture.scrolls.length > before, 'alignment still runs after Space on a button');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('non-scrolling or modified keydowns keep tracking', () => {
	const fixture = mountFixture();
	try {
		const before = fixture.scrolls.length;
		for (const event of [
			new KeyboardEvent('keydown', { key: 'a' }),
			new KeyboardEvent('keydown', { key: 'Enter' }),
			new KeyboardEvent('keydown', { key: 'End', ctrlKey: true }),
			new KeyboardEvent('keydown', { key: ' ', altKey: true }),
			new KeyboardEvent('keydown', { key: 'Home', metaKey: true })
		]) {
			fixture.scroller.dispatchEvent(event);
		}

		assert.deepEqual(fixture.removed, [], 'tracking is still active');
		assert.equal(fixture.observer.disconnected, false, 'the observer still samples geometry');

		fixture.observer.trigger();
		assert.ok(fixture.scrolls.length > before, 'alignment still runs for non-scroll keys');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('aligning the shell scrollport leaves the document scroll position alone', () => {
	const fixture = mountFixture();
	const originalScrollTo = window.scrollTo;
	let windowScrolls = 0;
	window.scrollTo = (() => {
		windowScrolls += 1;
	}) as typeof window.scrollTo;
	try {
		fixture.observer.trigger();

		assert.ok(fixture.scrolls.length > 0, 'the shell scrollport receives the alignment');
		assert.equal(windowScrolls, 0, 'window scrolling is never used to reach the panel');
		assert.equal(window.scrollY, 0, 'the page stays at the top for the deep link');
	} finally {
		window.scrollTo = originalScrollTo;
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('content growing above the panel re-aligns the scrollport after the first frame', async () => {
	let scrollHeight = 600;
	const fixture = mountFixture({
		scrollHeight: () => scrollHeight,
		pollMs: 5,
		settleMs: 15,
		minTrackMs: 10,
		maxTrackMs: 500
	});
	try {
		const initial = fixture.scrolls.length;

		// Async content above the panel grows the scrollport without resizing the
		// panel itself; the observer alone never sees this.
		scrollHeight = 1400;
		await new Promise((resolve) => setTimeout(resolve, 40));

		assert.ok(
			fixture.scrolls.length > initial,
			'the helper re-aligns when the scrollport geometry changes'
		);
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});

test('teardown clears the geometry watcher', async () => {
	let scrollHeight = 600;
	const fixture = mountFixture({
		scrollHeight: () => scrollHeight,
		pollMs: 5,
		settleMs: 15,
		minTrackMs: 10,
		maxTrackMs: 500
	});
	try {
		fixture.cleanup();
		const afterTeardown = fixture.scrolls.length;

		scrollHeight = 1400;
		await new Promise((resolve) => setTimeout(resolve, 40));

		assert.equal(fixture.scrolls.length, afterTeardown, 'the geometry watcher stops with teardown');
	} finally {
		fixture.scroller.remove();
	}
});

test('a detached panel does not scroll the scroller from a queued observer callback', () => {
	const fixture = mountFixture();
	try {
		const before = fixture.scrolls.length;
		fixture.panel.remove();
		assert.equal(fixture.panel.isConnected, false);

		fixture.observer.trigger();

		assert.equal(
			fixture.scrolls.length,
			before,
			'the scroller stays where it is once the panel is detached'
		);
		assert.equal(fixture.observer.disconnected, true, 'the stale observer stops itself');
	} finally {
		fixture.cleanup();
		fixture.scroller.remove();
	}
});
