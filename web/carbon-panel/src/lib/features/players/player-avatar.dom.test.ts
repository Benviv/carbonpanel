// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the player avatar's face/full-body split.

import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../../test/dom-setup.mjs';
import { PORTRAIT_HEIGHT, PORTRAIT_WIDTH } from './skin-portrait';

mock.module('$app/navigation', () => ({
	goto: () => Promise.resolve(),
	invalidateAll: () => Promise.resolve(),
	onNavigate: () => {},
	beforeNavigate: () => {},
	afterNavigate: () => {},
	pushState: () => {},
	replaceState: () => {},
	preloadData: () => Promise.resolve()
}));
mock.module('$app/paths', () => ({
	resolve: (path: string) => path,
	asset: (path: string) => path
}));
mock.module('$app/env', () => ({ browser: true }));
mock.module('$app/state', () => ({
	page: { url: new URL('http://localhost/players/player-1'), params: {}, data: {} }
}));
mock.module('svelte-sonner', () => ({
	toast: {
		error: () => {},
		success: () => {}
	}
}));

const { mount, unmount } = await import('svelte');
const { rpcClient } = await import('$lib/api/rpc-client');
const { default: PlayerAvatar } = await import('./player-avatar.svelte');

const originalPlayerClient = rpcClient.player;
const realImage = globalThis.Image;
let restoreImage: (() => void) | null = null;

afterEach(() => {
	(rpcClient as unknown as { player: typeof originalPlayerClient }).player = originalPlayerClient;
	restoreImage?.();
	restoreImage = null;
});

interface SkinRequest {
	identityKey: string;
	skinRef: string;
	kind: string;
	serverId: string;
}

interface RefreshRequest {
	identityKey: string;
	serverId: string;
}

function stubSkinClient() {
	const requests: SkinRequest[] = [];
	const refreshes: RefreshRequest[] = [];
	const asset = {
		data: new Uint8Array([137, 80, 78, 71]),
		contentType: 'image/png'
	};
	const player = {
		getPlayerSkin: async (request: SkinRequest) => {
			requests.push(request);
			return { asset };
		},
		refreshPlayerSkin: async (request: RefreshRequest) => {
			refreshes.push(request);
			return { asset };
		}
	};
	(rpcClient as unknown as { player: typeof player }).player = player;
	return { requests, refreshes };
}

/**
 * Give the avatar's decoded texture a real size without depending on the
 * browser's blob decoder. `null` leaves the image permanently unloaded;
 * `decodeFailure` fires the error path a corrupt blob would.
 */
function stubDecodedImage(size: { width: number; height: number } | null, decodeFailure = false) {
	class FakeImage {
		onload: (() => void) | null = null;
		onerror: (() => void) | null = null;
		naturalWidth = 0;
		naturalHeight = 0;
		width = 0;
		height = 0;
		currentSrc = '';
		set src(value: string) {
			this.currentSrc = value;
			if (decodeFailure) {
				queueMicrotask(() => this.onerror?.());
				return;
			}
			if (!size) return;
			this.naturalWidth = size.width;
			this.naturalHeight = size.height;
			this.width = size.width;
			this.height = size.height;
			queueMicrotask(() => this.onload?.());
		}
		get src() {
			return this.currentSrc;
		}
	}
	(globalThis as unknown as { Image: typeof Image }).Image = FakeImage as unknown as typeof Image;
	restoreImage = () => {
		(globalThis as unknown as { Image: typeof Image }).Image = realImage;
	};
}

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

