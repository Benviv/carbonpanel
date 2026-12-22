// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for native-map dimension integration. These mount the
// actual viewport (see test/dom-setup.mjs) and drive the public selector, deep
// link and coordinate seams. A manual dimension switch must keep the camera,
// Nether links must select the Nether, and an unavailable End link moves to the
// served Overworld spawn once per distinct link.
import test from 'node:test';
import assert from 'node:assert/strict';
import '../../../../test/dom-setup.mjs';
import { pinchZoomStep } from '../../features/worldview/native-map';

const session = '/api/v1/worldview/map/session_test/';
const originalFetch = globalThis.fetch;
// Each renewed session path serves its own manifest, so a test can keep this
// viewport mounted while the terrain it serves changes.
const manifests = new Map<string, { dimensions: string[]; spawn: MapPoint | null }>();

function serveManifest(
	dimensions: string[],
	spawn: { x: number; z: number } | null = { x: 12, z: -34 },
	path = session
) {
	manifests.set(path, { dimensions, spawn });
	globalThis.fetch = (async (input: RequestInfo | URL) => {
		const url = String(input);
		const suffix = 'native/manifest.json';
		const entry = manifests.get(url.endsWith(suffix) ? url.slice(0, -suffix.length) : '');
		if (!entry) return new Response(null, { status: 404 });
		return new Response(
			JSON.stringify({
				tileBlocks: 128,
				dimension: 'overworld',
				spawn: entry.spawn,
				dimensions: entry.dimensions
			}),
			{ headers: { 'content-type': 'application/json' } }
		);
	}) as typeof fetch;
}

// copyMapLink writes through the clipboard; the link value is captured before
// the write, so a resolving stub is enough.
Object.defineProperty(navigator, 'clipboard', {
	configurable: true,
	value: { writeText: async () => {} }
});

const { mount, unmount } = await import('svelte');
const { default: Host } = await import('../../../../test/fixtures/native-map-viewport-host.svelte');

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

interface MapPoint {
	x: number;
	z: number;
}

interface HostApi {
	setRequest(dimension: string, point: MapPoint | null): void;
	setProxyPath(path: string): void;
	changes(): string[];
	links(): Array<{ point: MapPoint; dimension: string }>;
}

async function open(
	dimensions: string[],
	initial: {
		initialDimension?: string;
		initialLocation?: MapPoint | null;
		initialProxyPath?: string;
		initialServerRunning?: boolean;
	} = {}
) {
	serveManifest(dimensions);
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(Host as never, { target, props: initial });
	const host = instance as unknown as HostApi;
	await flush(120);
	return {
		target,
		host,
		close() {
			unmount(instance);
			target.remove();
		}
	};
}

function coordinates(target: HTMLElement): string {
	const code = target.querySelector('[data-testid="native-map-coordinates"]');
	assert.ok(code, 'the map coordinates render');
	return code.textContent?.trim() ?? '';
}

function dimensionSelect(target: HTMLElement): HTMLSelectElement {
	const select = [...target.querySelectorAll('select')].find((element) =>
		[...element.options].some((option) => option.value === 'nether')
	);
	assert.ok(select, 'the map dimension selector renders');
	return select;
}

async function chooseDimension(target: HTMLElement, value: string) {
	const select = dimensionSelect(target);
	select.value = value;
	select.dispatchEvent(new Event('change', { bubbles: true }));
	await flush(30);
}

function mapElement(target: HTMLElement): HTMLElement {
	const map = target.querySelector<HTMLElement>('[role="application"]');
	assert.ok(map, 'the map application renders');
	return map;
}

function spanSelect(target: HTMLElement): HTMLSelectElement {
	const select = [...target.querySelectorAll('select')].find((element) =>
		[...element.options].some((option) => option.value === 'auto')
	);
	assert.ok(select, 'the map span selector renders');
	return select;
}

function selectedSpan(target: HTMLElement): string {
	const select = spanSelect(target);
	return select.options[select.selectedIndex]?.text?.trim() ?? '';
}

async function pan(target: HTMLElement, x: number, z: number) {
	for (const [label, value] of [
		['X coordinate', x],
		['Z coordinate', z]
	] as const) {
		const field = [...target.querySelectorAll('label')].find(
			(element) => element.textContent?.trim() === label
		);
		assert.ok(field, `${label} renders`);
		const input = target.querySelector<HTMLInputElement>('#' + field.htmlFor);
		assert.ok(input, `${label} input renders`);
		input.value = String(value);
		input.dispatchEvent(new Event('input', { bubbles: true }));
	}
	const form = target.querySelector<HTMLFormElement>('form[aria-label="Jump to coordinates"]');
	assert.ok(form, 'the coordinate form renders');
	form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
	await flush(30);
}

