// SPDX-License-Identifier: MPL-2.0

export function parseA11yOptions(args) {
	const engineOption = args.find((value) => value.startsWith('--engine='));
	const engine = engineOption ? engineOption.slice('--engine='.length) : 'chromium';
	const dashboardOnly = args.includes('--dashboard-telemetry-only');
	const shellOnly = args.includes('--shell-only');
	const packagedRoutesOnly = args.includes('--packaged-routes-only');

	if (packagedRoutesOnly && (dashboardOnly || shellOnly || !['firefox', 'webkit'].includes(engine))) {
		throw new Error('--packaged-routes-only requires Firefox or WebKit route smoke');
	}

	return {
		engine,
		dashboardOnly,
		shellOnly,
		needsComponentFixture: !dashboardOnly && !shellOnly && !packagedRoutesOnly
	};
}
