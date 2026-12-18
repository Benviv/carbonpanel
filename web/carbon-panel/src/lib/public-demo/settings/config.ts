// SPDX-License-Identifier: MPL-2.0

import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import {
	ConfigApplyWindow,
	type DiscardUpdateBatchRequest,
	DiscardUpdateBatchResponseSchema,
	type GetGlobalSettingsRequest,
	GetGlobalSettingsResponseSchema,
	type GetServerConfigRequest,
	GetServerConfigResponseSchema,
	type GetUpdateBatchRequest,
	type SyncGlobalSettingsToServersRequest,
	SyncGlobalSettingsToServersResponseSchema,
	type UpdateGlobalSettingsRequest,
	UpdateGlobalSettingsResponseSchema,
	type UpdateServerConfigRequest,
	UpdateServerConfigResponseSchema,
	type ValidateProviderKeyRequest,
	ValidateProviderKeyResponseSchema
} from '$lib/proto/carbonpanel/v1/config_pb';
import {
	StageServerRuntimeUpdateResponseSchema,
	type ServerRuntimePatch,
	type StageServerRuntimeUpdateRequest
} from '$lib/proto/carbonpanel/v1/server_pb';
import {
	batchToResponse,
	cloneConfigCategories,
	ensureDemoServerSettings,
	type DemoRuntimePatch,
	type DemoSettingsSessionState,
	type DemoUpdateBatch,
	type DemoUpdateBatchItem
} from './state';

function normalizeWindow(
	window: ConfigApplyWindow,
	applyAtUnix: bigint,
	idleMinutes: number
): { window: ConfigApplyWindow; applyAtUnix: bigint; idleMinutes: number } {
	if (window === ConfigApplyWindow.AT_TIME) {
		if (applyAtUnix <= 0n) {
			throw new ConnectError('apply time is required', Code.InvalidArgument);
		}
		return { window: ConfigApplyWindow.AT_TIME, applyAtUnix, idleMinutes: 0 };
	}
	if (window === ConfigApplyWindow.IDLE) {
		if (idleMinutes <= 0) {
			throw new ConnectError('idle minutes must be positive', Code.InvalidArgument);
		}
		return { window: ConfigApplyWindow.IDLE, applyAtUnix: 0n, idleMinutes };
	}
	return { window: ConfigApplyWindow.NEXT_RESTART, applyAtUnix: 0n, idleMinutes: 0 };
}

/**
 * Runtime patches are only accepted on the next restart in this version. Timed
 * and idle requests are refused instead of being retargeted to a window the
 * caller did not review, and a next-restart request cannot smuggle a timer.
 */
function normalizeRuntimeWindow(
	window: ConfigApplyWindow,
	applyAtUnix: bigint,
	idleMinutes: number
): ConfigApplyWindow {
	if (window === ConfigApplyWindow.NEXT_RESTART || window === ConfigApplyWindow.UNSPECIFIED) {
		if (applyAtUnix !== 0n || idleMinutes !== 0) {
			throw new ConnectError(
				'next-restart runtime changes do not take an apply time or idle minutes',
				Code.InvalidArgument
			);
		}
		return ConfigApplyWindow.NEXT_RESTART;
	}
	throw new ConnectError(
		'runtime changes can only wait for the next restart; timed and idle windows are not supported',
		Code.InvalidArgument
	);
}

function unsupportedRuntimeField(patch: ServerRuntimePatch): string | undefined {
	if (patch.name !== undefined) return 'name';
	if (patch.mcVersion !== undefined) return 'Minecraft version';
	if (patch.modLoader !== undefined) return 'mod loader';
	if (patch.loaderVersion !== undefined) return 'loader version';
	if (patch.dockerImage !== undefined) return 'Docker image';
	return undefined;
}

/**
 * Keep only fields the demo can apply and read back from the fleet model. An
 * unsupported or empty patch must not be acknowledged as staged.
 */
