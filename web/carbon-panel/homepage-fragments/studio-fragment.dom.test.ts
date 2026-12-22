// SPDX-License-Identifier: MPL-2.0
// The homepage Studio sample mirrors the installed Studio's batch completion:
// a successful Pin/Unpin/Side batch clears the selection. Mount the real
// fragment and exercise the shared mod table controls.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
import '../test/dom-setup.mjs';

const { mount, unmount } = await import('svelte');
const { default: StudioFragment } = await import('./StudioFragment.svelte');

let mounted: ReturnType<typeof mount> | null = null;
let target: HTMLElement | null = null;

const flush = async () => {
	await new Promise((resolve) => setTimeout(resolve, 0));
};

function query<T extends Element>(selector: string): T {
	const found = target?.querySelector<T>(selector);
	assert.ok(found, `${selector} must render`);
	return found;
}

function button(label: string): HTMLButtonElement {
	const found = [...(target?.querySelectorAll<HTMLButtonElement>('button') ?? [])].find(
		(element) => element.textContent?.trim() === label
	);
	assert.ok(found, `${label} button must render`);
	return found;
}

afterEach(async () => {
	if (mounted) await unmount(mounted);
	mounted = null;
	target?.remove();
	target = null;
});

test('a sample bulk pin clears the selection like the installed Studio', async () => {
	target = document.createElement('div');
	document.body.appendChild(target);
	mounted = mount(StudioFragment, { target });
	await flush();

	const packTab = [...target.querySelectorAll<HTMLElement>('[role="tab"]')].find((element) =>
		element.textContent?.includes('Your pack')
	);
	assert.ok(packTab, 'the Your pack tab must render');
	packTab.click();
	await flush();

	query<HTMLInputElement>('[aria-label="Select all mods"]').click();
	await flush();
	assert.ok(target.querySelector('.studio-bulk'), 'selecting mods reveals the batch actions');

	button('Pin selected').click();
	await flush();

	assert.equal(target.querySelector('.studio-bulk'), null, 'the batch bar clears after pinning');
});
