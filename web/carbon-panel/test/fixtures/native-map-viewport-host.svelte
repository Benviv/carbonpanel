<!-- SPDX-License-Identifier: MPL-2.0 -->
<script lang="ts">
	import NativeMapViewport from '../../src/lib/components/worldview/NativeMapViewport.svelte';
	import type { MapPoint, NativeDimension } from '../../src/lib/features/worldview/native-map';

	// Test-only host: mirrors the workspace's URL-backed dimension request so a
	// test can deliver a deep link or a selector change and read the result.
	let {
		initialDimension = undefined,
		initialLocation = null,
		initialProxyPath = '/api/v1/worldview/map/session_test/',
		initialServerRunning = true
	}: {
		initialDimension?: NativeDimension;
		initialLocation?: MapPoint | null;
		initialProxyPath?: string;
		initialServerRunning?: boolean;
	} = $props();
	let requestedDimension = $state<NativeDimension | undefined>(initialDimension);
	let location = $state<MapPoint | null>(initialLocation ? { ...initialLocation } : null);
	let proxyPath = $state(initialProxyPath);
	const dimensionChanges: NativeDimension[] = [];
	const copiedLinks: Array<{ point: MapPoint; dimension: NativeDimension }> = [];

	export function setRequest(dimension: NativeDimension, point: MapPoint | null) {
		requestedDimension = dimension;
		location = point ? { ...point } : null;
	}

	// A renewed map session keeps this viewport mounted but changes its manifest.
	export function setProxyPath(path: string) {
		proxyPath = path;
	}

	export function changes(): NativeDimension[] {
		return [...dimensionChanges];
	}

	export function links(): Array<{ point: MapPoint; dimension: NativeDimension }> {
		return copiedLinks.map((entry) => ({ ...entry }));
	}
</script>

<NativeMapViewport
	{proxyPath}
	title="Test terrain"
	preservePositionOnRenewal
	{location}
	{requestedDimension}
	serverRunning={initialServerRunning}
	onDimensionChange={(dimension) => {
		dimensionChanges.push(dimension);
		// The workspace writes the selected dimension to the URL and drops the
		// previous link's coordinates.
		setRequest(dimension, null);
	}}
	mapLink={(point, dimension) => {
		copiedLinks.push({ point, dimension });
		return 'https://example.invalid/map-link';
	}}
/>
