// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

import tailwindcss from '@tailwindcss/vite';
import { sveltekit } from '@sveltejs/kit/vite';
import sveltekitConfig from './sveltekit.config.js';
import { defineConfig } from 'vite';
import { execSync } from 'child_process';
import { readFileSync, existsSync } from 'fs';
import { join } from 'path';
import { homedir } from 'os';

// The build profile is the only compile-time demo selector, shared with
// sveltekit.config.js. The retired public-demo opt-in is never consulted. No
// runtime flag.
const publicDemo = process.env.CARBONPANEL_BUILD_PROFILE === 'demo';

// Get version from env for CI builds || version file || git tag for local
function getVersion() {
	if (process.env.APP_VERSION) {
		return process.env.APP_VERSION;
	}

	// Check version file stored in home
	try {
		for (const name of ['.carbon-panel', '.CARBONPANEL']) {
			const versionFile = join(homedir(), name);
			if (existsSync(versionFile)) {
				const version = readFileSync(versionFile, 'utf8').trim();
				if (version) return version;
			}
		}
	} catch {
		/* ignore */
	}

	// Derive version from git tags
	try {
		const version = execSync('git describe --tags --always').toString().trim();
		if (version) return version;
	} catch {
		/* ignore */
	}

	return 'dev'; // default
}

export default defineConfig({
	plugins: [tailwindcss(), sveltekit(sveltekitConfig)],
	define: {
		__APP_VERSION__: JSON.stringify(getVersion()),
		...(publicDemo
			? {
					__DEMO_SOURCE_REVISION__: JSON.stringify(
						process.env.CARBONPANEL_DEMO_SOURCE ?? execSync('git rev-parse HEAD').toString().trim()
					)
				}
			: {})
	},
	build: {
		sourcemap: false
	},
	server: {
		host: process.env.CARBONPANEL_DEV_HOST ?? '127.0.0.1',
		port: 5174,
		strictPort: true,
		proxy: publicDemo
			? undefined
			: (() => {
					// Default matches a local controller. Override for a staged or remote
					// backend without editing this file.
					const apiTarget = process.env.CARBONPANEL_API_TARGET ?? 'http://localhost:8080';
					const wsTarget = apiTarget.replace(/^http/, 'ws');
					return {
						'/api': {
							target: apiTarget,
							changeOrigin: true
						},
						// Proxy Connect RPC service paths
						'/carbonpanel.v1': {
							target: apiTarget,
							changeOrigin: true
						},
						// Proxy gRPC reflection service
						'/grpc.reflection': {
							target: apiTarget,
							changeOrigin: true
						},
						// Proxy Connect service paths
						'/connect': {
							target: apiTarget,
							changeOrigin: true
						},
						// Proxy WebSocket connections
						'/ws': {
							target: wsTarget,
							ws: true,
							changeOrigin: true
						}
					};
				})()
	},
	optimizeDeps: {
		include: ['monaco-editor']
	}
});
