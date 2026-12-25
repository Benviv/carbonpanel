// SPDX-License-Identifier: MPL-2.0
// Deterministic player directory for the public demo. The identities reuse the
// names the existing demo console and server sample already show, and every
// record is synthetic: no external identity provider, skin URL or real player
// data is involved.

import { create } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import {
	PlayerAccessStateSchema,
	PlayerAliasSchema,
	PlayerCapability,
	PlayerCapabilityStatusSchema,
	PlayerConfidence,
	PlayerDataSource,
	PlayerDetailSchema,
	PlayerFieldSchema,
	PlayerHistoryEntrySchema,
	PlayerObservationSchema,
	PlayerPresence,
	PlayerRefSchema,
	PlayerSessionSchema,
	PlayerSummarySchema,
	PlayerSupportState,
	type PlayerAccessState,
	type PlayerAlias,
	type PlayerCapabilityStatus,
	type PlayerDetail,
	type PlayerField,
	type PlayerHistoryEntry,
	type PlayerRef,
	type PlayerSession,
	type PlayerSummary
} from '../../proto/carbonpanel/v1/player_pb';
import { DEMO_FLEET_EPOCH_MS } from '../fleet/seed';
import { DEMO_SERVER_MODDED_ID, DEMO_SERVER_PAPER_ID, DEMO_SERVER_VANILLA_ID } from '../ids';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;

export const DEMO_PLAYER_IDENTITY_KEYS = [
	'demo_ada',
	'demo_bren',
	'demo_alex',
	'demo_river',
	'demo_sam'
] as const;

export const DEMO_PLAYER_SERVER_NAMES: Record<string, string> = {
	[DEMO_SERVER_VANILLA_ID]: 'Demo Vanilla',
	[DEMO_SERVER_PAPER_ID]: 'Demo Paper',
	[DEMO_SERVER_MODDED_ID]: 'Demo Modded'
};

export interface DemoPlayerRecord {
	readonly ref: PlayerRef;
	readonly serverId: string;
	readonly serverName: string;
	readonly summary: PlayerSummary;
	readonly detail: PlayerDetail;
	readonly advancements: PlayerField[];
	readonly sessions: PlayerSession[];
	readonly accessStates: PlayerAccessState[];
	readonly history: PlayerHistoryEntry[];
}

interface AliasSeed {
	name: string;
	offsetMs: number;
	source?: PlayerDataSource;
	serverId?: string;
}

interface SessionSeed {
	joinedOffsetMs: number;
	leftOffsetMs?: number;
	serverId?: string;
	source?: string;
	estimate?: boolean;
}

interface HistorySeed {
	id: string;
	action: string;
	offsetMs: number;
	actorName?: string;
	serverId?: string;
	reason?: string;
	requestId?: string;
	undone?: boolean;
}

interface PlayerSeed {
	identityKey: string;
	name: string;
	uuid: string;
	serverId: string;
	presence: PlayerPresence;
	firstSeenOffsetMs: number;
	lastSeenOffsetMs: number;
	whitelisted: boolean;
	operator: boolean;
	banned: boolean;
	banReason?: string;
	xpLevel: number;
	playHours: string;
	deaths: number;
	mobsKilled: number;
	advancements: number;
	aliases?: AliasSeed[];
	sessions?: SessionSeed[];
	history?: HistorySeed[];
}

function at(offsetMs: number) {
	return timestampFromMs(DEMO_FLEET_EPOCH_MS + offsetMs);
}

function observation(
	offsetMs: number,
	applicability: string,
	source: PlayerDataSource = PlayerDataSource.PRESENCE
) {
	return create(PlayerObservationSchema, {
		source,
		observedAt: at(offsetMs),
		confidence: PlayerConfidence.DETECTED,
		applicability,
		conflictNote: ''
	});
}

function field(
	name: string,
	value: string,
	unit: string,
	offsetMs: number,
	source: PlayerDataSource = PlayerDataSource.ON_DISK_NBT
): PlayerField {
	return create(PlayerFieldSchema, {
		name,
		value,
		unit,
		observation: observation(offsetMs, 'read-only demo snapshot', source)
	});
}

const ADVANCEMENT_SAMPLE_NAMES = [
	'minecraft:story/root',
	'minecraft:story/mine_stone',
	'minecraft:story/upgrade_tools',
	'minecraft:story/smelt_iron',
	'minecraft:story/obtain_armor',
	'minecraft:story/iron_tools',
	'minecraft:story/enter_the_nether'
] as const;

