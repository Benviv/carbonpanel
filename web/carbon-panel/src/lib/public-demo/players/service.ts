// SPDX-License-Identifier: MPL-2.0
// Read-only PlayerService adapter for the public demo. Every read is derived
// from the deterministic player directory and, for presence, the registered
// fleet's current player sample. Mutating player procedures are mounted as
// explicit FailedPrecondition refusals so the UI shows one bounded demo sentence
// instead of Connect's generic Unimplemented text.

import { clone, create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, type ServiceImpl } from '@connectrpc/connect';
import { ServerStatus } from '../../proto/carbonpanel/v1/common_pb';
import {
	GetPlayerDeepDataResponseSchema,
	GetPlayerResponseSchema,
	GetPlayerSkinResponseSchema,
	ListPlayerAccessResponseSchema,
	ListPlayerCapabilitiesResponseSchema,
	ListPlayerHistoryResponseSchema,
	ListPlayerSessionsResponseSchema,
	ListPlayersResponseSchema,
	LookupPlayerResponseSchema,
	PlayerAccessStateSchema,
	PlayerCapabilityStatusSchema,
	PlayerDataSource,
	PlayerDetailSchema,
	PlayerFieldSchema,
	PlayerHistoryEntrySchema,
	PlayerLookupStatus,
	PlayerObservationSchema,
	PlayerPresence,
	PlayerService,
	PlayerSessionSchema,
	PlayerSkinAssetSchema,
	PlayerSummarySchema,
	type BanPlayerRequest,
	type BanPlayerResponse,
	type BulkPlayerActionRequest,
	type BulkPlayerActionResponse,
	type GetPlayerDeepDataRequest,
	type GetPlayerDeepDataResponse,
	type GetPlayerRequest,
	type GetPlayerResponse,
	type GetPlayerSkinRequest,
	type GetPlayerSkinResponse,
	type KickPlayerRequest,
	type KickPlayerResponse,
	type ListPlayerAccessRequest,
	type ListPlayerAccessResponse,
	type ListPlayerCapabilitiesRequest,
	type ListPlayerCapabilitiesResponse,
	type ListPlayerHistoryRequest,
	type ListPlayerHistoryResponse,
	type ListPlayerSessionsRequest,
	type ListPlayerSessionsResponse,
	type ListPlayersRequest,
	type ListPlayersResponse,
	type LookupPlayerRequest,
	type LookupPlayerResponse,
	type PardonPlayerRequest,
	type PardonPlayerResponse,
	type PlayerCapabilityStatus,
	type PlayerField,
	type PlayerSummary,
	type RefreshPlayerSkinRequest,
	type RefreshPlayerSkinResponse,
	type SetOperatorRequest,
	type SetOperatorResponse,
	type SetWhitelistEntryRequest,
	type SetWhitelistEntryResponse,
	type UndoPlayerActionRequest,
	type UndoPlayerActionResponse
} from '../../proto/carbonpanel/v1/player_pb';
import type { DemoFleet } from '../fleet/types';
import {
	createDemoPlayerDirectory,
	type DemoPlayerDirectory,
	type DemoPlayerRecord
} from './fixtures';
import { demoPlayerSkin, type DemoSkinKind } from './skins';

type FleetLookup = () => DemoFleet | undefined;

export interface DemoPlayerService {
	lookupPlayer(request: LookupPlayerRequest): LookupPlayerResponse;
	listPlayers(request: ListPlayersRequest): ListPlayersResponse;
	getPlayer(request: GetPlayerRequest): GetPlayerResponse;
	listPlayerSessions(request: ListPlayerSessionsRequest): ListPlayerSessionsResponse;
	listPlayerAccess(request: ListPlayerAccessRequest): ListPlayerAccessResponse;
	listPlayerHistory(request: ListPlayerHistoryRequest): ListPlayerHistoryResponse;
	listPlayerCapabilities(request: ListPlayerCapabilitiesRequest): ListPlayerCapabilitiesResponse;
	getPlayerSkin(request: GetPlayerSkinRequest): GetPlayerSkinResponse;
	getPlayerDeepData(request: GetPlayerDeepDataRequest): GetPlayerDeepDataResponse;
	kickPlayer(request: KickPlayerRequest): KickPlayerResponse;
	banPlayer(request: BanPlayerRequest): BanPlayerResponse;
	pardonPlayer(request: PardonPlayerRequest): PardonPlayerResponse;
	setOperator(request: SetOperatorRequest): SetOperatorResponse;
	setWhitelistEntry(request: SetWhitelistEntryRequest): SetWhitelistEntryResponse;
	bulkPlayerAction(request: BulkPlayerActionRequest): BulkPlayerActionResponse;
	undoPlayerAction(request: UndoPlayerActionRequest): UndoPlayerActionResponse;
	refreshPlayerSkin(request: RefreshPlayerSkinRequest): RefreshPlayerSkinResponse;
}

