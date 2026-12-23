<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { User } from '@lucide/svelte';
	import { rpcClient } from '$lib/api/rpc-client';
	import { CarbonButton } from '$lib/components/carbon';
	import {
		PORTRAIT_HEIGHT,
		PORTRAIT_WIDTH,
		isSupportedSkinTexture,
		renderSkinPortrait
	} from './skin-portrait';
	import {
		GetPlayerSkinRequestSchema,
		RefreshPlayerSkinRequestSchema
	} from '$lib/proto/carbonpanel/v1/player_pb';

	interface Props {
		identityKey: string;
		name: string;
		skinRef?: string;
		serverId?: string;
		size?: 'sm' | 'md' | 'lg';
		/** Offer an explicit operator-driven cache refresh. */
		refreshable?: boolean;
		/**
		 * When false the server reported no resolvable skin for this identity,
		 * so no request is sent at all: the silhouette is shown without
		 * caching a placeholder as if the player had no skin.
		 */
		skinAvailable?: boolean;
		/** Also render the static three-quarter full-body skin portrait. */
		showFullSkin?: boolean;
	}

	let {
		identityKey,
		name,
		skinRef = '',
		serverId = '',
		size = 'sm',
		refreshable = false,
		skinAvailable = true,
		showFullSkin = false
	}: Props = $props();

	const sizeClass = {
		sm: 'h-6 w-6',
		md: 'h-9 w-9',
		lg: 'h-16 w-16'
	};

	// The portrait reserves its footprint before the texture decodes, so the
	// header does not grow when the full body appears. The narrow size keeps the
	// compact fallback comfortable at 360/390px; wide screens get the enlarged
	// three-quarter portrait in the same right-hand corner.
	const fullStageClass = {
		sm: 'h-32 sm:h-40',
		md: 'h-44 sm:h-52',
		lg: 'h-64 sm:h-80'
	};

	let url = $state<string | null>(null);
	let fullUrl = $state<string | null>(null);
	let fullRejected = $state(false);
	let fullRendered = $state(false);
	let fullUnavailable = $state(false);
	let canvas = $state<HTMLCanvasElement | null>(null);
	let loading = $state(false);
	let failed = $state(false);
	let currentUrl: string | null = null;
	let currentFullUrl: string | null = null;
	let generation = 0;
	let refreshing = $state(false);

	// Reserve the portrait's footprint while the texture is fetched or drawn.
	// The face waits in the same box, so the header never changes size between
	// loading, drawing and the rendered portrait. A texture the server rejects
	// or never returns collapses back to the compact face.
	const portraitActive = $derived(
		showFullSkin && !fullRejected && !fullUnavailable && skinAvailable
	);

	function revoke() {
		if (currentUrl) {
			URL.revokeObjectURL(currentUrl);
			currentUrl = null;
		}
		if (currentFullUrl) {
			URL.revokeObjectURL(currentFullUrl);
			currentFullUrl = null;
		}
	}

	function toObjectURL(data: Uint8Array, contentType: string | undefined): string {
		// Copying into a fresh ArrayBuffer-backed view satisfies Blob's part
		// type even when the RPC bytes use a wider buffer type.
		const bytes = new Uint8Array(data);
		const blob = new Blob([bytes], { type: contentType?.trim() || 'image/png' });
		return URL.createObjectURL(blob);
	}

	async function loadFace(key: string, ref: string, scope: string, mine: number) {
		if (!key || !ref) return;
		loading = true;
		failed = false;
		try {
			const response = await rpcClient.player.getPlayerSkin(
				create(GetPlayerSkinRequestSchema, {
					identityKey: key,
					skinRef: ref,
					kind: 'face',
					// A server-scoped moderator can only read skins for that server.
					serverId: scope
				})
			);
			if (mine !== generation) return;
			const asset = response.asset;
			if (asset && asset.data.length > 0) {
				const next = toObjectURL(new Uint8Array(asset.data), asset.contentType);
				if (currentUrl) URL.revokeObjectURL(currentUrl);
				currentUrl = next;
				url = next;
			} else {
				failed = true;
			}
		} catch {
			if (mine === generation) failed = true;
		} finally {
			if (mine === generation) loading = false;
		}
	}

	// The full texture is supplementary: a failure leaves the face intact and
	// never marks the avatar failed.
	async function loadFullSkin(key: string, ref: string, scope: string, mine: number) {
		if (!key || !ref) return;
		try {
			const response = await rpcClient.player.getPlayerSkin(
				create(GetPlayerSkinRequestSchema, {
					identityKey: key,
					skinRef: ref,
					kind: 'skin',
					serverId: scope
				})
			);
			if (mine !== generation) return;
			const asset = response.asset;
			if (asset && asset.data.length > 0) {
				const next = toObjectURL(new Uint8Array(asset.data), asset.contentType);
				if (currentFullUrl) URL.revokeObjectURL(currentFullUrl);
				currentFullUrl = next;
				fullRejected = false;
				fullRendered = false;
				fullUnavailable = false;
				fullUrl = next;
			} else {
				fullUnavailable = true;
			}
		} catch {
			// Supplementary asset: absence is rendered as the face fallback.
			if (mine === generation) fullUnavailable = true;
		}
	}

	// Draw the fetched texture into the fixed three-quarter canvas. The blob URL
	// stays owned by the existing revoke path; this effect only decodes it.
	$effect(() => {
		const src = fullUrl;
		const target = canvas;
		if (!src || !target) return;
		let cancelled = false;
		const mine = generation;
		const image = new Image();
		image.onload = () => {
			if (cancelled || mine !== generation) return;
			const width = image.naturalWidth || image.width;
			const height = image.naturalHeight || image.height;
			if (!isSupportedSkinTexture(width, height)) {
				// The backend returns a generated 96x96 silhouette for an
				// unavailable texture. It is not a skin atlas: keep the face
				// presentation and never draw the silhouette as a full body.
				fullRejected = true;
				fullRendered = false;
				return;
			}
			try {
				renderSkinPortrait(target, image);
				fullRendered = true;
			} catch {
				// Supplementary preview: a draw failure leaves the face untouched.
				fullRejected = true;
				fullRendered = false;
			}
		};
		image.onerror = () => {
			if (cancelled || mine !== generation) return;
			// A corrupt blob or corrupt PNG never reaches onload. Drop the
			// undecodable texture and collapse to the compact face instead of
			// leaving a reserved stage with a blank canvas.
			fullRendered = false;
			fullUnavailable = true;
			if (currentFullUrl) {
				URL.revokeObjectURL(currentFullUrl);
				currentFullUrl = null;
			}
			fullUrl = null;
		};
		image.src = src;
		return () => {
			cancelled = true;
			image.onload = null;
			image.onerror = null;
		};
	});

	// The skin is fetched only through the same-origin RPC. The rendered src is
	// an object URL for bytes returned by that RPC — never a third-party URL.
	$effect(() => {
		const key = identityKey;
		const ref = skinRef;
		const scope = serverId;
		const mine = ++generation;
		revoke();
		url = null;
		fullUrl = null;
		fullRejected = false;
		fullRendered = false;
		fullUnavailable = false;
		failed = false;
		loading = false;
		if (key && ref && skinAvailable) {
			loading = true;
			void loadFace(key, ref, scope, mine);
			if (showFullSkin) void loadFullSkin(key, ref, scope, mine);
		} else if (key && (ref || skinAvailable === false)) {
			// The server reported no resolvable skin: show unavailable instead
			// of sending a request that can only come back as a placeholder.
			// This also covers an identity known to have no skin reference at
			// all, which must not stay stuck in the loading presentation.
			failed = true;
		}
		return () => {
			generation++;
			revoke();
		};
	});

	async function refresh() {
		if (!identityKey || !serverId || refreshing) return;
		const mine = generation;
		refreshing = true;
		try {
			const response = await rpcClient.player.refreshPlayerSkin(
				create(RefreshPlayerSkinRequestSchema, { identityKey, serverId })
			);
			if (mine !== generation) return;
			const asset = response.asset;
			if (asset && asset.data.length > 0) {
				const next = toObjectURL(new Uint8Array(asset.data), asset.contentType);
				if (currentUrl) URL.revokeObjectURL(currentUrl);
				currentUrl = next;
				url = next;
				failed = false;
			}
			if (showFullSkin) {
				// The refresh RPC refreshes the full texture server-side too.
				// Drop the local object URL and rendered portrait, then re-read
				// the refreshed atlas.
				if (currentFullUrl) {
					URL.revokeObjectURL(currentFullUrl);
					currentFullUrl = null;
				}
				fullUrl = null;
				fullRejected = false;
				fullRendered = false;
				fullUnavailable = false;
				if (skinRef) void loadFullSkin(identityKey, skinRef, serverId, mine);
			}
		} catch {
			if (mine === generation) failed = true;
		} finally {
			refreshing = false;
		}
	}
