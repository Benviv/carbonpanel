// SPDX-License-Identifier: MPL-2.0
// Read-only content-surface contracts for the public demo: deterministic
// seeded reads, unknown-server refusal, no external calls, typed Unimplemented
// mutations, reset idempotence and per-runtime isolation.
import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import { CreateBackupRequestSchema, BackupService } from '$lib/proto/carbonpanel/v1/backup_pb';
import { DeleteModRequestSchema, ModService } from '$lib/proto/carbonpanel/v1/mod_pb';
import {
	GetFileRequestSchema,
	ListFilesRequestSchema,
	UpdateFileRequestSchema,
	FileService
} from '$lib/proto/carbonpanel/v1/file_pb';
import {
	InstallModsRequestSchema,
	ModBrowseService
} from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import {
	ListModuleTemplatesRequestSchema,
	ListModulesRequestSchema,
	ModuleService,
	StartModuleRequestSchema
} from '$lib/proto/carbonpanel/v1/module_pb';
import { ListOperationsRequestSchema } from '$lib/proto/carbonpanel/v1/operation_pb';
import {
	DEMO_CONTENT_SERVER_IDS,
	cloneDemoModuleTemplates,
	demoActivity,
	demoBackups,
	demoMods,
	demoModules
} from './fixtures/server-content';
import { registerPublicDemoContent } from './register';
import { PublicDemoRuntime } from '../runtime';

const VANILLA = 'demo-server-vanilla';
const PAPER = 'demo-server-paper';
const MODDED = 'demo-server-modded';
const UNKNOWN = 'demo-server-not-seeded';

function runtimeWithContent(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoContent(runtime);
	return runtime;
}

type DemoHandler = Record<string, (request: unknown) => unknown>;

function handler(runtime: PublicDemoRuntime, typeName: string): DemoHandler {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === typeName);
	assert.ok(registration, `${typeName} is registered`);
	return registration.implementation as DemoHandler;
}

function listFilePaths(files: Array<{ path: string; children?: unknown[] }>): string[] {
	const paths: string[] = [];
	for (const file of files) {
		paths.push(file.path);
		const children = (file.children ?? []) as Array<{ path: string; children?: unknown[] }>;
		if (children.length > 0) paths.push(...listFilePaths(children));
	}
	return paths;
}

function json(value: unknown): string {
	return JSON.stringify(value, (_key, entry) =>
		typeof entry === 'bigint' ? entry.toString() : entry
	);
}

function isNotFound(error: unknown): boolean {
	return error instanceof ConnectError && error.code === Code.NotFound;
}

test('seeded server content reads back from local fixtures only', () => {
	const runtime = runtimeWithContent();
	const files = handler(runtime, 'carbonpanel.v1.FileService');
	const listed = files.listFiles(
		create(ListFilesRequestSchema, { serverId: VANILLA, path: '', tree: true })
	) as { files: Array<{ path: string; children: unknown[] }> };
	const paths = listFilePaths(listed.files);
	assert.ok(paths.includes('/server.properties'));
	assert.ok(paths.includes('/world/level.dat'));
	assert.ok(paths.includes('/logs/latest.log'));

	const content = files.getFile(
		create(GetFileRequestSchema, { serverId: VANILLA, path: '/server.properties' })
	) as { content: Uint8Array; mimeType: string };
	assert.match(new TextDecoder().decode(content.content), /Demo Vanilla/);
	assert.equal(content.mimeType, 'text/plain');

	const backups = handler(runtime, 'carbonpanel.v1.BackupService').listBackups({
		serverId: VANILLA,
		limit: 100
	}) as {
		backups: Array<{
			name: string;
			sizeBytes: bigint;
			locked: boolean;
			createdAt?: { seconds: bigint };
		}>;
	};
	assert.equal(backups.backups.length, 3);
	assert.ok(backups.backups.some((backup) => backup.locked));

	const activity = handler(runtime, 'carbonpanel.v1.ActivityService').listActivityLogs({
		serverId: VANILLA,
		actor: '',
		limit: 100
	}) as {
		entries: Array<{
			id: string;
			event: string;
			subjectId: string;
			createdAt?: { seconds: bigint };
		}>;
	};
	assert.ok(activity.entries.length > 0);
	assert.ok(activity.entries.every((entry) => entry.id.includes('demo-activity-vanilla')));
	assert.ok(activity.entries.some((entry) => entry.subjectId === VANILLA));
	assert.ok(activity.entries.some((entry) => entry.event === 'server.restart'));

	const templates = handler(runtime, 'carbonpanel.v1.ModuleService').listModuleTemplates(
		create(ListModuleTemplatesRequestSchema, {})
	) as { templates: Array<{ id: string }> };
	assert.ok(templates.templates.some((template) => template.id === 'demo-template-metrics'));

	const modules = handler(runtime, 'carbonpanel.v1.ModuleService').listModules(
		create(ListModulesRequestSchema, { serverId: PAPER })
	) as { modules: Array<{ id: string; serverId: string }> };
	assert.equal(modules.modules.length, 1);
	assert.equal(modules.modules[0]?.serverId, PAPER);

	const mods = handler(runtime, 'carbonpanel.v1.ModService').listMods({
		serverId: PAPER,
		checkUpdates: false
	}) as { mods: Array<{ fileName: string; enabled: boolean }> };
	assert.deepEqual(
		mods.mods.map((mod) => mod.fileName),
		['demo-essentials-1.0.0.jar']
	);

	// The Activity tab also renders the lifecycle journal; it must read back a
	// seeded row instead of adding a second "Unimplemented" error banner.
	const operations = handler(runtime, 'carbonpanel.v1.OperationService').listOperations(
		create(ListOperationsRequestSchema, { serverId: VANILLA, limit: 50 })
	) as {
		operations: Array<{ serverId: string; outcome: string }>;
		countsByOutcome: Record<string, number>;
	};
	assert.equal(operations.operations.length, 1);
	assert.equal(operations.operations[0]?.serverId, VANILLA);
	assert.equal(operations.operations[0]?.outcome, 'success');
	assert.equal(operations.countsByOutcome.success, 1);
});

