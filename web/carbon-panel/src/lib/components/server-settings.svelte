<!--
SPDX-License-Identifier: MIT AND MPL-2.0
This file includes DiscoPanel material under the MIT License,
Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
and still applies to that inherited material.
Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
If a copy of the MPL was not distributed with this file, You can obtain
one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount } from 'svelte';
	import { rpcClient } from '$lib/api/rpc-client';
	import { beginLifecycleRequest } from '$lib/features/servers/lifecycle-request';
	import { dirtySectionInFlight, dirtySections } from '$lib/stores/dirty-sections.svelte';
	import { scheduledBatch } from '$lib/stores/scheduled-batch';
	import { create } from '@bufbuild/protobuf';
	import { toast } from 'svelte-sonner';
	import { Save, AlertCircle, ArrowRightLeft, CalendarClock } from '@lucide/svelte';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import {
		CarbonAccordion,
		CarbonAccordionItem,
		CarbonButton,
		CarbonConfirm,
		CarbonSelect,
		CarbonSpinner,
		CarbonTag,
		CarbonTextInput
	} from '$lib/components/carbon';
	import * as _ from 'lodash-es';
	import { ServerStatus, ModLoader } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { UpdateServerRequest } from '$lib/proto/carbonpanel/v1/server_pb';
	import {
		UpdateServerRequestSchema,
		MigrateServerRequestSchema
	} from '$lib/proto/carbonpanel/v1/server_pb';
	import type { Node } from '$lib/proto/carbonpanel/v1/node_pb';
	import { NodeStatus } from '$lib/proto/carbonpanel/v1/node_pb';
	import type {
		GetMinecraftVersionsResponse,
		GetModLoadersResponse,
		GetDockerImagesResponse
	} from '$lib/proto/carbonpanel/v1/minecraft_pb';
	import {
		GetMinecraftVersionsRequestSchema,
		GetModLoadersRequestSchema,
		GetDockerImagesRequestSchema
	} from '$lib/proto/carbonpanel/v1/minecraft_pb';
	import AdditionalPortsEditor from '$lib/components/additional-ports-editor.svelte';
	import { getUniqueDockerImages } from '$lib/utils';
	import DockerOverridesEditor from '$lib/components/docker-overrides-editor.svelte';
	import { enumToString } from '$lib/utils';
	import {
		serverFormDiffersFromBaseline,
		snapshotServerForm
	} from '$lib/components/server-settings-snapshot';
	import {
		applyImmediateSaveToBaseline,
		applyScheduleToBaseline,
		buildImmediateRequest,
		buildServerScheduleIntent,
		fieldLabels,
		isInt32,
		modLoaderTakesVersion,
		planServerEdit,
		serverEditEligibility,
		serverEditFieldError,
		serverEditRemainingMessage,
		serverScheduleIntentError,
		validateServerMemoryMb,
		type ServerEditField
	} from '$lib/features/servers/server-edit-intent';
	import {
		ServerFieldSchedulingUnavailableError,
		serverFieldScheduling,
		serverFieldSchedulingState
	} from '$lib/features/servers/server-field-scheduling';

	interface Props {
		server: Server;
		onUpdate?: () => void;
	}

	let { server, onUpdate }: Props = $props();

	let saving = $state(false);
	/** Sequence guard so a stale completion cannot clear a newer in-flight save. */
	let saveAttempt = 0;

	/** The form baseline for a server; shared by init, server changes and undo. */
	function serverFormValues(source: Server): UpdateServerRequest {
		return create(UpdateServerRequestSchema, {
			id: source.id,
			name: source.name,
			description: source.description || '',
			port: source.port,
			maxPlayers: source.maxPlayers,
			memory: source.memory,
			modLoader: enumToString(ModLoader, source.modLoader),
			mcVersion: source.mcVersion,
			loaderVersion: source.loaderVersion,
			dockerImage: source.dockerImage,
			detached: source.detached,
			autoStart: source.autoStart,
			tpsCommand: source.tpsCommand || '',
			autoHibernate: source.autoHibernate,
			idleTimeoutMinutes: source.idleTimeoutMinutes,
			autoDeepSleep: source.autoDeepSleep,
			deepSleepTimeoutMinutes: source.deepSleepTimeoutMinutes,
			modpackId: '', // Not used in this context
			modpackVersionId: '', // Not used in this context
			additionalPorts: source.additionalPorts || [],
			dockerOverrides: source.dockerOverrides
		});
	}

	let formData = $state<UpdateServerRequest>(serverFormValues(server));

	/**
	 * OSS-464: the dirty baseline — a deep snapshot of the form captured at
	 * load and re-captured to the sent values after each successful save.
	 * Comparing against this baseline instead of the live `server` store keeps
	 * background inventory polls and a failed post-save refresh from sticking
	 * the gate: the section is clean the moment its save resolves.
	 */
	let baseline = $state<UpdateServerRequest>(serverFormValues(server));

	// Numeric fields bind text so a partial entry is not rewritten while typing;
	// formData still receives the parsed number on every edit.
	let portText = $state(numericInputValue(formData.port));
	let memoryText = $state(numericInputValue(formData.memory));
	let maxPlayersText = $state(numericInputValue(formData.maxPlayers));
	let idleTimeoutText = $state(numericInputValue(formData.idleTimeoutMinutes));
	let deepSleepTimeoutText = $state(numericInputValue(formData.deepSleepTimeoutMinutes));

	function syncNumericTexts() {
		portText = numericInputValue(formData.port);
		memoryText = numericInputValue(formData.memory);
		maxPlayersText = numericInputValue(formData.maxPlayers);
		idleTimeoutText = numericInputValue(formData.idleTimeoutMinutes);
		deepSleepTimeoutText = numericInputValue(formData.deepSleepTimeoutMinutes);
	}

	/**
	 * Capture an independent snapshot of the reactive form state.
	 *
	 * Do not wrap `source` in `$state.snapshot` first: it deep-clones plain
	 * objects with `copy[key] = ...`, which silently drops an own `__proto__`
	 * map key (a legal Docker environment/label name) into the prototype
	 * setter. protobuf-es's clone reads the reactive proxy directly and keeps
	 * those keys.
	 */
	function snapshotForm(source: UpdateServerRequest): UpdateServerRequest {
		return snapshotServerForm(source);
	}

	/** Field-by-field comparison of the form against its captured baseline. */
	function formDiffersFromBaseline(form: UpdateServerRequest): boolean {
		return serverFormDiffersFromBaseline(form, baseline);
	}

	let isDirty = $derived(formDiffersFromBaseline(formData));

	/**
	 * OSS-511: one changed-field decision for the section footer and the shared
	 * floating bar. Only the cached `STOPPED` enum selects the stopped plan;
	 * every other cached or transitional status keeps the active fail-closed
	 * plan. The backend re-checks authoritative admission before any write.
	 */
	let editPlan = $derived(
		planServerEdit(formData, baseline, {
			cachedStopped: server.status === ServerStatus.STOPPED
		})
	);
	// The adapter is a store: a late OSS-510 install re-enables the action
	// without remounting the section.
	let scheduleCapability = $derived($serverFieldSchedulingState);
	/** The bar's stage/append/save run owns this section while it is in flight. */
	let sectionInFlight = $derived($dirtySectionInFlight['overview'] ?? false);
	let accountBusy = $derived(saving || sectionInFlight);

	// The footer delegates scheduling to the one bar-owned dialog. It reads the
	// same store so its label and refusal copy match the bar's action.
	let batch = $derived($scheduledBatch);
	let batchBelongs = $derived(batch.serverId === server.id && batch.loaded);
	let batchLoading = $derived(batch.serverId === server.id && batch.loading);
	let batchError = $derived(batchBelongs && !!batch.error);
	let pendingBatch = $derived(batch.serverId === server.id && batch.open);

	let scheduleActionLabel = $derived(
		pendingBatch
			? 'Add to scheduled batch'
			: editPlan.nextRestartOnly
				? 'Schedule for next restart'
				: 'Schedule changes'
	);

	/**
	 * Field-level validation shown by the control itself. The CarbonTextInput
	 * error prop owns `aria-invalid` and the `aria-describedby` link, so the
	 * same sentence is filtered out of the footer and bar summaries below.
	 */
	let nameFieldError = $derived(
		editPlan.invalid.includes('name') ? serverEditFieldError('name', formData) : ''
	);
	let inlineValidationFields = $derived<readonly ServerEditField[]>(nameFieldError ? ['name'] : []);
	let eligibility = $derived(
		serverEditEligibility(editPlan, formData, { inlineFields: inlineValidationFields })
	);
	let saveBlockedReason = $derived(
		serverEditRemainingMessage(editPlan, formData, { inlineFields: inlineValidationFields })
	);
	let scheduleValueError = $derived.by(() => {
		if (editPlan.schedulable.includes('name') && formData.name.trim() === '') {
			// The inline name error is the actionable copy; keep the action
			// blocked without announcing the same validation twice.
			return nameFieldError ? '' : 'Enter a server name before scheduling.';
		}
		if (editPlan.schedulable.includes('memory')) {
			const memoryError = validateServerMemoryMb(memoryText).error;
			if (memoryError) return memoryError;
		}
		return '';
	});
	let scheduleBlockedReason = $derived.by(() => {
		if (!editPlan.canSchedule) return '';
		if (!scheduleCapability.available) {
			return 'Scheduling server changes is not available in this build yet.';
		}
		if (scheduleValueError) return scheduleValueError;
		if (batchLoading || !batchBelongs) {
			return 'Wait for the scheduled changes to finish loading.';
		}
		if (batchError) {
			return 'Retry the scheduled changes read in the Unsaved changes bar.';
		}
		if (pendingBatch && batch.legacyCron) {
			return 'This batch uses a legacy cron trigger. Review it before adding changes.';
		}
		if (pendingBatch && editPlan.nextRestartOnly && batch.window !== 'next_restart') {
			return 'Scheduled server changes from this section join only a Next restart batch. Change its window in Scheduled update above the tabs.';
		}
		return '';
	});
	/**
	 * Value-level readiness for scheduling: the plan has a schedule path, the
	 * typed contract is installed, and the current name/memory values parse.
	 * It deliberately omits the batch read state that `scheduleBlockedReason`
	 * adds on top; the bar's action gate composes both, while a restart field's
	 * own validity decides whether its timing line reads "Restart required".
	 */
	let scheduleTimingReady = $derived(
		editPlan.canSchedule &&
			scheduleCapability.available &&
			scheduleValueError === '' &&
			nameFieldError === ''
	);
	/**
	 * Schedulable leftovers whose current value cannot be staged yet (an empty
	 * Server Name or a malformed Memory). They read "Fix before saving" rather
	 * than "Restart required" until corrected.
	 */
	let scheduleValueInvalidFields = $derived(
		editPlan.schedulable.filter((field) => {
			if (editPlan.immediate.includes(field)) return false;
			if (field === 'name') return formData.name.trim() === '';
			if (field === 'memory') return validateServerMemoryMb(memoryText).value === null;
			return false;
		})
	);
	let canRequestSchedule = $derived(
		editPlan.canSchedule && scheduleBlockedReason === '' && nameFieldError === ''
	);
	/**
	 * Keep the schedule action's title useful when its only blocker is the
	 * inline name error: point at the highlighted field instead of repeating
	 * the validation sentence.
	 */
	let scheduleBlockedTitle = $derived(
		scheduleBlockedReason ||
			(nameFieldError ? 'Correct the highlighted Server Name before scheduling.' : '')
	);

	let saveLabel = $derived(
		editPlan.canSaveImmediately && editPlan.leftovers.length > 0
			? 'Save available changes'
			: 'Save Changes'
	);

	// Available options
	let minecraftVersions = $state<GetMinecraftVersionsResponse | null>(null);
	let modLoaders = $state<GetModLoadersResponse | null>(null);

	// Exact loader builds for the selected loader + Minecraft version, so an
	// operator can pin or move a server to a specific loader release.
	let loaderVersions = $state<string[]>([]);
	let loadingLoaderVersions = $state(false);

	const loaderTakesVersion = $derived(modLoaderTakesVersion(formData.modLoader));

	/**
	 * A loader build pin belongs to the loader family that produced it. Clear it
	 * on every family change (not only when the destination cannot pin) so the
	 * form carries an explicit clear or a deliberate replacement. Switching back
	 * leaves it cleared instead of silently restoring the old family's build.
	 */
	function handleModLoaderChange(event: Event) {
		const loader = (event.currentTarget as HTMLSelectElement).value;
		if (loader !== formData.modLoader) formData.loaderVersion = '';
		formData.modLoader = loader;
	}

	$effect(() => {
		const loader = formData.modLoader;
		const mcVersion = formData.mcVersion;
		if (!loaderTakesVersion || !mcVersion) {
			loaderVersions = [];
			return;
		}
		let cancelled = false;
		loadingLoaderVersions = true;
		rpcClient.minecraft
			.getLoaderVersions({ loader, mcVersion })
			.then((response) => {
				if (!cancelled) loaderVersions = response.versions;
			})
			.catch(() => {
				if (!cancelled) loaderVersions = [];
			})
			.finally(() => {
				if (!cancelled) loadingLoaderVersions = false;
			});
		return () => {
			cancelled = true;
		};
	});
	let dockerImages = $state<GetDockerImagesResponse | null>(null);
	let loadingOptions = $state(true);

	// Reset state when server changes
	let previousServerId = $state(server.id);
	$effect(() => {
		if (server.id !== previousServerId) {
			previousServerId = server.id;

			// Reset form data to match new server; the baseline resets with it so
			// the previous server's edits cannot gate this server's actions.
			formData = serverFormValues(server);
			baseline = serverFormValues(server);
			syncNumericTexts();
			saving = false;
			// Reload options for new server
			loadOptions();
		}
	});

	// Load available options
	$effect(() => {
		loadOptions();
	});

	// Cluster Node & Migration state
	let nodes = $state<Node[]>([]);
	let loadingNodes = $state(true);
	let targetNodeId = $state<string>('');
	let forceMigrate = $state(false);
	let migrating = $state(false);
	let migrationStep = $state<string>('');

	$effect(() => {
		loadNodes();
	});

	async function loadNodes() {
		try {
			loadingNodes = true;
			const res = await rpcClient.node.listNodes({});
			nodes = res.nodes || [];
			const other = nodes.find((n) => n.id !== server.nodeId && n.enabled);
			if (other) {
				targetNodeId = other.id;
			} else if (nodes.length > 0) {
				targetNodeId = nodes[0].id;
			}
		} catch (err) {
			console.error('Failed to load nodes for migration:', err);
		} finally {
			loadingNodes = false;
		}
	}

	let confirmOpen = $state(false);
	let confirmTitle = $state('');
	let confirmMessage = $state('');
	let pendingMigrate = $state<{ targetNodeId: string; isLive: boolean } | null>(null);

	let portsCount = $derived(formData.additionalPorts?.length ?? 0);
	let overridesCount = $derived.by(() => {
		const o = formData.dockerOverrides;
		if (!o) return 0;
		let count = 0;
		if (o.environment && Object.keys(o.environment).length > 0) count++;
		if (o.volumes && o.volumes.length > 0) count++;
		if (o.cpuLimit) count++;
		if (o.cpusetCpus) count++;
		if (o.memoryLimit) count++;
		if (o.networkMode) count++;
		if (o.privileged) count++;
		if (o.user) count++;
		if (o.capAdd && o.capAdd.length > 0) count++;
		if (o.capDrop && o.capDrop.length > 0) count++;
		if (o.devices && o.devices.length > 0) count++;
		if (o.dns && o.dns.length > 0) count++;
		if (o.labels && Object.keys(o.labels).length > 0) count++;
		return count;
	});
	let currentNodeName = $derived(
		nodes.find((n) => n.id === server.nodeId)?.name ?? server.nodeId ?? 'unassigned'
	);

	async function handleMigrate() {
		if (!targetNodeId || targetNodeId === server.nodeId) {
			toast.error('Select a different target node.');
			return;
		}
		const target = nodes.find((n) => n.id === targetNodeId);
		const isLive = server.status === ServerStatus.RUNNING;
		confirmTitle = `Migrate "${server.name}"?`;
		confirmMessage =
			(target?.name || targetNodeId) +
			(isLive
				? ' — world state is flushed, the container transitions cleanly, proxy routing updates with zero player disconnection.'
				: ' — the container is recreated on the target node.');
		confirmOpen = true;
		pendingMigrate = { targetNodeId, isLive };
	}

	async function confirmMigrate() {
		const pending = pendingMigrate;
		if (!pending) return;
		const target = nodes.find((n) => n.id === pending.targetNodeId);
		const isLive = pending.isLive;
		migrating = true;
		migrationStep = isLive
			? 'Flushing world chunks and migrating container...'
			: 'Recreating container on target node...';
		const attempt = beginLifecycleRequest(server.id, 'migrate');
		try {
			const req = create(MigrateServerRequestSchema, {
				id: server.id,
				targetNodeId: targetNodeId,
				force: forceMigrate,
				requestId: attempt.requestId
			});
			const res = await rpcClient.server.migrateServer(req);
			if (res.success) {
				toast.success(res.message || `Server migrated to ${target?.name || targetNodeId}`);
				if (onUpdate) onUpdate();
				await loadNodes();
			} else {
				toast.error(res.message || 'Migration did not succeed');
			}
		} catch (err) {
			console.error('Live migration failed:', err);
			toast.error(
				`Migration failed: ${(err instanceof Error ? err.message : undefined) || 'Unknown error'}`
			);
		} finally {
			attempt.finish();
			migrating = false;
			migrationStep = '';
			pendingMigrate = null;
		}
	}

	async function loadOptions() {
		try {
			loadingOptions = true;
			const [versions, loaders, images] = await Promise.all([
				rpcClient.minecraft.getMinecraftVersions(create(GetMinecraftVersionsRequestSchema, {})),
				rpcClient.minecraft.getModLoaders(create(GetModLoadersRequestSchema, {})),
				rpcClient.minecraft.getDockerImages(create(GetDockerImagesRequestSchema, {}))
			]);

			minecraftVersions = versions;
			modLoaders = loaders;
			dockerImages = images;
		} catch (_e) {
			toast.error('Failed to load options');
		} finally {
			loadingOptions = false;
		}
	}

	/** A cleared optional number field stays empty instead of rendering "NaN". */
	function numericInputValue(value: number | undefined): string {
		return value === undefined ? '' : String(value);
	}

	function handlePortInput(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		portText = input.value;
		const value = input.valueAsNumber;
		// Keep the raw text, but never store a value the int32 wire field cannot
		// encode (for example a fractional or >2^31-1 draft). An in-range but
		// semantically invalid port still stays visible to the plan validator.
		formData.port =
			input.value === '' || !Number.isFinite(value) ? undefined : isInt32(value) ? value : -1;
	}

	function handleMemoryInput(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		const value = Number(input.value);

		// The confirmed-stopped path keeps its historical negative fallback. The
		// active schedule path validates the raw draft below, so it must never
		// see a rewritten or truncated value.
		if (editPlan.cachedStopped) {
			if (value < 0) {
				memoryText = '512';
				input.value = '512';
				formData.memory = 512;
				return;
			}
			memoryText = input.value;
			// Keep the operator's raw draft, but never store a value the int32
			// wire field cannot encode. An unencodable draft becomes the same
			// wire-safe sentinel the active branch uses, so a valid peer edit in
			// the stopped form can still snapshot and save.
			formData.memory = Number.isFinite(value) && isInt32(value) ? value : 0;
			return;
		}

		// Keep the operator's raw text in the control. Only an admissible value
		// reaches the typed field; an invalid draft stays dirty as 0 so the shared
		// validator can explain it instead of silently clamping or truncating.
		memoryText = input.value;
		formData.memory = validateServerMemoryMb(input.value).value ?? 0;
	}

	function handleMaxPlayersInput(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		const value = Number(input.value);

		// Prevent negative values and zero
		if (value <= 0) {
			maxPlayersText = '1';
			input.value = '1';
			formData.maxPlayers = 1;
			return;
		}
		maxPlayersText = input.value;
		// Keep an out-of-int32 draft in the control, but never in the typed
		// message: -1 is a wire-safe sentinel the plan reports as invalid.
		formData.maxPlayers = isInt32(value) ? value : -1;
	}

	function handleNonNegativeIntInput(field: 'idleTimeoutMinutes' | 'deepSleepTimeoutMinutes') {
		return (e: Event) => {
			const input = e.currentTarget as HTMLInputElement;
			const value = Number(input.value);

			// Prevent negative values (0 keeps the manager default)
			if (value < 0 || !Number.isFinite(value)) {
				if (field === 'idleTimeoutMinutes') idleTimeoutText = '0';
				else deepSleepTimeoutText = '0';
				input.value = '0';
				formData[field] = 0;
				return;
			}
			if (field === 'idleTimeoutMinutes') idleTimeoutText = input.value;
			else deepSleepTimeoutText = input.value;
			// Keep zero as a real timeout; an unencodable int32 draft keeps its
			// raw text and becomes the invalid -1 sentinel.
			formData[field] = isInt32(value) ? value : -1;
		};
	}

	function modLoaderDisplayName(name: string): string {
		return (
			modLoaders?.modloaders?.find((loader) => loader.name === name)?.displayName ||
			_.startCase(name) ||
			'Select a mod loader'
		);
	}

	function hasModLoaderOption(name: string): boolean {
		return getCompatibleModLoaders(formData.mcVersion || '').some((loader) => loader.name === name);
	}

	/** Native options cannot carry markup; keep the node status and capacity as text. */
	function nodeOptionLabel(node: Node): string {
		const current = node.id === server.nodeId ? ' (Current)' : '';
		const status = node.status === NodeStatus.ONLINE ? 'Online' : 'Offline';
		const memory =
			Number(node.availableMemoryMb) > 0
				? `${(Number(node.availableMemoryMb) / 1024).toFixed(1)} GB free`
				: Number(node.maxMemoryMb) > 0
					? `${(Math.max(0, Number(node.maxMemoryMb) - Number(node.allocatedMemoryMb)) / 1024).toFixed(1)} GB free`
					: `${(Number(node.allocatedMemoryMb) / 1024).toFixed(1)} GB allocated`;
		return `${node.name}${current} • ${status} • ${memory}`;
	}

	/**
	 * Shared save path for the section button and the floating action bar
	 * (OSS-464). Shows the section's own toasts either way; `rethrow` lets the
	 * bar aggregate failures while the button path keeps swallowing them. On
	 * success the baseline moves to the sent values (before the fire-and-forget
	 * store refresh lands), so the section is clean immediately; on failure the
	 * baseline never moves, so the section stays dirty.
	 */
	async function saveSettings(rethrow: boolean): Promise<void> {
		if (!isDirty) return;
		// Capture the decision this request is based on: edits typed while it is
		// in flight must stay dirty, and a stale plan must not re-baseline them.
		const attemptPlan = editPlan;
		if (!attemptPlan.canSaveImmediately) {
			const reason =
				serverEditRemainingMessage(attemptPlan, formData) ||
				'No changed settings can be saved now. Undo these edits or stop the server first.';
			toast.error(reason);
			if (rethrow) throw new Error(reason);
			return;
		}
		const savedServerId = server.id;
		const attempt = ++saveAttempt;
		saving = true;
		try {
			// Capture what this request sends before awaiting it: edits typed while
			// the request is in flight stay dirty against the sent baseline. Keeping
			// the capture inside `try` means a snapshot failure still clears
			// `saving` in `finally` and shows the failure toast instead of wedging
			// the Save button and the editor.
			const sent = snapshotForm(formData);
			// Both branches send only what changed and is writable. While stopped
			// the historical whole-form diff remains, with invalid no-op values
			// stripped; while active only the safe metadata subset is sent, so an
			// unchanged positive max-players (or an unsent port/override draft)
			// cannot recreate the container and the remaining draft stays live.
			const request = buildImmediateRequest(sent, baseline, attemptPlan);
			await rpcClient.server.updateServer(request);
			// The operator may have moved to another server while the request
			// ran: its baseline belongs to the server that sent it.
			if (server.id !== savedServerId) return;
			// Re-baseline only the fields actually sent. A stopped whole-form
			// save can also exclude an invalid value; keeping that draft dirty
			// lets the operator correct it instead of silently dropping it.
			baseline = applyImmediateSaveToBaseline(baseline, sent, attemptPlan.immediate);
			const saved = fieldLabels(attemptPlan.immediate);
			const remaining = serverEditRemainingMessage(attemptPlan, sent);
			if (attemptPlan.cachedStopped && !remaining) {
				toast.success('Server settings updated. Restart the server to apply changes.');
			} else if (remaining) {
				toast.success(`Saved ${saved.join(', ')}. ${remaining}`);
			} else {
				toast.success('Server settings updated.');
			}
			onUpdate?.();
		} catch (error) {
			toast.error('Failed to update server settings');
			if (rethrow) {
				throw error instanceof Error ? error : new Error('Failed to update server settings');
			}
		} finally {
			if (attempt === saveAttempt) saving = false;
		}
	}

	/** The footer delegates the one schedule action to the shared floating bar. */
	function requestSchedule() {
		if (!canRequestSchedule || accountBusy) return;
		dirtySections.requestSchedule('overview');
	}

	async function handleSave() {
		await saveSettings(false);
	}

	// OSS-464: the floating bar and the lifecycle gate read this section's
	// dirty state, save and undo through the registry. The closures keep the
	// reactivity: the bar's $derived tracks isDirty/saving through them, and
	// undo reverts the form to the captured baseline (client-side only).
	onMount(() => {
		dirtySections.register({
			id: 'overview',
			label: 'Server Settings',
			isDirty: () => isDirty,
			save: () => saveSettings(true),
			undo: () => {
				formData = snapshotForm(baseline);
				syncNumericTexts();
			},
			saving: () => saving,
			// The bar must not call save() when only stop-only or invalid fields
			// changed.
			saveReady: () => editPlan.canSaveImmediately,
			saveEligibility: () => eligibility,
			// The bar renders one visible timing line from this section's own
			// plan: fields it may send now, fields that can only join a
			// next-restart schedule, stop-only drafts, and invalid values. The
			// restart group is per field: a field whose own value is valid stays
			// visible even while a sibling blocks the section's schedule action.
			saveTiming: () => {
				const immediate = fieldLabels(editPlan.immediate);
				const schedulableLeft = editPlan.schedulable.filter(
					(field) => !editPlan.immediate.includes(field)
				);
				const invalidFields = new Set([...editPlan.invalid, ...scheduleValueInvalidFields]);
				const invalid = fieldLabels([...invalidFields]);
				const restart = fieldLabels(schedulableLeft.filter((field) => !invalidFields.has(field)));
				const blocked = fieldLabels(editPlan.blocked);
				return immediate.length > 0 ||
					restart.length > 0 ||
					blocked.length > 0 ||
					invalid.length > 0
					? { immediate, restart, blocked, invalid }
					: null;
			},
			// The bar must not count this section as fully saved while any change
			// is still unsaved. `changed` is re-derived after the successful save
			// re-baselines exactly the sent fields, so a valid edit typed while the
			// request was in flight keeps Overview out of the saved summary as
			// well as any runtime/name, stop-only or invalid draft.
			hasPendingDraft: () => editPlan.changed.length > 0,
			hasPendingSchedule: () => editPlan.canSchedule,
			// The typed Server patch contract is the only way to stage Overview
			// fields. When the OSS-510 adapter is not installed the action is not
			// offered, so no edit is silently applied or lost.
			scheduleReady: () => scheduleTimingReady,
			// Name and runtime both travel through the typed patch, whose contract
			// admits only Next restart. Configuration-only sections keep 'any'.
			scheduleWindowPolicy: () => (editPlan.nextRestartOnly ? 'next_restart' : 'any'),
			schedule: async (window, expectedRevision, expectedBatchId, options) => {
				const capability = serverFieldScheduling();
				if (!capability.available) throw new ServerFieldSchedulingUnavailableError();
				const attemptPlan = editPlan;
				const intent = buildServerScheduleIntent(formData, baseline, attemptPlan);
				if (intent.changes.length === 0) {
					throw new Error('No server settings changes can be scheduled.');
				}
				const invalid = serverScheduleIntentError(intent);
				if (invalid) throw new Error(invalid);
				const savedServerId = server.id;
				const sent = snapshotForm(formData);
				const receipt = await capability.stage(intent, {
					window,
					expectedBatchId: expectedBatchId ?? '',
					expectedRevision: expectedRevision ?? 0,
					silent: options?.silent
				});
				if (server.id !== savedServerId) return;
				// Stage only the reviewed fields; other drafts stay live.
				baseline = applyScheduleToBaseline(baseline, sent, intent);
				if (!options?.silent) toast.success('Server settings scheduled');
				onUpdate?.();
				return receipt;
			}
		});
		return () => dirtySections.unregister('overview');
	});

	function getCompatibleModLoaders(_mcVersion: string) {
		// The proto doesn't include version compatibility info, so all loaders are shown
		// Backend has SupportedVersions field but it's not populated or sent via proto
		return modLoaders?.modloaders || [];
	}