/**
 * Synthetic advancement snapshot. The completed total matches the same
 * deterministic count the progress tab exposes; the named entries are a small
 * seeded sample, not a full player-data read.
 */
function advancementFields(seed: PlayerSeed): PlayerField[] {
	const sampleSize = Math.min(seed.advancements, 4 + (seed.xpLevel % 4));
	const fields = [
		field(
			'advancements',
			String(seed.advancements),
			'completed',
			seed.lastSeenOffsetMs,
			PlayerDataSource.ON_DISK_JSON
		)
	];
	for (const name of ADVANCEMENT_SAMPLE_NAMES.slice(0, sampleSize)) {
		fields.push(field(name, 'completed', '', seed.lastSeenOffsetMs, PlayerDataSource.ON_DISK_JSON));
	}
	return fields;
}

function capability(
	capabilityValue: PlayerCapability,
	state: PlayerSupportState,
	detail: string
): PlayerCapabilityStatus {
	return create(PlayerCapabilityStatusSchema, {
		capability: capabilityValue,
		state,
		detail
	});
}

const CAPABILITIES_BY_SERVER: Record<string, PlayerCapabilityStatus[]> = {
	[DEMO_SERVER_VANILLA_ID]: [
		capability(
			PlayerCapability.MANAGEMENT_PROTOCOL,
			PlayerSupportState.SUPPORTED,
			'Roster and console actions use the demo management protocol.'
		),
		capability(
			PlayerCapability.RCON_EXEC,
			PlayerSupportState.SUPPORTED,
			'Read-only console commands are modeled; writes stay disabled.'
		),
		capability(
			PlayerCapability.ON_DISK_READ,
			PlayerSupportState.SUPPORTED,
			'Synthetic NBT and stat snapshots are available from the demo fixture.'
		),
		capability(
			PlayerCapability.SKIN_PROXY,
			PlayerSupportState.SUPPORTED,
			'Bundled local skin assets are served through the demo RPC only.'
		),
		capability(
			PlayerCapability.BRIDGE_VITALS,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge vitals remain a product decision and are not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_INVENTORY,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge inventory remains a product decision and is not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_GROUPS,
			PlayerSupportState.UNSUPPORTED,
			'No group bridge is available for this server.'
		),
		capability(
			PlayerCapability.BRIDGE_MUTE,
			PlayerSupportState.UNSUPPORTED,
			'No mute bridge is available for this server.'
		),
		capability(
			PlayerCapability.BEDROCK_XUID,
			PlayerSupportState.UNSUPPORTED,
			'Bedrock identities are not modeled by the Java demo fleet.'
		)
	],
	[DEMO_SERVER_PAPER_ID]: [
		capability(
			PlayerCapability.MANAGEMENT_PROTOCOL,
			PlayerSupportState.DEGRADED,
			'The joiner is stopped in this demo, so fresh protocol observations are unavailable.'
		),
		capability(
			PlayerCapability.RCON_EXEC,
			PlayerSupportState.DEGRADED,
			'RCON is only usable while the server is running.'
		),
		capability(
			PlayerCapability.ON_DISK_READ,
			PlayerSupportState.SUPPORTED,
			'Synthetic snapshots are available even while the server is stopped.'
		),
		capability(
			PlayerCapability.SKIN_PROXY,
			PlayerSupportState.SUPPORTED,
			'Bundled local skin assets are served through the demo RPC only.'
		),
		capability(
			PlayerCapability.BRIDGE_VITALS,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge vitals remain a product decision and are not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_INVENTORY,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge inventory remains a product decision and is not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_GROUPS,
			PlayerSupportState.UNSUPPORTED,
			'No group bridge is available for this server.'
		),
		capability(
			PlayerCapability.BRIDGE_MUTE,
			PlayerSupportState.UNSUPPORTED,
			'No mute bridge is available for this server.'
		),
		capability(
			PlayerCapability.BEDROCK_XUID,
			PlayerSupportState.UNSUPPORTED,
			'Bedrock identities are not modeled by the Java demo fleet.'
		)
	],
	[DEMO_SERVER_MODDED_ID]: [
		capability(
			PlayerCapability.MANAGEMENT_PROTOCOL,
			PlayerSupportState.DEGRADED,
			'The modded joiner is stopped in this demo.'
		),
		capability(
			PlayerCapability.RCON_EXEC,
			PlayerSupportState.DEGRADED,
			'RCON is only usable while the server is running.'
		),
		capability(
			PlayerCapability.ON_DISK_READ,
			PlayerSupportState.SUPPORTED,
			'Synthetic snapshots are available even while the server is stopped.'
		),
		capability(
			PlayerCapability.SKIN_PROXY,
			PlayerSupportState.SUPPORTED,
			'Bundled local skin assets are served through the demo RPC only.'
		),
		capability(
			PlayerCapability.BRIDGE_VITALS,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge vitals remain a product decision and are not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_INVENTORY,
			PlayerSupportState.DECISION_PENDING,
			'Plugin bridge inventory remains a product decision and is not enabled in this demo.'
		),
		capability(
			PlayerCapability.BRIDGE_GROUPS,
			PlayerSupportState.UNSUPPORTED,
			'No group bridge is available for this server.'
		),
		capability(
			PlayerCapability.BRIDGE_MUTE,
			PlayerSupportState.UNSUPPORTED,
			'No mute bridge is available for this server.'
		),
		capability(
			PlayerCapability.BEDROCK_XUID,
			PlayerSupportState.UNSUPPORTED,
			'Bedrock identities are not modeled by the Java demo fleet.'
		)
	]
};

