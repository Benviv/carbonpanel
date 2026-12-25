// SPDX-License-Identifier: MPL-2.0
// Built-artifact proof that the ordinary Carbon Panel build excludes the
// public-demo variant. Source/config tests cannot see what the bundler actually
// emits, so this suite builds the ordinary profile for real, scans the emitted
// files for demo-only markers, and calibrates the scanner with a positive
// control over the demo artifact and a negative control that injects one marker.

import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import {
	copyFileSync,
	existsSync,
	mkdirSync,
	mkdtempSync,
	readFileSync,
	readdirSync,
	rmSync,
	writeFileSync
} from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const FRONTEND = join(ROOT, 'web', 'carbon-panel');
const BUILD = join(FRONTEND, 'build');
const DEMO_BUILD = join(FRONTEND, 'demo-build');
const VITE_ENTRY = join(FRONTEND, 'node_modules', 'vite', 'bin', 'vite.js');
const VITE_MISSING = !existsSync(VITE_ENTRY);

// Only files the ordinary build actually emits are scanned. Sourcemaps are not
// emitted (vite.config.ts sets sourcemap: false), and assets such as fonts or
// PNGs cannot carry a text marker.
const SCANNED_EXTENSIONS = ['.html', '.js', '.css', '.json', '.svg'];

// Demo-only surfaces, calibrated against the real ordinary output. The raw
// `data-demo-` prefix cannot be a literal marker: ordinary route components
// legitimately emit hooks such as data-demo-readonly and
// data-demo-create-template-refusal, and the ordinary stylesheet references
// [data-demo-banner]. The demo banner's badge/reset hooks exist only in the
// aliased public-demo package, so the `data-demo-` entry matches those exact
// hooks while still reporting the family name.
const DEMO_MARKERS = [
	{ marker: 'data-demo-', match: /data-demo-(?:badge|reset)\b/ },
	{ marker: 'demo-server-', match: 'demo-server-' },
	{ marker: 'demo/metrics', match: 'demo/metrics' },
	{ marker: 'demo/map', match: 'demo/map' },
	{ marker: 'Demo Metrics', match: 'Demo Metrics' },
	{ marker: 'Demo Map Sidecar', match: 'Demo Map Sidecar' },
	{ marker: '__CARBON_PUBLIC_DEMO__', match: '__CARBON_PUBLIC_DEMO__' }
];

const ORDINARY_BUILD_ENV_KEYS =
	/^(CARBONPANEL_BUILD_PROFILE|CARBONPANEL_PUBLIC_DEMO|CARBONPANEL_DEMO_SOURCE)$/i;

function collectFiles(root) {
	const files = [];
	for (const entry of readdirSync(root, { withFileTypes: true })) {
		const path = join(root, entry.name);
		if (entry.isDirectory()) {
			files.push(...collectFiles(path));
		} else if (entry.isFile() && SCANNED_EXTENSIONS.some((ext) => entry.name.endsWith(ext))) {
			files.push(path);
		}
	}
	return files.sort();
}

function scanDirectory(root, markers = DEMO_MARKERS) {
	const findings = [];
	for (const file of collectFiles(root)) {
		const text = readFileSync(file, 'utf8');
		for (const { marker, match } of markers) {
			const hit = typeof match === 'string' ? text.includes(match) : match.test(text);
			if (hit) findings.push({ file, marker });
		}
	}
	return findings;
}

function describeFinding(finding) {
	return `${finding.file}: contains demo-only marker ${JSON.stringify(finding.marker)}`;
}

function describeFindings(findings) {
	return findings.map(describeFinding).join('\n');
}

function ordinaryBuildEnvironment() {
	const env = { ...process.env };
	for (const key of Object.keys(env)) {
		if (ORDINARY_BUILD_ENV_KEYS.test(key)) delete env[key];
	}
	return env;
}

function tail(text, limit = 4000) {
	if (typeof text !== 'string') return '';
	return text.length > limit ? text.slice(-limit) : text;
}

