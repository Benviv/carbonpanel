// SPDX-License-Identifier: MPL-2.0
// Contract coverage for secondary public-demo actions that need a host or an
// external service. Each registered handler must refuse with one typed,
// bounded sentence and leave the synthetic state untouched.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	GetGlobalSettingsRequestSchema,
	UpdateGlobalSettingsRequestSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import {
	DownloadSupportBundleRequestSchema,
	GenerateSupportBundleRequestSchema,
	UploadSupportBundleRequestSchema
} from '$lib/proto/carbonpanel/v1/support_pb';
import { ListNodesRequestSchema, ScanNodesRequestSchema } from '$lib/proto/carbonpanel/v1/node_pb';
import {
	ExportServerArchiveRequestSchema,
	GetServerLogsRequestSchema,
	ServerArchiveConsistency,
	ServerArchiveFormat,
	UploadToMCLogsRequestSchema
} from '$lib/proto/carbonpanel/v1/server_pb';
import { DEMO_SERVER_PAPER_ID } from './ids';
import { PublicDemoRuntime } from './runtime';
import { getDemoFleet, registerPublicDemoFleet } from './fleet/register';
import { registerPublicDemoSettings } from './settings/register';

const API_KEY_REFUSAL =
	'Saving provider API keys is unavailable in the public demo; no secret is stored.';
const GENERATE_REFUSAL =
	'Generating support bundles is unavailable in the public demo; no archive is created.';
const UPLOAD_SUPPORT_REFUSAL =
	'Uploading support bundles is unavailable in the public demo; nothing is sent to a support service.';
const DOWNLOAD_SUPPORT_REFUSAL =
	'Downloading support bundles is unavailable in the public demo; no bundle file is available.';
const SCAN_REFUSAL =
	'Docker daemon auto-detection is unavailable in the public demo; no host is scanned.';
const MCLOGS_REFUSAL =
	'Uploading logs to mclo.gs is unavailable in the public demo; no log leaves this tab.';

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	return runtime;
}

function implementation(runtime: PublicDemoRuntime, typeName: string) {
	const registration = runtime
		.getServiceRegistrations()
		.find((entry) => entry.service.typeName === typeName);
	assert.ok(registration, `${typeName} is registered`);
	return registration.implementation as Record<string, (...args: unknown[]) => unknown>;
}

function asConnectError(error: unknown): ConnectError {
	assert.ok(error instanceof ConnectError);
	return error;
}

function assertRefusal(error: unknown, message: string): true {
	const refusal = asConnectError(error);
	assert.equal(refusal.code, Code.FailedPrecondition);
	// The RPC message carries the sentence the UI renders; rawMessage is the
	// same text without Connect's transport-code prefix.
	assert.equal(refusal.rawMessage, message);
	assert.ok(refusal.message.includes(message));
	assert.doesNotMatch(refusal.message, /\[unimplemented\]|unknown config key|HTTP 5\d\d/i);
	return true;
}

/** Fail the test if any handler reaches the network while refusing. */
async function withBlockedFetch(run: () => Promise<void>): Promise<void> {
	const originalFetch = globalThis.fetch;
	const calls: string[] = [];
	globalThis.fetch = ((input: unknown) => {
		calls.push(String(input));
		throw new Error('external fetch blocked by test');
	}) as typeof fetch;
	try {
		await run();
		assert.deepEqual(calls, [], 'no refusal may attempt an external request');
	} finally {
		globalThis.fetch = originalFetch;
	}
}

test('provider secret global settings updates are refused without changing state', async () => {
	const runtime = combinedRuntime();
	const config = implementation(runtime, 'carbonpanel.v1.ConfigService');
	const snapshot = (categories: Array<{ properties: Array<{ key: string; value: string }> }>) =>
		categories.flatMap((category) =>
			category.properties.map((property) => [property.key, property.value])
		);

	await withBlockedFetch(async () => {
		const before = (await config.getGlobalSettings(create(GetGlobalSettingsRequestSchema))) as {
			categories: Array<{ properties: Array<{ key: string; value: string }> }>;
		};

		for (const key of ['cfApiKey', 'modrinthToken']) {
			await assert.rejects(
				async () =>
					config.updateGlobalSettings(
						create(UpdateGlobalSettingsRequestSchema, {
							updates: { [key]: 'demo-secret-value' }
						})
					),
				(error: unknown) => assertRefusal(error, API_KEY_REFUSAL)
			);
		}

		const after = (await config.getGlobalSettings(create(GetGlobalSettingsRequestSchema))) as {
			categories: Array<{ properties: Array<{ key: string; value: string }> }>;
		};
		assert.deepEqual(snapshot(after.categories), snapshot(before.categories));
		assert.equal(
			after.categories
				.flatMap((category) => category.properties)
				.some((property) => property.key === 'cfApiKey' || property.key === 'modrinthToken'),
			false,
			'no provider secret is stored'
		);

		// Non-secret global settings still work and remain isolated per session.
		const updated = (await config.updateGlobalSettings(
			create(UpdateGlobalSettingsRequestSchema, { updates: { TZ: 'UTC+10' } })
		)) as { categories: Array<{ properties: Array<{ key: string; value: string }> }> };
		assert.equal(
			updated.categories
				.flatMap((category) => category.properties)
				.find((property) => property.key === 'TZ')?.value,
			'UTC+10'
		);
	});

	// A reset rebuilds the settings state in place; the refusal must survive it.
	runtime.reset();
	await assert.rejects(
		async () =>
			config.updateGlobalSettings(
				create(UpdateGlobalSettingsRequestSchema, { updates: { cfApiKey: 'another' } })
			),
		(error: unknown) => assertRefusal(error, API_KEY_REFUSAL)
	);
});