const GLOBAL_CAPABILITIES = CAPABILITIES_BY_SERVER[DEMO_SERVER_VANILLA_ID];

const SEEDS: PlayerSeed[] = [
	{
		identityKey: 'demo_ada',
		name: 'demo_ada',
		uuid: 'dbcd9d75-8a9c-3fb3-a2e1-1cb4169c407c',
		serverId: DEMO_SERVER_VANILLA_ID,
		presence: PlayerPresence.RECENTLY_SEEN,
		firstSeenOffsetMs: -30 * 24 * HOUR,
		lastSeenOffsetMs: -15 * MINUTE,
		whitelisted: true,
		operator: false,
		banned: false,
		xpLevel: 27,
		playHours: '18.6',
		deaths: 4,
		mobsKilled: 219,
		advancements: 52,
		aliases: [
			{ name: 'demo_ada', offsetMs: -15 * MINUTE },
			{ name: 'ada_demo', offsetMs: -12 * 24 * HOUR, source: PlayerDataSource.PANEL_DB }
		],
		sessions: [
			{ joinedOffsetMs: -3 * HOUR, leftOffsetMs: -2 * HOUR, source: 'presence' },
			{
				joinedOffsetMs: -90 * MINUTE,
				leftOffsetMs: -15 * MINUTE,
				source: 'presence',
				estimate: true
			}
		],
		history: [
			{
				id: 'demo-history-ada-allowlist',
				action: 'allowlist_add',
				offsetMs: -2 * HOUR,
				reason: 'Synthetic demo allowlist seed',
				requestId: 'demo-request-ada-allowlist'
			}
		]
	},
	{
		identityKey: 'demo_bren',
		name: 'demo_bren',
		uuid: '3d02db4a-5081-37df-bb39-6ce9702c3922',
		serverId: DEMO_SERVER_VANILLA_ID,
		presence: PlayerPresence.OFFLINE,
		firstSeenOffsetMs: -45 * 24 * HOUR,
		lastSeenOffsetMs: -3 * HOUR,
		whitelisted: false,
		operator: false,
		banned: true,
		banReason: 'Synthetic demo: repeated block griefing',
		xpLevel: 8,
		playHours: '4.2',
		deaths: 17,
		mobsKilled: 31,
		advancements: 11,
		aliases: [{ name: 'demo_bren', offsetMs: -3 * HOUR }],
		sessions: [{ joinedOffsetMs: -4 * HOUR, leftOffsetMs: -3 * HOUR, source: 'presence' }],
		history: [
			{
				id: 'demo-history-bren-ban',
				action: 'ban',
				offsetMs: -3 * HOUR,
				reason: 'Synthetic demo: repeated block griefing',
				requestId: 'demo-request-bren-ban'
			}
		]
	},
	{
		identityKey: 'demo_alex',
		name: 'Alex',
		uuid: '36532b5e-c442-3dbb-a24c-c7e55d0f979a',
		serverId: DEMO_SERVER_VANILLA_ID,
		presence: PlayerPresence.ONLINE,
		firstSeenOffsetMs: -21 * 24 * HOUR,
		lastSeenOffsetMs: -2 * MINUTE,
		whitelisted: true,
		operator: false,
		banned: false,
		xpLevel: 34,
		playHours: '26.8',
		deaths: 2,
		mobsKilled: 384,
		advancements: 67,
		aliases: [
			{ name: 'Alex', offsetMs: -30 * MINUTE },
			{ name: 'alex_builds', offsetMs: -7 * 24 * HOUR, source: PlayerDataSource.PANEL_DB }
		],
		sessions: [{ joinedOffsetMs: -30 * MINUTE, source: 'presence' }],
		history: [
			{
				id: 'demo-history-alex-allowlist',
				action: 'allowlist_add',
				offsetMs: -6 * 24 * HOUR,
				reason: 'Synthetic demo allowlist seed',
				requestId: 'demo-request-alex-allowlist'
			}
		]
	},
	{
		identityKey: 'demo_river',
		name: 'River',
		uuid: 'a19b8a16-394a-3aac-ae8b-49747406c1a1',
		serverId: DEMO_SERVER_VANILLA_ID,
		presence: PlayerPresence.ONLINE,
		firstSeenOffsetMs: -60 * 24 * HOUR,
		lastSeenOffsetMs: -1 * MINUTE,
		whitelisted: true,
		operator: true,
		banned: false,
		xpLevel: 42,
		playHours: '61.3',
		deaths: 1,
		mobsKilled: 702,
		advancements: 89,
		aliases: [
			{ name: 'River', offsetMs: -29 * MINUTE },
			{ name: 'river_demo', offsetMs: -30 * 24 * HOUR, source: PlayerDataSource.PANEL_DB }
		],
		sessions: [{ joinedOffsetMs: -29 * MINUTE, source: 'presence' }],
		history: [
			{
				id: 'demo-history-river-op',
				action: 'op',
				offsetMs: -20 * 24 * HOUR,
				reason: 'Synthetic demo operator seed',
				requestId: 'demo-request-river-op'
			}
		]
	},
	{
		identityKey: 'demo_sam',
		name: 'Sam',
		uuid: 'f532bcd7-7c7f-3a67-b540-4530d9614222',
		serverId: DEMO_SERVER_VANILLA_ID,
		presence: PlayerPresence.ONLINE,
		firstSeenOffsetMs: -14 * 24 * HOUR,
		lastSeenOffsetMs: -3 * MINUTE,
		whitelisted: true,
		operator: false,
		banned: false,
		xpLevel: 19,
		playHours: '9.7',
		deaths: 6,
		mobsKilled: 148,
		advancements: 34,
		aliases: [{ name: 'Sam', offsetMs: -28 * MINUTE }],
		sessions: [{ joinedOffsetMs: -28 * MINUTE, source: 'presence' }],
		history: []
	}
];

