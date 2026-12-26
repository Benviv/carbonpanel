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
	import { onDestroy } from 'svelte';
	import {
		Upload,
		Download,
		Trash2,
		FileText,
		X,
		Boxes,
		Search,
		Check,
		Ban,
		RefreshCw,
		CalendarClock
	} from '@lucide/svelte';
	import { resolve } from '$app/paths';
	import { rpcClient, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { PANEL_TRANSPORT_KIND } from '$lib/api/panel-transport';
	import { toast } from 'svelte-sonner';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import { ConfigApplyWindow } from '$lib/proto/carbonpanel/v1/config_pb';
	import type { Mod } from '$lib/proto/carbonpanel/v1/mod_pb';
	import {
		ExecutionStatus,
		ScheduleType,
		TaskStatus,
		TaskType,
		type ScheduledTask,
		type TaskExecution
	} from '$lib/proto/carbonpanel/v1/task_pb';
	import { formatBytes } from '$lib/utils';
	import {
		canManageContent,
		contentDirectoryFor,
		contentNounFor
	} from '$lib/features/mods/loader-directories';
	import {
		buildPolicyConfig,
		buildUpdateSelections,
		currentUpdateSelectionIds,
		DEFAULT_POLICY_STATE,
		isCurrentServer,
		modSelectionKey,
		policyFromPersistedTask,
		policyScheduleStatusLabel,
		pruneUpdateSelections,
		updateCandidateFingerprint,
		updateStateClass,
		type PolicyFormState
	} from '$lib/mod-update-ui';
	import { summarizeModUpdateCheck } from '$lib/utils/mod-update-summary';
	import { uploadFile, cancelUpload, type UploadProgress } from '$lib/utils/chunked-upload';
	import ModBrowserDialog from '$lib/components/mod-browser-dialog.svelte';
	import {
		CarbonTag,
		CarbonInlineLoading,
		CarbonButton,
		CarbonConfirm,
		CarbonModal,
		CarbonSpinner,
		CarbonDataTable,
		CarbonEmptyState,
		CarbonErrorState
	} from '$lib/components/carbon';
	import ServerTabPanel from '$lib/components/server-ui/ServerTabPanel.svelte';

	interface Props {
		server: Server;
		active?: boolean;
		/** Explicit override for embedding and tests; defaults to the transport kind. */
		readOnly?: boolean;
	}

	let { server, active = false, readOnly: readOnlyOverride }: Props = $props();

	let mods = $state<Mod[]>([]);
	let loading = $state(true);
	// The demo only implements ListMods (plus the seeded file download). Toggle,
	// upload, browse-install and delete stay typed Unavailable.
	const readOnly = readOnlyOverride ?? (PANEL_TRANSPORT_KIND as string) === 'public-demo';
	// E1: a failed load must never render as the "No content installed" success
	// state; the error carries its own retry affordance.
	let loadError = $state('');
	let uploading = $state(false);
	let uploadProgress = $state<UploadProgress | null>(null);
	let currentUploadFilename = $state('');
	let uploadAbortController = $state<AbortController | null>(null);
	let fileInput = $state<HTMLInputElement | null>(null);
	let browserDialogOpen = $state(false);

	let searchQuery = $state('');
	let modFilter = $state<'all' | 'enabled' | 'disabled'>('all');

	// One noun and one directory come from the resolved loader so every state
	// (search, empty, error, chip) speaks the same language as the installed
	// directory.
	let contentDirectory = $derived(contentDirectoryFor(server.modLoader));
	let contentNoun = $derived(contentNounFor(server.modLoader));
	let contentPlural = $derived(`${contentNoun}s`);
	let configurationHref = $derived(
		`${resolve('/servers/[id]', { id: server.id })}?tab=configuration`
	);

	let hasLoaded = false;
	let requestNumber = 0;
	// Status-strip ownership: update checks take a token so an older in-flight
	// check can never overwrite a newer result on the strip.
	let statusNumber = 0;
	let updateStatus = $state('');
	// A check runs against an already-listed set. Keeping it separate from
	// `loading` leaves the rows on screen while the provider is queried.
	let checking = $state(false);
	let previousServerId = $state(server.id);

	// E3: per-row pending state so double-clicks cannot double-apply.
	let busyMods = $state<Record<string, 'toggle' | 'delete'>>({});

	// OSS-424 manual review and apply. Selection is explicit: a preview never
	// stages bytes on its own, and only state=available rows can be selected.
	let selectedUpdates = $state<string[]>([]);
	// The reviewed candidate identity for each checked row. A selection is only
	// stageable while the current preview still matches this fingerprint.
	let selectedUpdateFingerprints = $state<Record<string, string>>({});
	// True only while `mods` came from a check that attached previews. A plain
	// reload returns no previews, so their absence must not invalidate a review.
	let previewsSupplied = $state(false);
	// Why a selection was dropped, kept apart from the check summary so a later
	// status update cannot hide it.
	let selectionNotice = $state('');
	let updateWindow = $state<'next' | 'time' | 'idle'>('next');
	let applyAtLocal = $state('');
	let idleMinutes = $state(15);
	let stagingUpdates = $state(false);
	let stagingGeneration = 0;

	// OSS-425 per-server opt-in policy. The policy is a typed mod_update task;
	// TaskService owns schedule, timezone, next/last run and bounded retries.
	let policyTask = $state<ScheduledTask | null>(null);
	let savedPolicyState = $state<PolicyFormState>({ ...DEFAULT_POLICY_STATE });
	let policyEnabled = $state(false);
	let policyMalformed = $state(false);
	let policyCron = $state(DEFAULT_POLICY_STATE.cron);
	let policyTimezone = $state(DEFAULT_POLICY_STATE.timezone);
	let policyExcluded = $state(DEFAULT_POLICY_STATE.excludedProjects);
	let policyMax = $state(DEFAULT_POLICY_STATE.maxPerRun);
	let policySkipRunning = $state(true);
	// Whether the operator (or a persisted config) has an explicit value. An
	// omitted persisted setting stays omitted on save so the scheduler's zero
	// value is not silently replaced.
	let policySkipRunningExplicit = $state(true);
	let policyWindow = $state<'next_restart' | 'idle'>(DEFAULT_POLICY_STATE.window);
	let policyIdleMinutes = $state(DEFAULT_POLICY_STATE.idleMinutes);
	let policyValidationError = $state('');
	let policyValidationField = $state<'max' | 'idle' | ''>('');
	let policyLastOutcome = $state('No runs yet');
	let policySaving = $state(false);
	let policyLoading = $state(false);
	// The policy form is 555 px tall on a phone. Inline it consumed the whole
	// mods pane and left the list at 0 px, so it opens in a dialog instead.
	let policyOpen = $state(false);
	let policyLoadedServer = $state<string | null>(null);
	let policyReady = $derived(policyLoadedServer === server.id);
	let loadedPolicyOptIn = false;
	let policyGeneration = 0;
	onDestroy(() => {
		policyGeneration++;
	});

	let availableUpdates = $derived(mods.filter((mod) => mod.updatePreview?.state === 'available'));

	let currentSelectedUpdates = $derived(
		currentUpdateSelectionIds(mods, selectedUpdates, selectedUpdateFingerprints)
	);

	function toggleUpdateSelection(mod: Mod) {
		if (readOnly || mod.updatePreview?.state !== 'available') return;
		selectionNotice = '';
		const key = modSelectionKey(mod);
		if (selectedUpdates.includes(key)) {
			selectedUpdates = selectedUpdates.filter((selected) => selected !== key);
			const fingerprints = { ...selectedUpdateFingerprints };
			delete fingerprints[key];
			selectedUpdateFingerprints = fingerprints;
		} else {
			selectedUpdates = [...selectedUpdates, key];
			selectedUpdateFingerprints = {
				...selectedUpdateFingerprints,
				[key]: updateCandidateFingerprint(mod.updatePreview)
			};
		}
	}

	function applyWindowEnum(): ConfigApplyWindow {
		if (updateWindow === 'time') return ConfigApplyWindow.AT_TIME;
		if (updateWindow === 'idle') return ConfigApplyWindow.IDLE;
		return ConfigApplyWindow.NEXT_RESTART;
	}

	function timestampLabel(value: { seconds: bigint | number } | undefined): string {
		if (!value || !value.seconds) return '—';
		return new Date(Number(value.seconds) * 1000).toLocaleString();
	}

	function applyPolicyState(state: PolicyFormState, hasTask: boolean) {
		policyEnabled = state.enabled;
		loadedPolicyOptIn = state.enabled;
		policyMalformed = state.malformed === true;
		policyCron = state.cron;
		policyTimezone = state.timezone;
		policyExcluded = state.excludedProjects;
		policyMax = state.maxPerRun;
		policySkipRunning = state.skipWhenRunning ?? false;
		policySkipRunningExplicit = state.skipWhenRunning !== undefined || !hasTask;
		policyWindow = state.window;
		policyIdleMinutes = state.idleMinutes;
	}

	function openPolicyDialog() {
		if (readOnly) return;
		policyValidationError = '';
		policyValidationField = '';
		applyPolicyState(savedPolicyState, policyTask !== null);
		policyOpen = true;
	}

	function closePolicyDialog() {
		if (policySaving) return;
		policyOpen = false;
		policyValidationError = '';
		policyValidationField = '';
		applyPolicyState(savedPolicyState, policyTask !== null);
	}

	function commitPolicySnapshot(savedTask: ScheduledTask | null) {
		policyTask = savedTask;
		savedPolicyState = policyFromPersistedTask(savedTask);
		loadedPolicyOptIn = savedPolicyState.enabled;
	}

	let policyNextRun = $derived(
		timestampLabel(policyTask?.status === TaskStatus.ENABLED ? policyTask.nextRun : undefined)
	);
	let policyScheduleStatus = $derived(
		policyScheduleStatusLabel(policyTask?.status, TaskStatus, policyMalformed)
	);
	let policyLastRun = $derived(timestampLabel(policyTask?.lastRun));

	async function loadPolicy() {
		if (readOnly || !canHaveMods() || policyLoading) return;
		const serverId = server.id;
		const generation = policyGeneration;
		const current = () => generation === policyGeneration && isCurrentServer(serverId, server.id);
		try {
			policyLoading = true;
			const response = await rpcClient.task.listTasks({ serverId });
			if (!current()) return;
			const task = response.tasks.find((candidate) => candidate.taskType === TaskType.MOD_UPDATE);
			policyTask = task ?? null;
			const state = policyFromPersistedTask(task ?? null);
			savedPolicyState = { ...state };
			applyPolicyState(state, Boolean(task));
			policyValidationError = '';
			policyValidationField = '';
			policyLoadedServer = serverId;
			if (task) {
				const history = await rpcClient.task.listTaskExecutions({ taskId: task.id, limit: 1 });
				if (!current()) return;
				const latest: TaskExecution | undefined = history.executions[0];
				if (latest) {
					const outcome =
						latest.status === ExecutionStatus.FAILED
							? `Failed: ${latest.error || 'unknown error'}`
							: latest.status === ExecutionStatus.TIMEOUT
								? 'Timed out'
								: latest.status === ExecutionStatus.COMPLETED
									? latest.output || 'Completed'
									: latest.status === ExecutionStatus.SKIPPED
										? `Skipped${latest.error ? `: ${latest.error}` : ''}`
										: latest.status === ExecutionStatus.CANCELLED
											? 'Cancelled'
											: latest.status === ExecutionStatus.PENDING
												? 'Pending'
												: latest.status === ExecutionStatus.RUNNING
													? 'Running'
													: 'Last run recorded';
					policyLastOutcome = `${outcome} (${timestampLabel(latest.startedAt)})`;
				} else {
					policyLastOutcome = 'No runs yet';
				}
			} else {
				policyLastOutcome = 'No runs yet';
			}
		} catch (error) {
			if (current() && !wasRpcErrorToasted(error))
				toast.error('Failed to load the mod update policy');
		} finally {
			if (current()) policyLoading = false;
		}
	}

	async function savePolicy() {
		if (readOnly || !policyReady || policyLoading || policySaving) return;
		const parsedMax = Number(policyMax);
		if (!Number.isInteger(parsedMax) || parsedMax < 1 || parsedMax > 50) {
			policyValidationField = 'max';
			policyValidationError = 'Max per run must be a whole number between 1 and 50.';
			return;
		}
		const parsedIdle = Number(policyIdleMinutes);
		if (
			policyWindow === 'idle' &&
			(!Number.isInteger(parsedIdle) || parsedIdle < 1 || parsedIdle > 10080)
		) {
			policyValidationField = 'idle';
			policyValidationError = 'Idle minutes must be a whole number between 1 and 10080.';
			return;
		}
		policyValidationError = '';
		policyValidationField = '';
		const serverId = server.id;
		const generation = policyGeneration;
		const current = () => generation === policyGeneration && isCurrentServer(serverId, server.id);
		const task = policyTask;
		const enabled = policyEnabled;
		const explicitOptInChange = enabled !== loadedPolicyOptIn;
		const config = buildPolicyConfig({
			enabled,
			excludedProjects: policyExcluded,
			maxPerRun: parsedMax,
			skipWhenRunning: policySkipRunningExplicit ? policySkipRunning : undefined,
			window: policyWindow,
			idleMinutes: parsedIdle
		});
		try {
			policySaving = true;
			let savedTask: ScheduledTask | null;
			if (task) {
				const updated = await rpcClient.task.updateTask({
					id: task.id,
					cronExpr: policyCron,
					timezone: policyTimezone,
					config
				});
				savedTask = updated.task ?? task;
				if (current()) {
					commitPolicySnapshot(savedTask);
				}
				// Finish the mutation on the captured task even after navigation.
				if (explicitOptInChange) {
					const status = enabled ? TaskStatus.ENABLED : TaskStatus.DISABLED;
					if (savedTask.status !== status) {
						const toggled = await rpcClient.task.toggleTask({ id: task.id, status });
						savedTask = toggled.task ?? savedTask;
					}
				}
			} else {
				const created = await rpcClient.task.createTask({
					serverId,
					name: 'Automatic mod updates',
					description: 'Stages compatible Modrinth updates into the pending batch.',
					taskType: TaskType.MOD_UPDATE,
					schedule: ScheduleType.CRON,
					cronExpr: policyCron,
					timezone: policyTimezone,
					config,
					retryCount: 1,
					retryDelay: 60
				});
				savedTask = created.task ?? null;
			}
			if (!current()) return;
			commitPolicySnapshot(savedTask);
			applyPolicyState(savedPolicyState, savedTask !== null);
			toast.success('Mod update policy saved');
			await loadPolicy();
		} catch (error) {
			if (current() && !wasRpcErrorToasted(error))
				toast.error('Failed to save the mod update policy');
		} finally {
			if (current()) policySaving = false;
		}
	}

	$effect(() => {
		if (server.id !== previousServerId) {
			previousServerId = server.id;
			// E4: an in-flight upload must not import the old file into the new
			// server. Aborting and cancelling the session happens before the
			// state reset; the upload flow also re-checks the target server id.
			cancelCurrentUpload();
			// Invalidate any in-flight list/check/stage work even if navigation
			// returns to the same server (A -> B -> A) before the response lands.
			requestNumber++;
			statusNumber++;
			checking = false;
			updateStatus = '';
			selectionNotice = '';
			selectedUpdates = [];
			selectedUpdateFingerprints = {};
			updateWindow = 'next';
			applyAtLocal = '';
			idleMinutes = 15;
			mods = [];
			previewsSupplied = false;
			loading = true;
			loadError = '';
			uploading = false;
			stagingGeneration++;
			stagingUpdates = false;
			uploadProgress = null;
			currentUploadFilename = '';
			uploadAbortController = null;
			busyMods = {};
			hasLoaded = false;
			// Invalidate outstanding policy work even if navigation returns to
			// the same server before an earlier response arrives.
			policyGeneration++;
			policyTask = null;
			policyLoadedServer = null;
			policyLoading = false;
			savedPolicyState = { ...DEFAULT_POLICY_STATE };
			applyPolicyState(DEFAULT_POLICY_STATE, false);
			policyValidationError = '';
			policyValidationField = '';
			policyLastOutcome = 'No runs yet';
			policySaving = false;
			policyOpen = false;
		}
		if (active && !hasLoaded) {
			hasLoaded = true;
			loadMods();
			loadPolicy();
		}
	});

	// A refresh can replace or withdraw the candidate an operator selected. Drop
	// only what the refresh proves stale, so a provider outage cannot discard
	// intent: a plain reload has no previews and only drops deleted rows, a check
	// clears a changed available candidate and reports it, and a row that is no
	// longer available is cleared silently because the check summary explains it.
	$effect(() => {
		const prune = pruneUpdateSelections(
			mods,
			selectedUpdates,
			selectedUpdateFingerprints,
			previewsSupplied
		);
		if (prune.kept.length === selectedUpdates.length) return;
		selectedUpdates = prune.kept;
		selectedUpdateFingerprints = prune.fingerprints;
		if (prune.changed.length > 0) {
			const files = prune.changed.map(
				(key) => mods.find((mod) => modSelectionKey(mod) === key)?.fileName ?? key
			);
			selectionNotice = `Selection cleared for ${files.join(', ')}: the installed file or offered release changed; review and select it again.`;
		}
	});

	let filteredMods = $derived.by(() => {
		let result = [...mods];
		if (modFilter === 'enabled') {
			result = result.filter((m) => m.enabled);
		} else if (modFilter === 'disabled') {
			result = result.filter((m) => !m.enabled);
		}

		if (searchQuery.trim()) {
			const q = searchQuery.toLowerCase().trim();
			result = result.filter(
				(m) =>
					m.displayName.toLowerCase().includes(q) ||
					m.fileName.toLowerCase().includes(q) ||
					(m.description && m.description.toLowerCase().includes(q))
			);
		}
		return result;
	});

	function startUpdateCheck() {
		if (checking || loading || uploading || stagingUpdates || !mods.length) return;
		void loadMods(true);
	}

	async function loadMods(checkUpdates = false) {
		const serverId = server.id;
		const request = ++requestNumber;
		const isCurrent = () => request === requestNumber && server.id === serverId;
		// Only a check writes the status strip; plain refreshes never do.
		const statusToken = checkUpdates ? ++statusNumber : 0;
		const ownsStatus = () => statusToken !== 0 && statusToken === statusNumber;
		// The check trigger keeps focus while a check runs: it is only
		// aria-disabled, never natively disabled, so Enter/Space do not send a
		// keyboard user back to the top of the page. Restore focus defensively
		// if an unrelated path did drop it to the document.
		const focused = document.activeElement instanceof HTMLElement ? document.activeElement : null;
		checking = checkUpdates;
		if (checkUpdates) {
			updateStatus = 'Checking installed files for compatible releases…';
		}
		// A vanilla server has no mods directory, and asking for one returns an
		// error the RPC interceptor turns into a toast - on a tab that already
		// explains the server cannot take mods. Do not make the call.
		if (!canHaveMods()) {
			mods = [];
			previewsSupplied = false;
			loading = false;
			checking = false;
			return;
		}
		try {
			// A check keeps the current rows visible; only the first load (or a
			// mutation-triggered refresh) replaces them with the loading state.
			if (!checkUpdates) loading = true;
			// checkUpdates hashes every installed jar server-side, so it only
			// rides along when the operator explicitly asks for a check.
			const response = await rpcClient.mod.listMods({ serverId, checkUpdates });
			if (!isCurrent()) return;
			mods = response.mods;
			previewsSupplied = checkUpdates;
			loadError = '';
			if (checkUpdates) {
				// A completed check supersedes the notice an earlier check left
				// behind. Clear it before the prune effect reads the new rows, so
				// this check either raises its own still-true notice or leaves
				// none; a plain reload, server change or failure keeps the old one.
				selectionNotice = '';
			}
			if (checkUpdates && ownsStatus()) {
				updateStatus = summarizeModUpdateCheck(mods.map((mod) => mod.updatePreview?.state));
			}
		} catch (error) {
			if (isCurrent()) {
				if (checkUpdates) {
					// A failed check does not invalidate the rows already on
					// screen: keep the list and report the failure on the status
					// strip instead of replacing it with the load-error state
					// (idx 44).
					if (ownsStatus()) updateStatus = 'Update check failed. Try again.';
				} else {
					// E1: record the failure so the error state renders instead of
					// the empty state, with a retry affordance.
					loadError = `Failed to read the installed ${contentPlural} from the server.`;
				}
				// E2: the interceptor already toasted the formatted RPC error.
				if (!wasRpcErrorToasted(error))
					toast.error(checkUpdates ? 'Failed to check for updates' : 'Failed to load mods');
			}
		} finally {
			if (isCurrent()) {
				loading = false;
				checking = false;
				if (focused && !document.activeElement?.isConnected) focused.focus();
				else if (focused && document.activeElement === document.body) focused.focus();
			}
		}
	}

	// Sonner anchors toasts to the bottom-right of the viewport, which is where
	// the apply bar sits on a phone. A refusal toast then covered the Stage
	// button. The Stage-path notices go to the top on narrow screens; desktop
	// keeps the app default position.
	function toastStageOutcome(message: string) {
		const narrow =
			typeof window !== 'undefined' &&
			typeof window.matchMedia === 'function' &&
			window.matchMedia('(max-width: 639px)').matches;
		toast.error(message, narrow ? { position: 'top-center' } : undefined);
	}

	async function stageSelectedUpdates() {
		if (readOnly || checking || loading || uploading || stagingUpdates) return;
		const selections = buildUpdateSelections(
			mods,
			currentSelectedUpdates,
			selectedUpdateFingerprints
		);
		if (selections.length === 0) return;

		let applyAtUnix = 0;
		if (updateWindow === 'time') {
			const parsed = new Date(applyAtLocal).getTime();
			if (!applyAtLocal || !Number.isFinite(parsed)) {
				toastStageOutcome('Choose a valid apply time');
				return;
			}
			applyAtUnix = Math.floor(parsed / 1000);
		}
		if (updateWindow === 'idle' && (!Number.isInteger(idleMinutes) || idleMinutes <= 0)) {
			toastStageOutcome('Idle minutes must be a positive whole number');
			return;
		}

		const serverId = server.id;
		const request = ++requestNumber;
		const generation = ++stagingGeneration;
		const isCurrent = () => request === requestNumber && server.id === serverId;
		const ownsStaging = () => generation === stagingGeneration && server.id === serverId;

		try {
			stagingUpdates = true;
			const response = await rpcClient.mod.updateMod({
				serverId,
				updateSelections: selections,
				updateWindow: applyWindowEnum(),
				updateApplyAtUnix: BigInt(applyAtUnix),
				updateIdleMinutes: updateWindow === 'idle' ? idleMinutes : 0
			});
			if (!isCurrent()) return;
			const staged = response.stagedUpdates.filter((row) => row.outcome === 'staged').length;
			const alreadyStaged = response.stagedUpdates.filter(
				(row) => row.outcome === 'already_staged' || row.outcome === 'already_selected'
			).length;
			const retryable = response.stagedUpdates.filter((row) => row.outcome === 'retryable').length;
			const refused = response.stagedUpdates.length - staged - alreadyStaged - retryable;
			statusNumber++;
			const parts = [`Staged ${staged} update(s) for the pending batch`];
			if (alreadyStaged) parts.push(`${alreadyStaged} already staged`);
			if (retryable) parts.push(`${retryable} retryable`);
			if (refused) parts.push(`${refused} refused and left untouched`);
			updateStatus = `${parts.join('; ')}.`;
			selectionNotice = '';
			selectedUpdates = [];
			selectedUpdateFingerprints = {};
			if (staged > 0) {
				toast.success(`${staged} ${staged === 1 ? contentNoun : contentPlural} update(s) staged`);
				// The refresh starts a newer request generation. End this
				// stage's ownership before waiting so its finally does not
				// reopen the button over the refresh.
				stagingUpdates = false;
				await loadMods(true);
			} else {
				toastStageOutcome('No update was staged. Recheck the installed files and try again.');
			}
		} catch (error) {
			if (isCurrent() && !wasRpcErrorToasted(error))
				toastStageOutcome(`Failed to stage ${contentNoun} updates`);
		} finally {
			if (ownsStaging()) stagingUpdates = false;
		}
	}

	async function handleFileSelect(event: Event) {
		const input = event.target as HTMLInputElement;
		// Snapshot the selection: `input.files` is a live FileList that a stale
		// batch's `input.value = ''` empties, so the winning batch would
		// otherwise toast a count of 0 after every file was staged (OSS-807).
		const files = Array.from(input.files ?? []);
		if (files.length === 0) return;

		// E4: the upload is bound to the server it was started on. A server
		// switch aborts it and the import re-checks the target before running.
		const targetServerId = server.id;
		// The batch keeps its own controller reference: a server switch tears
		// the shared state down (sets it to null), and the remaining files
		// must see the aborted signal instead of dereferencing a nulled
		// controller and reporting a misleading "failed to upload" toast.
		const batchController = new AbortController();
		uploadAbortController = batchController;
		uploading = true;

		try {
			for (const file of files) {
				if (batchController.signal.aborted) break;
				currentUploadFilename = file.name;
				uploadProgress = null;

				const result = await uploadFile(file, {
					onProgress: (progress) => {
						uploadProgress = progress;
					},
					signal: batchController.signal
				});

				// Ownership is by controller identity: a newer batch on the same
				// server replaced the shared controller, so this stale loop must
				// stop instead of importing into the new batch's session.
				if (uploadAbortController !== batchController) break;
				if (server.id !== targetServerId) {
					toast.info(`Server changed — upload of ${file.name} was discarded`);
					continue;
				}
				await rpcClient.mod.importUploadedMod({
					serverId: targetServerId,
					uploadSessionId: result.sessionId,
					displayName: file.name,
					description: ''
				});
				if (server.id !== targetServerId || batchController.signal.aborted) break;
			}
			if (
				server.id === targetServerId &&
				!batchController.signal.aborted &&
				uploadAbortController === batchController
			) {
				toast.success(`Staged ${files.length} mod(s) for the next apply window`);
				await loadMods();
			}
		} catch (error: unknown) {
			if (error instanceof Error && error.message === 'Upload cancelled') {
				toast.info('Upload cancelled');
			} else if (!wasRpcErrorToasted(error)) {
				toast.error('Failed to upload mod');
			}
		} finally {
			// Only the batch that still owns the shared controller may normalize
			// the upload UI: a stale batch finishing after a newer one started
			// must not null the newer controller or hide its progress (idx 34).
			if (uploadAbortController === batchController) {
				uploading = false;
				uploadProgress = null;
				currentUploadFilename = '';
				uploadAbortController = null;
			}
			input.value = '';
		}
	}

	function cancelCurrentUpload() {
		if (uploadAbortController) {
			uploadAbortController.abort();
		}
		if (uploadProgress?.sessionId) {
			cancelUpload(uploadProgress.sessionId).catch(() => {});
		}
	}

	async function toggleMod(mod: Mod) {
		if (busyMods[mod.id]) return;
		busyMods = { ...busyMods, [mod.id]: 'toggle' };
		try {
			await rpcClient.mod.updateMod({
				serverId: server.id,
				modId: mod.id,
				enabled: !mod.enabled,
				displayName: mod.displayName,
				description: mod.description
			});
			toast.success(`Mod ${!mod.enabled ? 'enabled' : 'disabled'}`);
			await loadMods();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) toast.error('Failed to toggle mod');
		} finally {
			const { [mod.id]: _settled, ...rest } = busyMods;
			busyMods = rest;
		}
	}

	let pendingDelete = $state<Mod | null>(null);
	let confirmOpen = $state(false);

	async function deleteMod(mod: Mod) {
		pendingDelete = mod;
		confirmOpen = true;
	}

	async function confirmDeleteMod() {
		const mod = pendingDelete;
		if (!mod || busyMods[mod.id]) return;
		busyMods = { ...busyMods, [mod.id]: 'delete' };
		try {
			await rpcClient.mod.deleteMod({
				serverId: server.id,
				modId: mod.id
			});
			toast.success('Mod deleted');
			await loadMods();
		} catch (error) {
			if (!wasRpcErrorToasted(error)) toast.error('Failed to delete mod');
		} finally {
			const { [mod.id]: _settled, ...rest } = busyMods;
			busyMods = rest;
			pendingDelete = null;
		}
	}

	async function downloadMod(mod: Mod) {
		try {
			const response = await rpcClient.file.getFile({
				serverId: server.id,
				path: `${contentDirectory}/${mod.fileName}`
			});
			const blob = new Blob([new Uint8Array(response.content)]);
			const url = URL.createObjectURL(blob);
			const a = document.createElement('a');
			a.href = url;
			a.download = mod.fileName;
			a.click();
			URL.revokeObjectURL(url);
		} catch (error) {
			if (!wasRpcErrorToasted(error)) toast.error('Failed to download mod');
		}
	}

	function canHaveMods(): boolean {
		return canManageContent(server.modLoader);
	}