test('support bundle generate, upload and download are typed refusals', async () => {
	const runtime = combinedRuntime();
	const support = implementation(runtime, 'carbonpanel.v1.SupportService');

	await withBlockedFetch(async () => {
		await assert.rejects(
			async () => support.generateSupportBundle(create(GenerateSupportBundleRequestSchema)),
			(error: unknown) => assertRefusal(error, GENERATE_REFUSAL)
		);
		await assert.rejects(
			async () => support.uploadSupportBundle(create(UploadSupportBundleRequestSchema)),
			(error: unknown) => assertRefusal(error, UPLOAD_SUPPORT_REFUSAL)
		);
		await assert.rejects(
			async () => support.downloadSupportBundle(create(DownloadSupportBundleRequestSchema)),
			(error: unknown) => assertRefusal(error, DOWNLOAD_SUPPORT_REFUSAL)
		);
	});

	assert.equal(runtime.currentModel.generation, 0, 'a refusal does not reset the model');
	assert.deepEqual(runtime.properties().deniedRequests, [], 'a refusal records no denied request');
});

test('archive preparation refuses both formats before creating a download session', async () => {
	const runtime = combinedRuntime();
	const fleet = getDemoFleet(runtime);
	const server = implementation(runtime, 'carbonpanel.v1.ServerService');
	const revision = fleet.state.revision();

	await withBlockedFetch(async () => {
		for (const format of [ServerArchiveFormat.ZIP, ServerArchiveFormat.TAR_GZ]) {
			const request = create(ExportServerArchiveRequestSchema, {
				serverId: DEMO_SERVER_PAPER_ID,
				format,
				consistency: ServerArchiveConsistency.STOPPED
			});
			await assert.rejects(
				async () => server.exportServerArchive(request),
				(error: unknown) =>
					assertRefusal(error, 'Server archive export is unavailable in the public demo.')
			);
		}
	});
	assert.equal(fleet.state.revision(), revision);
	assert.deepEqual(runtime.properties().deniedRequests, []);
});

test('node scan and mclo.gs upload are typed refusals with no state change', async () => {
	const runtime = combinedRuntime();
	const fleet = getDemoFleet(runtime);
	const node = implementation(runtime, 'carbonpanel.v1.NodeService');
	const server = implementation(runtime, 'carbonpanel.v1.ServerService');
	const revision = fleet.state.revision();

	await withBlockedFetch(async () => {
		const nodesBefore = (await node.listNodes(create(ListNodesRequestSchema))) as {
			nodes: Array<{ id: string }>;
		};
		await assert.rejects(
			async () => node.scanNodes(create(ScanNodesRequestSchema)),
			(error: unknown) => assertRefusal(error, SCAN_REFUSAL)
		);
		const nodesAfter = (await node.listNodes(create(ListNodesRequestSchema))) as {
			nodes: Array<{ id: string }>;
		};
		assert.deepEqual(
			nodesAfter.nodes.map((entry) => entry.id),
			nodesBefore.nodes.map((entry) => entry.id)
		);
		assert.equal(fleet.state.revision(), revision, 'a scan refusal does not mutate the fleet');

		const logsBefore = (await server.getServerLogs(
			create(GetServerLogsRequestSchema, { id: 'demo-server-vanilla' })
		)) as { logs: Array<{ message: string }> };
		await assert.rejects(
			async () =>
				server.uploadToMCLogs(create(UploadToMCLogsRequestSchema, { id: 'demo-server-vanilla' })),
			(error: unknown) => assertRefusal(error, MCLOGS_REFUSAL)
		);
		const logsAfter = (await server.getServerLogs(
			create(GetServerLogsRequestSchema, { id: 'demo-server-vanilla' })
		)) as { logs: Array<{ message: string }> };
		assert.deepEqual(
			logsAfter.logs.map((entry) => entry.message),
			logsBefore.logs.map((entry) => entry.message)
		);
		assert.equal(fleet.state.revision(), revision, 'an upload refusal does not mutate the fleet');
	});

	// Reset replaces the fleet model; the registered refusals stay mounted.
	runtime.reset();
	await assert.rejects(
		async () => node.scanNodes(create(ScanNodesRequestSchema)),
		(error: unknown) => assertRefusal(error, SCAN_REFUSAL)
	);
	await assert.rejects(
		async () =>
			server.uploadToMCLogs(create(UploadToMCLogsRequestSchema, { id: 'demo-server-paper' })),
		(error: unknown) => assertRefusal(error, MCLOGS_REFUSAL)
	);
});