function createRecord(seed: PlayerSeed): DemoPlayerRecord {
	const serverName = DEMO_PLAYER_SERVER_NAMES[seed.serverId] ?? seed.serverId;
	const presenceObservation = observation(seed.lastSeenOffsetMs, `server:${seed.serverId}`);
	const ref = create(PlayerRefSchema, {
		identityKey: seed.identityKey,
		name: seed.name,
		uuid: seed.uuid,
		xuid: '',
		offlineUuid: true
	});
	const aliases: PlayerAlias[] = (
		seed.aliases ?? [{ name: seed.name, offsetMs: seed.lastSeenOffsetMs }]
	).map((alias) =>
		create(PlayerAliasSchema, {
			name: alias.name,
			observedAt: at(alias.offsetMs),
			sourceServerId: alias.serverId ?? seed.serverId,
			source: alias.source ?? PlayerDataSource.PRESENCE
		})
	);
	const sessions = (seed.sessions ?? []).map((session) =>
		create(PlayerSessionSchema, {
			identityKey: seed.identityKey,
			serverId: session.serverId ?? seed.serverId,
			joinedAt: at(session.joinedOffsetMs),
			leftAt: session.leftOffsetMs === undefined ? undefined : at(session.leftOffsetMs),
			source: session.source ?? 'presence',
			estimate: session.estimate ?? false
		})
	);
	const accessStates = [
		create(PlayerAccessStateSchema, {
			serverId: seed.serverId,
			whitelisted: seed.whitelisted,
			operator: seed.operator,
			opLevel: seed.operator ? 4 : 0,
			banned: seed.banned,
			banReason: seed.banReason ?? '',
			mute: false,
			observation: presenceObservation
		})
	];
	const history = (seed.history ?? []).map((entry) =>
		create(PlayerHistoryEntrySchema, {
			id: entry.id,
			action: entry.action,
			actorName: entry.actorName ?? 'demo_operator',
			serverId: entry.serverId ?? seed.serverId,
			reason: entry.reason ?? '',
			occurredAt: at(entry.offsetMs),
			requestId: entry.requestId ?? '',
			undone: entry.undone ?? false
		})
	);

	const character: PlayerField[] = [
		field('health', '20', 'HP', seed.lastSeenOffsetMs),
		field('food', '20', '', seed.lastSeenOffsetMs),
		field('xp level', String(seed.xpLevel), '', seed.lastSeenOffsetMs),
		field(
			'dimension',
			'minecraft:overworld',
			'',
			seed.lastSeenOffsetMs,
			PlayerDataSource.ON_DISK_JSON
		),
		field('game mode', 'survival', '', seed.lastSeenOffsetMs)
	];
	const progress: PlayerField[] = [
		field('play time', seed.playHours, 'hours', seed.lastSeenOffsetMs),
		field('deaths', String(seed.deaths), '', seed.lastSeenOffsetMs),
		field('mobs killed', String(seed.mobsKilled), '', seed.lastSeenOffsetMs),
		field('advancements', String(seed.advancements), 'completed', seed.lastSeenOffsetMs)
	];
	const advancements = advancementFields(seed);
	const access: PlayerField[] = [
		field(
			'whitelisted',
			seed.whitelisted ? 'yes' : 'no',
			'',
			seed.lastSeenOffsetMs,
			PlayerDataSource.PANEL_DB
		),
		field(
			'operator',
			seed.operator ? 'yes' : 'no',
			'',
			seed.lastSeenOffsetMs,
			PlayerDataSource.PANEL_DB
		),
		field(
			'op level',
			seed.operator ? '4' : '0',
			'',
			seed.lastSeenOffsetMs,
			PlayerDataSource.PANEL_DB
		),
		field(
			'ban',
			seed.banned ? (seed.banReason ?? 'banned') : 'none',
			'',
			seed.lastSeenOffsetMs,
			PlayerDataSource.PANEL_DB
		),
		field('mute', 'no', '', seed.lastSeenOffsetMs, PlayerDataSource.PANEL_DB)
	];

	const summary = create(PlayerSummarySchema, {
		ref,
		serverId: seed.serverId,
		serverName,
		presence: seed.presence,
		presenceObservation,
		aliases,
		whitelisted: seed.whitelisted,
		operator: seed.operator,
		banned: seed.banned,
		lastSeen: at(seed.lastSeenOffsetMs),
		skinRef: `demo-skin-${seed.identityKey}`,
		skinAvailable: true,
		accessBand: seed.banned
			? 'Banned'
			: seed.operator
				? 'Operator'
				: seed.whitelisted
					? 'Allowlisted'
					: 'No restriction'
	});
	const detail = create(PlayerDetailSchema, {
		ref,
		aliases,
		presence: seed.presence,
		presenceObservation,
		primaryServerId: seed.serverId,
		firstSeen: at(seed.firstSeenOffsetMs),
		lastSeen: at(seed.lastSeenOffsetMs),
		character,
		progress,
		access,
		capabilities: CAPABILITIES_BY_SERVER[seed.serverId] ?? [],
		nameHistoryNote: 'Synthetic public-demo aliases only; no external name history was queried.'
	});

	return {
		ref,
		serverId: seed.serverId,
		serverName,
		summary,
		detail,
		advancements,
		sessions,
		accessStates,
		history
	};
}