</script>

{#snippet faceAvatar()}
	<div
		class="inline-flex shrink-0 items-center justify-center overflow-hidden border border-border bg-muted {sizeClass[
			size
		]}"
		title={url ? `${name} skin (face)` : `${name} skin unavailable`}
		aria-busy={loading}
		data-skin-state={failed ? 'unavailable' : url ? 'ready' : 'loading'}
	>
		{#if url}
			<img
				src={url}
				alt="{name} skin (face)"
				class="h-full w-full object-cover"
				style="image-rendering: pixelated"
			/>
		{:else}
			<User class="h-1/2 w-1/2 text-muted-foreground" aria-hidden="true" />
			<span class="sr-only">{name} skin unavailable</span>
		{/if}
	</div>
{/snippet}

<div class="inline-flex items-center gap-2">
	{#if showFullSkin}
		<div
			class="relative inline-flex shrink-0 items-center justify-center {portraitActive
				? fullStageClass[size]
				: ''}"
			style={portraitActive ? `aspect-ratio: ${PORTRAIT_WIDTH} / ${PORTRAIT_HEIGHT}` : undefined}
			data-skin-stage={portraitActive ? 'portrait' : 'face'}
		>
			{#if portraitActive && fullUrl}
				<canvas
					bind:this={canvas}
					width={PORTRAIT_WIDTH}
					height={PORTRAIT_HEIGHT}
					class="absolute inset-0 block h-full w-full max-w-none bg-transparent"
					style="image-rendering: pixelated"
					role="img"
					aria-label="{name} full-body skin preview"
					aria-hidden={!fullRendered}
					data-skin-preview="full"
					data-skin-rendered={fullRendered ? 'true' : 'false'}
				>
					{name} full-body skin preview
				</canvas>
			{/if}
			{#if !portraitActive || !fullRendered}
				{@render faceAvatar()}
			{/if}
		</div>
	{:else}
		{@render faceAvatar()}
	{/if}
	{#if refreshable && identityKey && serverId}
		<CarbonButton
			kind="tertiary"
			size="sm"
			aria-label="Refresh skin for {name}"
			loading={refreshing}
			disabled={refreshing}
			onclick={refresh}
		>
			Refresh skin
		</CarbonButton>
	{/if}
</div>