function notFound(message: string): ConnectError {
	return new ConnectError(message, Code.NotFound);
}

// The demo has no game server or moderation journal to write to. Refuse each
// mutation with one bounded sentence that names the consequence, so the inline
// error and toast stay specific instead of falling back to Connect's generic
// Unimplemented copy. No handler reads or mutates demo state.
function playerMutationRefusal(message: string): never {
	throw new ConnectError(message, Code.FailedPrecondition);
}

function presenceRank(presence: PlayerPresence): number {
	switch (presence) {
		case PlayerPresence.ONLINE:
			return 0;
		case PlayerPresence.RECENTLY_SEEN:
			return 1;
		case PlayerPresence.OFFLINE:
			return 2;
		case PlayerPresence.UNOBSERVED:
			return 3;
		default:
			return 4;
	}
}

function accessRank(record: DemoPlayerRecord): number {
	if (record.summary.banned) return 3;
	if (record.summary.operator) return 2;
	if (record.summary.whitelisted) return 1;
	return 0;
}

function matchesState(presence: PlayerPresence, filter: string): boolean {
	switch (filter.trim().toLowerCase()) {
		case '':
		case 'all':
			return true;
		case 'online':
			return presence === PlayerPresence.ONLINE;
		case 'offline':
			return presence === PlayerPresence.OFFLINE;
		case 'recent':
			return presence === PlayerPresence.RECENTLY_SEEN;
		case 'unobserved':
			return presence === PlayerPresence.UNOBSERVED;
		default:
			return true;
	}
}

function matchesAccess(record: DemoPlayerRecord, filter: string): boolean {
	switch (filter.trim().toLowerCase()) {
		case '':
		case 'all':
			return true;
		case 'operator':
			return record.summary.operator;
		case 'whitelisted':
			return record.summary.whitelisted;
		case 'banned':
			return record.summary.banned;
		default:
			return true;
	}
}

function matchesQuery(record: DemoPlayerRecord, query: string): boolean {
	const needle = query.trim().toLowerCase();
	if (!needle) return true;
	const haystack = [
		record.ref.name,
		record.ref.identityKey,
		record.ref.uuid,
		record.ref.uuid.replace(/-/g, ''),
		record.ref.xuid,
		record.serverId,
		record.serverName,
		...record.summary.aliases.map((alias) => alias.name)
	]
		.join(' ')
		.toLowerCase();
	return haystack.includes(needle) || haystack.includes(needle.replace(/-/g, ''));
}

function skinKind(kind: string): DemoSkinKind {
	switch (kind.trim().toLowerCase()) {
		case 'face':
			return 'face';
		case 'skin':
			return 'skin';
		case 'portrait':
			return 'portrait';
		case 'cape':
			return 'cape';
		default:
			throw new ConnectError(
				'skin kind must be one of face, skin, portrait or cape',
				Code.InvalidArgument
			);
	}
}

interface SortableRow {
	record: DemoPlayerRecord;
	summary: PlayerSummary;
}

function primarySort(left: SortableRow, right: SortableRow, sortBy: string): number {
	switch (sortBy) {
		case 'server':
			return (left.record.serverName || left.record.serverId)
				.toLowerCase()
				.localeCompare((right.record.serverName || right.record.serverId).toLowerCase());
		case 'presence':
			return presenceRank(left.summary.presence) - presenceRank(right.summary.presence);
		case 'lastSeen':
			return (
				Number(left.summary.lastSeen?.seconds ?? 0) - Number(right.summary.lastSeen?.seconds ?? 0)
			);
		case 'access':
			return accessRank(left.record) - accessRank(right.record);
		case 'name':
		default:
			return left.record.ref.name.toLowerCase().localeCompare(right.record.ref.name.toLowerCase());
	}
}

/**
 * Build one read-only player service. `findFleet` is read on every call so the
 * adapter sees the runtime's fleet even when registration order changes.
 */