export interface DemoPlayerDirectory {
	readonly records: readonly DemoPlayerRecord[];
	findByIdentityKey(identityKey: string): DemoPlayerRecord | undefined;
	findByNameOrUuid(query: string): DemoPlayerRecord | undefined;
	capabilitiesFor(serverId: string): PlayerCapabilityStatus[] | undefined;
	globalCapabilities(): PlayerCapabilityStatus[];
}

/** Build a fresh directory; no record or message is shared between calls. */
export function createDemoPlayerDirectory(): DemoPlayerDirectory {
	const records = SEEDS.map(createRecord);
	const byIdentityKey = new Map(records.map((record) => [record.ref.identityKey, record]));
	const normalized = (value: string) => value.trim().toLowerCase();
	const dashless = (value: string) => value.replace(/-/g, '');
	return {
		records,
		findByIdentityKey(identityKey) {
			return byIdentityKey.get(identityKey.trim());
		},
		findByNameOrUuid(query) {
			const value = normalized(query);
			if (!value) return undefined;
			return records.find((record) => {
				const ref = record.ref;
				return (
					normalized(ref.name) === value ||
					normalized(ref.identityKey) === value ||
					normalized(ref.uuid) === value ||
					dashless(normalized(ref.uuid)) === dashless(value)
				);
			});
		},
		capabilitiesFor(serverId) {
			return CAPABILITIES_BY_SERVER[serverId];
		},
		globalCapabilities() {
			return GLOBAL_CAPABILITIES;
		}
	};
}