function runtimePatchFromRequest(
	patch: ServerRuntimePatch | undefined
): Required<DemoRuntimePatch> {
	if (!patch) {
		throw new ConnectError('runtime patch is empty', Code.InvalidArgument);
	}
	const unsupported = unsupportedRuntimeField(patch);
	if (unsupported) {
		throw new ConnectError(
			`staging ${unsupported} changes is not available in the public demo`,
			Code.Unimplemented
		);
	}
	if (patch.memory === undefined) {
		throw new ConnectError(
			'runtime patch is empty; a memory change is required',
			Code.InvalidArgument
		);
	}
	// The generated field is an int32, but a direct caller can pass a number
	// the wire never would. Reject it here so no later BigInt conversion throws
	// an untyped RangeError.
	if (!Number.isInteger(patch.memory) || patch.memory <= 0) {
		throw new ConnectError('memory must be a positive whole number of MiB', Code.InvalidArgument);
	}
	return { memory: patch.memory };
}

function runtimeDiffSummary(patch: DemoRuntimePatch): string {
	return `runtime: memory ${patch.memory} MiB`;
}

/**
 * Admit a scheduled memory increase against the owning node, mirroring the
 * live ServerService: the delta over the current allocation must fit the node
 * limit already reported by ListNodes. A decrease or unchanged value is never
 * blocked. There is no fleet in a standalone settings session, so admission is
 * skipped rather than inventing capacity.
 */
function requireNodeMemoryCapacity(
	state: DemoSettingsSessionState,
	serverId: string,
	requestedMemory: number
): number | undefined {
	if (!state.nodeMemoryCapacity) return undefined;
	const capacity = state.nodeMemoryCapacity(serverId);
	if (!capacity) {
		throw new ConnectError(
			'cannot verify the owning node memory capacity for this server',
			Code.FailedPrecondition
		);
	}
	if (requestedMemory > capacity.currentMemoryMb) {
		const delta = BigInt(requestedMemory - capacity.currentMemoryMb);
		if (capacity.limitMb > 0n && capacity.allocatedMb + delta > capacity.limitMb) {
			throw new ConnectError(
				`node ${capacity.nodeName} lacks memory capacity (allocated ${capacity.allocatedMb} MB + requested ${delta} MB > limit ${capacity.limitMb} MB)`,
				Code.ResourceExhausted
			);
		}
	}
	return capacity.currentMemoryMb;
}

function ensureServerConfig(state: DemoSettingsSessionState, serverId: string) {
	if (!ensureDemoServerSettings(state, serverId)) {
		throw new ConnectError('server not found', Code.NotFound);
	}
	const config = state.serverConfigs.get(serverId);
	if (!config) {
		throw new ConnectError('server not found', Code.NotFound);
	}
	return config;
}

function configDiffSummary(updates: Record<string, string>): string {
	const keys = Object.keys(updates).sort();
	if (keys.length === 0) return 'config update';
	return `config: ${keys.join(', ')}`;
}

function sameWindow(
	batch: DemoUpdateBatch,
	window: ConfigApplyWindow,
	applyAtUnix: bigint,
	idleMinutes: number
): boolean {
	return (
		batch.window === window &&
		batch.applyAtUnix === applyAtUnix &&
		batch.idleMinutes === idleMinutes
	);
}

export function requireReviewedBatch(
	state: DemoSettingsSessionState,
	serverId: string,
	expectedBatchId: string,
	expectedRevision: bigint
): DemoUpdateBatch {
	const batch = state.batches.get(serverId);
	if (!batch) {
		throw new ConnectError(`no open update batch for server ${serverId}`, Code.FailedPrecondition);
	}
	if (batch.id !== expectedBatchId) {
		throw new ConnectError(
			`batch ${batch.id} is not the reviewed batch ${expectedBatchId}`,
			Code.FailedPrecondition
		);
	}
	if (batch.revision !== expectedRevision) {
		throw new ConnectError(
			`batch ${batch.id} changed since it was reviewed`,
			Code.FailedPrecondition
		);
	}
	return batch;
}

function requireBatchId(expectedBatchId: string): string {
	const id = expectedBatchId.trim();
	if (!id) {
		throw new ConnectError('a batch id is required', Code.FailedPrecondition);
	}
	return id;
}

/**
 * A publication refusal stays on the server until the operator responds to it:
 * discard the refused batch, stage another change for that server, or publish
 * successfully. Clear only this server's error so another server's refusal is
 * never hidden by an unrelated action.
 */