test('paper fixture copy matches the installed mods surface', () => {
	const mods = demoMods(PAPER);
	assert.deepEqual(
		mods.map((mod) => mod.fileName),
		['demo-essentials-1.0.0.jar'],
		'the Mods surface shows the installed plugin'
	);

	const install = demoActivity(PAPER).find((entry) => entry.event === 'mod.install');
	assert.ok(install, 'the install activity is seeded');
	assert.equal(
		JSON.parse(install.properties).outcome,
		'success',
		'the activity does not promise a staged batch with no batch surface'
	);
	assert.doesNotMatch(install.properties, /staged|batch|pending/i);

	const backups = demoBackups(PAPER);
	assert.ok(
		backups.every((backup) => !/before-plugin-update|staged|batch/i.test(backup.name)),
		'backup names do not promise plugin prep the surface cannot show'
	);
});

test('unknown servers are refused instead of returning another server fixture', () => {
	const runtime = runtimeWithContent();
	const files = handler(runtime, 'carbonpanel.v1.FileService');
	assert.throws(
		() => files.listFiles(create(ListFilesRequestSchema, { serverId: UNKNOWN })),
		isNotFound
	);
	assert.throws(
		() =>
			files.getFile(
				create(GetFileRequestSchema, { serverId: UNKNOWN, path: '/server.properties' })
			),
		isNotFound
	);
	assert.throws(
		() => handler(runtime, 'carbonpanel.v1.BackupService').listBackups({ serverId: UNKNOWN }),
		isNotFound
	);
	assert.throws(
		() =>
			handler(runtime, 'carbonpanel.v1.ActivityService').listActivityLogs({ serverId: UNKNOWN }),
		isNotFound
	);
	assert.throws(
		() => handler(runtime, 'carbonpanel.v1.ModuleService').listModules({ serverId: UNKNOWN }),
		isNotFound
	);
	assert.throws(
		() => handler(runtime, 'carbonpanel.v1.ModService').listMods({ serverId: UNKNOWN }),
		isNotFound
	);
	assert.throws(
		() => handler(runtime, 'carbonpanel.v1.OperationService').listOperations({ serverId: UNKNOWN }),
		isNotFound
	);
});

