<!-- SPDX-License-Identifier: MPL-2.0 -->
<script lang="ts">
	import { untrack } from 'svelte';
	import {
		Crosshair,
		Copy,
		Flag,
		Landmark,
		Link,
		MapPin,
		Minus,
		Plus,
		RefreshCw,
		X
	} from '@lucide/svelte';
	import CarbonAccordion from '$lib/components/carbon/CarbonAccordion.svelte';
	import CarbonAccordionItem from '$lib/components/carbon/CarbonAccordionItem.svelte';
	import CarbonButton from '$lib/components/carbon/CarbonButton.svelte';
	import CarbonErrorState from '$lib/components/carbon/CarbonErrorState.svelte';
	import WorldMapLoading from './WorldMapLoading.svelte';
	import CarbonSelect from '$lib/components/carbon/CarbonSelect.svelte';
	import CarbonTextInput from '$lib/components/carbon/CarbonTextInput.svelte';
	import {
		blockScale,
		CHUNKS_PER_TILE,
		clampBlock,
		loadNativeManifest,
		MAP_SPANS,
		NATIVE_FAILURE_MESSAGE,
		nativeDimensionLabel,
		parseNativeCoordinate,
		pinchZoomStep,
		resolveNativeDimension,
		savedAgeLabel,
		TILE_BLOCKS,
		tileKey,
		visibleNativeTiles,
		type ManifestResult,
		type MapPoint,
		type MapSize,
		type NativeDimension,
		type NativeMapFailure,
		type TileResult
	} from '$lib/features/worldview/native-map';
	import { createNativeTileLoader } from '$lib/features/worldview/native-map-loader';
	import {
		projectNativeMapPoint,
		type NativeMapMarker,
		type NativeMarkerKind
	} from '$lib/features/worldview/native-map-markers';
	import { overlayKindLabel } from '$lib/features/worldview/overlays';

	let {
		proxyPath,
		title,
		preservePositionOnRenewal = false,
		onReopen,
		location = null,
		requestedDimension,
		onDimensionChange,
		onActiveDimensionChange,
		mapLink,
		markers = [],
		markersUnavailable = false,
		serverRunning = true
	}: {
		proxyPath: string;
		title: string;
		preservePositionOnRenewal?: boolean;
		onReopen?: () => void;
		location?: MapPoint | null;
		/** Deep-link intent; the manifest decides whether the session serves it. */
		requestedDimension?: NativeDimension;
		onDimensionChange?: (dimension: NativeDimension) => void;
		onActiveDimensionChange?: (dimension: NativeDimension | null) => void;
		mapLink?: (point: MapPoint, dimension: NativeDimension) => string;
		markers?: readonly NativeMapMarker[];
		markersUnavailable?: boolean;
		/** Whether the backing server is running. Defaults Live on when running. */
		serverRunning?: boolean;
	} = $props();
	const id = $props.id();
	const markerIcons = { marker: MapPin, waypoint: Flag, poi: Landmark };
	const markerInset = 22;
	const mostImportantFailure: NativeMapFailure[] = [
		'access',
		'unsupported',
		'changed',
		'busy',
		'unavailable'
	];
	const initialZoom = 2;
	const maximumZoom = MAP_SPANS.length - 1;
	const formatTime = new Intl.DateTimeFormat(undefined, {
		dateStyle: 'medium',
		timeStyle: 'short'
	});

	let center = $state<MapPoint>({ x: 0, z: 0 });
	let size = $state<MapSize>({ width: 0, height: 0 });
	let zoom = $state(initialZoom);
	let spanChoice = $state('auto');
	let xInput = $state('');
	let zInput = $state('');
	let coordinateError = $state({ x: '', z: '' });
	let copyNote = $state('');
	let revision = $state(0);
	let source = $state.raw<{ path: string; revision: number; result: ManifestResult } | undefined>();
	let tileState = $state.raw<{
		path: string;
		revision: number;
		dimension: NativeDimension;
		results: ReadonlyMap<string, TileResult>;
	}>();
	let loader = $state.raw<ReturnType<typeof createNativeTileLoader> | undefined>();
	let dragging = $state(false);
	let showMarkers = $state(true);
	let selectedMarkerId = $state('');
	let viewport = $state<HTMLDivElement>();
	let markerTrigger: HTMLButtonElement | undefined;
	let details = $state<HTMLDivElement>();
	// The manifest is the source of truth for served dimensions. A requested
	// deep link is kept locally until a later manifest confirms it.
	let localDimension = $state<NativeDimension>('overworld');
	let lastRequestedDimension: NativeDimension | undefined;
	let previousDimension = '';
	// The last dimension a settled manifest actually served. A renewal that
	// drops it must not keep the old dimension's camera over new terrain.
	let settledDimension: NativeDimension | '' = '';
	// A deep link is consumed once per dimension and coordinate pair. Clearing
	// the link releases it so the same URL positions the map again later.
	let appliedLinkKey: string | null = null;
	// A link whose dimension this manifest does not serve falls back to the
	// served spawn, but its coordinates stay pending: a later manifest may
	// start serving that dimension, and the link is then applied once. Manual
	// navigation clears it so the map never jumps after the user takes over.
	let pendingLinkKey: string | null = null;
	// A link is spent once its coordinates were applied, or once the user
	// navigated away from it. Spent state survives a manifest that stops and
	// later resumes serving the link's dimension, so a spent link is never
	// replayed: only the pending path may still apply it once, and only a
	// genuinely cleared URL releases it for a fresh visit.
	let spentLinkKey: string | null = null;
	// Live keeps complete tiles revalidating against the region file mtime;
	// off is the classic behavior (manual refresh only). Live is the default:
	// the map reads the server's live world directory.
	let live = $state(serverRunning);
	let now = $state(Date.now());
	let positionedPath: string | undefined;
	let drag: { pointer: number; x: number; y: number; center: MapPoint } | undefined;
	// Touch pointers are tracked separately from the pan candidate: a second
	// finger turns the gesture into a pinch, and a wheel notch accumulates
	// until it is clearly deliberate.
	let touchPointers: Array<{ id: number; x: number; y: number }> = [];
	let pinch: { distance: number } | undefined;
	let wheelDelta = 0;
	const wheelStepThreshold = 40;
	const emptyTiles = new Map<string, TileResult>();

	let result = $derived(
		source?.path === proxyPath && source.revision === revision ? source.result : undefined
	);
	let manifest = $derived(result?.status === 'ready' ? result.manifest : undefined);
	let dimensions = $derived<NativeDimension[]>(manifest?.dimensions ?? ['overworld']);
	let activeDimension = $derived(resolveNativeDimension(localDimension, dimensions));
	let spawn = $derived(activeDimension === 'overworld' ? (manifest?.spawn ?? null) : null);
	let dimensionMarkers = $derived(markers.filter((marker) => marker.dimension === activeDimension));
	let selectedMarker = $derived(dimensionMarkers.find((marker) => marker.id === selectedMarkerId));
	let tiles = $derived(
		tileState?.path === proxyPath &&
			tileState.revision === revision &&
			tileState.dimension === activeDimension
			? tileState.results
			: emptyTiles
	);
	let scale = $derived(blockScale(size, zoom));
	let visible = $derived(visibleNativeTiles(center, size, scale));
	let block = $derived({ x: Math.floor(center.x), z: Math.floor(center.z) });
	let visiblePins = $derived(
		showMarkers
			? dimensionMarkers
					.map((marker) => ({ marker, ...projectNativeMapPoint(marker, center, size, scale) }))
					.filter(
						({ left, top }) =>
							left >= markerInset &&
							left <= size.width - markerInset &&
							top >= markerInset &&
							top <= size.height - markerInset
					)
			: []
	);
	// The spawn is a static landmark, not an overlay marker: it is projected
	// from the manifest every time the camera or zoom changes and only drawn
	// while its point is inside the viewport.
	let spawnMarker = $derived(spawn ? projectNativeMapPoint(spawn, center, size, scale) : null);

	// Follow an external deep-link change (history, editor link, parent state).
	// A local selection is left alone until the request value itself changes,
	// so a parent that is still catching up cannot flick the map back.
	$effect(() => {
		if (requestedDimension === undefined || requestedDimension === lastRequestedDimension) return;
		lastRequestedDimension = requestedDimension;
		localDimension = requestedDimension;
	});

	$effect(() => {
		const path = proxyPath;
		const generation = revision;
		const abort = new AbortController();
		source = undefined;
		tileState = undefined;
		copyNote = '';
		drag = undefined;
		dragging = false;
		void loadNativeManifest(path, abort.signal)
			.catch((): ManifestResult => ({ status: 'unavailable' }))
			.then((next) => {
				if (abort.signal.aborted) return;
				// Compare against the last settled manifest before publishing the
				// new one. `manifest` is unset while a refresh is pending, so this
				// never treats that transient fallback as a lost dimension.
				const dimensionLost =
					next.status === 'ready' &&
					settledDimension !== '' &&
					!next.manifest.dimensions.includes(settledDimension);
				source = { path, revision: generation, result: next };
				if (next.status !== 'ready' || !dimensionLost) return;
				// The session still answers but no longer serves the dimension it
				// served before. Its coordinates address terrain this manifest does
				// not have, so fall back to the served Overworld origin.
				center = next.manifest.spawn ?? { x: 0, z: 0 };
				appliedLinkKey = null;
				zoom = initialZoom;
				spanChoice = 'auto';
			});
		return () => abort.abort();
	});

	// Tell the parent which manifest-backed dimension is actually visible, so
	// its scoped ListMapOverlays request follows the terrain and not a stale
	// URL value. A loading or failed manifest reports no active dimension.
	$effect(() => {
		onActiveDimensionChange?.(manifest ? activeDimension : null);
	});

	// Track the dimension of a settled manifest only. During a pending refresh
	// the derived fallback is Overworld, and observing it would reset a still
	// valid End camera before the replacement manifest arrives.
	$effect(() => {
		if (!manifest) return;
		settledDimension = resolveNativeDimension(localDimension, manifest.dimensions);
	});

	// A dimension switch or an overlay refresh can remove the selected point
	// before the detail panel is re-rendered. Capture focus first so a keyboard
	// user lands on the map instead of the document body.
	$effect.pre(() => {
		const dimension = activeDimension;
		const selectionGone = selectedMarkerId !== '' && !selectedMarker;
		if ((previousDimension !== '' && dimension !== previousDimension) || selectionGone) {
			const active = document.activeElement;
			// Focus can already have fallen to <body> when the browser removed
			// the focused pin; a control the user moved to (for example the
			// dimension select) is never stolen.
			const restoreFocus = Boolean(
				details && active && details.contains(active)
					? true
					: markerTrigger && (active === markerTrigger || active === document.body)
			);
			selectedMarkerId = '';
			markerTrigger = undefined;
			if (restoreFocus) queueMicrotask(() => viewport?.focus());
		}
		previousDimension = dimension;
	});

	// Position the camera for a mount, session renewal or deep link. A manual
	// dimension switch only swaps terrain: the current center stays, because
	// the selector is not a coordinate link. A link naming an unavailable
	// dimension still moves once to the served spawn, per distinct link.
	$effect(() => {
		if (!manifest) return;
		const active = activeDimension;
		const requested = requestedDimension;
		const point = location;
		const nextLocation = requested === undefined || requested === active ? point : null;
		const unavailableLink = requested !== undefined && requested !== active && point !== null;
		const path = proxyPath;
		const initial = !positionedPath || (!preservePositionOnRenewal && positionedPath !== path);
		if (initial) {
			// A deep link carries coordinates for the dimension it names. When
			// the manifest falls back, those coordinates would point at the
			// wrong terrain, so use the served dimension's spawn instead and
			// keep the link pending for a manifest that serves it later.
			const position = nextLocation ?? spawn ?? { x: 0, z: 0 };
			moveTo(position.x, position.z);
			const deferredKey = unavailableLink ? linkKey(requested, point) : null;
			appliedLinkKey = nextLocation ? linkKey(active, nextLocation) : deferredKey;
			pendingLinkKey = deferredKey;
			spentLinkKey = appliedLinkKey;
			zoom = initialZoom;
			spanChoice = 'auto';
			selectedMarkerId = '';
			markerTrigger = undefined;
		} else if (nextLocation) {
			const key = linkKey(active, nextLocation);
			// Move for an unspent link, and also for a pending one whose
			// dimension this manifest now serves: it fell back to the spawn
			// before. A spent link stays put even if its dimension returns.
			if (pendingLinkKey === key || spentLinkKey !== key) {
				moveTo(nextLocation.x, nextLocation.z);
				appliedLinkKey = key;
				pendingLinkKey = null;
				spentLinkKey = key;
			}
		} else if (unavailableLink) {
			// The requested dimension is not served. Move to the served spawn
			// once per distinct link, then leave later manual panning alone. A
			// spent link is not re-pended: its fallback already ran, and the
			// link's coordinates must not be replayed if the dimension returns.
			const key = linkKey(requested, point);
			if (spentLinkKey !== key) {
				const position = spawn ?? { x: 0, z: 0 };
				moveTo(position.x, position.z);
				appliedLinkKey = key;
				pendingLinkKey = key;
				spentLinkKey = key;
			}
		} else {
			// A cleared link releases its coordinates: reopening the same URL
			// must be able to position the map again after the user pans.
			appliedLinkKey = null;
			pendingLinkKey = null;
			spentLinkKey = null;
		}
		positionedPath = path;
	});

	// The tile loader is keyed on the session path and the active dimension;
	// switching dimensions keeps the camera and reloads terrain. Seeding
	// liveness is untracked so this effect never depends on `live`: toggling
	// the checkbox must only change the cadence through the dedicated effect
	// below, never dispose the loader or invalidate its tile cache.
	$effect(() => {
		if (!manifest) return;
		const path = proxyPath;
		const dimension = activeDimension;
		const generation = revision;
		const tileLoader = createNativeTileLoader(path, dimension, (results) => {
			tileState = { path, revision: generation, dimension, results };
		});
		loader = tileLoader;
		untrack(() => tileLoader.setLive(live));
		return () => {
			if (loader === tileLoader) loader = undefined;
			tileLoader.dispose();
		};
	});

	$effect(() => {
		loader?.setVisible(visible);
	});

	$effect(() => {
		loader?.setLive(live);
	});

	// The staleness age only needs minute granularity; tick while live so the
	// indicator keeps up with revalidations without its own timer pressure
	// when the map is closed or frozen.
	$effect(() => {
		if (!live) return;
		const timer = setInterval(() => (now = Date.now()), 30_000);
		return () => clearInterval(timer);
	});

	// A small spawn save stays legible. Open up one step when the first
	// viewport has continuous saved coverage. Manual zoom always takes priority.
	$effect(() => {
		if (spanChoice !== 'auto' || zoom !== initialZoom || !visible.length) return;
		if (
			visible.every((tile) => {
				const result = tiles.get(tileKey(tile));
				return result?.status === 'saved' && result.chunks === CHUNKS_PER_TILE;
			})
		)
			zoom = initialZoom - 1;
	});

	let summary = $derived.by(() => {
		const states = visible.map((tile) => tiles.get(tileKey(tile)));
		const saved = states.filter((tile) => tile?.status === 'saved');
		const loading = states.length === 0 || states.some((tile) => !tile);
		const failure = mostImportantFailure.find((status) =>
			states.some((tile) => tile?.status === status)
		);
		const partial = saved.some((tile) => tile.chunks === null || tile.chunks < CHUNKS_PER_TILE);
		const provisional = saved.some((tile) => tile.provisionalChunks > 0);
		const savedAt = saved
			.map((tile) => tile.savedAt)
			.filter((time) => time !== null)
			.sort((a, b) => Date.parse(b) - Date.parse(a))[0];
		let message = 'All visible chunks have terrain.';
		if (loading) {
			message = 'Loading saved terrain…';
		} else if (failure) {
			message = NATIVE_FAILURE_MESSAGE[failure];
		} else if (saved.length === 0) {
			message = 'Explore this area in Minecraft. The map checks for new saves automatically.';
		} else if (partial || saved.length < states.length) {
			message =
				'Blank areas have no readable terrain yet. The map checks for new saves automatically.';
		}
		return {
			loading,
			failure,
			savedAt,
			message,
			provisional,
			empty: !loading && !failure && !saved.length
		};
	});

	/**
	 * A consumed deep link is identified by the dimension it names as well as
	 * its coordinates: the same X/Z in another dimension addresses different
	 * terrain and is a new link, not a repeat of the previous one.
	 */
	function linkKey(dimension: NativeDimension, point: MapPoint): string {
		return dimension + ':' + point.x + ':' + point.z;
	}

	function moveTo(x: number, z: number) {
		center = { x: clampBlock(x), z: clampBlock(z) };
		copyNote = '';
	}

	/**
	 * Manual navigation wins over a link: once the user pans, jumps or picks a
	 * marker, a later manifest must not move the camera out from under them.
	 * The link is marked spent so re-delivering the same coordinate pair, or a
	 * manifest that stops and later serves its dimension again, does not
	 * re-apply it. A fallback can drop the applied key while the link stays
	 * spent, so an existing spent key survives a pan with no active link.
	 * Only clearing the URL link releases it.
	 */
	function userMoveTo(x: number, z: number) {
		spentLinkKey = appliedLinkKey ?? pendingLinkKey ?? spentLinkKey;
		pendingLinkKey = null;
		moveTo(x, z);
	}

	function moveToSpawn() {
		if (!spawn) return;
		userMoveTo(spawn.x, spawn.z);
	}

	function changeZoom(direction: number) {
		zoom = Math.min(maximumZoom, Math.max(0, zoom + direction));
		spanChoice = String(MAP_SPANS[zoom]);
	}

	function setMapSpan(value: string) {
		spanChoice = value;
		zoom = value === 'auto' ? initialZoom : MAP_SPANS.findIndex((span) => String(span) === value);
	}

	function chooseDimension(event: Event) {
		const next = (event.currentTarget as HTMLSelectElement).value;
		if (next === localDimension || !dimensions.includes(next)) return;
		localDimension = next;
		onDimensionChange?.(next);
	}

	function unavailableDimensionMessage(): string {
		if (!requestedDimension || requestedDimension === activeDimension) return '';
		const active = nativeDimensionLabel(activeDimension);
		const activeWithArticle = active.startsWith('The ')
			? 'the ' + active.slice(4)
			: 'the ' + active;
		return (
			`${nativeDimensionLabel(requestedDimension)} is unavailable for this save. ` +
			`Showing ${activeWithArticle}.`
		);
	}

	function jumpToCoordinates(event: SubmitEvent) {
		event.preventDefault();
		const x = parseNativeCoordinate(xInput);
		const z = parseNativeCoordinate(zInput);
		const invalid = 'Enter a whole number from −30,000,000 to 29,999,999.';
		coordinateError = { x: x === null ? invalid : '', z: z === null ? invalid : '' };
		if (x === null || z === null) return;
		userMoveTo(x, z);
	}

	async function copyCoordinates() {
		try {
			await navigator.clipboard.writeText(block.x + ', ' + block.z);
			copyNote = 'Coordinates copied.';
		} catch {
			copyNote = 'Clipboard unavailable. Select the coordinates to copy them.';
		}
	}

	async function copyMapLink() {
		if (!mapLink) return;
		try {
			await navigator.clipboard.writeText(mapLink(block, activeDimension));
			copyNote = 'Map link copied.';
		} catch {
			copyNote = 'Could not copy the map link.';
		}
	}

	function keyPan(event: KeyboardEvent) {
		if (event.target !== event.currentTarget) return;
		if (event.ctrlKey || event.altKey || event.metaKey || (event.shiftKey && event.key !== '+'))
			return;
		const step = Math.max(4, Math.round(48 / scale));
		switch (event.key) {
			case 'ArrowLeft':
				userMoveTo(center.x - step, center.z);
				break;
			case 'ArrowRight':
				userMoveTo(center.x + step, center.z);
				break;
			case 'ArrowUp':
				userMoveTo(center.x, center.z - step);
				break;
			case 'ArrowDown':
				userMoveTo(center.x, center.z + step);
				break;
			case '+':
			case '=':
				changeZoom(1);
				break;
			case '-':
				changeZoom(-1);
				break;
			default:
				return;
		}
		event.preventDefault();
	}

	function setTouchPointer(event: PointerEvent) {
		const point = { id: event.pointerId, x: event.clientX, y: event.clientY };
		touchPointers = [...touchPointers.filter((entry) => entry.id !== event.pointerId), point];
	}

	function pinchDistance(): number {
		if (touchPointers.length < 2) return 0;
		const [first, second] = touchPointers;
		return Math.hypot(first.x - second.x, first.y - second.y);
	}

	function wheelZoom(event: WheelEvent) {
		if (event.deltaY === 0) return;
		// Keep the page still whenever the wheel is over the map, including at
		// a zoom limit; only interactive content inside the map opts out.
		event.preventDefault();
		if (
			event.target instanceof Element &&
			event.target.closest('button, a, input, select, textarea')
		)
			return;
		const direction = event.deltaY < 0 ? 1 : -1;
		if (wheelDelta !== 0 && Math.sign(wheelDelta) !== Math.sign(event.deltaY)) wheelDelta = 0;
		wheelDelta += event.deltaY;
		if (Math.abs(wheelDelta) < wheelStepThreshold) return;
		wheelDelta = 0;
		changeZoom(direction);
	}

	function startPan(event: PointerEvent) {
		if (event.button !== 0) return;
		if (event.target instanceof Element && event.target.closest('button')) return;
		if (event.pointerType === 'touch') {
			setTouchPointer(event);
			if (touchPointers.length >= 2) {
				// A second finger turns the gesture into a pinch. The first finger
				// may already have panned this far; stop that and measure from here.
				drag = undefined;
				dragging = false;
				pinch = { distance: pinchDistance() };
				return;
			}
		}
		if (drag) return;
		const element = event.currentTarget as HTMLElement;
		try {
			element.setPointerCapture(event.pointerId);
		} catch {
			// Pointer capture is unavailable in the DOM test harness; the pointer
			// still targets the viewport for the gesture.
		}
		drag = { pointer: event.pointerId, x: event.clientX, y: event.clientY, center: { ...center } };
		dragging = true;
	}

	function continuePan(event: PointerEvent) {
		if (
			event.pointerType === 'touch' &&
			touchPointers.some((entry) => entry.id === event.pointerId)
		) {
			setTouchPointer(event);
		}
		if (pinch) {
			const distance = pinchDistance();
			const step = pinchZoomStep(pinch.distance, distance);
			if (step !== 0) {
				changeZoom(step);
				pinch.distance = distance;
			}
			return;
		}
		if (drag?.pointer !== event.pointerId) return;
		userMoveTo(
			drag.center.x - (event.clientX - drag.x) / scale,
			drag.center.z - (event.clientY - drag.y) / scale
		);
	}

	function endPan(event: PointerEvent) {
		touchPointers = touchPointers.filter((entry) => entry.id !== event.pointerId);
		if (pinch && touchPointers.length < 2) pinch = undefined;
		if (drag?.pointer !== event.pointerId) return;
		drag = undefined;
		dragging = false;
	}

	function retryMap() {
		const failure = result?.status === 'ready' ? summary.failure : result?.status;
		if (onReopen && (failure === 'access' || failure === 'changed')) {
			onReopen();
		} else if (result?.status === 'ready') {
			loader?.refresh();
		} else {
			revision += 1;
		}
	}

	function selectMarker(markerId: string, event: MouseEvent) {
		markerTrigger = event.currentTarget as HTMLButtonElement;
		selectedMarkerId = markerId;
	}

	function focusMarker(marker: NativeMapMarker, event: MouseEvent) {
		showMarkers = true;
		selectMarker(marker.id, event);
		userMoveTo(marker.x, marker.z);
		viewport?.focus();
	}

	function closeMarkerDetails() {
		const trigger = markerTrigger?.isConnected ? markerTrigger : viewport;
		selectedMarkerId = '';
		markerTrigger = undefined;
		trigger?.focus();
	}

	function markerName(marker: NativeMapMarker): string {
		return overlayKindLabel(marker.kind) + ': ' + marker.label;
	}

	function tilePixel(block: number, centerBlock: number, viewport: number): number {
		return Math.round(viewport / 2 + (block * TILE_BLOCKS - centerBlock) * scale);
	}