test('a manual Nether switch keeps the camera and shows Nether terrain', async () => {
	const ui = await open(['overworld', 'nether']);
	try {
		ui.host.setRequest('overworld', { x: -128, z: 92 });
		await flush(60);
		assert.equal(coordinates(ui.target), 'X: -128 · Z: 92');

		await chooseDimension(ui.target, 'nether');
		assert.equal(
			coordinates(ui.target),
			'X: -128 · Z: 92',
			'the dimension switch preserves the camera'
		);
		assert.equal(dimensionSelect(ui.target).value, 'nether');
		assert.match(ui.target.textContent ?? '', /The Nether/);
		assert.deepEqual(ui.host.changes(), ['nether']);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('a dimension=nether deep link selects the Nether at the linked coordinates', async () => {
	const ui = await open(['overworld', 'nether', 'end']);
	try {
		ui.host.setRequest('nether', { x: -300, z: 450 });
		await flush(80);
		assert.equal(dimensionSelect(ui.target).value, 'nether');
		assert.equal(coordinates(ui.target), 'X: -300 · Z: 450');

		const copy = [...ui.target.querySelectorAll('button')].find((button) =>
			button.textContent?.includes('Copy map link')
		);
		assert.ok(copy, 'the copy map link control renders');
		copy.click();
		await flush(30);
		assert.deepEqual(ui.host.links().at(-1), {
			point: { x: -300, z: 450 },
			dimension: 'nether'
		});
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('selecting Nether from End keeps Nether selected and the camera', async () => {
	const ui = await open(['overworld', 'nether', 'end']);
	try {
		ui.host.setRequest('end', { x: 140, z: -150 });
		await flush(80);
		assert.equal(dimensionSelect(ui.target).value, 'end');

		await chooseDimension(ui.target, 'nether');
		assert.equal(dimensionSelect(ui.target).value, 'nether');
		assert.equal(coordinates(ui.target), 'X: 140 · Z: -150');
		assert.deepEqual(ui.host.changes(), ['nether']);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('an in-route unavailable End link moves once to the Overworld spawn', async () => {
	const ui = await open(['overworld', 'nether']);
	try {
		ui.host.setRequest('overworld', { x: -128, z: 92 });
		await flush(60);
		await pan(ui.target, 40, 20);
		assert.equal(coordinates(ui.target), 'X: 40 · Z: 20');

		ui.host.setRequest('end', { x: 245, z: -560 });
		await flush(60);
		assert.equal(dimensionSelect(ui.target).value, 'overworld');
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34');
		assert.match(
			ui.target.textContent ?? '',
			/The End is unavailable for this save\. Showing the Overworld\./
		);

		await pan(ui.target, 500, 500);
		assert.equal(coordinates(ui.target), 'X: 500 · Z: 500');
		ui.host.setRequest('end', { x: 245, z: -560 });
		await flush(60);
		assert.equal(
			coordinates(ui.target),
			'X: 500 · Z: 500',
			'the same unavailable link does not re-move after panning'
		);

		ui.host.setRequest('end', { x: 300, z: 400 });
		await flush(60);
		assert.equal(
			coordinates(ui.target),
			'X: 12 · Z: -34',
			'a distinct unavailable link moves once to the spawn'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('an initial unavailable End link falls back to the Overworld spawn', async () => {
	const ui = await open(['overworld'], {
		initialDimension: 'end',
		initialLocation: { x: 245, z: -560 }
	});
	try {
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34');
		assert.match(
			ui.target.textContent ?? '',
			/The End is unavailable for this save\. Showing the Overworld\./
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('a pending End link is applied once when the session starts serving it', async () => {
	const endSession = '/api/v1/worldview/map/session_end/';
	const refreshedSession = '/api/v1/worldview/map/session_refreshed/';
	const ui = await open(['overworld']);
	try {
		ui.host.setRequest('end', { x: 245, z: -560 });
		await flush(80);
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34', 'the unavailable link falls back');

		// The viewport stays mounted; its refreshed manifest now serves the End.
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, endSession);
		ui.host.setProxyPath(endSession);
		await flush(120);
		assert.match(ui.target.textContent ?? '', /The End · Saved terrain/);
		assert.equal(
			coordinates(ui.target),
			'X: 245 · Z: -560',
			'the pending End link is applied when the End becomes served'
		);

		// A genuinely new coordinate pair is not suppressed by the consumed key.
		ui.host.setRequest('end', { x: 300, z: -400 });
		await flush(60);
		assert.equal(coordinates(ui.target), 'X: 300 · Z: -400', 'a new End link still moves');

		// The link is spent: a manual pan then a later refresh leave the camera alone.
		await pan(ui.target, 500, 500);
		assert.equal(coordinates(ui.target), 'X: 500 · Z: 500');
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, refreshedSession);
		ui.host.setProxyPath(refreshedSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 500 · Z: 500',
			'the applied link is not replayed by a later manifest'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('a spent End link is not replayed when its dimension returns', async () => {
	const endSession = '/api/v1/worldview/map/session_end_replay_start/';
	const lostSession = '/api/v1/worldview/map/session_end_replay_lost/';
	const returnedSession = '/api/v1/worldview/map/session_end_replay_returned/';
	const refreshedSession = '/api/v1/worldview/map/session_end_replay_refreshed/';
	serveManifest(['overworld', 'end'], { x: 12, z: -34 }, endSession);
	const ui = await open(['overworld', 'end'], {
		initialProxyPath: endSession,
		initialDimension: 'end',
		initialLocation: { x: 245, z: -560 }
	});
	try {
		assert.equal(coordinates(ui.target), 'X: 245 · Z: -560', 'the End link is applied');

		await pan(ui.target, 500, 500);
		assert.equal(coordinates(ui.target), 'X: 500 · Z: 500');

		// The refreshed manifest temporarily stops serving the End, so the
		// viewport deliberately falls back to the served Overworld spawn.
		serveManifest(['overworld'], { x: 12, z: -34 }, lostSession);
		ui.host.setProxyPath(lostSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 12 · Z: -34',
			'the lost dimension falls back to the served spawn'
		);

		// Serving the End again must not replay the spent link coordinates.
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, returnedSession);
		ui.host.setProxyPath(returnedSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 12 · Z: -34',
			'a spent link is not replayed when its dimension returns'
		);

		// A further refresh of the serving manifest keeps the camera.
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, refreshedSession);
		ui.host.setProxyPath(refreshedSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 12 · Z: -34',
			'a further refresh never moves the camera'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('panning during the lost-dimension fallback does not replay the spent End link', async () => {
	const endSession = '/api/v1/worldview/map/session_end_fallback_pan_start/';
	const lostSession = '/api/v1/worldview/map/session_end_fallback_pan_lost/';
	const returnedSession = '/api/v1/worldview/map/session_end_fallback_pan_returned/';
	serveManifest(['overworld', 'end'], { x: 12, z: -34 }, endSession);
	const ui = await open(['overworld', 'end'], {
		initialProxyPath: endSession,
		initialDimension: 'end',
		initialLocation: { x: 245, z: -560 }
	});
	try {
		assert.equal(coordinates(ui.target), 'X: 245 · Z: -560', 'the End link is applied');

		// The End disappears; the viewport falls back to the served spawn.
		serveManifest(['overworld'], { x: 12, z: -34 }, lostSession);
		ui.host.setProxyPath(lostSession);
		await flush(120);
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34');

		// The user pans while the fallback is showing. That pan must not
		// release the spent link just because the applied key was cleared.
		await pan(ui.target, 40, 20);
		assert.equal(coordinates(ui.target), 'X: 40 · Z: 20');

		// A manifest that serves the End again must not replay the link.
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, returnedSession);
		ui.host.setProxyPath(returnedSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 40 · Z: 20',
			'a pan during the fallback keeps a spent link from replaying'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('panning during the lost-dimension fallback survives a still-unavailable refresh', async () => {
	const endSession = '/api/v1/worldview/map/session_end_still_lost_start/';
	const lostSession = '/api/v1/worldview/map/session_end_still_lost_first/';
	const stillLostSession = '/api/v1/worldview/map/session_end_still_lost_second/';
	serveManifest(['overworld', 'end'], { x: 12, z: -34 }, endSession);
	const ui = await open(['overworld', 'end'], {
		initialProxyPath: endSession,
		initialDimension: 'end',
		initialLocation: { x: 245, z: -560 }
	});
	try {
		assert.equal(coordinates(ui.target), 'X: 245 · Z: -560', 'the End link is applied');

		serveManifest(['overworld'], { x: 12, z: -34 }, lostSession);
		ui.host.setProxyPath(lostSession);
		await flush(120);
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34');

		await pan(ui.target, 40, 20);
		assert.equal(coordinates(ui.target), 'X: 40 · Z: 20');

		// Another refresh still does not serve the End. The spent link's
		// fallback already ran, so the user's panned position stays.
		serveManifest(['overworld'], { x: 12, z: -34 }, stillLostSession);
		ui.host.setProxyPath(stillLostSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 40 · Z: 20',
			'a still-unavailable refresh keeps the panned fallback'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('a manual pan cancels a pending unavailable End link', async () => {
	const endSession = '/api/v1/worldview/map/session_end_panned/';
	const ui = await open(['overworld']);
	try {
		ui.host.setRequest('end', { x: 245, z: -560 });
		await flush(80);
		assert.equal(coordinates(ui.target), 'X: 12 · Z: -34');

		await pan(ui.target, 500, 500);
		serveManifest(['overworld', 'end'], { x: 12, z: -34 }, endSession);
		ui.host.setProxyPath(endSession);
		await flush(120);
		assert.equal(
			coordinates(ui.target),
			'X: 500 · Z: 500',
			'a deferred jump never moves a user who has taken control'
		);
		assert.match(ui.target.textContent ?? '', /The End · Saved terrain/);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('the wheel zooms one span step and consumes the page scroll', async () => {
	const ui = await open(['overworld']);
	try {
		const map = mapElement(ui.target);
		assert.equal(selectedSpan(ui.target), 'Auto (256 blocks)');

		const zoomIn = new WheelEvent('wheel', { deltaY: -120, bubbles: true, cancelable: true });
		assert.equal(map.dispatchEvent(zoomIn), false, 'the map cancels the wheel default');
		assert.equal(zoomIn.defaultPrevented, true);
		await flush(20);
		assert.equal(selectedSpan(ui.target), '128 blocks');

		const zoomOut = new WheelEvent('wheel', { deltaY: 120, bubbles: true, cancelable: true });
		map.dispatchEvent(zoomOut);
		assert.equal(zoomOut.defaultPrevented, true);
		await flush(20);
		assert.equal(selectedSpan(ui.target), '256 blocks');
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('small wheel deltas in one direction add up to a zoom step', async () => {
	const ui = await open(['overworld']);
	try {
		const map = mapElement(ui.target);
		const wheel = async (deltaY: number, count: number) => {
			for (let index = 0; index < count; index += 1) {
				const event = new WheelEvent('wheel', { deltaY, bubbles: true, cancelable: true });
				map.dispatchEvent(event);
				assert.equal(event.defaultPrevented, true, 'every small delta keeps the page still');
			}
			await flush(20);
		};

		await wheel(-13, 3);
		assert.equal(selectedSpan(ui.target), 'Auto (256 blocks)', '39 px is below the threshold');
		await wheel(-1, 1);
		assert.equal(selectedSpan(ui.target), '128 blocks', 'the 40th pixel zooms in once');

		await wheel(-10, 3);
		assert.equal(selectedSpan(ui.target), '128 blocks', 'a completed step leaves no remainder');
		await wheel(-10, 1);
		assert.equal(selectedSpan(ui.target), '64 blocks', 'the next step needs its own 40 px');

		await wheel(10, 3);
		assert.equal(selectedSpan(ui.target), '64 blocks', 'zooming out waits for the threshold too');
		await wheel(10, 1);
		assert.equal(selectedSpan(ui.target), '128 blocks', 'small deltas also zoom out');

		await wheel(-13, 3);
		await wheel(-40, 1);
		assert.equal(selectedSpan(ui.target), '64 blocks', 'overshooting the threshold zooms in once');
		await wheel(-1, 1);
		assert.equal(selectedSpan(ui.target), '64 blocks', 'the overshoot is not carried forward');
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('reversing the wheel discards the unfinished step', async () => {
	const ui = await open(['overworld']);
	try {
		const map = mapElement(ui.target);
		const wheel = async (deltaY: number) => {
			map.dispatchEvent(new WheelEvent('wheel', { deltaY, bubbles: true, cancelable: true }));
			await flush(20);
		};

		await wheel(-30);
		await wheel(30);
		assert.equal(selectedSpan(ui.target), 'Auto (256 blocks)', 'neither direction reached a step');
		await wheel(10);
		assert.equal(
			selectedSpan(ui.target),
			'512 blocks',
			'the new direction counts from zero, not from the abandoned delta'
		);

		await wheel(30);
		await wheel(-30);
		assert.equal(selectedSpan(ui.target), '512 blocks', 'neither direction reached a step');
		await wheel(-10);
		assert.equal(selectedSpan(ui.target), '256 blocks', 'reversing the other way is the same');
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('pinch arithmetic steps only past the distance ratio threshold', () => {
	assert.equal(pinchZoomStep(100, 100), 0, 'no movement leaves the zoom alone');
	assert.equal(pinchZoomStep(100, 120), 0, 'finger tremor does not zoom');
	assert.equal(pinchZoomStep(100, 140), 1, 'spreading fingers zooms in');
	assert.equal(pinchZoomStep(100, 70), -1, 'closing fingers zooms out');
	assert.equal(pinchZoomStep(100, 0), 0, 'a collapsed gesture is ignored');
	assert.equal(pinchZoomStep(0, 100), 0, 'a missing reference distance is ignored');
});

test('a two-finger pinch changes the map span while a single finger pans', async () => {
	const ui = await open(['overworld']);
	try {
		const map = mapElement(ui.target);
		const dispatch = (type: string, pointerId: number, x: number, y: number) =>
			map.dispatchEvent(
				new PointerEvent(type, {
					bubbles: true,
					cancelable: true,
					pointerId,
					pointerType: 'touch',
					isPrimary: pointerId === 1,
					button: 0,
					buttons: type === 'pointerup' ? 0 : 1,
					clientX: x,
					clientY: y
				})
			);

		dispatch('pointerdown', 1, 100, 100);
		dispatch('pointerdown', 2, 200, 100);
		assert.equal(
			selectedSpan(ui.target),
			'Auto (256 blocks)',
			'the pinch starts from the current span'
		);

		// 100 px apart -> 180 px apart is past the ratio threshold.
		dispatch('pointermove', 2, 280, 100);
		await flush(20);
		assert.equal(selectedSpan(ui.target), '128 blocks', 'spreading two pointers zooms in');

		dispatch('pointerup', 2, 280, 100);
		dispatch('pointerup', 1, 100, 100);
		await flush(20);

		const beforePan = coordinates(ui.target);
		dispatch('pointerdown', 3, 100, 100);
		dispatch('pointermove', 3, 150, 100);
		await flush(20);
		assert.notEqual(coordinates(ui.target), beforePan, 'a single finger still pans');
		dispatch('pointerup', 3, 150, 100);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

function liveCheckbox(target: HTMLElement): HTMLInputElement {
	const input = target.querySelector<HTMLInputElement>('[data-testid="native-map-live"]');
	assert.ok(input, 'the Live toggle renders');
	return input;
}

test('serverRunning=false starts with Live off', async () => {
	const ui = await open(['overworld'], { initialServerRunning: false });
	try {
		assert.equal(
			liveCheckbox(ui.target).checked,
			false,
			'Live starts off when the server is not running'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('serverRunning=true starts with Live on', async () => {
	const ui = await open(['overworld'], { initialServerRunning: true });
	try {
		assert.equal(
			liveCheckbox(ui.target).checked,
			true,
			'Live starts on when the server is running'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('the default (no prop) starts with Live on', async () => {
	const ui = await open(['overworld']);
	try {
		assert.equal(
			liveCheckbox(ui.target).checked,
			true,
			'Live defaults on for backward compatibility'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});

test('the overworld spawn renders a labelled marker and the Nether does not', async () => {
	const ui = await open(['overworld', 'nether']);
	try {
		const marker = ui.target.querySelector('[data-testid="native-map-spawn-marker"]');
		assert.ok(marker, 'the spawn marker renders');
		assert.equal(marker.getAttribute('aria-label'), 'Spawn marker at X 12, Z -34');
		assert.match(marker.textContent ?? '', /\bSpawn\b/);
		assert.ok(mapElement(ui.target).contains(marker), 'the marker sits on the map');
		assert.equal(marker.getAttribute('role'), 'img', 'the static marker is not an extra tab stop');
		assert.equal(
			(marker as HTMLElement).tabIndex,
			-1,
			'the static marker is not an extra tab stop'
		);

		await chooseDimension(ui.target, 'nether');
		assert.equal(
			ui.target.querySelector('[data-testid="native-map-spawn-marker"]'),
			null,
			'the Nether has no spawn marker'
		);
	} finally {
		ui.close();
		globalThis.fetch = originalFetch;
	}
});