test('content fixtures contain no external URL and make no fetch calls', () => {
	const serialized = json({
		templates: cloneDemoModuleTemplates(),
		modules: DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoModules(serverId)),
		mods: DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoMods(serverId)),
		backups: DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoBackups(serverId)),
		activity: DEMO_CONTENT_SERVER_IDS.flatMap((serverId) => demoActivity(serverId))
	});
	assert.ok(!/https?:\/\//i.test(serialized), 'fixtures must not reference external URLs');

	const originalFetch = globalThis.fetch;
	let fetchCalls = 0;
	globalThis.fetch = (async () => {
		fetchCalls++;
		throw new Error('demo reads must stay local');
	}) as typeof fetch;
	try {
		const runtime = runtimeWithContent();
		handler(runtime, 'carbonpanel.v1.FileService').listFiles({
			serverId: MODDED,
			path: '',
			tree: true
		});
		handler(runtime, 'carbonpanel.v1.ModService').listMods({
			serverId: MODDED,
			checkUpdates: true
		});
		handler(runtime, 'carbonpanel.v1.ModuleService').listModules({});
		assert.equal(fetchCalls, 0);
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('mutation methods stay absent and fail with typed Unimplemented', async () => {
	const runtime = runtimeWithContent();
	const transport = createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});

	const file = createClient(FileService, transport);
	await assert.rejects(
		() =>
			file.updateFile(
				create(UpdateFileRequestSchema, {
					serverId: VANILLA,
					path: '/server.properties',
					content: new TextEncoder().encode('motd=fake\n')
				})
			),
		(error) => ConnectError.from(error).code === Code.Unimplemented
	);

	const backup = createClient(BackupService, transport);
	await assert.rejects(
		() => backup.createBackup(create(CreateBackupRequestSchema, { serverId: VANILLA })),
		(error) => ConnectError.from(error).code === Code.Unimplemented
	);

	const moduleClient = createClient(ModuleService, transport);
	await assert.rejects(
		() =>
			moduleClient.startModule(
				create(StartModuleRequestSchema, { id: 'demo-module-vanilla-metrics' })
			),
		(error) => ConnectError.from(error).code === Code.Unimplemented
	);

	const mod = createClient(ModService, transport);
	await assert.rejects(
		() => mod.deleteMod(create(DeleteModRequestSchema, { serverId: VANILLA, modId: 'demo-mod' })),
		(error) => ConnectError.from(error).code === Code.Unimplemented
	);

	const modBrowse = createClient(ModBrowseService, transport);
	await assert.rejects(
		() =>
			modBrowse.installMods(
				create(InstallModsRequestSchema, {
					serverId: PAPER,
					items: [{ name: 'Demo', fileName: 'demo.jar', downloadUrl: 'demo://mods/demo.jar' }]
				})
			),
		(error) => ConnectError.from(error).code === Code.Unimplemented
	);

	// A read still succeeds on the same router after every refusal.
	const listed = await file.listFiles(
		create(ListFilesRequestSchema, { serverId: VANILLA, path: '', tree: false })
	);
	assert.ok(listed.files.length > 0);
});

test('module templates and ports are cloned per runtime and reset to the seed', () => {
	const first = runtimeWithContent();
	const second = runtimeWithContent();
	const firstModules = handler(first, 'carbonpanel.v1.ModuleService');
	const secondModules = handler(second, 'carbonpanel.v1.ModuleService');

	const templates = firstModules.listModuleTemplates(
		create(ListModuleTemplatesRequestSchema, {})
	) as {
		templates: Array<{
			name: string;
			ports: Array<{ name: string }>;
		}>;
	};
	const metrics = templates.templates.find((template) => template.name === 'Demo Metrics');
	assert.ok(metrics?.ports[0], 'the seeded metrics template carries a port');
	metrics.name = 'Tampered Metrics';
	metrics.ports[0].name = 'Tampered Metrics Port';

	const modules = firstModules.listModules(
		create(ListModulesRequestSchema, { serverId: PAPER })
	) as { modules: Array<{ ports: Array<{ name: string }> }> };
	assert.ok(modules.modules[0]?.ports[0], 'the paper module carries a template port');
	modules.modules[0].ports[0].name = 'Tampered Module Port';

	// The same runtime's next read must not see a visitor mutation. Isolation
	// across runtimes and reset are not enough if the live seed was aliased.
	const sameRuntimeTemplates = firstModules.listModuleTemplates(
		create(ListModuleTemplatesRequestSchema, {})
	) as { templates: Array<{ name: string; ports: Array<{ name: string }> }> };
	const sameRuntimeMetrics = sameRuntimeTemplates.templates.find(
		(template) => template.name === 'Demo Metrics'
	);
	assert.equal(
		sameRuntimeMetrics?.name,
		'Demo Metrics',
		'a returned template mutation stays local'
	);
	assert.equal(sameRuntimeMetrics?.ports[0]?.name, 'Metrics');
	const sameRuntimePaper = firstModules.listModules(
		create(ListModulesRequestSchema, { serverId: PAPER })
	) as { modules: Array<{ ports: Array<{ name: string }> }> };
	assert.equal(
		sameRuntimePaper.modules[0]?.ports[0]?.name,
		'Map',
		'a returned module port mutation stays local'
	);

	// A second runtime never sees the first runtime's mutations.
	const secondTemplates = secondModules.listModuleTemplates(
		create(ListModuleTemplatesRequestSchema, {})
	) as { templates: Array<{ name: string; ports: Array<{ name: string }> }> };
	const secondMetrics = secondTemplates.templates.find(
		(template) => template.name === 'Demo Metrics'
	);
	assert.equal(secondMetrics?.name, 'Demo Metrics');
	assert.equal(secondMetrics?.ports[0]?.name, 'Metrics');
	const secondPaper = secondModules.listModules(
		create(ListModulesRequestSchema, { serverId: PAPER })
	) as { modules: Array<{ ports: Array<{ name: string }> }> };
	assert.equal(secondPaper.modules[0]?.ports[0]?.name, 'Map');

	// Reset restores the first runtime's template and port seed as well.
	first.reset();
	const afterReset = firstModules.listModuleTemplates(
		create(ListModuleTemplatesRequestSchema, {})
	) as { templates: Array<{ name: string; ports: Array<{ name: string }> }> };
	const resetMetrics = afterReset.templates.find((template) => template.name === 'Demo Metrics');
	assert.equal(resetMetrics?.name, 'Demo Metrics');
	assert.equal(resetMetrics?.ports[0]?.name, 'Metrics');
	const resetPaper = firstModules.listModules(
		create(ListModulesRequestSchema, { serverId: PAPER })
	) as { modules: Array<{ ports: Array<{ name: string }> }> };
	assert.equal(resetPaper.modules[0]?.ports[0]?.name, 'Map');
});