function clearBatchApplyError(state: DemoSettingsSessionState, serverId: string): void {
	if (state.lastBatchApplyError?.serverId === serverId) {
		state.lastBatchApplyError = undefined;
	}
}

// Provider API keys are secrets. The public demo has no provider egress and no
// persistent secret store, so an API-key save is refused before any value is
// written instead of falling through to the generic unknown-key error.
const PROVIDER_SECRET_CONFIG_KEYS = new Set(['cfApiKey', 'modrinthToken']);

function includesProviderSecret(updates: Record<string, string>): boolean {
	return Object.keys(updates).some((key) => PROVIDER_SECRET_CONFIG_KEYS.has(key));
}

function applyUpdatesToCategories(
	categories: ReturnType<typeof cloneConfigCategories>,
	updates: Record<string, string>
) {
	for (const [key, value] of Object.entries(updates)) {
		let found = false;
		for (const category of categories) {
			for (const property of category.properties) {
				if (property.key === key) {
					property.value = value;
					found = true;
				}
			}
		}
		if (!found) {
			throw new ConnectError(`unknown config key: ${key}`, Code.InvalidArgument);
		}
	}
}

function hasDiff(
	categories: ReturnType<typeof cloneConfigCategories>,
	updates: Record<string, string>
): boolean {
	for (const [key, value] of Object.entries(updates)) {
		for (const category of categories) {
			for (const property of category.properties) {
				if (property.key === key && property.value !== value) return true;
			}
		}
	}
	return false;
}

export function nextBatchId(state: DemoSettingsSessionState): string {
	const id = `batch-demo-${state.nextBatchSeq}`;
	state.nextBatchSeq += 1;
	return id;
}

export function nextItemId(state: DemoSettingsSessionState): string {
	const id = `staged-demo-${state.nextItemSeq}`;
	state.nextItemSeq += 1;
	return id;
}

function upsertConfigBatchItem(batch: DemoUpdateBatch, item: DemoUpdateBatchItem) {
	// A staged config diff is represented as one config item in the batch for demo simplicity.
	const existing = batch.items.find((i) => i.kind === 'config');
	if (existing) {
		existing.summary = item.summary;
		existing.action = item.action;
		return;
	}
	batch.items.push(item);
}

function upsertRuntimeBatchItem(batch: DemoUpdateBatch, item: DemoUpdateBatchItem) {
	// Runtime edits share one batch item, mirroring the one staged config item.
	const existing = batch.items.find((i) => i.kind === 'runtime');
	if (existing) {
		existing.summary = item.summary;
		existing.action = item.action;
		return;
	}
	batch.items.push(item);
}