async function mountAvatar(
	showFullSkin: boolean,
	options: { refreshable?: boolean; skinAvailable?: boolean; skinRef?: string } = {}
) {
	const client = stubSkinClient();
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(PlayerAvatar as never, {
		target,
		props: {
			identityKey: 'player-1',
			name: 'Steve',
			skinRef: options.skinRef ?? 'skin-ref',
			serverId: 'srv-1',
			size: 'md',
			showFullSkin,
			skinAvailable: options.skinAvailable ?? true,
			refreshable: options.refreshable ?? false
		}
	});
	await flush();
	return {
		target,
		requests: client.requests,
		refreshes: client.refreshes,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

test('a drawn full body replaces the face with one unframed portrait', async () => {
	stubDecodedImage({ width: 64, height: 64 });
	const ui = await mountAvatar(true);
	try {
		const canvas = ui.target.querySelector<HTMLCanvasElement>('[data-skin-preview="full"]');
		assert.ok(canvas, 'the full-body preview renders');
		assert.equal(canvas.getAttribute('data-skin-rendered'), 'true');
		assert.equal(canvas.getAttribute('role'), 'img');
		assert.equal(canvas.getAttribute('aria-label'), 'Steve full-body skin preview');
		assert.equal(canvas.getAttribute('width'), String(PORTRAIT_WIDTH));
		assert.equal(canvas.getAttribute('height'), String(PORTRAIT_HEIGHT));
		assert.doesNotMatch(
			canvas.className,
			/\b(border|bg-muted|bg-card|shadow)\b/,
			'the portrait sits directly on the page background'
		);
		const stage = ui.target.querySelector('[data-skin-stage]');
		assert.equal(stage?.getAttribute('data-skin-stage'), 'portrait');
		assert.match(
			stage?.getAttribute('style') ?? '',
			new RegExp(`aspect-ratio:\\s*${PORTRAIT_WIDTH}\\s*/\\s*${PORTRAIT_HEIGHT}`),
			'the stage keeps the intrinsic portrait ratio'
		);
		assert.equal(
			ui.target.querySelector('img[alt="Steve skin (face)"]'),
			null,
			'the duplicate square face is removed once the full body draws'
		);
		assert.equal(
			ui.target.querySelectorAll('[role="img"][aria-label="Steve full-body skin preview"]').length,
			1,
			'the drawn portrait is the single accessible full-body image'
		);
		assert.notEqual(
			canvas.getAttribute('aria-hidden'),
			'true',
			'the drawn portrait is exposed to assistive technology'
		);
		assert.ok(
			ui.requests.some((request) => request.kind === 'face'),
			'the face is still fetched as the fallback'
		);
		assert.ok(
			ui.requests.some((request) => request.kind === 'skin' && request.serverId === 'srv-1'),
			'the full texture reuses the scoped same-origin RPC'
		);
	} finally {
		ui.unmount();
	}
});

test('the face occupies the reserved portrait stage while the texture decodes', async () => {
	stubDecodedImage(null);
	const ui = await mountAvatar(true);
	try {
		const stage = ui.target.querySelector('[data-skin-stage]');
		assert.equal(stage?.getAttribute('data-skin-stage'), 'portrait');
		assert.ok(
			ui.target.querySelector('img[alt="Steve skin (face)"]'),
			'the face keeps the reserved area visible instead of leaving a blank box'
		);
		const canvas = ui.target.querySelector<HTMLCanvasElement>('[data-skin-preview="full"]');
		assert.ok(canvas, 'the canvas exists while the image loads');
		assert.equal(canvas.getAttribute('data-skin-rendered'), 'false');
		assert.equal(
			canvas.getAttribute('aria-hidden'),
			'true',
			'a pending canvas is not announced as a second blank image'
		);
	} finally {
		ui.unmount();
	}
});

test('a texture that fails to decode collapses to the compact face', async () => {
	stubDecodedImage({ width: 64, height: 64 }, true);
	const ui = await mountAvatar(true);
	try {
		assert.equal(
			ui.target.querySelector('[data-skin-preview="full"]'),
			null,
			'a decode failure removes the canvas instead of leaving a blank reserved stage'
		);
		assert.equal(
			ui.target.querySelector('[data-skin-stage]')?.getAttribute('data-skin-stage'),
			'face',
			'the decode failure collapses to the compact face'
		);
		assert.ok(
			ui.target.querySelector('img[alt="Steve skin (face)"]'),
			'the face fallback remains visible'
		);
		assert.equal(
			ui.target.querySelectorAll('[role="img"]').length,
			0,
			'no blank full-body image is announced after the decode failure'
		);
		assert.ok(
			ui.requests.some((request) => request.kind === 'skin'),
			'the corrupt texture was actually fetched and decoded'
		);
	} finally {
		ui.unmount();
	}
});

test('a known-unavailable identity with no skin reference reports unavailable, not loading', async () => {
	const ui = await mountAvatar(true, { skinAvailable: false, skinRef: '' });
	try {
		assert.equal(ui.requests.length, 0, 'no request is sent for a known-unavailable identity');
		assert.equal(
			ui.target.querySelector('[data-skin-stage]')?.getAttribute('data-skin-stage'),
			'face',
			'the stage stays compact without a reserved empty box'
		);
		assert.equal(
			ui.target.querySelector('[data-skin-state]')?.getAttribute('data-skin-state'),
			'unavailable',
			'a known-unavailable identity is not reported as still loading'
		);
	} finally {
		ui.unmount();
	}
});

test('an unavailable skin keeps the accessible compact face fallback', async () => {
	const ui = await mountAvatar(true, { skinAvailable: false });
	try {
		assert.equal(ui.requests.length, 0, 'no skin request is sent for an unavailable identity');
		assert.equal(
			ui.target.querySelector('[data-skin-preview="full"]'),
			null,
			'no portrait stage is drawn for an unavailable skin'
		);
		assert.equal(
			ui.target.querySelector('[data-skin-stage]')?.getAttribute('data-skin-stage'),
			'face'
		);
		assert.ok(
			ui.target.querySelector('span.sr-only')?.textContent?.includes('Steve skin unavailable'),
			'the face fallback is still announced'
		);
	} finally {
		ui.unmount();
	}
});

test('a 96x96 unavailable silhouette is never drawn as a full-body atlas', async () => {
	stubDecodedImage({ width: 96, height: 96 });
	const ui = await mountAvatar(true);
	try {
		assert.ok(ui.target.querySelector('img[alt="Steve skin (face)"]'), 'the face still renders');
		assert.equal(
			ui.target.querySelector('[data-skin-preview="full"]'),
			null,
			'the placeholder silhouette is rejected instead of sampled as a skin atlas'
		);
		assert.equal(
			ui.target.querySelector('[data-skin-stage]')?.getAttribute('data-skin-stage'),
			'face',
			'the rejected portrait collapses back to the compact face'
		);
		assert.ok(
			ui.requests.some((request) => request.kind === 'skin'),
			'the rejected texture was actually fetched and decoded'
		);
	} finally {
		ui.unmount();
	}
});

for (const size of [
	{ width: 64, height: 64 },
	{ width: 64, height: 32 }
]) {
	test(`a ${size.width}x${size.height} skin atlas still renders the full body`, async () => {
		stubDecodedImage(size);
		const ui = await mountAvatar(true);
		try {
			const canvas = ui.target.querySelector<HTMLCanvasElement>('[data-skin-preview="full"]');
			assert.ok(canvas, 'a supported atlas keeps the full-body preview');
			assert.equal(canvas.getAttribute('data-skin-rendered'), 'true');
			assert.equal(canvas.width, PORTRAIT_WIDTH);
			assert.equal(canvas.height, PORTRAIT_HEIGHT);
		} finally {
			ui.unmount();
		}
	});
}

test('list avatars keep the face-only rendering', async () => {
	const ui = await mountAvatar(false);
	try {
		assert.ok(ui.target.querySelector('img[alt="Steve skin (face)"]'), 'the face renders');
		assert.equal(
			ui.target.querySelector('[data-skin-preview="full"]'),
			null,
			'no full-body canvas is added without the detail opt-in'
		);
		assert.equal(
			ui.target.querySelector('[data-skin-stage]'),
			null,
			'list avatars keep the separate compact face, not the portrait stage'
		);
		assert.ok(
			ui.requests.every((request) => request.kind !== 'skin'),
			'list avatars do not fetch the raw full texture'
		);
	} finally {
		ui.unmount();
	}
});

test('the explicit refresh reloads the full texture as well as the face', async () => {
	stubDecodedImage({ width: 64, height: 64 });
	const ui = await mountAvatar(true, { refreshable: true });
	try {
		assert.equal(
			ui.requests.filter((request) => request.kind === 'skin').length,
			1,
			'the initial load fetches one full texture'
		);
		const button = ui.target.querySelector<HTMLButtonElement>(
			'button[aria-label="Refresh skin for Steve"]'
		);
		assert.ok(button, 'the explicit refresh action is present');
		button.click();
		await flush();
		assert.equal(ui.refreshes.length, 1, 'the refresh action calls the refresh RPC');
		assert.equal(
			ui.requests.filter((request) => request.kind === 'skin').length,
			2,
			'refresh invalidates and reloads the cached full texture'
		);
		const canvas = ui.target.querySelector<HTMLCanvasElement>('[data-skin-preview="full"]');
		assert.ok(canvas, 'the refreshed portrait is rendered again');
		assert.equal(canvas.getAttribute('data-skin-rendered'), 'true');
	} finally {
		ui.unmount();
	}
});
