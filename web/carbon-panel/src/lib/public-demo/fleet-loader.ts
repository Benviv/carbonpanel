// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Optional seam for OSS-516/519/520 fleet, settings and content adapters. Each
// slice drops a `register.ts` module under its package directory and exports
// one of the registrar names below. The glob keeps the foundation independent
// of slice file names while still loading every adapter in the demo build.
import { getPublicDemoRuntime, type PublicDemoRuntime } from './runtime';

export type PublicDemoRegistrar = (runtime: PublicDemoRuntime) => void;

const REGISTRAR_EXPORTS = [
	'registerPublicDemoFleet',
	'registerPublicDemoSettings',
	'registerPublicDemoContent',
	'registerPublicDemoProxy',
	'registerPublicDemoPlayers',
	'registerPublicDemoStudio'
] as const;

export function loadOptionalFleetAdapters(): string[] {
	const runtime = getPublicDemoRuntime();
	const modules = import.meta.glob('./*/register.ts', { eager: true }) as Record<
		string,
		Record<string, unknown>
	>;
	const loaded: string[] = [];
	for (const [path, module] of Object.entries(modules)) {
		if (/\.(?:test|spec)\.ts$/.test(path)) continue;
		for (const name of REGISTRAR_EXPORTS) {
			const register = module[name] as PublicDemoRegistrar | undefined;
			if (typeof register !== 'function') continue;
			register(runtime);
			loaded.push(`${path}#${name}`);
		}
	}
	return loaded;
}