export function createDemoConfigHandlers(state: DemoSettingsSessionState) {
	return {
		async getServerConfig(req: GetServerConfigRequest) {
			const categories = ensureServerConfig(state, req.serverId);
			return create(GetServerConfigResponseSchema, {
				categories: cloneConfigCategories(categories)
			});
		},

		async updateServerConfig(req: UpdateServerConfigRequest) {
			const categories = ensureServerConfig(state, req.serverId);
			if (req.updateBatchWindow) {
				if (Object.keys(req.updates).length !== 0) {
					throw new ConnectError(
						'a schedule edit cannot carry config updates',
						Code.InvalidArgument
					);
				}
				const expectedId = requireBatchId(req.expectedBatchId);
				const normalized = normalizeWindow(req.window, req.applyAtUnix, req.idleMinutes);
				const batch = requireReviewedBatch(
					state,
					req.serverId,
					expectedId,
					req.expectedBatchRevision
				);
				if (batch.legacyCron) {
					throw new ConnectError(
						`batch ${batch.id} has an independently scheduled legacy config row; apply or discard it before changing the window`,
						Code.FailedPrecondition
					);
				}
				if (batch.stagedRuntime) {
					// A runtime patch can only publish on the next restart, so
					// retargeting the batch would silently change what the
					// operator reviewed.
					throw new ConnectError(
						`batch ${batch.id} carries a staged runtime change; runtime changes can only wait for the next restart`,
						Code.FailedPrecondition
					);
				}
				batch.window = normalized.window;
				batch.applyAtUnix = normalized.applyAtUnix;
				batch.idleMinutes = normalized.idleMinutes;
				batch.revision += 1n;
				return create(UpdateServerConfigResponseSchema, {
					categories: cloneConfigCategories(categories),
					staged: true,
					batchId: batch.id,
					batchRevision: batch.revision
				});
			}

			if (req.stage) {
				const normalized = normalizeWindow(req.window, req.applyAtUnix, req.idleMinutes);
				if (!hasDiff(categories, req.updates)) {
					throw new ConnectError('no differences vs current config', Code.InvalidArgument);
				}
				// Validate keys before mutating batch state.
				applyUpdatesToCategories(cloneConfigCategories(categories), req.updates);

				let batch = state.batches.get(req.serverId);
				if (!batch) {
					if (req.expectedBatchId !== '') {
						throw new ConnectError(
							`reviewed batch ${req.expectedBatchId} is no longer open`,
							Code.FailedPrecondition
						);
					}
					batch = {
						id: nextBatchId(state),
						serverId: req.serverId,
						window: normalized.window,
						applyAtUnix: normalized.applyAtUnix,
						idleMinutes: normalized.idleMinutes,
						revision: 0n,
						legacyCron: false,
						items: []
					};
					state.batches.set(req.serverId, batch);
				} else {
					const expectedId = req.expectedBatchId.trim();
					if (expectedId === '') {
						throw new ConnectError(
							`server ${req.serverId} already has an open batch; refresh the batch before staging`,
							Code.FailedPrecondition
						);
					}
					requireReviewedBatch(state, req.serverId, expectedId, req.expectedBatchRevision);
					if (
						!sameWindow(batch, normalized.window, normalized.applyAtUnix, normalized.idleMinutes)
					) {
						throw new ConnectError(
							`batch ${batch.id} window changed since it was reviewed`,
							Code.FailedPrecondition
						);
					}
				}

				upsertConfigBatchItem(batch, {
					id: batch.items.find((i) => i.kind === 'config')?.id ?? nextItemId(state),
					kind: 'config',
					action: 'update',
					summary: configDiffSummary(req.updates)
				});
				// Store staged values on the item for apply simulation. Keep a simple shadow map.
				(batch as DemoUpdateBatch & { stagedConfig?: Record<string, string> }).stagedConfig = {
					...((batch as DemoUpdateBatch & { stagedConfig?: Record<string, string> }).stagedConfig ??
						{}),
					...req.updates
				};
				batch.revision += 1n;
				clearBatchApplyError(state, req.serverId);

				return create(UpdateServerConfigResponseSchema, {
					categories: cloneConfigCategories(categories),
					staged: true,
					batchId: batch.id,
					batchRevision: batch.revision
				});
			}

			// Live update.
			const next = cloneConfigCategories(categories);
			applyUpdatesToCategories(next, req.updates);
			state.serverConfigs.set(req.serverId, next);
			return create(UpdateServerConfigResponseSchema, {
				categories: cloneConfigCategories(next),
				staged: false
			});
		},

		async stageServerRuntimeUpdate(req: StageServerRuntimeUpdateRequest) {
			// The fleet owns existence; a deleted server must fail closed even
			// when this session still has a stale reviewed batch.
			ensureServerConfig(state, req.serverId);
			const window = normalizeRuntimeWindow(req.window, req.applyAtUnix, req.idleMinutes);
			const stagedRuntime = runtimePatchFromRequest(req.patch);

			// Validate the reviewed identity before admitting capacity, but do
			// not create the batch until every refusal has passed.
			const existing = state.batches.get(req.serverId);
			if (existing) {
				if (existing.legacyCron) {
					throw new ConnectError(
						`batch ${existing.id} has an independently scheduled legacy config row; apply or discard it before staging runtime changes`,
						Code.FailedPrecondition
					);
				}
				const expectedId = req.expectedBatchId.trim();
				if (expectedId === '') {
					throw new ConnectError(
						`server ${req.serverId} already has an open batch; refresh the batch before staging`,
						Code.FailedPrecondition
					);
				}
				requireReviewedBatch(state, req.serverId, expectedId, req.expectedBatchRevision);
				if (existing.window !== ConfigApplyWindow.NEXT_RESTART) {
					throw new ConnectError(
						`batch ${existing.id} uses a timed or idle window; runtime changes can only wait for the next restart`,
						Code.FailedPrecondition
					);
				}
			} else if (req.expectedBatchId.trim() !== '') {
				throw new ConnectError(
					`reviewed batch ${req.expectedBatchId} is no longer open`,
					Code.FailedPrecondition
				);
			}

			// Node-capacity admission happens before any batch mutation so a
			// refused increase leaves no empty batch and no revision bump.
			const liveMemory = requireNodeMemoryCapacity(state, req.serverId, stagedRuntime.memory);

			// Staging the current live allocation is not a change: report it as
			// not staged and leave any existing item and revision untouched.
			if (liveMemory !== undefined && stagedRuntime.memory === liveMemory) {
				// A different value is already waiting. Returning "not staged"
				// would leave that pending item looking accepted, so refuse and
				// make the operator discard it explicitly first.
				if (existing?.stagedRuntime && existing.stagedRuntime.memory !== liveMemory) {
					throw new ConnectError(
						'a different memory change is already staged; discard it first',
						Code.FailedPrecondition
					);
				}
				return create(StageServerRuntimeUpdateResponseSchema, {
					staged: false,
					batch: batchToResponse(state.batches.get(req.serverId))
				});
			}

			let batch = existing;
			if (!batch) {
				batch = {
					id: nextBatchId(state),
					serverId: req.serverId,
					window,
					applyAtUnix: 0n,
					idleMinutes: 0,
					revision: 0n,
					legacyCron: false,
					items: []
				};
				state.batches.set(req.serverId, batch);
			}

			batch.stagedRuntime = { ...(batch.stagedRuntime ?? {}), ...stagedRuntime };
			upsertRuntimeBatchItem(batch, {
				id: batch.items.find((i) => i.kind === 'runtime')?.id ?? nextItemId(state),
				kind: 'runtime',
				action: 'update',
				summary: runtimeDiffSummary(stagedRuntime)
			});
			batch.revision += 1n;
			clearBatchApplyError(state, req.serverId);

			return create(StageServerRuntimeUpdateResponseSchema, {
				staged: true,
				batch: batchToResponse(batch)
			});
		},

		async getUpdateBatch(req: GetUpdateBatchRequest) {
			ensureServerConfig(state, req.serverId);
			const batch = state.batches.get(req.serverId);
			return batchToResponse(batch);
		},

		async discardUpdateBatch(req: DiscardUpdateBatchRequest) {
			ensureServerConfig(state, req.serverId);
			const expectedId = requireBatchId(req.expectedBatchId);
			const batch = requireReviewedBatch(
				state,
				req.serverId,
				expectedId,
				req.expectedBatchRevision
			);
			if (req.itemId === '') {
				state.batches.delete(req.serverId);
				clearBatchApplyError(state, req.serverId);
				return create(DiscardUpdateBatchResponseSchema, {});
			}
			const index = batch.items.findIndex((item) => item.id === req.itemId);
			if (index < 0) {
				throw new ConnectError('staged item not found', Code.NotFound);
			}
			const [removed] = batch.items.splice(index, 1);
			if (removed.kind === 'config') {
				delete batch.stagedConfig;
			}
			if (removed.kind === 'runtime') {
				delete batch.stagedRuntime;
			}
			batch.revision += 1n;
			if (batch.items.length === 0) {
				state.batches.delete(req.serverId);
			}
			// A successful discard is the operator's answer to the refusal,
			// even when other staged items remain in the batch.
			clearBatchApplyError(state, req.serverId);
			return create(DiscardUpdateBatchResponseSchema, {});
		},

		async getGlobalSettings(_req: GetGlobalSettingsRequest) {
			return create(GetGlobalSettingsResponseSchema, {
				categories: cloneConfigCategories(state.globalSettings)
			});
		},

		async updateGlobalSettings(req: UpdateGlobalSettingsRequest) {
			if (includesProviderSecret(req.updates)) {
				throw new ConnectError(
					'Saving provider API keys is unavailable in the public demo; no secret is stored.',
					Code.FailedPrecondition
				);
			}
			const next = cloneConfigCategories(state.globalSettings);
			applyUpdatesToCategories(next, req.updates);
			state.globalSettings = next;
			return create(UpdateGlobalSettingsResponseSchema, {
				categories: cloneConfigCategories(next)
			});
		},

		async syncGlobalSettingsToServers(req: SyncGlobalSettingsToServersRequest) {
			// Copy matching global keys (all keys, or OPS/whitelist only) into
			// each server's in-memory config. Server-specific keys that do not
			// exist globally are left alone.
			const syncable = (key: string) =>
				!req.opsAndWhitelistOnly || key === 'OPS' || key === 'WHITELIST';
			let updatedServers = 0;
			for (const [serverId, categories] of state.serverConfigs) {
				const next = cloneConfigCategories(categories);
				let changed = false;
				for (const category of state.globalSettings) {
					for (const globalProperty of category.properties) {
						if (!syncable(globalProperty.key)) continue;
						for (const serverCategory of next) {
							for (const property of serverCategory.properties) {
								if (
									property.key === globalProperty.key &&
									property.value !== globalProperty.value
								) {
									property.value = globalProperty.value;
									changed = true;
								}
							}
						}
					}
				}
				if (changed) {
					state.serverConfigs.set(serverId, next);
					updatedServers += 1;
				}
			}
			return create(SyncGlobalSettingsToServersResponseSchema, {
				updatedServersCount: updatedServers,
				message:
					updatedServers > 0
						? `Demo sync updated ${updatedServers} server(s).`
						: 'Demo sync found no changed server settings.'
			});
		},

		async validateProviderKey(req: ValidateProviderKeyRequest) {
			const provider = req.provider.trim().toLowerCase();
			if (provider !== 'curseforge' && provider !== 'modrinth') {
				return create(ValidateProviderKeyResponseSchema, {
					valid: false,
					message: 'Unsupported provider.'
				});
			}
			// There is no provider egress in the demo, so claiming a key works
			// would be a success without doing the work.
			return create(ValidateProviderKeyResponseSchema, {
				valid: false,
				message: `${provider} key validation is unavailable in the public demo.`
			});
		}
	};
}

