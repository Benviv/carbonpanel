// SPDX-License-Identifier: MPL-2.0
// Real-DOM coverage for the Backups tab: failures the RPC interceptor already
// toasted add no component toast, while unmarked failures still toast once.
import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
// @ts-expect-error -- Bun supplies this test-only module; the app tsconfig omits Bun types.
import { mock } from 'bun:test';
import '../../../test/dom-setup.mjs';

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
	page: { url: new URL('http://localhost/servers/srv-1'), params: { id: 'srv-1' }, data: {} }
}));

const errorToasts: string[] = [];
mock.module('svelte-sonner', () => ({
	toast: {
		error: (message: unknown) => errorToasts.push(String(message)),
		success: () => {}
	}
}));

const { mount, unmount } = await import('svelte');
const { createClassComponent } = await import('svelte/legacy');
const { create } = await import('@bufbuild/protobuf');

const { rpcClient } = await import('$lib/api/rpc-client');
const originalBackupClient = rpcClient.backup;
afterEach(() => {
	errorToasts.length = 0;
	(rpcClient as unknown as { backup: typeof originalBackupClient }).backup = originalBackupClient;
});
const { BackupRecordSchema } = await import('$lib/proto/carbonpanel/v1/backup_pb');
const { ServerSchema, ServerStatus } = await import('$lib/proto/carbonpanel/v1/common_pb');
const { default: ServerBackups } = await import('./server-backups.svelte');

const flush = async (ms = 80) => {
	await new Promise((resolve) => setTimeout(resolve, ms));
};

function taggedError(message: string): Error {
	return Object.assign(new Error(message), { __rpcToasted: true });
}

const backup = create(BackupRecordSchema, {
	id: 'backup-1',
	serverId: 'srv-1',
	name: 'nightly',
	sizeBytes: 1024n,
	sha256: 'abc',
	locked: false,
	status: 'complete'
});

type BackupClient = {
	listBackups: (request?: { serverId: string }) => Promise<{ backups: unknown[] }>;
	createBackup: () => Promise<{ message: string }>;
	deleteBackup: () => Promise<unknown>;
	restoreBackup: () => Promise<{ message: string }>;
	setBackupLocked: () => Promise<unknown>;
};

function stubBackupClient(overrides: Partial<BackupClient> = {}): BackupClient {
	const stub: BackupClient = {
		listBackups: async () => ({ backups: [backup] }),
		createBackup: async () => ({ message: 'Backup created' }),
		deleteBackup: async () => ({}),
		restoreBackup: async () => ({ message: 'Backup restored' }),
		setBackupLocked: async () => ({}),
		...overrides
	};
	(rpcClient as unknown as { backup: BackupClient }).backup = stub;
	return stub;
}

const server = create(ServerSchema, {
	id: 'srv-1',
	name: 'survival',
	containerId: 'container-1',
	status: ServerStatus.RUNNING
});

function mountUi(extraProps: Record<string, unknown> = {}) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = mount(ServerBackups as never, {
		target,
		props: { server, active: true, ...extraProps }
	});
	return {
		target,
		unmount() {
			unmount(instance);
			target.remove();
		}
	};
}

function serverWith(id: string, name: string) {
	return create(ServerSchema, {
		id,
		name,
		containerId: `container-${id}`,
		status: ServerStatus.RUNNING
	});
}

function deferred<T>() {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
}

function mountBackups(initialServer: ReturnType<typeof serverWith>) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const instance = createClassComponent({
		component: ServerBackups as never,
		target,
		props: { server: initialServer, active: true }
	}) as unknown as {
		$set: (props: Record<string, unknown>) => void;
		$destroy: () => void;
	};
	let destroyed = false;
	return {
		target,
		setServer(next: ReturnType<typeof serverWith>) {
			instance.$set({ server: next });
		},
		unmount() {
			if (destroyed) return;
			destroyed = true;
			instance.$destroy();
			target.remove();
		}
	};
}

function clickBackUpNow(target: HTMLElement): void {
	const button = Array.from(target.querySelectorAll('button')).find((candidate) =>
		candidate.textContent?.includes('Back up now')
	) as HTMLButtonElement | undefined;
	assert.ok(button, 'the tab exposes the back-up action');
	button.click();
}

