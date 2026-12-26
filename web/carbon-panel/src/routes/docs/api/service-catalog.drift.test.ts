// SPDX-License-Identifier: MPL-2.0
// Guard the static service catalog shown at /docs/api. The route cannot query a
// controller, so the committed JSON fixture is the whole source of truth. This
// test regenerates it from proto/carbonpanel/v1 and also compares the totals to
// the public-demo coverage matrix; adding or removing an RPC therefore fails
// here instead of leaving a plausible but stale number on the page.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

import {
	buildServiceCatalog,
	CATALOG_PATH,
	renderServiceCatalog
} from '../../../../../../scripts/generate-docs-service-catalog.mjs';

const matrixPath = fileURLToPath(
	new URL('../../../../../../scripts/demo-gate/matrix.json', import.meta.url)
);
const committedSource = readFileSync(CATALOG_PATH, 'utf8').replace(/\r\n/g, '\n');
/** @type {{ totals: { services: number; methods: number }; services: Array<{ name: string; methods: number }> }} */
const committed = JSON.parse(committedSource);

test('the committed service catalog matches the proto tree', async () => {
	const generated = await buildServiceCatalog();
	assert.equal(
		committedSource,
		renderServiceCatalog(generated),
		'run node scripts/generate-docs-service-catalog.mjs after changing proto/carbonpanel/v1'
	);
	assert.deepEqual(committed, generated);
	assert.equal(
		committed.totals.services,
		committed.services.length,
		'the service total counts the rows'
	);
	assert.equal(
		committed.totals.methods,
		committed.services.reduce((total, service) => total + service.methods, 0),
		'the method total counts the rows'
	);
});

test('the service catalog agrees with the public-demo coverage matrix', async () => {
	const matrix = JSON.parse(readFileSync(matrixPath, 'utf8'));
	const generated = await buildServiceCatalog();
	assert.equal(generated.totals.services, matrix.services.length);
	assert.equal(generated.totals.methods, matrix.methods.length);

	const matrixCounts = new Map();
	for (const method of matrix.methods) {
		matrixCounts.set(method.service, (matrixCounts.get(method.service) ?? 0) + 1);
	}
	for (const service of generated.services) {
		assert.equal(
			service.methods,
			matrixCounts.get(service.name) ?? 0,
			`${service.name} count agrees with the matrix`
		);
	}
});