export type DemoConfigHandlers = ReturnType<typeof createDemoConfigHandlers>;

function commitDemoUpdateBatch(state: DemoSettingsSessionState, serverId: string): boolean {
	const batch = state.batches.get(serverId);
	if (!batch) return false;
	if (batch.stagedRuntime) {
		if (!state.applyRuntimePatch) {
			throw new ConnectError(
				'runtime changes cannot be applied in this demo session',
				Code.FailedPrecondition
			);
		}
		// Stage-time admission is not enough: several batches can each fit when
		// reviewed and still overcommit once the first one publishes. Re-check
		// against the allocation current at publication, before mutating the
		// fleet's server memory. A refusal throws with the batch still open.
		requireNodeMemoryCapacity(state, serverId, batch.stagedRuntime.memory);
		state.applyRuntimePatch(serverId, batch.stagedRuntime);
	}
	if (batch.stagedConfig) {
		const categories = ensureServerConfig(state, serverId);
		const next = cloneConfigCategories(categories);
		applyUpdatesToCategories(next, batch.stagedConfig);
		state.serverConfigs.set(serverId, next);
	}
	for (const item of batch.items) {
		if (item.kind !== 'datapack' || !item.stagedDatapack) continue;
		if (!state.applyStagedDatapack) {
			throw new ConnectError(
				'staged datapacks cannot be applied in this demo session',
				Code.FailedPrecondition
			);
		}
		state.applyStagedDatapack(serverId, item.stagedDatapack);
	}
	state.batches.delete(serverId);
	clearBatchApplyError(state, serverId);
	return true;
}

/** Apply-now: commit the open batch regardless of its reviewed window. */
export function applyDemoUpdateBatch(state: DemoSettingsSessionState, serverId: string): boolean {
	return commitDemoUpdateBatch(state, serverId);
}

/**
 * Apply on a fleet start/restart. Only NEXT_RESTART batches are committed;
 * AT_TIME and IDLE stay staged so the demo never claims an early apply.
 */
export function applyDemoNextRestartBatch(
	state: DemoSettingsSessionState,
	serverId: string
): boolean {
	const batch = state.batches.get(serverId);
	if (!batch || batch.window !== ConfigApplyWindow.NEXT_RESTART) return false;
	return commitDemoUpdateBatch(state, serverId);
}