test('the marker table covers every demo-only surface', () => {
	const labels = DEMO_MARKERS.map(({ marker }) => marker);
	for (const marker of [
		'data-demo-',
		'demo-server-',
		'demo/metrics',
		'demo/map',
		'Demo Metrics',
		'Demo Map Sidecar'
	]) {
		assert.ok(labels.includes(marker), `marker table is missing ${JSON.stringify(marker)}`);
	}
});

test(
	'the ordinary build excludes every demo-only marker',
	{
		skip: VITE_MISSING
			? 'web/carbon-panel/node_modules/vite is not installed; run bun install --frozen-lockfile'
			: false
	},
	() => {
		// build/.gitkeep is tracked, so preserve it and restore it after the build
		// directory is removed to leave the checkout clean.
		const gitkeep = join(BUILD, '.gitkeep');
		const gitkeepContent = existsSync(gitkeep) ? readFileSync(gitkeep) : null;

		try {
			rmSync(BUILD, { recursive: true, force: true });

			const result = spawnSync(process.execPath, [VITE_ENTRY, 'build'], {
				cwd: FRONTEND,
				env: ordinaryBuildEnvironment(),
				encoding: 'utf8',
				timeout: 15 * 60 * 1000
			});

			assert.equal(
				result.status,
				0,
				`ordinary vite build failed (status ${result.status}, signal ${result.signal})\n${tail(result.stderr)}\n${tail(result.stdout)}`
			);
			assert.ok(existsSync(join(BUILD, 'index.html')), 'ordinary build did not emit index.html');
			assert.ok(collectFiles(BUILD).length > 0, 'ordinary build emitted no scannable files');

			const findings = scanDirectory(BUILD);
			assert.equal(findings.length, 0, describeFindings(findings));
		} finally {
			rmSync(BUILD, { recursive: true, force: true });
			if (gitkeepContent !== null) {
				mkdirSync(BUILD, { recursive: true });
				writeFileSync(gitkeep, gitkeepContent);
			}
		}
	}
);

test('the demo artifact contains every demo-only marker (positive control)', (t) => {
	if (!existsSync(DEMO_BUILD)) {
		if (process.env.DEMO_ARTIFACT_REQUIRED === '1') {
			assert.fail(
				`demo artifact not found at ${DEMO_BUILD}; DEMO_ARTIFACT_REQUIRED=1 requires it. Build it with scripts/web-demo-build.sh`
			);
		}
		t.skip(`demo artifact not found at ${DEMO_BUILD}; build it with scripts/web-demo-build.sh`);
		return;
	}

	const findings = scanDirectory(DEMO_BUILD);
	const found = new Set(findings.map((finding) => finding.marker));
	const missing = DEMO_MARKERS.map(({ marker }) => marker).filter((marker) => !found.has(marker));
	assert.deepEqual(
		missing,
		[],
		`demo artifact ${DEMO_BUILD} is missing markers ${JSON.stringify(missing)}; the scan below would be vacuous`
	);
});

test('the scanner rejects an injected marker (negative control)', () => {
	mkdirSync(join(ROOT, 'tmp'), { recursive: true });
	const temporary = mkdtempSync(join(ROOT, 'tmp', 'ordinary-artifact-scan-'));
	try {
		const js = join(temporary, 'main.js');
		copyFileSync(join(FRONTEND, 'src', 'app.html'), join(temporary, 'index.html'));
		copyFileSync(join(FRONTEND, 'package.json'), join(temporary, 'package.json'));
		copyFileSync(join(FRONTEND, 'sveltekit.config.js'), js);

		assert.deepEqual(scanDirectory(temporary), [], 'ordinary copies must scan clean');

		writeFileSync(js, `${readFileSync(js, 'utf8')}\nexport const injected = 'data-demo-badge';\n`);

		const findings = scanDirectory(temporary);
		assert.equal(findings.length, 1, describeFindings(findings));
		assert.equal(findings[0].file, resolve(js));
		assert.equal(findings[0].marker, 'data-demo-');
		assert.match(describeFinding(findings[0]), /main\.js: contains demo-only marker "data-demo-"/);
	} finally {
		rmSync(temporary, { recursive: true, force: true });
	}
});
