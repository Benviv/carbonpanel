// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
	GetWorldViewSessionResponseSchema,
	GetWorldViewStatusResponseSchema,
	ListCapabilitiesResponseSchema,
	ListMapOverlaysResponseSchema,
	ListWorldViewTargetsResponseSchema,
	MapOverlaySchema,
	SetMapOverlayResponseSchema,
	RendererState,
	type GetWorldViewSessionRequest,
	type GetWorldViewSessionResponse,
	type GetWorldViewStatusRequest,
	type GetWorldViewStatusResponse,
	type ListCapabilitiesRequest,
	type ListCapabilitiesResponse,
	type ListMapOverlaysRequest,
	type ListMapOverlaysResponse,
	type ListWorldViewTargetsRequest,
	type ListWorldViewTargetsResponse,
	type SetMapOverlayRequest,
	type SetMapOverlayResponse,
	type WorldViewTarget
} from '$lib/proto/carbonpanel/v1/worldview_pb';
import type { DemoWorldViewService } from './contracts';
import { DEMO_MAP_OVERLAYS, DEMO_WORLDVIEW_TARGETS, demoCapabilitiesFor } from './fixtures/maps';
import { DEMO_WORLD_MAP_ASSET } from '../ids';

function nowTs() {
	return timestampFromDate(new Date('2026-04-01T12:00:00Z'));
}

/**
 * A short real-time renewal window. A fixed far-future timestamp overflows the
 * browser's 32-bit setTimeout delay and makes the workspace renew in a tight
 * loop; one hour is comfortably inside the timer range.
 */
function expiryTs() {
	return timestampFromDate(new Date(Date.now() + 60 * 60_000));
}

function matchesTarget(target: WorldViewTarget, serverId: string, levelName?: string): boolean {
	if (target.serverId !== serverId) return false;
	if (!levelName) return true;
	return target.worldRef?.levelName === levelName;
}

export class DemoWorldViewServiceImpl implements DemoWorldViewService {
	private targets: WorldViewTarget[] = [];
	private overlays: ReturnType<typeof create<typeof MapOverlaySchema>>[] = [];

	constructor() {
		this.reset();
	}

	reset(): void {
		this.targets = DEMO_WORLDVIEW_TARGETS.map((t) => t);
		this.overlays = DEMO_MAP_OVERLAYS.map((o) => create(MapOverlaySchema, o));
	}

	async listWorldViewTargets(
		_request: ListWorldViewTargetsRequest
	): Promise<ListWorldViewTargetsResponse> {
		return create(ListWorldViewTargetsResponseSchema, { targets: this.targets });
	}

	async getWorldViewStatus(
		request: GetWorldViewStatusRequest
	): Promise<GetWorldViewStatusResponse> {
		const level = request.worldRef?.levelName;
		const target = this.targets.find((t) => matchesTarget(t, request.serverId, level));
		return create(GetWorldViewStatusResponseSchema, { target });
	}

	async getWorldViewSession(
		request: GetWorldViewSessionRequest
	): Promise<GetWorldViewSessionResponse> {
		const level = request.worldRef?.levelName;
		const target = this.targets.find((t) => matchesTarget(t, request.serverId, level));
		if (!target) {
			return create(GetWorldViewSessionResponseSchema, {
				proxyPath: '',
				state: RendererState.UNSPECIFIED,
				reason: 'Unknown demo world view target.'
			});
		}
		const proxyPath = target.renderer?.webBasePath || DEMO_WORLD_MAP_ASSET;
		return create(GetWorldViewSessionResponseSchema, {
			proxyPath,
			expiresAt: expiryTs(),
			state: target.rendererState,
			reason: target.error
		});
	}

	async listCapabilities(request: ListCapabilitiesRequest): Promise<ListCapabilitiesResponse> {
		const target = this.targets.find((t) => t.serverId === request.serverId);
		const type = target?.rendererType;
		return create(ListCapabilitiesResponseSchema, {
			rendererType: type ?? 0,
			capabilities: type ? demoCapabilitiesFor(type) : []
		});
	}

	async listMapOverlays(request: ListMapOverlaysRequest): Promise<ListMapOverlaysResponse> {
		const overlays = this.overlays.filter(
			(o) =>
				o.serverId === request.serverId && (!request.dimension || o.dimension === request.dimension)
		);
		return create(ListMapOverlaysResponseSchema, { overlays });
	}

	async setMapOverlay(request: SetMapOverlayRequest): Promise<SetMapOverlayResponse> {
		const incoming = request.overlay;
		if (!incoming) return create(SetMapOverlayResponseSchema, {});
		const overlay = create(MapOverlaySchema, {
			...incoming,
			id: incoming.id || `ov-demo-${this.overlays.length + 1}`,
			updatedAt: nowTs()
		});
		const idx = this.overlays.findIndex((o) => o.id === overlay.id);
		if (idx >= 0) this.overlays[idx] = overlay;
		else this.overlays.push(overlay);
		return create(SetMapOverlayResponseSchema, { overlay });
	}
}

export function createDemoWorldViewService(): DemoWorldViewServiceImpl {
	return new DemoWorldViewServiceImpl();
}
