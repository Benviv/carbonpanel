// SPDX-License-Identifier: MPL-2.0
/**
 * Administrative map actions are deliberately separated from viewing. They
 * reuse the existing ServerService.SendCommand RPC with its own authorization
 * and audit; a map session key never authorizes them. This module is pure so
 * the gating and confirmation copy can be tested without a browser.
 */

export type AdminActionId = 'teleport' | 'save-world' | 'pause-autosave' | 'resume-autosave';

export interface AdminAction {
	id: AdminActionId;
	label: string;
	/** Plain-language consequence shown in CarbonConfirm before execution. */
	consequence: string;
	allowed: boolean;
	deniedReason: string;
}

export interface AdminRequest {
	serverId: string;
	command: string;
}

const DENIED =
	'Your account lacks the servers/command permission for this server. Ask an administrator for access; a map session cannot grant it.';

/** Vanilla dimensions a saved map can select and a teleport can name. */
export type AdminDimension = 'overworld' | 'nether' | 'end';

/** Command selector for the dimensions that are not the implicit default. */
const EXECUTE_DIMENSION: Record<AdminDimension, string | null> = {
	overworld: null,
	nether: 'minecraft:the_nether',
	end: 'minecraft:the_end'
};

const DIMENSION_PLACE: Record<AdminDimension, string> = {
	overworld: '',
	nether: ' in the Nether',
	end: ' in the End'
};

/**
 * Read a selected dimension as a teleport target. Omitted keeps the historical
 * Overworld behavior; an explicit null or unknown value is not a safe target
 * and is refused instead of silently teleporting in the player's dimension.
 * World status reports the namespaced ids (`minecraft:the_nether`), so accept
 * both the bare aliases and the canonical namespaced form.
 */
export function parseAdminDimension(value: string | null | undefined): AdminDimension | null {
	if (value === undefined) return 'overworld';
	if (value === null) return null;
	const normalized = value
		.trim()
		.toLowerCase()
		.replace(/^minecraft:\s*/, '')
		.trim();
	switch (normalized) {
		case 'overworld':
			return 'overworld';
		case 'nether':
		case 'the_nether':
			return 'nether';
		case 'end':
		case 'the_end':
			return 'end';
		default:
			return null;
	}
}

/**
 * Build the separated Administration action set. Permission is checked against
 * the concrete server id; the world-view grant is never consulted here. The
 * selected map dimension only affects the consequence copy, never permission.
 */
export function adminActions(canCommandServer: boolean, dimension?: string | null): AdminAction[] {
	const target = parseAdminDimension(dimension);
	const place = target ? DIMENSION_PLACE[target] : '';
	return [
		{
			id: 'teleport',
			label: 'Teleport player to marker',
			consequence: `Moves your in-game player to the selected X/Z${place} on this server. Other players are not moved.`,
			allowed: canCommandServer,
			deniedReason: DENIED
		},
		{
			id: 'save-world',
			label: 'Save world now',
			consequence:
				'Forces the server to flush the world to disk. The server may pause briefly while this runs.',
			allowed: canCommandServer,
			deniedReason: DENIED
		},
		{
			id: 'pause-autosave',
			label: 'Pause autosave',
			consequence:
				'Pauses automatic world saves. Changes made while paused are not written to disk until saving is resumed.',
			allowed: canCommandServer,
			deniedReason: DENIED
		},
		{
			id: 'resume-autosave',
			label: 'Resume autosave',
			consequence: 'Re-enables automatic world saves on this server.',
			allowed: canCommandServer,
			deniedReason: DENIED
		}
	];
}

/** Build a real console command for an allowed action; null if not allowed. */
export function buildAdminRequest(
	action: AdminAction,
	serverId: string,
	position: { x: number; z: number } | null,
	dimension?: string | null
): AdminRequest | null {
	if (!action.allowed || !serverId) return null;
	switch (action.id) {
		case 'teleport': {
			if (!position || !Number.isFinite(position.x) || !Number.isFinite(position.z)) return null;
			const target = parseAdminDimension(dimension);
			if (!target) return null;
			// '~' keeps the player's current height; no Y value is fabricated.
			// Name the dimension so a shared End/Nether link does not teleport
			// to those coordinates in whatever dimension the player stands in.
			const selector = EXECUTE_DIMENSION[target];
			const command = selector
				? `/execute in ${selector} run tp @s ${position.x} ~ ${position.z}`
				: `/execute at @s run tp @s ${position.x} ~ ${position.z}`;
			return { serverId, command };
		}
		case 'save-world':
			return { serverId, command: 'save-all flush' };
		case 'pause-autosave':
			return { serverId, command: 'save-off' };
		case 'resume-autosave':
			return { serverId, command: 'save-on' };
		default:
			return null;
	}
}