export function createDemoPlayerService(
	findFleet: FleetLookup = () => undefined
): DemoPlayerService {
	const directory: DemoPlayerDirectory = createDemoPlayerDirectory();

	function presenceFor(record: DemoPlayerRecord): PlayerPresence {
		const fleet = findFleet();
		if (!fleet) return record.summary.presence;
		const server = fleet.state.server(record.serverId);
		if (!server) return record.summary.presence;
		if (server.status === ServerStatus.RUNNING && server.playerSample.includes(record.ref.name)) {
			return PlayerPresence.ONLINE;
		}
		if (record.summary.presence === PlayerPresence.ONLINE) {
			return PlayerPresence.RECENTLY_SEEN;
		}
		return record.summary.presence;
	}

	function summaryFor(record: DemoPlayerRecord): PlayerSummary {
		const summary = clone(PlayerSummarySchema, record.summary);
		summary.presence = presenceFor(record);
		return summary;
	}

	function detailFor(record: DemoPlayerRecord) {
		const detail = clone(PlayerDetailSchema, record.detail);
		detail.presence = presenceFor(record);
		return detail;
	}

	function skinAsset(record: DemoPlayerRecord, kind: DemoSkinKind) {
		const data = demoPlayerSkin(record.ref.identityKey, kind);
		if (!data) throw notFound('skin not found');
		return create(PlayerSkinAssetSchema, {
			data,
			contentType: 'image/png',
			fromCache: true,
			observation: record.summary.presenceObservation
				? clone(PlayerObservationSchema, record.summary.presenceObservation)
				: undefined
		});
	}

	function requireIdentity(identityKey: string): DemoPlayerRecord {
		if (!identityKey.trim()) {
			throw new ConnectError('identity_key is required', Code.InvalidArgument);
		}
		const record = directory.findByIdentityKey(identityKey);
		if (!record) throw notFound('player not found');
		return record;
	}

	return {
		lookupPlayer(request: LookupPlayerRequest) {
			const query = request.query.trim();
			if (!query) {
				throw new ConnectError('query is required', Code.InvalidArgument);
			}
			const record = directory.findByNameOrUuid(query);
			if (!record) {
				return create(LookupPlayerResponseSchema, {
					status: PlayerLookupStatus.NOT_FOUND,
					note: 'No demo player matches that exact username or UUID.'
				});
			}
			const observation = record.summary.presenceObservation
				? clone(PlayerObservationSchema, record.summary.presenceObservation)
				: undefined;
			if (observation) {
				observation.source = PlayerDataSource.PANEL_DB;
				observation.applicability = 'public-demo player directory';
			}
			return create(LookupPlayerResponseSchema, {
				status: PlayerLookupStatus.FOUND,
				name: record.ref.name,
				uuid: record.ref.uuid,
				observation,
				note: 'Synthetic public-demo identity; no external provider was queried.',
				skin: request.includeSkin ? skinAsset(record, 'portrait') : undefined,
				observedIdentityKey: record.ref.identityKey
			});
		},

		listPlayers(request: ListPlayersRequest) {
			const rows = directory.records
				.filter((record) => {
					if (request.serverId && record.serverId !== request.serverId) return false;
					const presence = presenceFor(record);
					if (!matchesState(presence, request.stateFilter)) return false;
					if (!matchesAccess(record, request.accessFilter)) return false;
					return matchesQuery(record, request.query);
				})
				.map((record) => ({ record, summary: summaryFor(record) }));

			const sortBy = request.sortBy.trim();
			rows.sort((left, right) => {
				const primary = primarySort(left, right, sortBy);
				const ordered =
					primary === 0
						? left.record.ref.identityKey.localeCompare(right.record.ref.identityKey)
						: primary;
				return request.sortDescending ? -ordered : ordered;
			});

			const limited = request.limit > 0 ? rows.slice(0, request.limit) : rows;
			return create(ListPlayersResponseSchema, {
				players: limited.map((row) => row.summary),
				sourceDetail: 'Synthetic public-demo player directory.'
			});
		},

		getPlayer(request: GetPlayerRequest) {
			const record = requireIdentity(request.identityKey);
			if (request.serverId && request.serverId !== record.serverId) {
				throw notFound('player not found on that server');
			}
			return create(GetPlayerResponseSchema, { detail: detailFor(record) });
		},

		listPlayerSessions(request: ListPlayerSessionsRequest) {
			const record = requireIdentity(request.identityKey);
			const presence = presenceFor(record);
			const sessions = record.sessions
				.filter((session) => !request.serverId || session.serverId === request.serverId)
				.map((session) => {
					const copy = clone(PlayerSessionSchema, session);
					if (presence !== PlayerPresence.ONLINE && !copy.leftAt && record.summary.lastSeen) {
						copy.leftAt = clone(TimestampSchema, record.summary.lastSeen);
					}
					return copy;
				});
			return create(ListPlayerSessionsResponseSchema, { sessions });
		},

		listPlayerAccess(request: ListPlayerAccessRequest) {
			const record = requireIdentity(request.identityKey);
			const states = record.accessStates
				.filter((state) => !request.serverId || state.serverId === request.serverId)
				.map((state) => clone(PlayerAccessStateSchema, state));
			return create(ListPlayerAccessResponseSchema, { states });
		},

		listPlayerHistory(request: ListPlayerHistoryRequest) {
			const record = requireIdentity(request.identityKey);
			const entries = record.history
				.filter((entry) => !request.serverId || entry.serverId === request.serverId)
				.map((entry) => clone(PlayerHistoryEntrySchema, entry))
				.sort(
					(left, right) =>
						Number(right.occurredAt?.seconds ?? 0) - Number(left.occurredAt?.seconds ?? 0)
				);
			const limited = request.limit > 0 ? entries.slice(0, request.limit) : entries;
			return create(ListPlayerHistoryResponseSchema, { entries: limited });
		},

		listPlayerCapabilities(request: ListPlayerCapabilitiesRequest) {
			if (!request.serverId) {
				return create(ListPlayerCapabilitiesResponseSchema, {
					capabilities: directory
						.globalCapabilities()
						.map((entry: PlayerCapabilityStatus) => clone(PlayerCapabilityStatusSchema, entry))
				});
			}
			const capabilities = directory.capabilitiesFor(request.serverId);
			if (!capabilities) throw notFound('server not found');
			return create(ListPlayerCapabilitiesResponseSchema, {
				capabilities: capabilities.map((entry) => clone(PlayerCapabilityStatusSchema, entry))
			});
		},

		getPlayerSkin(request: GetPlayerSkinRequest) {
			const record = requireIdentity(request.identityKey);
			if (request.serverId && request.serverId !== record.serverId) {
				throw notFound('player not found on that server');
			}
			if (request.skinRef && request.skinRef !== record.summary.skinRef) {
				throw notFound('skin reference not found');
			}
			return create(GetPlayerSkinResponseSchema, {
				asset: skinAsset(record, skinKind(request.kind))
			});
		},

		getPlayerDeepData(request: GetPlayerDeepDataRequest) {
			const record = requireIdentity(request.identityKey);
			if (request.serverId && request.serverId !== record.serverId) {
				throw notFound('player not found on that server');
			}
			const kind = request.kind.trim().toLowerCase();
			let fields: PlayerField[];
			switch (kind) {
				case 'stats':
				case 'progress':
					fields = record.detail.progress;
					break;
				case 'advancements':
					fields = record.advancements;
					break;
				case 'character':
					fields = record.detail.character;
					break;
				default:
					throw new ConnectError(
						'kind must be one of stats, advancements or character',
						Code.InvalidArgument
					);
			}
			return create(GetPlayerDeepDataResponseSchema, {
				fields: fields.map((entry) => clone(PlayerFieldSchema, entry)),
				snapshotNote: 'Read-only synthetic public-demo snapshot.'
			});
		},

		kickPlayer(_request: KickPlayerRequest) {
			return playerMutationRefusal(
				'Kicking players is unavailable in the public demo; no player was changed.'
			);
		},

		banPlayer(_request: BanPlayerRequest) {
			return playerMutationRefusal(
				'Banning players is unavailable in the public demo; no ban was recorded.'
			);
		},

		pardonPlayer(_request: PardonPlayerRequest) {
			return playerMutationRefusal(
				'Pardoning players is unavailable in the public demo; no ban was lifted.'
			);
		},

		setOperator(_request: SetOperatorRequest) {
			return playerMutationRefusal(
				'Changing operator status is unavailable in the public demo; no permission was changed.'
			);
		},

		setWhitelistEntry(_request: SetWhitelistEntryRequest) {
			return playerMutationRefusal(
				'Changing the allowlist is unavailable in the public demo; no allowlist entry was changed.'
			);
		},

		bulkPlayerAction(_request: BulkPlayerActionRequest) {
			return playerMutationRefusal(
				'Bulk player actions are unavailable in the public demo; no player was changed.'
			);
		},

		undoPlayerAction(_request: UndoPlayerActionRequest) {
			return playerMutationRefusal(
				'Undoing player actions is unavailable in the public demo; nothing was changed.'
			);
		},

		refreshPlayerSkin(_request: RefreshPlayerSkinRequest) {
			return playerMutationRefusal(
				'Refreshing player skins is unavailable in the public demo; no external profile was contacted.'
			);
		}
	} satisfies DemoPlayerService & Partial<ServiceImpl<typeof PlayerService>>;
}
