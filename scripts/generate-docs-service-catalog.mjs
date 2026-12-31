// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Generate the static ConnectRPC service catalog shown by the docs API route.
// The route is built without a controller, so it cannot introspect the live
// spec; the committed JSON fixture is its only source. Counts come from the
// same proto scan the public-demo gate uses, so a new or removed RPC fails the
// drift test instead of leaving a plausible but stale total on the page.
//
// Usage:
//   node scripts/generate-docs-service-catalog.mjs
//   node scripts/generate-docs-service-catalog.mjs --check

import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..');

export const CATALOG_PATH = fileURLToPath(
	new URL('../web/carbon-panel/src/routes/docs/api/service-catalog.json', import.meta.url)
);

// Short catalog copy, not generated: a new service falls back to a neutral
// label rather than silently inheriting another service's description.
/** @type {Readonly<Record<string, string>>} */
export const SERVICE_BLURBS = Object.freeze({
	ActivityService: 'Audit trail and activity history',
	AuthService: 'Sessions, OIDC, API keys',
	BackupService: 'On-demand server backups',
	BlueprintService: 'Server flavor blueprints',
	ConfigService: 'Settings, config, credential validation',
	DatapackService: 'World datapacks',
	FileService: 'Browse, edit, transfer',
	MinecraftService: 'Versions, loaders',
	ModBrowseService: 'Mod search and install',
	ModService: 'Server mod install, versions',
	ModpackService: 'Index, import, versions',
	ModuleService: 'Sidecars, lifecycle hooks',
	NodeControlService: 'Node registration, enrollment and control',
	NodeService: 'Docker nodes, placement',
	OperationService: 'Tracked multi-step operations',
	PackwizService: 'Packwiz pack authoring and export',
	PlayerService: 'Player lookup and moderation',
	ProxyService: 'Routing, virtual hosts',
	RoleService: 'RBAC roles',
	ServerService: 'Lifecycle, migrate, console',
	StagedConfigService: 'Staged config drafts and apply',
	SubuserService: 'Per-server subuser grants',
	SupportService: 'Diagnostics, bundles',
	TaskService: 'Schedules, runs',
	UploadService: 'Chunked upload sessions',
	UserService: 'Users, profiles',
	WorldService: 'World library revisions and clones',
	WorldViewService: 'Read-only world map observation'
});

/**
 * Build the catalog from the compiled proto contracts. The scan helper is
 * loaded dynamically so the SvelteKit check only sees this file's public shape,
 * not the untyped demo-gate modules it reuses.
 * @param {string} scanRoot repository root
 */
export async function buildServiceCatalog(scanRoot = root) {
	const specifier = './demo-gate/inventory.mjs';
	const { scanProto } = await import(specifier);
	const { services, methods } = scanProto(scanRoot);
	const counts = new Map();
	for (const method of methods) {
		counts.set(method.service, (counts.get(method.service) ?? 0) + 1);
	}
	/** @type {Array<{ name: string; methods: number; blurb: string }>} */
	const rows = services.map(
		/** @param {{ name: string }} service */ (service) => ({
			name: service.name,
			methods: counts.get(service.name) ?? 0,
			blurb: SERVICE_BLURBS[service.name] ?? 'Generated ConnectRPC service'
		})
	);
	return {
		generator: 'scripts/generate-docs-service-catalog.mjs',
		source: 'proto/carbonpanel/v1/*.proto',
		totals: {
			services: rows.length,
			methods: rows.reduce((total, row) => total + row.methods, 0)
		},
		services: rows
	};
}

/** @param {object} catalog */
export function renderServiceCatalog(catalog) {
	return `${JSON.stringify(catalog, null, '\t')}\n`;
}

/** @param {string} source */
function normalize(source) {
	return source.replace(/\r\n/g, '\n');
}

async function main() {
	const catalog = await buildServiceCatalog();
	const output = renderServiceCatalog(catalog);
	const summary = `${catalog.totals.services} services, ${catalog.totals.methods} methods`;

	if (process.argv.includes('--check')) {
		let current;
		try {
			current = normalize(readFileSync(CATALOG_PATH, 'utf8'));
		} catch {
			console.error(`Missing committed service catalog: ${CATALOG_PATH}`);
			process.exitCode = 1;
			return;
		}
		if (current !== output) {
			console.error(
				`Committed service catalog is stale (${CATALOG_PATH}). ` +
					'Run node scripts/generate-docs-service-catalog.mjs and commit the result.'
			);
			process.exitCode = 1;
			return;
		}
		console.log(`Service catalog is current (${summary}).`);
		return;
	}

	mkdirSync(dirname(CATALOG_PATH), { recursive: true });
	writeFileSync(CATALOG_PATH, output);
	console.log(`Wrote ${CATALOG_PATH} (${summary}).`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
	await main();
}