</script>

<ServerTabPanel
	title="Mod & Plugin Management"
	description={canHaveMods()
		? `Manage extensions in the container ${contentDirectory} directory`
		: 'Vanilla Minecraft does not support external mod injection'}
>
	{#snippet chip()}
		{#if canHaveMods()}
			<CarbonTag type="teal" size="sm">{contentDirectory}/</CarbonTag>
		{/if}
	{/snippet}
	{#snippet actions()}
		{#if canHaveMods() && readOnly}
			<CarbonTag type="gray" size="sm">Read-only demo</CarbonTag>
		{:else if canHaveMods()}
			<!--
				Icon-only below sm. The full label otherwise wraps onto a third
				action row at 390 px and takes the height the mod list needs. One
				element only, so the tab order and accessible name stay stable.
			-->
			<CarbonButton
				kind="secondary"
				size="sm"
				class="max-sm:px-2! {checking ? 'opacity-50' : ''}"
				disabled={loading || uploading || !mods.length}
				aria-disabled={checking ? 'true' : undefined}
				aria-label="Check for updates"
				title="Check for updates"
				onclick={startUpdateCheck}
			>
				<RefreshCw class="h-4 w-4 sm:hidden {checking ? 'animate-spin' : ''}" />
				<span class="hidden sm:inline">Check for updates</span>
			</CarbonButton>
			<CarbonButton kind="primary" size="sm" onclick={() => (browserDialogOpen = true)}>
				<Boxes class="h-4 w-4" />
				<span>Browse & Install</span>
			</CarbonButton>
			<CarbonButton
				kind="secondary"
				size="sm"
				onclick={() => fileInput?.click()}
				disabled={uploading}
			>
				{#if uploading}
					<CarbonSpinner size="sm" label="Uploading mod" />
				{:else}
					<Upload class="h-4 w-4" />
				{/if}
				<span class="sm:hidden">Upload</span>
				<span class="hidden sm:inline">Upload .jar</span>
			</CarbonButton>
			<!--
				The policy used to be an inline disclosure. Its form is taller than
				the pane on a phone, which collapsed the list to 0 px and clipped
				the fields. It now opens in a dialog; the narrow trigger is
				icon-only with a stable accessible name, like Check.
			-->
			<CarbonButton
				kind="secondary"
				size="sm"
				class="max-sm:px-2!"
				aria-label="Automatic update policy"
				title="Automatic update policy"
				onclick={openPolicyDialog}
			>
				<CalendarClock class="h-4 w-4 sm:hidden" />
				<span class="hidden sm:inline">Automatic update policy</span>
			</CarbonButton>
			<input
				bind:this={fileInput}
				type="file"
				multiple
				accept=".jar,.zip"
				onchange={handleFileSelect}
				class="hidden"
			/>
		{/if}
	{/snippet}
	<!--
		Always mounted: a live region must already be in the accessibility tree
		before its text changes, or a screen reader may not announce the update.
		An empty region renders no line box, so it adds no gap before the update
		bar below.
	-->
	<p role="status" class="px-3 text-sm text-warning-text">{selectionNotice}</p>
	{#if !readOnly && availableUpdates.length > 0}
		<!--
			One compact control per row on a phone: an inline label beside the
			input keeps the three window choices and their inputs, while the
			Stage action gets its own full-width row. The stacked desktop form
			(sm+) keeps the labels above their inputs.
		-->
		<div
			class="flex flex-col gap-2 border border-border bg-card p-2 sm:flex-row sm:items-end sm:gap-3 sm:p-3"
		>
			<div class="flex min-w-0 flex-1 items-center gap-2 sm:block sm:flex-none">
				<label
					for="mod-update-window"
					class="shrink-0 font-mono text-xs text-muted-foreground uppercase sm:mb-1 sm:block"
				>
					Apply window
				</label>
				<select
					id="mod-update-window"
					bind:value={updateWindow}
					class="h-8 min-w-0 flex-1 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none sm:flex-none"
				>
					<option value="next">Next restart</option>
					<option value="time">At a chosen time (browser local)</option>
					<option value="idle">When the server is empty</option>
				</select>
			</div>
			{#if updateWindow === 'time'}
				<div class="flex min-w-0 flex-1 items-center gap-2 sm:block sm:flex-none">
					<label
						for="mod-update-apply-at"
						class="shrink-0 font-mono text-xs text-muted-foreground uppercase sm:mb-1 sm:block"
					>
						Apply at
					</label>
					<input
						id="mod-update-apply-at"
						type="datetime-local"
						bind:value={applyAtLocal}
						class="h-8 min-w-0 flex-1 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none sm:flex-none"
					/>
				</div>
			{/if}
			{#if updateWindow === 'idle'}
				<div class="flex min-w-0 flex-1 items-center gap-2 sm:block sm:flex-none">
					<label
						for="mod-update-idle"
						class="shrink-0 font-mono text-xs text-muted-foreground uppercase sm:mb-1 sm:block"
					>
						Idle minutes
					</label>
					<input
						id="mod-update-idle"
						type="number"
						min="1"
						bind:value={idleMinutes}
						class="h-8 w-24 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
					/>
				</div>
			{/if}
			<CarbonButton
				kind="primary"
				size="sm"
				class="w-full justify-center sm:w-auto"
				disabled={stagingUpdates ||
					checking ||
					loading ||
					uploading ||
					currentSelectedUpdates.length === 0}
				onclick={stageSelectedUpdates}
			>
				Stage {currentSelectedUpdates.length} selected update{currentSelectedUpdates.length === 1
					? ''
					: 's'}
			</CarbonButton>
		</div>
	{/if}
	{#snippet toolbar()}
		{#if canHaveMods() && !loading && !loadError}
			<div
				class="flex flex-col items-stretch justify-between gap-3 p-3 sm:flex-row sm:items-center"
			>
				<div class="relative max-w-md flex-1">
					<Search
						class="absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground"
					/>
					<input
						type="search"
						placeholder="Search installed {contentPlural}..."
						bind:value={searchQuery}
						onkeydown={(e) => e.key === 'Escape' && (searchQuery = '')}
						class="h-8 w-full rounded-none border-b border-border bg-card pr-3 pl-8 text-xs text-foreground placeholder-muted-foreground focus:border-b-2 focus:border-primary focus:outline-none"
					/>
				</div>
				<div class="flex items-center gap-1">
					<button
						type="button"
						onclick={() => (modFilter = 'all')}
						aria-pressed={modFilter === 'all'}
						class="cursor-pointer rounded-none border px-2.5 py-1 font-mono text-xs uppercase transition-colors {modFilter ===
						'all'
							? 'border-primary bg-primary text-white'
							: 'border-border bg-card text-muted-foreground hover:bg-secondary'}"
					>
						All ({mods.length})
					</button>
					<button
						type="button"
						onclick={() => (modFilter = 'enabled')}
						aria-pressed={modFilter === 'enabled'}
						class="cursor-pointer rounded-none border px-2.5 py-1 font-mono text-xs uppercase transition-colors {modFilter ===
						'enabled'
							? 'border-success bg-success text-white'
							: 'border-success/50 bg-card text-success-text hover:bg-secondary'}"
					>
						Enabled ({mods.filter((m) => m.enabled).length})
					</button>
					<button
						type="button"
						onclick={() => (modFilter = 'disabled')}
						aria-pressed={modFilter === 'disabled'}
						class="cursor-pointer rounded-none border px-2.5 py-1 font-mono text-xs uppercase transition-colors {modFilter ===
						'disabled'
							? 'border-border bg-secondary text-foreground'
							: 'border-border/60 bg-card text-muted-foreground hover:bg-secondary'}"
					>
						Disabled ({mods.filter((m) => !m.enabled).length})
					</button>
				</div>
			</div>
		{/if}
	{/snippet}

	<!-- Status strip: one place the eye checks after any operation. Upload
		progress lives inline here instead of in its own floating bar. Always
		mounted so screen readers see live updates reliably. -->
	<div class="border-y border-border bg-card px-3 py-2" role="status">
		<div class="flex items-center gap-2 text-sm text-muted-foreground">
			{#if checking}
				<CarbonSpinner size="sm" label="Checking installed {contentPlural} for updates" />
			{/if}
			<span class="min-w-0 flex-1">{updateStatus}</span>
		</div>
		{#if uploading && uploadProgress}
			<div class="mt-2 text-xs">
				<div class="mb-1 flex items-center justify-between">
					<span class="truncate font-mono text-foreground">
						Uploading: {currentUploadFilename}
					</span>
					<div class="flex items-center gap-2">
						<span class="font-mono text-accent-text">
							{uploadProgress.percentComplete.toFixed(0)}%
						</span>
						<button
							type="button"
							onclick={cancelCurrentUpload}
							class="p-0.5 text-destructive-text hover:text-foreground"
							title="Cancel upload"
							aria-label="Cancel upload"
						>
							<X class="h-3.5 w-3.5" />
						</button>
					</div>
				</div>
				<div class="h-1.5 w-full rounded-none border border-border bg-background">
					<div
						class="h-full rounded-none bg-primary transition-all"
						style="width: {uploadProgress.percentComplete}%"
					></div>
				</div>
				<p class="mt-1 font-mono text-xs text-muted-foreground">
					{formatBytes(uploadProgress.bytesUploaded)} / {formatBytes(uploadProgress.totalBytes)}
				</p>
			</div>
		{/if}
	</div>

	<div class="min-h-0 flex-1 overflow-auto bg-background" aria-busy={checking ? 'true' : undefined}>
		{#if !canHaveMods()}
			<div class="p-6">
				<CarbonEmptyState
					title="This server type doesn't load mods or plugins"
					description="To install mods or plugins, configure this server to use Fabric, Forge, NeoForge, Paper, or Purpur."
					actionLabel="Open Configuration"
					actionHref={configurationHref}
				/>
			</div>
		{:else if loading}
			<div class="flex items-center justify-center p-12">
				<CarbonInlineLoading description="Reading {contentDirectory}/ directory..." />
			</div>
		{:else if loadError}
			<!-- E1: a failed load is never rendered as the empty state. -->
			<div class="p-6">
				<CarbonErrorState
					title="Couldn't load installed {contentPlural}"
					message={loadError}
					retryLabel="Retry"
					onretry={() => loadMods()}
				/>
			</div>
		{:else if mods.length === 0}
			<div class="p-6">
				{#if readOnly}
					<CarbonEmptyState
						title="No {contentPlural} installed"
						description="This demo server has no seeded mods or plugins."
					/>
				{:else}
					<CarbonEmptyState
						title="No {contentPlural} installed"
						description="Browse the repository or upload .jar files directly."
						actionLabel="Browse & install"
						onaction={() => (browserDialogOpen = true)}
					/>
				{/if}
			</div>
		{:else if filteredMods.length === 0}
			<div class="p-8 text-center text-xs text-muted-foreground">
				No {contentPlural} match the search query or filter.
			</div>
		{:else}
			<div class="installed-mods-table">
				<CarbonDataTable
					title="Installed content"
					description="{filteredMods.length} of {mods.length} in {contentDirectory}/"
				>
					{#snippet header()}
						<tr class="installed-mods-header">
							<th scope="col" class="px-3 py-2.5 text-xs font-semibold tracking-wider uppercase">
								Name
							</th>
							<th scope="col" class="px-3 py-2.5 text-xs font-semibold tracking-wider uppercase">
								Status
							</th>
							<th
								scope="col"
								class="detail px-3 py-2.5 text-xs font-semibold tracking-wider uppercase"
							>
								File
							</th>
							<th
								scope="col"
								class="detail px-3 py-2.5 text-xs font-semibold tracking-wider uppercase"
							>
								Size
							</th>
							<th
								scope="col"
								class="detail px-3 py-2.5 text-xs font-semibold tracking-wider uppercase"
							>
								Updated
							</th>
							<th scope="col" class="px-3 py-2.5 text-xs font-semibold tracking-wider uppercase">
								Update
							</th>
							<th
								scope="col"
								class="px-3 py-2.5 text-right text-xs font-semibold tracking-wider uppercase"
							>
								Actions
							</th>
						</tr>
					{/snippet}
					{#each filteredMods as mod (modSelectionKey(mod))}
						<tr class="transition-colors hover:bg-secondary">
							<td class="px-3 py-3 align-top">
								<div class="flex min-w-0 flex-col gap-1">
									<div class="flex items-center gap-2">
										<h4
											class="truncate text-sm font-medium text-foreground {mod.enabled
												? ''
												: 'line-through opacity-70'}"
										>
											{mod.displayName}
										</h4>
										{#if mod.version}
											<span
												class="border border-border bg-background px-1.5 py-0 font-mono text-xs text-muted-foreground"
											>
												{mod.version}
											</span>
										{/if}
									</div>
									{#if mod.description}
										<p class="line-clamp-1 max-w-sm font-sans text-xs text-muted-foreground">
											{mod.description}
										</p>
									{/if}
									<!-- Below 800px the table hides the File/Size/Updated
										columns; this line keeps every identifying field
										reachable in table and card layouts. -->
									<div
										class="compact-detail items-center gap-x-1.5 gap-y-0.5 font-mono text-xs text-muted-foreground"
									>
										<span class="flex min-w-0 items-center gap-1">
											<FileText class="h-3 w-3 shrink-0" />
											<span class="break-all">{mod.fileName}</span>
										</span>
										<span aria-hidden="true">·</span>
										<span>{formatBytes(Number(mod.fileSize))}</span>
										<span aria-hidden="true">·</span>
										<span>
											{#if mod.uploadedAt}
												{new Date(Number(mod.uploadedAt.seconds) * 1000).toLocaleDateString()}
											{:else}
												—
											{/if}
										</span>
									</div>
								</div>
							</td>
							<td class="mods-status-cell px-3 py-3 align-top">
								{#if readOnly}
									<span
										class="flex h-7 items-center gap-1 rounded-none border px-2 font-mono text-xs {mod.enabled
											? 'border-success bg-success/20 text-success-text'
											: 'border-border bg-background text-muted-foreground'}"
									>
										{#if mod.enabled}
											<Check class="h-3 w-3" />
											<span class="text-xs uppercase">Active</span>
										{:else}
											<Ban class="h-3 w-3" />
											<span class="text-xs uppercase">Disabled</span>
										{/if}
									</span>
								{:else}
									<button
										type="button"
										onclick={() => toggleMod(mod)}
										disabled={busyMods[mod.id] !== undefined}
										class="flex h-7 cursor-pointer items-center gap-1 rounded-none border px-2 font-mono text-xs transition-colors select-none disabled:cursor-not-allowed disabled:opacity-50 {mod.enabled
											? 'border-success bg-success/20 text-success-text'
											: 'border-border bg-background text-muted-foreground'}"
										title={mod.enabled ? 'Disable' : 'Enable'}
										aria-label="{mod.enabled ? 'Disable' : 'Enable'} {mod.displayName}"
									>
										{#if mod.enabled}
											<Check class="h-3 w-3" />
											<span class="text-xs uppercase">Active</span>
										{:else}
											<Ban class="h-3 w-3" />
											<span class="text-xs uppercase">Disabled</span>
										{/if}
									</button>
								{/if}
							</td>
							<td
								class="detail max-w-[180px] truncate px-3 py-3 align-top font-mono text-xs text-muted-foreground"
							>
								<span class="flex items-center gap-1">
									<FileText class="h-3 w-3 shrink-0" />
									<span class="truncate">{mod.fileName}</span>
								</span>
							</td>
							<td class="detail px-3 py-3 align-top font-mono text-xs text-muted-foreground">
								{formatBytes(Number(mod.fileSize))}
							</td>
							<td class="detail px-3 py-3 align-top font-mono text-xs text-muted-foreground">
								{#if mod.uploadedAt}
									{new Date(Number(mod.uploadedAt.seconds) * 1000).toLocaleDateString()}
								{:else}
									—
								{/if}
							</td>
							<td class="mods-update-cell px-3 py-3 align-top">
								{#if mod.updatePreview}
									<div class="mt-1 flex flex-wrap items-center gap-2">
										<span
											class="border px-1.5 py-0 font-mono text-xs uppercase {updateStateClass(
												mod.updatePreview.state
											)}"
										>
											{mod.updatePreview.state.replace(/_/g, ' ')}
										</span>
										{#if !readOnly && mod.updatePreview.state === 'available'}
											<label
												class="flex cursor-pointer items-center gap-1.5 text-xs text-foreground"
											>
												<input
													type="checkbox"
													checked={currentSelectedUpdates.includes(modSelectionKey(mod))}
													aria-label="Stage update for {mod.fileName}"
													onchange={() => toggleUpdateSelection(mod)}
													class="h-3.5 w-3.5 accent-primary"
												/>
												Stage this update
											</label>
										{/if}
									</div>
									{#if mod.updatePreview.installedVersion}
										<p class="mt-1 text-xs break-words text-muted-foreground">
											{mod.updatePreview.provider || 'Modrinth'} · Installed
											{mod.updatePreview.installedVersion}
											{#if mod.updatePreview.candidateVersion && mod.updatePreview.candidateVersionId !== mod.updatePreview.installedVersionId}
												· Candidate {mod.updatePreview.candidateVersion}
											{/if}
										</p>
									{/if}
									<p class="mt-1 text-sm text-muted-foreground">{mod.updatePreview.reason}</p>
								{:else}
									<span class="font-mono text-xs text-muted-foreground">—</span>
								{/if}
							</td>
							<td class="mods-actions-cell px-3 py-3 text-right align-top">
								<div class="inline-flex items-center border border-border bg-background">
									<button
										type="button"
										onclick={() => downloadMod(mod)}
										class="flex h-8 w-8 cursor-pointer items-center justify-center rounded-none border-r border-border text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground"
										title="Download {contentNoun} file"
										aria-label="Download {mod.fileName}"
									>
										<Download class="h-3.5 w-3.5" />
									</button>
									{#if !readOnly}
										<button
											type="button"
											onclick={() => deleteMod(mod)}
											disabled={busyMods[mod.id] !== undefined}
											class="flex h-8 w-8 cursor-pointer items-center justify-center rounded-none text-destructive-text transition-colors hover:bg-destructive/20 disabled:cursor-not-allowed disabled:opacity-50"
											title="Delete {mod.displayName}"
											aria-label="Delete {mod.displayName}"
										>
											<Trash2 class="h-3.5 w-3.5" />
										</button>
									{/if}
								</div>
							</td>
						</tr>
					{/each}
				</CarbonDataTable>
			</div>
		{/if}
	</div>
</ServerTabPanel>

<ModBrowserDialog bind:open={browserDialogOpen} {server} onInstalled={loadMods} />
{#if !readOnly}
	<CarbonModal
		bind:open={policyOpen}
		title="Automatic update policy"
		description="Opt in to stage compatible Modrinth updates on a schedule for this server"
		size="lg"
		beforeClose={() => !policySaving}
		onclose={closePolicyDialog}
	>
		<div class="flex flex-col gap-3 sm:flex-row sm:flex-wrap sm:items-end">
			<label class="flex w-full items-center gap-2 text-xs text-foreground">
				<input type="checkbox" bind:checked={policyEnabled} class="h-3.5 w-3.5 accent-primary" />
				Opt in to automatic updates
			</label>
			<div class="min-w-0">
				<label
					for="mod-policy-cron"
					class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
				>
					Schedule (cron)
				</label>
				<input
					id="mod-policy-cron"
					bind:value={policyCron}
					class="h-8 w-40 rounded-none border border-border bg-background px-2 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
				/>
			</div>
			<div class="min-w-0">
				<label
					for="mod-policy-tz"
					class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
				>
					Timezone
				</label>
				<input
					id="mod-policy-tz"
					bind:value={policyTimezone}
					class="h-8 w-32 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
				/>
			</div>
			<div class="min-w-0">
				<label
					for="mod-policy-excluded"
					class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
				>
					Excluded project IDs
				</label>
				<input
					id="mod-policy-excluded"
					bind:value={policyExcluded}
					placeholder="project-a, project-b"
					class="h-8 w-48 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
				/>
			</div>
			<div class="min-w-0">
				<label
					for="mod-policy-max"
					class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
				>
					Max per run
				</label>
				<input
					id="mod-policy-max"
					type="number"
					min="1"
					max="50"
					step="1"
					aria-invalid={policyValidationField === 'max' ? 'true' : undefined}
					aria-describedby={policyValidationField === 'max' ? 'mod-policy-error' : undefined}
					bind:value={policyMax}
					class="h-8 w-20 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
				/>
			</div>
			<div class="min-w-0">
				<label
					for="mod-policy-window"
					class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
				>
					Apply window
				</label>
				<select
					id="mod-policy-window"
					bind:value={policyWindow}
					onchange={() => {
						if (policyWindow !== 'idle' && policyValidationField === 'idle') {
							policyValidationError = '';
							policyValidationField = '';
						}
					}}
					class="h-8 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
				>
					<option value="next_restart">Next restart</option>
					<option value="idle">When empty</option>
				</select>
			</div>
			{#if policyWindow === 'idle'}
				<div class="min-w-0">
					<label
						for="mod-policy-idle"
						class="mb-1 block font-mono text-xs text-muted-foreground uppercase"
					>
						Idle minutes
					</label>
					<input
						id="mod-policy-idle"
						type="number"
						min="1"
						max="10080"
						step="1"
						aria-invalid={policyValidationField === 'idle' ? 'true' : undefined}
						aria-describedby={policyValidationField === 'idle' ? 'mod-policy-error' : undefined}
						bind:value={policyIdleMinutes}
						class="h-8 w-24 rounded-none border border-border bg-background px-2 text-xs text-foreground focus:border-primary focus:outline-none"
					/>
				</div>
			{/if}
			<label class="flex items-center gap-2 text-xs text-foreground">
				<input
					type="checkbox"
					bind:checked={policySkipRunning}
					onchange={() => (policySkipRunningExplicit = true)}
					class="h-3.5 w-3.5 accent-primary"
				/>
				Skip while running
			</label>
		</div>
		{#if policyValidationError}
			<p id="mod-policy-error" role="alert" class="text-xs text-destructive-text">
				{policyValidationError}
			</p>
		{/if}
		{#if policyLoading && !policyReady}
			<CarbonInlineLoading description="Loading policy" />
		{:else if !policyReady}
			<CarbonButton kind="ghost" size="sm" onclick={loadPolicy}>Retry loading policy</CarbonButton>
		{/if}
		<dl
			class="grid grid-cols-1 gap-1 border-t border-border pt-3 font-mono text-xs text-muted-foreground sm:grid-cols-2"
		>
			<div>
				<dt class="inline">Schedule:</dt>
				<dd class="inline">{policyScheduleStatus}</dd>
			</div>
			<div>
				<dt class="inline">Next run:</dt>
				<dd class="inline">{policyNextRun}</dd>
			</div>
			<div>
				<dt class="inline">Last run:</dt>
				<dd class="inline">{policyLastRun}</dd>
			</div>
			<div>
				<dt class="inline">Outcome:</dt>
				<dd class="inline break-words">{policyLastOutcome}</dd>
			</div>
		</dl>

		{#snippet footer()}
			<div class="flex w-full">
				<CarbonButton
					kind="secondary"
					size="lg"
					class="w-1/2 justify-center rounded-none"
					disabled={policySaving}
					onclick={closePolicyDialog}
				>
					Close
				</CarbonButton>
				<CarbonButton
					kind="primary"
					size="lg"
					class="w-1/2 justify-center rounded-none"
					disabled={!policyReady || policyLoading || policySaving}
					onclick={savePolicy}
				>
					Save policy
				</CarbonButton>
			</div>
		{/snippet}
	</CarbonModal>
{/if}
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete mod?"
	message="The file is removed from the server. This cannot be undone."
	confirmLabel="Delete Mod"
	danger
	confirming={Boolean(pendingDelete && busyMods[pendingDelete.id] === 'delete')}
	onconfirm={confirmDeleteMod}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.displayName}{/if}
	{/snippet}
</CarbonConfirm>

<style>
	/* Container-query collapse for the installed table: File/Size/Updated hide
		under 800px, and narrow containers fall back to a card grid (<420px).
		The compact line under the name restates the hidden fields so no
		identifying detail is lost at 390px or 320px. The wrapper div lives in
		this component, so the anchor selector matches and the :global
		descendants survive pruning. */
	.installed-mods-table {
		container-type: inline-size;
	}
	.compact-detail {
		display: none;
	}
	@container (max-width: 800px) {
		.installed-mods-table :global(.detail) {
			display: none;
		}
		.installed-mods-table :global(.compact-detail) {
			display: flex;
			flex-wrap: wrap;
		}
	}
	@container (max-width: 420px) {
		.installed-mods-table :global(thead) {
			display: none;
		}
		.installed-mods-table :global(tbody),
		.installed-mods-table :global(tr) {
			display: block;
		}
		.installed-mods-table :global(tr) {
			display: grid;
			/* The status badge keeps its intrinsic width; the update preview
			   takes the remaining column and wraps instead of collapsing it. */
			grid-template-columns: auto minmax(0, 1fr);
			gap: 6px 10px;
			padding: 12px;
		}
		.installed-mods-table :global(td) {
			padding: 0;
			min-width: 0;
		}
		.installed-mods-table :global(td:first-child) {
			grid-column: 1 / 3;
		}
		.installed-mods-table :global(.mods-status-cell) {
			grid-column: 1;
			grid-row: 2;
		}
		.installed-mods-table :global(.mods-update-cell) {
			grid-column: 2;
			grid-row: 2;
		}
		.installed-mods-table :global(.mods-actions-cell) {
			grid-column: 2;
			grid-row: 3;
		}
	}
</style>