</script>

{#snippet kindIcon(kind: NativeMarkerKind)}
	{@const Icon = markerIcons[kind]}
	<Icon class="h-4 w-4 shrink-0" aria-hidden="true" />
{/snippet}

<section class="min-w-0 border border-border bg-card" aria-labelledby={id + '-title'}>
	<header class="flex flex-wrap items-start justify-between gap-3 border-b border-border px-4 py-3">
		<div class="min-w-0">
			<h2 id={id + '-title'} class="text-sm font-semibold text-foreground">{title}</h2>
			<p class="mt-1 text-xs text-muted-foreground">
				{nativeDimensionLabel(activeDimension)} · Saved terrain
			</p>
		</div>
		{#if result?.status === 'ready'}
			<div role="group" aria-label="Map zoom and position" class="flex flex-wrap items-end gap-1">
				{#if dimensions.length > 1}
					<CarbonSelect label="Map dimension" value={activeDimension} onchange={chooseDimension}>
						{#each dimensions as option (option)}
							<option value={option}>{nativeDimensionLabel(option)}</option>
						{/each}
					</CarbonSelect>
				{/if}
				<CarbonSelect
					label="Map span"
					value={spanChoice}
					onchange={(event) => setMapSpan(event.currentTarget.value)}
				>
					<option value="auto">
						{spanChoice === 'auto' ? `Auto (${MAP_SPANS[zoom]} blocks)` : 'Auto'}
					</option>
					{#each MAP_SPANS as span (span)}
						<option value={String(span)}>{span.toLocaleString()} blocks</option>
					{/each}
				</CarbonSelect>
				<div class="inline-flex shrink-0 items-center gap-1">
					<CarbonButton
						kind="secondary"
						size="md"
						iconOnly
						aria-label="Zoom out"
						disabled={zoom === 0}
						onclick={() => changeZoom(-1)}
					>
						<Minus class="h-4 w-4" aria-hidden="true" />
					</CarbonButton>
					<CarbonButton
						kind="secondary"
						size="md"
						iconOnly
						aria-label="Zoom in"
						disabled={zoom === maximumZoom}
						onclick={() => changeZoom(1)}
					>
						<Plus class="h-4 w-4" aria-hidden="true" />
					</CarbonButton>
				</div>
				{#if spawn}
					<CarbonButton kind="tertiary" size="md" onclick={moveToSpawn}>
						<Crosshair class="h-4 w-4" aria-hidden="true" />
						<span>World spawn</span>
					</CarbonButton>
				{/if}
			</div>
			<form
				onsubmit={jumpToCoordinates}
				class="flex min-w-0 basis-full flex-wrap items-end gap-2"
				aria-label="Jump to coordinates"
			>
				<div class="grid max-w-[17rem] min-w-0 flex-[1_1_12rem] grid-cols-2 gap-2">
					<CarbonTextInput
						label="X coordinate"
						bind:value={xInput}
						error={coordinateError.x}
						maxlength={9}
					/>
					<CarbonTextInput
						label="Z coordinate"
						bind:value={zInput}
						error={coordinateError.z}
						maxlength={9}
					/>
				</div>
				<CarbonButton type="submit" kind="secondary" size="md">Jump</CarbonButton>
			</form>
		{/if}
	</header>

	{#if result?.status === 'ready' && unavailableDimensionMessage()}
		<p role="status" class="border-b border-border px-4 py-3 text-sm text-foreground">
			{unavailableDimensionMessage()}
		</p>
	{/if}

	{#if !result}
		<WorldMapLoading label="Loading saved terrain…" />
	{:else if result.status !== 'ready'}
		<CarbonErrorState
			class="border-0"
			title="Map unavailable"
			message={NATIVE_FAILURE_MESSAGE[result.status]}
			onretry={result.status === 'access' || result.status === 'unsupported' ? undefined : retryMap}
		/>
	{:else}
		<div
			role="application"
			tabindex="0"
			aria-label={title}
			aria-describedby={id + '-controls'}
			class="map-viewport focus-ring relative isolate w-full touch-none overflow-hidden bg-background select-none"
			class:dragging
			bind:this={viewport}
			bind:clientWidth={size.width}
			bind:clientHeight={size.height}
			onkeydown={keyPan}
			onwheel={wheelZoom}
			onpointerdown={startPan}
			onpointermove={continuePan}
			onpointerup={endPan}
			onpointercancel={endPan}
			onlostpointercapture={endPan}
		>
			{#each visible as tile (tileKey(tile))}
				{@const saved = tiles.get(tileKey(tile))}
				{@const left = tilePixel(tile.x, center.x, size.width)}
				{@const top = tilePixel(tile.z, center.z, size.height)}
				<div
					class="tile pointer-events-none absolute overflow-hidden"
					style:left={left + 'px'}
					style:top={top + 'px'}
					style:width={tilePixel(tile.x + 1, center.x, size.width) - left + 'px'}
					style:height={tilePixel(tile.z + 1, center.z, size.height) - top + 'px'}
					aria-hidden="true"
				>
					{#if saved?.status === 'saved'}
						<img src={saved.src} alt="" class="size-full" draggable="false" />
					{/if}
				</div>
			{/each}
			<div class="pointer-events-none absolute inset-0 grid place-items-center" aria-hidden="true">
				<Crosshair class="map-cursor h-5 w-5" strokeWidth={2} />
				{#if summary.empty}
					<div
						class="absolute top-1/2 mt-6 max-w-[85%] border border-border bg-card px-3 py-2 text-center text-sm text-foreground"
					>
						No terrain available at these coordinates
					</div>
				{/if}
			</div>
			{#if spawn && spawnMarker}
				{#if spawnMarker.left >= 0 && spawnMarker.left <= size.width && spawnMarker.top >= 0 && spawnMarker.top <= size.height}
					<div
						role="img"
						class="spawn-marker pointer-events-none absolute z-10 inline-flex -translate-x-1 -translate-y-1/2 items-center gap-1.5 border-0 bg-transparent p-0 text-foreground select-none"
						style:left={spawnMarker.left + 'px'}
						style:top={spawnMarker.top + 'px'}
						aria-label={'Spawn marker at X ' + spawn.x + ', Z ' + spawn.z}
						title={'World spawn: X ' + spawn.x + ', Z ' + spawn.z}
						data-testid="native-map-spawn-marker"
					>
						<span class="spawn-marker-dot" aria-hidden="true"></span>
						<span class="spawn-marker-label">Spawn</span>
					</div>
				{/if}
			{/if}
			{#each visiblePins as { marker, left, top } (marker.id)}
				<button
					type="button"
					class="focus-ring absolute z-10 grid size-10 -translate-x-1/2 -translate-y-1/2 cursor-pointer place-items-center border border-border bg-card text-foreground shadow-sm hover:bg-accent aria-pressed:border-primary aria-pressed:bg-primary aria-pressed:text-primary-foreground"
					style:left={left + 'px'}
					style:top={top + 'px'}
					aria-label={markerName(marker)}
					aria-pressed={selectedMarkerId === marker.id}
					title={markerName(marker)}
					onclick={(event) => selectMarker(selectedMarkerId === marker.id ? '' : marker.id, event)}
				>
					{@render kindIcon(marker.kind)}
				</button>
			{/each}
		</div>
		{#if selectedMarker && showMarkers}
			<div
				bind:this={details}
				class="flex flex-wrap items-start justify-between gap-2 border-t border-border bg-background px-4 py-3"
			>
				<div role="status" class="flex min-w-0 items-start gap-2">
					{@render kindIcon(selectedMarker.kind)}
					<div class="min-w-0">
						<h3 class="text-sm font-semibold break-words text-foreground">
							{selectedMarker.label}
						</h3>
						<p class="mt-1 text-xs break-words text-muted-foreground">
							{overlayKindLabel(selectedMarker.kind)} ·
							<code>X: {selectedMarker.x} · Z: {selectedMarker.z}</code>
						</p>
					</div>
				</div>
				<CarbonButton
					kind="ghost"
					size="sm"
					iconOnly
					aria-label="Close marker details"
					onclick={closeMarkerDetails}
				>
					<X class="h-4 w-4" aria-hidden="true" />
				</CarbonButton>
			</div>
		{/if}
		<div class="space-y-3 border-t border-border px-4 py-3">
			<div class="flex min-w-0 flex-wrap items-center justify-between gap-2">
				<div class="min-w-0 text-xs text-muted-foreground">
					<p role="status">{summary.message}</p>
					{#if summary.empty}
						<p class="mt-1">
							If Chunky is installed, you can also
							<a
								class="focus-ring text-accent-text underline"
								href="https://github.com/pop4959/Chunky/wiki/Pregeneration"
								target="_blank"
								rel="noreferrer"
							>
								pregenerate this area from the server console
							</a>.
						</p>
					{/if}
					{#if summary.provisional}
						<p class="mt-1">Faded terrain shows saved heights from chunks still generating.</p>
					{/if}
					{#if summary.savedAt}
						<p class="mt-1">
							Latest chunk save in this view <time datetime={summary.savedAt}>
								{formatTime.format(new Date(summary.savedAt))}
							</time>{#if savedAgeLabel(summary.savedAt, now)}
								· saved {savedAgeLabel(summary.savedAt, now)}
							{/if}
						</p>
					{/if}
				</div>
				<div class="flex flex-wrap items-center gap-3">
					<label class="flex cursor-pointer items-center gap-2 text-xs text-foreground">
						<input
							type="checkbox"
							bind:checked={live}
							class="focus-ring size-4 cursor-pointer"
							data-testid="native-map-live"
						/>
						Live updates
					</label>
					{#if summary.failure !== 'access' && summary.failure !== 'unsupported' && !summary.loading}
						<CarbonButton kind="tertiary" size="sm" onclick={retryMap}>
							<RefreshCw class="h-3.5 w-3.5" aria-hidden="true" />
							<span>{summary.failure ? 'Retry terrain' : 'Refresh terrain'}</span>
						</CarbonButton>
					{/if}
				</div>
			</div>

			<p id={id + '-controls'} class="text-xs text-muted-foreground">
				Drag or use the arrow keys to pan. Use + and − or scroll to zoom.
			</p>
			<div class="flex min-w-0 flex-wrap items-end justify-between gap-3">
				<div class="flex min-w-0 flex-wrap items-center gap-2">
					<code class="text-xs text-foreground" data-testid="native-map-coordinates">
						X: {block.x} · Z: {block.z}
					</code>
					<CarbonButton kind="tertiary" size="md" onclick={copyCoordinates}>
						<Copy class="h-4 w-4" aria-hidden="true" />
						<span>Copy coordinates</span>
					</CarbonButton>
					{#if mapLink}
						<CarbonButton kind="tertiary" size="md" onclick={copyMapLink}>
							<Link class="h-4 w-4" aria-hidden="true" />
							<span>Copy map link</span>
						</CarbonButton>
					{/if}
				</div>
			</div>
			{#if copyNote}
				<p role="status" class="text-xs text-muted-foreground">{copyNote}</p>
			{/if}
		</div>
		{#if markersUnavailable}
			<p role="status" class="border-t border-border px-4 py-3 text-xs text-muted-foreground">
				{dimensionMarkers.length
					? 'Could not refresh map markers. Showing the last known markers.'
					: 'Map markers are unavailable.'}
			</p>
		{/if}
		{#if dimensionMarkers.length}
			<CarbonAccordion>
				<CarbonAccordionItem title={'Map markers (' + dimensionMarkers.length + ')'}>
					<label class="mb-3 flex items-center gap-2 text-xs text-foreground">
						<input
							type="checkbox"
							bind:checked={showMarkers}
							class="focus-ring size-4 cursor-pointer"
						/>
						Show markers on map
					</label>
					<ul
						class="max-h-56 divide-y divide-border overflow-auto"
						aria-label="Map marker locations"
					>
						{#each dimensionMarkers as marker (marker.id)}
							<li>
								<button
									type="button"
									class="focus-ring flex w-full min-w-0 cursor-pointer items-start gap-2 px-2 py-2 text-left text-sm hover:bg-accent"
									aria-label={'Center map on ' + markerName(marker)}
									onclick={(event) => focusMarker(marker, event)}
								>
									{@render kindIcon(marker.kind)}
									<span class="min-w-0 break-words">
										<span class="block text-foreground">{marker.label}</span>
										<span class="block text-xs text-muted-foreground">
											{overlayKindLabel(marker.kind)} · <code>X: {marker.x} · Z: {marker.z}</code>
										</span>
									</span>
								</button>
							</li>
						{/each}
					</ul>
				</CarbonAccordionItem>
			</CarbonAccordion>
		{/if}
	{/if}
</section>

<style>
	.map-viewport {
		block-size: clamp(17rem, 50vh, 37rem);
		cursor: grab;
	}
	.map-viewport.dragging {
		cursor: grabbing;
	}
	.map-viewport:focus-visible {
		outline-offset: -3px;
	}
	.tile {
		box-shadow: inset -1px -1px var(--border);
	}
	.tile img {
		image-rendering: pixelated;
	}
	.map-viewport :global(.map-cursor) {
		color: var(--foreground);
		filter: drop-shadow(0 0 2px var(--background));
	}
	.spawn-marker-dot {
		display: block;
		inline-size: 0.625rem;
		block-size: 0.625rem;
		border: 2px solid var(--card);
		border-radius: 9999px;
		background: var(--primary);
		box-shadow: 0 0 0 1px var(--border);
	}
	.spawn-marker-label {
		border: 1px solid var(--border);
		background: var(--card);
		padding: 0.0625rem 0.375rem;
		color: var(--foreground);
		font-size: 0.6875rem;
		line-height: 1.4;
		white-space: nowrap;
		box-shadow: 0 1px 2px rgb(0 0 0 / 0.18);
	}
	/* Zoom, pan and resize all reposition the marker directly; there is no
	   transition, so reduced-motion users see exactly the same static label. */
</style>
