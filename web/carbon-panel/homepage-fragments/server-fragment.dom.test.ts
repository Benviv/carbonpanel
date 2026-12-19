// SPDX-License-Identifier: MPL-2.0
// The homepage server sample must render the same status label and semantic
// tone as the installed panel. Production centralizes both in
// features/servers/presentation; this mounts the real fragment and drives a
// real lifecycle transition instead of inspecting source text.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
import '../test/dom-setup.mjs';

const { mount, unmount } = await import('svelte');
const { default: ServerFragment } = await import('./ServerFragment.svelte');

let mounted: ReturnType<typeof mount> | null = null;
let target: HTMLElement | null = null;

const flush = async () => {
	await new Promise((resolve) => setTimeout(resolve, 0));
};

function button(label: string): HTMLButtonElement {
	const found = [...(target?.querySelectorAll<HTMLButtonElement>('button') ?? [])].find(
		(element) => element.textContent?.trim() === label
	);
	assert.ok(found, `${label} button must render`);
	return found;
}

function statusTag(): HTMLElement {
	const found = [...(target?.querySelectorAll<HTMLElement>('span') ?? [])].find((element) =>
		element.className.includes(' uppercase ')
	);
	assert.ok(found, 'the status tag must render');
	return found;
}

afterEach(async () => {
	if (mounted) await unmount(mounted);
	mounted = null;
	target?.remove();
	target = null;
});

test('the sample status tag follows the production label and tone for a stop transition', async () => {
	target = document.createElement('div');
	document.body.appendChild(target);
	mounted = mount(ServerFragment, { target });
	await flush();

	assert.equal(statusTag().textContent?.trim(), 'RUNNING');
	assert.match(statusTag().className, /tag-green-bg/);

	button('Stop').click();
	await flush();

	assert.equal(statusTag().textContent?.trim(), 'STOPPING');
	assert.match(statusTag().className, /tag-warm-gray-bg/);
	const activity = target.querySelector('details');
	assert.ok(activity);
	assert.equal(activity.open, false);
	assert.match(activity.querySelector('summary')?.textContent ?? '', /Stopping server/);
});