test('getFile maps invalid traversal paths to the same NotFound as listFiles', () => {
	const runtime = runtimeWithContent();
	const files = handler(runtime, 'carbonpanel.v1.FileService');
	assert.throws(
		() =>
			files.getFile(create(GetFileRequestSchema, { serverId: VANILLA, path: '/../etc/passwd' })),
		isNotFound
	);
	assert.throws(
		() => files.listFiles(create(ListFilesRequestSchema, { serverId: VANILLA, path: '/../etc' })),
		isNotFound
	);
	assert.throws(
		() =>
			files.getFile(
				create(GetFileRequestSchema, { serverId: VANILLA, path: '/missing-on-disk.txt' })
			),
		isNotFound
	);
});

test('getFile keeps an unexpected read failure Internal instead of calling it NotFound', () => {
	const runtime = runtimeWithContent();
	const files = handler(runtime, 'carbonpanel.v1.FileService');
	assert.throws(
		() => files.getFile({ serverId: VANILLA, path: 42 }),
		(error) => error instanceof ConnectError && error.code === Code.Internal
	);
});

test('reset restores the same seed and returned messages are copies', () => {
	const runtime = runtimeWithContent();
	const files = handler(runtime, 'carbonpanel.v1.FileService');
	const before = files.listFiles(
		create(ListFilesRequestSchema, { serverId: VANILLA, path: '', tree: true })
	) as { files: Array<{ name: string; path: string; modified: bigint }> };
	const beforeSnapshot = json(before);

	before.files[0]!.name = 'tampered.txt';
	const reread = files.listFiles(
		create(ListFilesRequestSchema, { serverId: VANILLA, path: '', tree: true })
	) as { files: Array<{ name: string; path: string }> };
	assert.notEqual(reread.files[0]?.name, 'tampered.txt');

	runtime.reset();
	const after = files.listFiles(
		create(ListFilesRequestSchema, { serverId: VANILLA, path: '', tree: true })
	) as { files: Array<{ name: string; path: string; modified: bigint }> };
	assert.equal(json(after), beforeSnapshot);

	const backups = handler(runtime, 'carbonpanel.v1.BackupService').listBackups({
		serverId: PAPER
	}) as { backups: Array<{ name: string; sizeBytes: bigint }> };
	assert.equal(backups.backups.length, demoBackups(PAPER).length);
});

test('separate runtimes never share visitor state', () => {
	const first = runtimeWithContent();
	const second = runtimeWithContent();
	const firstFiles = handler(first, 'carbonpanel.v1.FileService');
	const secondFiles = handler(second, 'carbonpanel.v1.FileService');

	const firstList = firstFiles.listFiles(
		create(ListFilesRequestSchema, { serverId: MODDED, path: '', tree: true })
	) as { files: Array<{ name: string }> };
	firstList.files[0]!.name = 'first-visitor.txt';
	const secondList = secondFiles.listFiles(
		create(ListFilesRequestSchema, { serverId: MODDED, path: '', tree: true })
	) as { files: Array<{ name: string }> };
	assert.notEqual(secondList.files[0]?.name, 'first-visitor.txt');

	first.reset();
	const secondMods = handler(second, 'carbonpanel.v1.ModService').listMods({
		serverId: MODDED
	}) as { mods: Array<{ fileName: string }> };
	assert.equal(secondMods.mods.length, demoMods(MODDED).length);
});