</script>

<div class="server-settings-body h-full space-y-6 overflow-y-auto p-4">
	{#if !editPlan.cachedStopped}
		<div
			role="alert"
			class="flex items-start gap-3 border border-warning/50 bg-warning/10 px-4 py-3"
		>
			<AlertCircle class="mt-0.5 h-4 w-4 shrink-0 text-warning-text" aria-hidden="true" />
			<p class="text-sm text-foreground">
				The last known status of this server is not stopped; the panel re-checks with the owning
				node before applying. Name and description save immediately.
				{#if scheduleCapability.available}
					Minecraft version, mod loader, loader pin, Docker image and memory can be scheduled only
					for the next restart; they are not applied now.
				{:else}
					Minecraft version, mod loader, loader pin, Docker image and memory can be scheduled once
					the typed schedule contract is available in this build.
				{/if}
				Ports and max players need a stopped server.
			</p>
		</div>
	{/if}

	<div class="grid gap-6 md:grid-cols-2">
		<div class="space-y-2">
			<CarbonTextInput
				id="name"
				label="Server Name"
				bind:value={formData.name}
				error={nameFieldError}
				placeholder="My Server"
			/>
		</div>

		<div class="space-y-2">
			<CarbonTextInput
				id="description"
				label="Description"
				bind:value={formData.description}
				placeholder="A Minecraft server"
			/>
		</div>

		<div class="space-y-2">
			<CarbonTextInput
				id="port"
				label="Port"
				type="number"
				bind:value={portText}
				oninput={handlePortInput}
				min="1"
				max="65535"
				disabled={server.proxyHostname !== ''}
				helperText={server.proxyHostname ? 'Port cannot be changed for proxy-enabled servers' : ''}
			/>
		</div>

		<div class="space-y-2">
			<CarbonTextInput
				id="memory"
				label="Memory (MB)"
				type="number"
				bind:value={memoryText}
				oninput={handleMemoryInput}
				min="512"
				helperText={`Recommended: ${formData.modLoader === 'vanilla' ? '2048' : '4096'} MB`}
			/>
		</div>

		<div class="space-y-2">
			<CarbonTextInput
				id="max_players"
				label="Max Players"
				type="number"
				bind:value={maxPlayersText}
				oninput={handleMaxPlayersInput}
				min="1"
				max="1000"
			/>
		</div>

		<div class="space-y-2">
			<CarbonSelect
				id="mc_version"
				label="Minecraft Version"
				disabled={loadingOptions}
				value={formData.mcVersion}
				onchange={(event) => (formData.mcVersion = event.currentTarget.value)}
			>
				<option value="" disabled>Select a version</option>
				{#if formData.mcVersion && !(minecraftVersions?.versions ?? []).some((version) => version.id === formData.mcVersion)}
					<option value={formData.mcVersion}>{formData.mcVersion}</option>
				{/if}
				{#if minecraftVersions}
					{#each minecraftVersions.versions as version (version.id)}
						<option value={version.id}>{version.id}</option>
					{/each}
				{/if}
			</CarbonSelect>
		</div>

		<div class="space-y-2">
			<CarbonSelect
				id="mod_loader"
				label="Mod Loader"
				disabled={loadingOptions}
				value={formData.modLoader}
				onchange={handleModLoaderChange}
			>
				<option value="" disabled>Select a mod loader</option>
				{#if formData.modLoader && (!formData.mcVersion || !hasModLoaderOption(formData.modLoader))}
					<option value={formData.modLoader}>{modLoaderDisplayName(formData.modLoader)}</option>
				{/if}
				{#if formData.mcVersion}
					{#each getCompatibleModLoaders(formData.mcVersion || '') as loader (loader.name)}
						<option value={loader.name}>{loader.displayName}</option>
					{/each}
				{/if}
			</CarbonSelect>
		</div>

		{#if loaderTakesVersion}
			<div class="space-y-2">
				<CarbonSelect
					id="loader_version"
					label="Loader Version"
					disabled={loadingOptions || loadingLoaderVersions}
					value={formData.loaderVersion || '__latest__'}
					onchange={(event) => {
						formData.loaderVersion =
							event.currentTarget.value === '__latest__' ? '' : event.currentTarget.value;
					}}
					helperText="Saved changes recreate the container. Worlds and mods are kept."
				>
					<option value="__latest__">Latest (recommended)</option>
					{#if formData.loaderVersion && formData.loaderVersion !== 'latest' && !loaderVersions.includes(formData.loaderVersion)}
						<option value={formData.loaderVersion}>{formData.loaderVersion}</option>
					{/if}
					{#each loaderVersions as version (version)}
						{#if version !== 'latest'}
							<option value={version}>{version}</option>
						{/if}
					{/each}
				</CarbonSelect>
			</div>
		{/if}

		<div class="space-y-2">
			<CarbonSelect
				id="docker_image"
				label="Docker Image (Advanced)"
				disabled={loadingOptions}
				value={formData.dockerImage}
				onchange={(event) => (formData.dockerImage = event.currentTarget.value)}
			>
				<option value="" disabled>Select Docker image</option>
				{#if formData.dockerImage && !getUniqueDockerImages(dockerImages?.images || []).some((image) => image.tag === formData.dockerImage)}
					<option value={formData.dockerImage}>{formData.dockerImage}</option>
				{/if}
				{#each getUniqueDockerImages(dockerImages?.images || []) as image (image.tag)}
					<option value={image.tag}>{image.displayName || image.tag}</option>
				{/each}
			</CarbonSelect>
		</div>

		<div class="space-y-2">
			<CarbonTextInput
				id="tps_command"
				label="TPS Command (Optional)"
				placeholder="Polling TPS command"
				bind:value={formData.tpsCommand}
				helperText="Override the TPS monitoring command (empty to disable). Use &quot; ?? &quot; to specify fallback commands (e.g., &quot;forge tps ?? neoforge tps ?? tps&quot;)"
			/>
		</div>

		<div class="space-y-4">
			<h4 class="text-sm font-semibold">Lifecycle Management</h4>

			<div class="flex items-center justify-between gap-4 border border-border bg-card p-3">
				<div class="space-y-0.5 pr-4">
					<label for="detached" class="cursor-pointer font-sans text-sm text-foreground">
						Detached Mode
					</label>
					<p class="text-xs text-muted-foreground">
						Server continues running when Carbon Panel stops (not available for proxied servers)
					</p>
				</div>
				<!-- Carbon has no switch primitive; migrated settings use the native checkbox. -->
				<input
					id="detached"
					type="checkbox"
					class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
					checked={formData.detached}
					disabled={server.proxyHostname !== ''}
					onchange={(event) => {
						const checked = event.currentTarget.checked;
						if (checked && server.proxyHostname !== '') {
							toast.error('Cannot detach proxied servers');
							formData.detached = false;
							return;
						}
						formData.detached = checked;
						// If detaching, disable auto-start
						if (checked) {
							formData.autoStart = false;
						}
					}}
				/>
			</div>

			<div class="flex items-center justify-between gap-4 border border-border bg-card p-3">
				<div class="space-y-0.5 pr-4">
					<label for="auto_start" class="cursor-pointer font-sans text-sm text-foreground">
						Auto Start
					</label>
					<p class="text-xs text-muted-foreground">
						Automatically start when Carbon Panel starts{formData.detached
							? ' (disabled for detached servers)'
							: ''}
					</p>
				</div>
				<input
					id="auto_start"
					type="checkbox"
					class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
					checked={formData.autoStart}
					disabled={formData.detached}
					onchange={(event) => {
						const checked = event.currentTarget.checked;
						if (formData.detached) {
							toast.error('Cannot enable auto-start for detached servers');
							formData.autoStart = false;
							return;
						}
						formData.autoStart = checked;
					}}
				/>
			</div>

			<div class="space-y-4 pt-2">
				<h4 class="text-sm font-semibold">Sleep & Deep Sleep</h4>
				<p class="text-xs text-muted-foreground">
					Freeze keeps the server in memory (~0 CPU, instant wake); deep sleep stops it entirely
					(zero RAM, boots on join). Only player joins wake a server; server-list pings do not.
				</p>

				<div class="flex items-center justify-between gap-4 border border-border bg-card p-3">
					<div class="space-y-0.5 pr-4">
						<label for="auto_hibernate" class="cursor-pointer font-sans text-sm text-foreground">
							Freeze on Idle
						</label>
						<p class="text-xs text-muted-foreground">
							Pause the container after N idle minutes (wakes on player join)
						</p>
					</div>
					<input
						id="auto_hibernate"
						type="checkbox"
						class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
						checked={formData.autoHibernate}
						onchange={(event) => (formData.autoHibernate = event.currentTarget.checked)}
					/>
				</div>

				{#if formData.autoHibernate}
					<div class="space-y-2">
						<CarbonTextInput
							id="idle_timeout_minutes"
							label="Idle minutes before freeze"
							type="number"
							bind:value={idleTimeoutText}
							oninput={handleNonNegativeIntInput('idleTimeoutMinutes')}
							min="0"
							class="[&_input]:w-32"
						/>
					</div>
				{/if}

				<div class="flex items-center justify-between gap-4 border border-border bg-card p-3">
					<div class="space-y-0.5 pr-4">
						<label for="auto_deep_sleep" class="cursor-pointer font-sans text-sm text-foreground">
							Deep Sleep on Idle
						</label>
						<p class="text-xs text-muted-foreground">
							Stop the container after N idle minutes (zero RAM; boots on join, held up to ~25s)
						</p>
					</div>
					<input
						id="auto_deep_sleep"
						type="checkbox"
						class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
						checked={formData.autoDeepSleep}
						onchange={(event) => (formData.autoDeepSleep = event.currentTarget.checked)}
					/>
				</div>

				{#if formData.autoDeepSleep}
					<div class="space-y-2">
						<CarbonTextInput
							id="deep_sleep_timeout_minutes"
							label="Idle minutes before deep sleep"
							type="number"
							bind:value={deepSleepTimeoutText}
							oninput={handleNonNegativeIntInput('deepSleepTimeoutMinutes')}
							min="0"
							class="[&_input]:w-32"
						/>
					</div>
				{/if}
			</div>
		</div>
	</div>

	<hr class="my-4 border-t border-border" />

	<CarbonAccordion>
		<CarbonAccordionItem
			title="Additional Ports"
			subtitle={portsCount === 0 ? 'none' : portsCount + ' configured'}
			open={false}
		>
			<AdditionalPortsEditor
				bind:ports={formData.additionalPorts}
				disabled={saving}
				onchange={(ports) => (formData.additionalPorts = ports)}
			/>
		</CarbonAccordionItem>
		<CarbonAccordionItem
			title="Docker Overrides"
			subtitle={overridesCount === 0 ? 'none' : overridesCount + ' active'}
			open={false}
		>
			<DockerOverridesEditor
				bind:overrides={formData.dockerOverrides}
				disabled={saving}
				collapsible={false}
				onchange={(overrides) => (formData.dockerOverrides = overrides)}
			/>
		</CarbonAccordionItem>
		<CarbonAccordionItem title="Cluster Migration" subtitle={currentNodeName} open={true}>
			<!-- Current Placement Info -->
			<div
				class="grid grid-cols-1 gap-3 rounded-lg border border-border/50 bg-muted/40 p-3.5 text-xs sm:grid-cols-2"
			>
				<div>
					<span class="text-muted-foreground">Current Node:</span>
					<div class="mt-1 flex min-w-0 flex-wrap items-center gap-2">
						<span class="min-w-0 text-sm font-semibold [overflow-wrap:anywhere] text-foreground">
							{server.nodeId || 'unassigned'}
						</span>
						{#if nodes.find((n) => n.id === server.nodeId)?.isLocal}
							<CarbonTag type="gray" size="sm">Local</CarbonTag>
						{/if}
					</div>
				</div>
				<div>
					<span class="text-muted-foreground">Container Endpoint:</span>
					<div class="mt-1 min-w-0 font-mono [overflow-wrap:anywhere] text-foreground">
						{nodes.find((n) => n.id === server.nodeId)?.host || 'local daemon'}
					</div>
				</div>
			</div>

			<!-- Target Node Migration Form -->
			<div class="space-y-3">
				<div class="flex flex-col items-stretch gap-3 sm:flex-row sm:items-end">
					<div class="min-w-0 flex-1">
						<CarbonSelect
							id="target_node"
							label="Migrate to Target Node"
							value={targetNodeId}
							onchange={(event) => (targetNodeId = event.currentTarget.value)}
							disabled={migrating || loadingNodes}
							class="[&_select]:h-auto [&_select]:min-h-10 [&_select]:py-1.5 [&_select]:whitespace-normal"
						>
							<option value="" disabled>Select destination node...</option>
							{#each nodes as node (node.id)}
								<option value={node.id} disabled={node.id === server.nodeId || !node.enabled}>
									{nodeOptionLabel(node)}
								</option>
							{/each}
						</CarbonSelect>
					</div>

					<CarbonButton
						kind="primary"
						size="md"
						class="min-w-36 gap-2"
						onclick={handleMigrate}
						disabled={migrating || !targetNodeId || targetNodeId === server.nodeId}
					>
						{#if migrating}
							<CarbonSpinner size="sm" label="Migrating" />
							Migrating...
						{:else}
							<ArrowRightLeft class="h-4 w-4" />
							Migrate Node
						{/if}
					</CarbonButton>
				</div>

				<!-- Migration Helper & Force Bypass -->
				<div class="flex flex-col justify-between gap-2 pt-1 sm:flex-row sm:items-center">
					<p class="text-xs text-muted-foreground">
						{#if server.status === ServerStatus.RUNNING}
							<b>Live zero-downtime migration</b>: Memory & world state are synced before proxy
							rerouting.
						{:else}
							<b>Offline migration</b>: Container will be initialized on the selected node.
						{/if}
					</p>
					<div class="flex items-center gap-2 text-xs text-muted-foreground">
						<input
							id="force_migrate"
							type="checkbox"
							class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
							bind:checked={forceMigrate}
							disabled={migrating}
						/>
						<label
							for="force_migrate"
							class="cursor-pointer font-sans text-xs text-muted-foreground"
						>
							Bypass capacity checks
						</label>
					</div>
				</div>

				{#if migrating && migrationStep}
					<div
						class="flex animate-pulse items-center gap-2 rounded-md border border-primary/20 bg-primary/10 p-3 text-xs text-primary"
					>
						<CarbonSpinner size="sm" label="Migrating" />
						<span>{migrationStep}</span>
					</div>
				{/if}
			</div>
		</CarbonAccordionItem>
	</CarbonAccordion>

	<hr class="my-4 border-t border-border" />

	<div class="flex flex-col items-stretch justify-end gap-2 pt-2 sm:flex-row sm:items-center">
		{#if editPlan.canSchedule}
			<CarbonButton
				kind="secondary"
				size="sm"
				class="gap-2"
				onclick={requestSchedule}
				disabled={!canRequestSchedule || accountBusy}
				title={scheduleBlockedTitle ||
					(pendingBatch
						? 'Add these server settings to the reviewed scheduled batch'
						: 'Stage these server settings; they apply only on the next restart')}
			>
				<CalendarClock class="h-4 w-4" />
				{scheduleActionLabel}
			</CarbonButton>
		{/if}
		<CarbonButton
			kind="primary"
			size="sm"
			class="min-w-[120px] gap-2"
			onclick={handleSave}
			disabled={!editPlan.canSaveImmediately || accountBusy}
			title={!editPlan.canSaveImmediately && editPlan.changed.length > 0
				? saveBlockedReason || 'No changed settings can be saved now.'
				: editPlan.leftovers.length > 0
					? `Save the settings that can be applied now. ${saveBlockedReason}`.trim()
					: 'Save the settings that can be applied now'}
		>
			{#if saving}
				<CarbonSpinner size="sm" label="Saving" />
			{:else}
				<Save class="h-4 w-4" />
			{/if}
			{saveLabel}
		</CarbonButton>
	</div>
	{#if editPlan.canSchedule && scheduleBlockedReason}
		<p class="pt-2 text-right text-xs text-muted-foreground" role="status">
			{scheduleBlockedReason}
		</p>
	{/if}
	{#if saveBlockedReason}
		<p class="pt-2 text-right text-xs text-warning-text" role="status">
			{saveBlockedReason}
		</p>
	{/if}
	<div
		class="server-settings-bar-clearance"
		data-server-settings-bar-clearance
		aria-hidden="true"
	></div>
</div>
<CarbonConfirm
	bind:open={confirmOpen}
	title={confirmTitle}
	message={confirmMessage}
	confirmLabel="Migrate Server"
	onconfirm={confirmMigrate}
	onclose={() => (pendingMigrate = null)}
/>

<style>
	/*
	 * Overview owns its own scrollport inside the tab panel body. Reserve the
	 * floating bar's published height here too, so focusing Memory or another
	 * late field scrolls it clear instead of leaving it behind the bar. The
	 * surrounding ServerTabPanel also opts into the shared reserve contract.
	 */
	.server-settings-body {
		scroll-padding-bottom: calc(var(--carbon-floating-bar-clearance, 0px) + var(--carbon-space-4));
	}

	.server-settings-bar-clearance {
		block-size: calc(var(--carbon-floating-bar-clearance, 0px) + var(--carbon-space-4));
	}
</style>