test('a tagged backup-listing failure adds no component toast', async () => {
	stubBackupClient({
		listBackups: async () => {
			throw taggedError('Backups rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, []);
	} finally {
		ui.unmount();
	}
});

test('an unmarked backup-listing failure produces exactly one component toast', async () => {
	stubBackupClient({
		listBackups: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		assert.deepEqual(errorToasts, ['Failed to load backups: plain failure']);
	} finally {
		ui.unmount();
	}
});

test('an interrupted deletion refreshes the row and offers only a deletion retry', async () => {
	let firstDelete = true;
	const refresh = deferred<{ backups: unknown[] }>();
	stubBackupClient({
		listBackups: async () => (firstDelete ? { backups: [backup] } : refresh.promise),
		deleteBackup: async () => {
			firstDelete = false;
			throw new Error('Deletion interrupted');
		}
	});
	const ui = mountUi();
	const buttonWithText = (within: HTMLElement, text: string) => {
		const button = [...within.querySelectorAll('button')].find(
			(entry) => entry.textContent?.trim() === text
		);
		assert.ok(button, `${text} button is present`);
		return button;
	};
	try {
		await flush();
		const trigger = buttonWithText(ui.target, 'Delete');
		trigger.focus();
		trigger.click();
		await flush();
		const confirm = buttonWithText(document.body, 'Delete backup');
		confirm.focus();
		confirm.click();
		await flush();
		assert.equal(trigger.isConnected, true, 'the refresh keeps the original trigger mounted');
		assert.ok(trigger.closest('[hidden]'), 'the existing loading state hides the table');
		refresh.resolve({ backups: [{ ...backup, status: 'deleting' }] });
		await flush();
		const retry = buttonWithText(ui.target, 'Retry delete');
		assert.equal(retry.disabled, false);
		assert.ok(
			document.activeElement === retry,
			`focus should return to Retry delete, currently on ${document.activeElement?.tagName}`
		);
		assert.equal(buttonWithText(ui.target, 'Restore').disabled, true);
		assert.equal(buttonWithText(ui.target, 'Lock').disabled, true);
		assert.deepEqual(errorToasts, ['Failed to delete backup: Deletion interrupted']);
	} finally {
		ui.unmount();
	}
});

test('the read-only empty state describes the seed instead of offering create actions', async () => {
	stubBackupClient({ listBackups: async () => ({ backups: [] }) });
	const ui = mountUi({ readOnly: true });
	try {
		await flush();
		const text = ui.target.textContent ?? '';
		assert.match(text, /No seeded backups exist for this demo server/);
		assert.doesNotMatch(text, /Back up now or create a scheduled backup task/);
		assert.equal(
			Array.from(ui.target.querySelectorAll('button')).some((button) =>
				(button.textContent ?? '').includes('Back up now')
			),
			false,
			'the read-only demo must not expose a create action'
		);
	} finally {
		ui.unmount();
	}
});

test('a stale backup failure for the previous server cannot set the new error state', async () => {
	const pending = new Map<string, ReturnType<typeof deferred<{ backups: unknown[] }>>>();
	stubBackupClient({
		listBackups: (request) => {
			const next = deferred<{ backups: unknown[] }>();
			pending.set(request?.serverId ?? '', next);
			return next.promise;
		}
	});

	const ui = mountBackups(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		assert.equal(pending.has('server-a'), true, "A's listing is in flight");

		ui.setServer(serverWith('server-b', 'Beta'));
		await flush();
		assert.equal(pending.has('server-b'), true, "B's listing starts after the switch");
		pending.get('server-b')?.resolve({ backups: [] });
		await flush();

		pending.get('server-a')?.reject(new Error('server A backup listing failed'));
		await flush();

		assert.deepEqual(errorToasts, [], 'the obsolete failure must not toast');
		assert.doesNotMatch(
			ui.target.textContent ?? '',
			/Failed to load backups/,
			'the obsolete failure must not set the new server error state'
		);
		assert.match(ui.target.textContent ?? '', /No backups yet/, "B's empty result stays rendered");
	} finally {
		ui.unmount();
	}
});

test('a stale backup success for the previous server cannot overwrite the new list', async () => {
	const pending = new Map<string, ReturnType<typeof deferred<{ backups: unknown[] }>>>();
	stubBackupClient({
		listBackups: (request) => {
			const next = deferred<{ backups: unknown[] }>();
			pending.set(request?.serverId ?? '', next);
			return next.promise;
		}
	});

	const ui = mountBackups(serverWith('server-a', 'Alpha'));
	try {
		await flush(10);
		assert.equal(pending.has('server-a'), true, "A's listing is in flight");

		ui.setServer(serverWith('server-b', 'Beta'));
		await flush();
		assert.equal(pending.has('server-b'), true, "B's listing starts after the switch");
		pending.get('server-b')?.resolve({
			backups: [
				create(BackupRecordSchema, {
					id: 'backup-b',
					serverId: 'server-b',
					name: 'beta-nightly',
					sizeBytes: 1024n,
					status: 'complete'
				})
			]
		});
		await flush();
		assert.match(ui.target.textContent ?? '', /beta-nightly/, "B's listing renders");

		pending.get('server-a')?.resolve({
			backups: [
				create(BackupRecordSchema, {
					id: 'backup-a',
					serverId: 'server-a',
					name: 'alpha-nightly',
					sizeBytes: 1024n,
					status: 'complete'
				})
			]
		});
		await flush();

		assert.match(ui.target.textContent ?? '', /beta-nightly/, "B's rows stay put");
		assert.doesNotMatch(
			ui.target.textContent ?? '',
			/alpha-nightly/,
			"the obsolete success must not replace B's rows"
		);
	} finally {
		ui.unmount();
	}
});

test('a tagged create-backup failure adds no component toast', async () => {
	stubBackupClient({
		createBackup: async () => {
			throw taggedError('Create rejected.');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickBackUpNow(ui.target);
		await flush();
		assert.deepEqual(errorToasts, []);
	} finally {
		ui.unmount();
	}
});

test('an unmarked create-backup failure produces exactly one component toast', async () => {
	stubBackupClient({
		createBackup: async () => {
			throw new Error('plain failure');
		}
	});
	const ui = mountUi();
	try {
		await flush();
		clickBackUpNow(ui.target);
		await flush();
		assert.deepEqual(errorToasts, ['Failed to create backup: plain failure']);
	} finally {
		ui.unmount();
	}
});

test('the read-only demo describes seeded archives without promising restore or locks', async () => {
	stubBackupClient();
	const ui = mountUi({ readOnly: true });
	try {
		await flush();
		const text = ui.target.textContent ?? '';
		assert.match(text, /Seeded backup records in a read-only demo/);
		assert.doesNotMatch(
			text,
			/restore and sticky locks/,
			'the demo must not promise actions it refuses'
		);
		assert.doesNotMatch(text, /Back up now/);

		const table = ui.target.querySelector<HTMLTableElement>('table[aria-label="Server backups"]');
		assert.ok(table, 'the seeded backups table renders');
		assert.ok(
			table.className.includes('min-w-[36rem]'),
			'the demo table keeps an explicit readable width instead of compressing columns'
		);
		const region = table.parentElement;
		assert.equal(region?.getAttribute('role'), 'region', 'the scroll container is announced');
		assert.equal(
			region?.getAttribute('tabindex'),
			'0',
			'the scroll container is keyboard reachable'
		);
		assert.ok(
			region?.className.includes('overflow-x-auto'),
			'the narrow-width table scrolls horizontally inside the demo tab'
		);
	} finally {
		ui.unmount();
	}
});

test('the ordinary backups tab keeps its full description and unwrapped table', async () => {
	stubBackupClient();
	const ui = mountUi();
	try {
		await flush();
		const text = ui.target.textContent ?? '';
		assert.match(text, /Scheduled and on-demand archives with restore and sticky locks/);
		assert.match(text, /Back up now/, 'the ordinary product keeps its create action');
		const table = ui.target.querySelector<HTMLTableElement>('table[aria-label="Server backups"]');
		assert.ok(table);
		assert.equal(
			table.parentElement?.getAttribute('role'),
			null,
			'the ordinary layout gains no demo scroll region'
		);
		assert.doesNotMatch(table.className, /min-w-\[36rem\]/);
	} finally {
		ui.unmount();
	}
});
