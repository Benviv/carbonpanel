<!-- SPDX-License-Identifier: MPL-2.0 -->

<!--
	OSS-464: floating save/undo actions over server view sections.

	One bar lists every registered section that currently holds unsaved edits
	(sections stay mounted across tab switches, so several can be dirty while
	only one is visible). "Save" runs each section's save sequentially and
	reports the first failure; "Undo" reverts each section to its loaded
	snapshot without an RPC. Eligible configuration edits can also start a
	scheduled batch, or join the open batch on its existing window; unrelated
	dirty sections stay unsaved. The server page refuses gated lifecycle actions
	while sections are dirty and calls dirtySections.requestShake(), which
	re-fires the carbon-shake animation through the data-shake attribute and
	moves focus to the bar (brief B3: "the bar shakes, focus moves to it").
-->

<script lang="ts">
	import { onMount, tick, untrack } from 'svelte';
	import { get } from 'svelte/store';
	import { fly } from 'svelte/transition';
	import { cubicOut } from 'svelte/easing';
	import { CalendarClock, Loader2, Save, Undo2 } from '@lucide/svelte';
	import { toast } from 'svelte-sonner';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { motionDuration } from '../../motion';
	import { wasRpcErrorToasted } from '$lib/api/rpc-client';
	import {
		dirtySectionEntries,
		dirtySectionScheduleRequest,
		dirtySectionShakeTick,
		dirtySections,
		type DirtySectionEntry,
		type DirtySectionSaveEligibility,
		type DirtySectionSaveTiming
	} from '../../stores/dirty-sections.svelte';
	import {
		loadScheduledBatch,
		refreshScheduledBatch,
		scheduledBatch
	} from '../../stores/scheduled-batch';
	import ScheduleChangesDialog from '../ScheduleChangesDialog.svelte';
	import {
		acknowledgeStageIdentity,
		type ScheduledStageReceipt
	} from '../../features/servers/schedule-stage-identity';
	import {
		draftFromStoredWindow,
		type ScheduleWindowDraft
	} from '../../features/servers/schedule-window';
	import { inlineRpcMessage } from '$lib/api/rpc-error';

	interface Props {
		/** Identity of the server whose sections are registered; save-all is bound to it. */
		serverId?: string;
		/** Deep-link a dirty section chip to its server-view tab. */
		onSelectSection?: (id: string) => void;
		/** Optional stable element; defaults to this bar's own anchor. */
		restoreFocusTo?: HTMLElement | null;
	}

	let { serverId, onSelectSection, restoreFocusTo = null }: Props = $props();
	const demoMode = isPublicDemoSession();

	/** Two carbon-shake cycles at --motion-slow (300ms each). */
	const shakeMs = 600;

	/**
	 * The section owns its changed-field classification. The bar only consumes
	 * the eligibility it registers, falling back to the older boolean for a
	 * section that has not adopted the richer contract yet.
	 */
	function saveEligibilityOf(entry: DirtySectionEntry): DirtySectionSaveEligibility {
		if (entry.saveEligibility) return entry.saveEligibility();
		const ready = entry.saveReady?.() !== false;
		return { canSave: ready, partial: !ready, reason: '', nextRestartOnly: false };
	}

	function hasPendingDraft(entry: DirtySectionEntry): boolean {
		return entry.hasPendingDraft?.() ?? entry.hasPendingSchedule?.() ?? false;
	}

	let savingAll = $state(false);
	let scheduleOpen = $state(false);
	let addingToBatch = $state(false);
	let shaking = $state(false);
	type TimingScheduleVoice = 'ready' | 'loading' | 'unavailable';

	let announcement = $state('');
	/**
	 * OSS-550: spoken timing state lives outside the reactive graph. Only a
	 * settled plan change may write to the live region, and an action result
	 * holds the region until the plan itself changes.
	 */
	const timingSettleMs = 700;
	let announcedTiming = '';
	let heldTiming: string | null = null;
	let spokenScheduleVoice: TimingScheduleVoice = 'ready';
	let timingBaseline = false;
	let timingTimer: number | undefined;
	let actionEpoch = 0;
	let barHost = $state<HTMLDivElement | null>(null);
	let focusAnchor = $state<HTMLElement | null>(null);
	let focusTarget = $derived(restoreFocusTo ?? focusAnchor);

	// Reading isDirty()/saving() inside a $derived tracks each section's own
	// Svelte 5 state through the registered closure, so the bar follows edits
	// and in-flight saves without the registry being involved.
	const dirtyList = $derived($dirtySectionEntries.filter((entry) => entry.isDirty()));
	const dirtyCount = $derived(dirtyList.length);
	/** A section whose save request is in flight must not be double-submitted or undone. */
	const anySaving = $derived(dirtyList.some((entry) => entry.saving()));
	const batch = $derived($scheduledBatch);
	const batchLoaded = $derived(batch.serverId === serverId && batch.loaded);
	const batchLoading = $derived(batch.serverId === serverId && batch.loading);
	const batchError = $derived(batchLoaded && !!batch.error);
	const pendingBatch = $derived(batch.serverId === serverId && batch.open);
	const batchLegacy = $derived(batchLoaded && batch.legacyCron);
	const schedulable = $derived(
		dirtyList.filter((entry) => entry.schedule && entry.scheduleReady?.() !== false)
	);
	/** Sections with at least one field the immediate save may write now. */
	const savable = $derived(dirtyList.filter((entry) => saveEligibilityOf(entry).canSave));
	/** Dirty sections whose eligible subset is only part of their changed fields. */
	const constrained = $derived(
		dirtyList.filter((entry) => {
			const eligibility = saveEligibilityOf(entry);
			return eligibility.partial || !eligibility.canSave;
		})
	);
	const canSave = $derived(savable.length > 0);
	/** Some changed field anywhere cannot be written by this immediate save. */
	const hasUnsavable = $derived(constrained.length > 0);
	/**
	 * Precise reasons from the sections themselves. A disabled Save explains
	 * the actual blocker (validation, stop-only or next-restart) instead of a
	 * blanket "stop or schedule" instruction.
	 */
	const saveConstraintReason = $derived(
		[
			...new Set(
				constrained
					.map((entry) => saveEligibilityOf(entry).reason)
					.filter((reason) => reason !== '')
			)
		].join(' ')
	);
	/**
	 * Visible timing lines come only from sections that registered their own
	 * field split. The bar never guesses a timing line for a section without
	 * a schedule path.
	 */
	const dirtyTimings = $derived(
		dirtyList.flatMap((entry) => {
			const registered: DirtySectionSaveTiming | null = entry.saveTiming?.() ?? null;
			if (!registered) return [];
			// Sections own the per-field split. A valid restart field stays in
			// the restart group even while a sibling field (or a missing
			// capability) withholds the schedule action; only the field's own
			// invalid value moves it to the fix group. The action gate below is
			// independent.
			const visible =
				registered.immediate.length +
				registered.restart.length +
				(registered.blocked?.length ?? 0) +
				(registered.invalid?.length ?? 0);
			if (visible === 0) return [];
			return [{ entry, timing: registered }];
		})
	);
	const hasRestartTiming = $derived(dirtyTimings.some(({ timing }) => timing.restart.length > 0));
	/** Which schedule-state sentence the visible timing block is showing. */
	const timingScheduleVoice = $derived<TimingScheduleVoice>(
		hasRestartTiming
			? batchError
				? 'unavailable'
				: batchLoading && !batchLoaded
					? 'loading'
					: 'ready'
			: 'ready'
	);
	/**
	 * One spoken sentence for the settled field plan, mirroring the visible
	 * timing copy. Empty when no section reports a timing split, so a fully
	 * blank draft never produces speech.
	 */
	function timingSentenceOf(): string {
		const sections = dirtyTimings
			.map(({ entry, timing }) => {
				const parts: string[] = [];
				if (timing.immediate.length > 0) parts.push(`Saves now ${timing.immediate.join(', ')}`);
				if (timing.restart.length > 0) parts.push(`Restart required ${timing.restart.join(', ')}`);
				if (timing.blocked && timing.blocked.length > 0)
					parts.push(`Needs server stopped ${timing.blocked.join(', ')}`);
				if (timing.invalid && timing.invalid.length > 0)
					parts.push(`Fix before saving ${timing.invalid.join(', ')}`);
				if (parts.length === 0) return '';
				return `${entry.label}: ${parts.join('; ')}.`;
			})
			.filter((sentence) => sentence !== '');
		if (sections.length === 0) return '';
		let sentence = sections.join(' ');
		if (timingScheduleVoice === 'loading') {
			sentence +=
				' Schedule data is still loading. Restart scheduling will be available when it finishes.';
		} else if (timingScheduleVoice === 'unavailable') {
			sentence +=
				' Schedule data is unavailable. Retry scheduled changes before scheduling restart-required edits.';
		}
		return sentence;
	}
	const timingSentence = $derived(timingSentenceOf());

	/**
	 * Action results own the live region until the field plan changes again.
	 * Clearing the pending timer and bumping the epoch keeps an already
	 * scheduled debounce from overwriting the fresh result.
	 */
	function announceAction(message: string) {
		actionEpoch += 1;
		if (timingTimer !== undefined) {
			clearTimeout(timingTimer);
			timingTimer = undefined;
		}
		announcedTiming = '';
		heldTiming = untrack(() => timingSentence);
		announcement = message;
	}
	/**
	 * A pending typed Server patch that contains a stop-only runtime field can
	 * only publish on Next restart. Configuration-only batches keep every
	 * existing window.
	 */
	const scheduleNextRestartOnly = $derived(
		schedulable.some(
			(entry) =>
				entry.scheduleWindowPolicy?.() === 'next_restart' ||
				saveEligibilityOf(entry).nextRestartOnly === true
		)
	);
	/** A first batch can be started only after a settled, closed read. */
	const canSchedule = $derived(
		batchLoaded && !batchLoading && !batchError && !pendingBatch && schedulable.length > 0
	);
	/**
	 * An existing batch can take eligible edits; never offer a second batch.
	 * While an append is in flight the sections report saving (and may stop
	 * reporting schedule-ready), and the follow-up batch read sets loading.
	 * Keep the action mounted in its busy state through both so focus never
	 * falls to the document body before the success/refusal handoff. A server
	 * change still drops it with the run.
	 */
	const canAddToBatch = $derived(
		(addingToBatch && batch.serverId === serverId) ||
			(batchLoaded &&
				!batchLoading &&
				!batchError &&
				pendingBatch &&
				!batchLegacy &&
				schedulable.length > 0)
	);

	/**
	 * The bar can stage, append or save a section from its own controls. Mark
	 * those sections in flight in the shared registry so the section footer
	 * cannot submit a racing action while the bar's run is unresolved.
	 */
	function claimSections(entries: readonly { id: string }[]) {
		for (const entry of entries) dirtySections.setInFlight(entry.id, true);
	}

	function releaseSections(entries: readonly { id: string }[]) {
		for (const entry of entries) dirtySections.setInFlight(entry.id, false);
	}

	onMount(() => {
		if (serverId) void loadScheduledBatch(serverId);
	});

	let previousServerId = '';
	$effect(() => {
		if (!serverId || serverId === previousServerId) return;
		previousServerId = serverId;
		void loadScheduledBatch(serverId);
	});

	// Announce the bar appearing or changing so screen readers follow it.
	$effect(() => {
		if (dirtyCount === 0) return;
		announcement =
			dirtyCount === 1
				? `${dirtyList[0].label} has unsaved changes.`
				: `${dirtyCount} sections have unsaved changes.`;
	});

	// OSS-550: speak one settled plan sentence through the single status region.
	// The first run only records the mount baseline, so the section-count
	// announcement above is the first thing heard instead of a stale plan. A
	// quiet window collapses a burst of keystrokes into one sentence, and an
	// in-flight action pauses speech so its own result is not overwritten.
	$effect(() => {
		const sentence = timingSentence;
		const voice = timingScheduleVoice;
		const busy = savingAll || anySaving || addingToBatch || scheduleOpen;
		if (!timingBaseline) {
			timingBaseline = true;
			// A settled ready plan at mount is already covered by the section
			// count above; speaking it would be the stale plan the brief warns
			// about. Loading or unavailable is a real state that would otherwise
			// stay silent on a slow read, so let it settle and speak once.
			if (voice === 'ready') {
				announcedTiming = sentence;
				return;
			}
		}
		if (timingTimer !== undefined) {
			clearTimeout(timingTimer);
			timingTimer = undefined;
		}
		if (busy || sentence === '') return;
		if (heldTiming !== null) {
			if (sentence === heldTiming) return;
			heldTiming = null;
		}
		// A loading or unavailable read is spoken once when it appears; edits
		// made while it is still unresolved do not repeat that state.
		if (voice !== 'ready' && voice === spokenScheduleVoice) return;
		if (sentence === announcedTiming) return;
		const epoch = actionEpoch;
		timingTimer = window.setTimeout(() => {
			timingTimer = undefined;
			if (epoch !== actionEpoch) return;
			if (savingAll || anySaving || addingToBatch || scheduleOpen) return;
			if (sentence !== untrack(() => timingSentence)) return;
			announcedTiming = sentence;
			spokenScheduleVoice = voice;
			announcement = sentence;
		}, timingSettleMs);
		return () => {
			if (timingTimer !== undefined) {
				clearTimeout(timingTimer);
				timingTimer = undefined;
			}
		};
	});

	// The page refuses a gated action and bumps the shake counter. Re-firing
	// the attribute from a clean frame keeps repeated refusals visible; under
	// reduced motion the duration snaps to zero and no reset timer is armed.
	// B3: the refusal also moves focus to the bar so keyboard users land on
	// the unsaved-changes context. Focus already inside the bar is kept.
	$effect(() => {
		if (!$dirtySectionShakeTick) return;
		announceAction('Unsaved changes must be saved or undone first.');
		shaking = false;
		const frame = requestAnimationFrame(() => {
			shaking = true;
			if (barHost && !barHost.contains(document.activeElement)) {
				barHost.focus({ preventScroll: true });
			}
		});
		const duration = motionDuration(shakeMs);
		const timer = duration > 0 ? window.setTimeout(() => (shaking = false), duration) : undefined;
		return () => {
			cancelAnimationFrame(frame);
			if (timer !== undefined) clearTimeout(timer);
		};
	});

	// A section footer can ask for the same action the bar owns. Handle each
	// request once; the derived gates below are read under this effect so a
	// request that arrives before the batch read settles is not forgotten.
	// Seed from the current tick: a request left by a previous mount (or another
	// test file in the same process) is not this bar's action.
	let handledScheduleRequest = get(dirtySectionScheduleRequest).tick;
	$effect(() => {
		const request = $dirtySectionScheduleRequest;
		if (request.tick === handledScheduleRequest) return;
		handledScheduleRequest = request.tick;
		if (canSchedule) {
			scheduleOpen = true;
		} else if (canAddToBatch) {
			void addToBatch();
		} else {
			announceAction(
				batchError
					? 'Retry the scheduled changes read before scheduling.'
					: 'No unsaved changes can be scheduled yet.'
			);
		}
	});

	// OSS-460/OSS-464 follow-up: the bottom toast viewport must clear the bar at
	// every width. Publish the bar's occupied height from the viewport bottom
	// (bar height + margins + safe area) so the toaster can sit above it only
	// while the bar is mounted.
	$effect(() => {
		const host = barHost;
		if (!host) return;
		const root = document.documentElement;
		const syncClearance = () => {
			const clearance = Math.ceil(window.innerHeight - host.getBoundingClientRect().top);
			root.style.setProperty('--carbon-floating-bar-clearance', `${clearance}px`);
		};
		root.setAttribute('data-carbon-floating-bar-visible', 'true');
		syncClearance();
		const observer =
			typeof ResizeObserver === 'function' ? new ResizeObserver(syncClearance) : null;
		observer?.observe(host);
		// A wrapping banner can move the bar without resizing it. The shell
		// scrollport changes height with the inset, including after a resize.
		if (root.style.getPropertyValue('--carbon-bottom-inset')) {
			const scrollport = host.closest('#carbon-main');
			if (scrollport) observer?.observe(scrollport);
		}
		window.addEventListener('resize', syncClearance);
		return () => {
			observer?.disconnect();
			window.removeEventListener('resize', syncClearance);
			root.removeAttribute('data-carbon-floating-bar-visible');
			root.style.removeProperty('--carbon-floating-bar-clearance');
		};
	});

	async function saveAll() {
		if (savingAll || addingToBatch || anySaving || dirtyCount === 0) return;
		// Preserve the sections' own exit paths: an entry with no immediately
		// safe field keeps its draft and is not asked to save a whole form.
		const entries = [...savable];
		const skipped = [...constrained];
		if (entries.length === 0) {
			const reasons = [
				...new Set(skipped.map((entry) => saveEligibilityOf(entry).reason).filter(Boolean))
			];
			const reason = reasons.length > 0 ? reasons.join(' ') : 'No changes can be saved.';
			toast.error(reason);
			announceAction(reason);
			return;
		}
		savingAll = true;
		claimSections(entries);
		// Each entry's save closure reads the live section state, so a route
		// change between entries would save server B's form with server A's
		// values. Bind the run to the server it started on and stop on a change.
		const batchServerId = serverId;
		// Remember which sections completed a save cleanly. The aggregate below
		// re-checks their live state: a newer edit can arrive after a section's
		// own request resolved but while a later section's save is still in
		// flight, so "clean when its save finished" is not enough to claim the
		// section was fully saved when the whole batch finishes.
		const savedIds: string[] = [];
		let failure: { label: string; reason: string; error: unknown } | null = null;
		let stoppedByServerChange = false;
		try {
			// Sequential by design: the first failure stops the run and reports.
			for (const entry of entries) {
				if (failure) break;
				if (batchServerId !== undefined && serverId !== batchServerId) {
					stoppedByServerChange = true;
					break;
				}
				// dirtyList is the snapshot from when Save all started: a section
				// that became clean mid-run (its own chip's save completed while
				// this run goes) must be skipped — re-saving it would reject with
				// "No changes to save" and toast a spurious failure.
				if (!entry.isDirty()) continue;
				// A save already in flight from the section itself is skipped, not
				// double-submitted; it stays dirty until its own request settles.
				if (entry.saving()) continue;
				// The live decision can change between the click and this turn:
				// an effect or another action may have made the remaining draft
				// invalid or unsavable. Re-read it and leave those edits intact
				// instead of starting a request that cannot carry them.
				const live = saveEligibilityOf(entry);
				if (!live.canSave) continue;
				try {
					await entry.save();
				} catch (error) {
					failure = {
						label: entry.label,
						reason: error instanceof Error && error.message ? error.message : 'Unknown error',
						error
					};
				}
				// The route can switch servers while the entry's save is in flight,
				// after the guard at the top of the loop already ran. Re-check every
				// resolved save before counting it, so a switch during the last
				// entry cannot fall through to a completed-batch message for the
				// previous server. A genuine failure keeps its own report.
				if (batchServerId !== undefined && serverId !== batchServerId) {
					stoppedByServerChange = true;
					break;
				}
				// A mixed Overview save can leave any unsent draft (runtime/name,
				// stop-only or an invalid value). Do not count that section as
				// fully saved in the aggregate.
				if (!failure && !hasPendingDraft(entry)) savedIds.push(entry.id);
			}
			// A change observed after the loop must not produce a stale success.
			if (batchServerId !== undefined && serverId !== batchServerId) {
				stoppedByServerChange = true;
			}
			// Re-read every section that saved cleanly before the aggregate. A
			// newer edit can arrive after that section's request resolved but
			// while a later save is still in flight, so only the sections that
			// are clean at this exact point may be reported as fully saved.
			const liveById = new Map(get(dirtySectionEntries).map((entry) => [entry.id, entry]));
			const fullySaved = savedIds
				.map((id) => liveById.get(id))
				.filter((entry): entry is DirtySectionEntry => entry !== undefined)
				.filter((entry) => !entry.isDirty() && !hasPendingDraft(entry) && !entry.saving());
			const savedLabels = fullySaved.map((entry) => entry.label);
			if (failure) {
				const done = savedLabels.length > 0 ? `Saved ${savedLabels.join(', ')}. ` : '';
				const message = `${done}${failure.label} failed: ${failure.reason}`;
				// The RPC interceptor (or a section that already reported the same
				// tagged refusal) owns the single visible message. Keep the
				// aggregate announcement for assistive technology either way.
				if (!wasRpcErrorToasted(failure.error)) toast.error(message);
				announceAction(message);
			} else if (stoppedByServerChange) {
				// The guard skipped the remaining sections; say so instead of
				// reporting a partial batch as a completed save.
				announceAction('Save all stopped because the server changed.');
			} else {
				if (savedLabels.length >= 2) {
					// Single-section saves keep their own success toasts (restart
					// hints, staging windows); the aggregate is only worth a toast for
					// several.
					toast.success(`Saved ${savedLabels.length} sections.`);
					announceAction(`Saved ${savedLabels.length} sections.`);
				} else if (savedLabels.length === 1) {
					announceAction(`Saved ${savedLabels[0]}.`);
				}
				// Name every draft that still needs another action. A section can
				// keep a schedulable runtime/name draft, a stop-only draft or an
				// invalid value; the section reports the precise reason through
				// its eligibility closure. A section that saved earlier and then
				// received a newer valid edit has no excluded-field reason, so
				// keep that applied-then-edited feedback instead of going silent.
				const remaining = dirtyList
					.filter((entry) => entry.isDirty())
					.map((entry) => {
						const reason = saveEligibilityOf(entry).reason;
						if (reason) return `${entry.label}: ${reason}`;
						return savedIds.includes(entry.id)
							? `${entry.label}: earlier fields saved; newer unsaved changes remain.`
							: '';
					})
					.filter(Boolean);
				if (remaining.length > 0) {
					const message = remaining.join(' ');
					toast.info(message);
					announceAction(announcement ? `${announcement} ${message}` : message);
				}
			}
		} finally {
			releaseSections(entries);
			savingAll = false;
		}
	}

	function undoAll() {
		// Undoing while a save or stage is in flight would race the post-save baseline.
		if (savingAll || addingToBatch || anySaving || dirtyCount === 0) return;
		const message = `Reverted unsaved changes in ${dirtyCount} ${
			dirtyCount === 1 ? 'section' : 'sections'
		}.`;
		for (const entry of dirtyList) entry.undo();
		toast.success(message);
		announceAction(message);
	}

	/**
	 * Stage only the sections that registered a schedule closure. Other dirty
	 * sections are deliberately left untouched, so their edits neither join the
	 * batch nor get discarded. The dialog owns refusal messages.
	 */
	async function scheduleAll(window: ScheduleWindowDraft) {
		if (savingAll || addingToBatch || anySaving) {
			throw new Error('Wait for the save in flight to finish before scheduling.');
		}
		// A retry clears the visible error before its replacement read settles.
		// Treat that window as unknown state, not as a closed batch.
		if (batchLoading || !batchLoaded) {
			throw new Error('Wait for the scheduled changes to finish loading.');
		}
		if (batchError) {
			throw new Error('Retry the scheduled changes read before scheduling.');
		}
		if (pendingBatch)
			throw new Error(
				'A scheduled batch is already open. Review it in the Scheduled update card above the tabs.'
			);
		if (!serverId) throw new Error('Choose a server before scheduling changes.');
		if (scheduleNextRestartOnly && window.choice !== 'next_restart') {
			throw new Error(
				'Runtime changes apply on the next restart. Choose Next restart to schedule them.'
			);
		}
		let attemptedStage = false;
		let claimed: typeof schedulable = [];
		try {
			// The dialog is long-lived: another surface can open a batch while it
			// is up. Re-read immediately before staging and refuse rather than
			// joining a batch this operator never reviewed. The backend also
			// refuses an empty reviewed batch id if one appears after this read.
			await refreshScheduledBatch(serverId);
			const reviewed = get(scheduledBatch);
			if (reviewed.serverId !== serverId || !reviewed.loaded || reviewed.loading) {
				throw new Error('Wait for the scheduled changes to finish loading.');
			}
			if (reviewed.error) {
				throw new Error('Retry the scheduled changes read before scheduling.');
			}
			if (reviewed.open) {
				throw new Error(
					'A scheduled batch is already open. Review it in the Scheduled update card above the tabs.'
				);
			}
			const entries = schedulable.filter((entry) => entry.isDirty() && !entry.saving());
			if (entries.length === 0) throw new Error('No unsaved changes can be scheduled.');
			claimed = entries;
			claimSections(claimed);
			const batchServerId = serverId;
			// Start from the reviewed identity. Each successful stage returns the
			// exact batch it committed, so the next section joins that batch even
			// when the first section created it. Never take this identity from a
			// later read that another surface could have retargeted.
			let identity: ScheduledStageReceipt = {
				batchId: reviewed.batchId,
				revision: reviewed.revision
			};
			for (let index = 0; index < entries.length; index += 1) {
				if (serverId !== batchServerId) {
					throw new Error('The server changed. Review the current schedule and try again.');
				}
				const entry = entries[index];
				attemptedStage = true;
				const receipt = await entry.schedule!(window, identity.revision, identity.batchId, {
					silent: true
				});
				if (serverId !== batchServerId) {
					throw new Error('The server changed. Review the current schedule and try again.');
				}
				identity = acknowledgeStageIdentity({
					current: identity,
					receipt,
					moreRemaining: entries
						.slice(index + 1)
						.some((candidate) => candidate.isDirty() && !candidate.saving())
				});
			}
			if (serverId) await refreshScheduledBatch(serverId);
			// Staging makes the sections clean, which removes the bar and the
			// dialog trigger. Land focus on the persistent visible anchor instead.
			// No preventScroll: the anchor must be brought on-screen.
			focusTarget?.focus();
			toast.success('Changes scheduled');
			announceAction('Changes scheduled. They wait for the chosen window.');
		} catch (error) {
			// The dialog owns the inline copy. A silent stage leaves the error
			// untagged, so toast once here; an interceptor toast stays the only
			// one. Local pre-stage refusals keep their inline-only contract.
			const message = inlineRpcMessage(error, 'Could not schedule the changes');
			if (attemptedStage && !wasRpcErrorToasted(error)) toast.error(message);
			if (serverId) await refreshScheduledBatch(serverId).catch(() => {});
			throw new Error(message, { cause: error });
		} finally {
			releaseSections(claimed);
		}
	}

	/**
	 * Append only the eligible dirty sections to the batch already on screen.
	 * The window and batch identity come from that same settled read, so this
	 * joins the reviewed batch instead of retargeting a replacement. A refusal
	 * is not retried: refresh the authoritative batch once, leave every dirty
	 * section untouched, and let the operator review the new state.
	 */
	async function addToBatch() {
		if (addingToBatch || savingAll || anySaving) return;
		const batchServerId = serverId;
		if (!batchServerId || batchLoading || !batchLoaded || batchError) return;
		if (!pendingBatch || batchLegacy) return;
		const expectedWindow = batch.window;
		const window = draftFromStoredWindow(batch.window, batch.applyAtUnix, batch.idleMinutes);
		const entries = schedulable.filter((entry) => entry.isDirty() && !entry.saving());
		if (entries.length === 0) return;
		// Never move a reviewed batch's window just to make an engine field fit.
		if (scheduleNextRestartOnly && expectedWindow !== 'next_restart') {
			const message =
				'Scheduled server changes join only a Next restart batch. Change its window in the Scheduled update card, then add again.';
			toast.error(message);
			announceAction(message);
			return;
		}
		addingToBatch = true;
		claimSections(entries);
		let appendFailed = false;
		try {
			let staged = 0;
			// The reviewed batch stays the target. A successful mutation may
			// acknowledge its successor revision, which is the only reason to
			// advance; a foreign batch id is refused below.
			let identity: ScheduledStageReceipt = {
				batchId: batch.batchId,
				revision: batch.revision
			};
			for (let index = 0; index < entries.length; index += 1) {
				if (serverId !== batchServerId) {
					throw new Error('The server changed. Review the current schedule and try again.');
				}
				// A section saved by another surface while this run is in flight
				// has nothing left to append; skip it instead of failing the add.
				const entry = entries[index];
				if (!entry.isDirty() || entry.saving()) continue;
				const receipt = await entry.schedule!(window, identity.revision, identity.batchId, {
					silent: true
				});
				if (serverId !== batchServerId) {
					throw new Error('The server changed. Review the current schedule and try again.');
				}
				identity = acknowledgeStageIdentity({
					current: identity,
					receipt,
					moreRemaining: entries
						.slice(index + 1)
						.some((candidate) => candidate.isDirty() && !candidate.saving())
				});
				staged += 1;
			}
			if (staged === 0) return;
			if (serverId !== batchServerId) return;
			await refreshScheduledBatch(batchServerId);
			// Staging cleans the eligible section and may remove this action while
			// unrelated dirty sections keep the bar mounted. Land focus on the
			// persistent anchor rather than the document body.
			focusTarget?.focus();
			toast.success('Added to the scheduled batch');
			announceAction('Unsaved changes added to the scheduled batch.');
		} catch (error) {
			// Direct action, no dialog: this surface owns the single failure
			// message. A tagged interceptor toast stays the only visible one.
			const message = inlineRpcMessage(error, 'Could not add the changes to the scheduled batch');
			if (!wasRpcErrorToasted(error)) toast.error(message);
			announceAction(message);
			// Show the replacement batch instead of continuing to offer the old
			// identity; the dirty edits stay live for the next reviewed attempt.
			if (serverId === batchServerId) {
				await refreshScheduledBatch(batchServerId).catch(() => {});
			}
			appendFailed = true;
		} finally {
			releaseSections(entries);
			addingToBatch = false;
			if (appendFailed) {
				// The refresh can briefly unmount the action while the batch read
				// settles. Wait for the final render, then restore focus to the
				// action (or the persistent anchor if the edit became clean or the
				// action is disabled by another in-flight save).
				await tick();
				const action = barHost?.querySelector<HTMLButtonElement>('[data-add-to-batch]');
				if (action?.isConnected && !action.disabled) action.focus();
				else focusTarget?.focus();
			}
		}
	}
</script>

<!-- The bar and its dialog disappear when staging cleans the last dirty section.
     Keep a stable focus target outside that conditional so success, cancel and
     delete cannot drop focus to the document body. The target is a skip-style
     control: clipped while idle, but a real on-screen 2px ring when focused. -->
<span
	bind:this={focusAnchor}
	tabindex="-1"
	class="schedule-focus-anchor"
	data-schedule-focus-anchor="bar"
	aria-label={dirtyCount > 0 ? 'Unsaved changes' : undefined}
>
	{#if !demoMode || dirtyCount > 0}Unsaved changes{/if}
</span>

{#if dirtyCount > 0}
	<div
		class="fixed right-0 bottom-0 left-0 z-50 mb-[var(--carbon-bottom-inset,0px)] pr-[env(safe-area-inset-right)] pb-[max(var(--carbon-space-3),env(safe-area-inset-bottom))] pl-[env(safe-area-inset-left)] sm:right-auto sm:bottom-6 sm:left-1/2 sm:-translate-x-1/2 sm:pr-0 sm:pb-0 sm:pl-0"
		transition:fly={{ y: 8, duration: motionDuration(200), easing: cubicOut }}
	>
		<div
			bind:this={barHost}
			data-carbon-floating-action-bar="true"
			data-shake={shaking ? 'true' : undefined}
			role="group"
			aria-label="Unsaved changes"
			tabindex="-1"
			class="carbon-floating-action-bar mx-3 max-w-full border border-input bg-popover text-popover-foreground shadow-[var(--carbon-shadow-raised)] sm:mx-0 sm:w-max sm:max-w-[min(48rem,calc(100vw-1.5rem))]"
		>
			<p class="sr-only" role="status" aria-live="polite">{announcement}</p>
			{#if batchError}
				<div
					role="alert"
					class="flex min-w-0 flex-wrap items-center gap-2 border-b border-border bg-card px-3 py-2 text-xs text-destructive-text sm:px-4"
				>
					<span class="min-w-0 [overflow-wrap:anywhere]">
						Could not read scheduled changes. {batch.error}
					</span>
					<button
						type="button"
						class="focus-ring min-h-8 border border-border bg-background px-2 font-sans text-xs text-foreground hover:bg-accent"
						onclick={() => serverId && void loadScheduledBatch(serverId)}
					>
						Retry
					</button>
				</div>
			{/if}
			<div
				class="flex flex-col gap-3 p-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:p-4"
			>
				<div
					class="flex min-w-0 flex-col gap-2"
					role="group"
					aria-label="Sections with unsaved changes"
				>
					<div class="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
						<h2 class="text-sm leading-5 font-semibold text-foreground">Unsaved changes</h2>
						<span class="font-mono text-xs text-accent-text">
							{dirtyCount}
							{dirtyCount === 1 ? 'section' : 'sections'}
						</span>
					</div>
					<div class="flex min-w-0 flex-wrap items-center gap-1.5">
						{#each dirtyList as entry (entry.id)}
							<button
								type="button"
								class="focus-ring inline-flex min-h-10 max-w-full items-center gap-[var(--carbon-button-icon-gap)] border border-border bg-background px-2.5 font-mono text-xs text-foreground transition-colors hover:bg-accent sm:min-h-8"
								title="Review unsaved changes in {entry.label}"
								onclick={() => onSelectSection?.(entry.id)}
							>
								{#if entry.saving()}
									<Loader2
										class="h-3 w-3 shrink-0 animate-spin text-accent-text"
										aria-hidden="true"
									/>
								{/if}
								<span class="truncate">{entry.label}</span>
							</button>
						{/each}
					</div>
					{#if dirtyTimings.length > 0}
						<div class="space-y-0.5 text-xs leading-5 text-muted-foreground">
							{#each dirtyTimings as { entry, timing } (entry.id)}
								<p data-change-timing={entry.id}>
									<span class="font-medium text-foreground">{entry.label}:</span>
									{#if timing.immediate.length > 0}
										<span>Saves now: {timing.immediate.join(', ')}.</span>
									{/if}
									{#if timing.restart.length > 0}
										<span>Restart required: {timing.restart.join(', ')}.</span>
									{/if}
									{#if timing.blocked && timing.blocked.length > 0}
										<span data-timing-blocked>
											Needs server stopped: {timing.blocked.join(', ')}.
										</span>
									{/if}
									{#if timing.invalid && timing.invalid.length > 0}
										<span data-timing-invalid>Fix before saving: {timing.invalid.join(', ')}.</span>
									{/if}
								</p>
							{/each}
							{#if hasRestartTiming && batchLoading && !batchLoaded}
								<p data-timing-schedule="loading">
									Schedule data is still loading. Restart scheduling will be available when it
									finishes.
								</p>
							{:else if hasRestartTiming && batchError}
								<p data-timing-schedule="unavailable">
									Schedule data is unavailable. Retry scheduled changes before scheduling
									restart-required edits.
								</p>
							{/if}
						</div>
					{/if}
				</div>
				<div
					class="flex w-full flex-col gap-2 sm:w-auto sm:shrink-0 sm:flex-row sm:items-center sm:justify-end"
					role="group"
					aria-label="Unsaved changes actions"
				>
					{#if canSchedule}
						<button
							type="button"
							class="focus-ring inline-flex min-h-10 w-full cursor-pointer items-center justify-center gap-[var(--carbon-button-icon-gap)] border border-border bg-card px-3 font-sans text-xs whitespace-nowrap text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 sm:min-h-8 sm:w-auto"
							disabled={savingAll || anySaving || addingToBatch}
							title={scheduleNextRestartOnly
								? 'Stage these changes; they apply only on the next restart'
								: 'Stage these changes and choose when they apply'}
							onclick={() => (scheduleOpen = true)}
						>
							<CalendarClock class="h-3.5 w-3.5" aria-hidden="true" />
							<span>
								{scheduleNextRestartOnly ? 'Schedule for next restart' : 'Schedule changes'}
							</span>
						</button>
					{/if}
					{#if canAddToBatch}
						<!-- Keep this action focusable while its own append runs. Staging
						     flips the section's saving flag, which would otherwise make
						     the button natively disabled and blur it to document.body
						     for the whole request. aria-disabled + the addToBatch guard
						     still reject a second Enter/Space/click. A save started by
						     another surface (addingToBatch false) keeps the native
						     disabled state. -->
						<button
							type="button"
							data-add-to-batch="true"
							class="focus-ring inline-flex min-h-10 w-full cursor-pointer items-center justify-center gap-[var(--carbon-button-icon-gap)] border border-border bg-card px-3 font-sans text-xs whitespace-nowrap text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 sm:min-h-8 sm:w-auto"
							disabled={savingAll || (anySaving && !addingToBatch)}
							aria-disabled={addingToBatch ? 'true' : undefined}
							aria-busy={addingToBatch ? 'true' : undefined}
							title={scheduleNextRestartOnly && batch.window !== 'next_restart'
								? 'Scheduled server changes join only a Next restart batch. Review the schedule window first.'
								: 'Add these eligible changes to the scheduled batch'}
							onclick={addToBatch}
						>
							{#if addingToBatch}
								<Loader2 class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
							{:else}
								<CalendarClock class="h-3.5 w-3.5" aria-hidden="true" />
							{/if}
							<span>Add to scheduled batch</span>
						</button>
					{/if}
					<button
						type="button"
						class="focus-ring inline-flex min-h-10 w-full cursor-pointer items-center justify-center gap-[var(--carbon-button-icon-gap)] border border-border bg-card px-3 font-sans text-xs whitespace-nowrap text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 sm:min-h-8 sm:w-auto"
						disabled={savingAll || anySaving || addingToBatch}
						title={anySaving
							? 'Wait for the save in flight to finish before undoing'
							: pendingBatch
								? 'Discard the unsaved edits; the scheduled batch stays as it is'
								: 'Revert to the saved values'}
						onclick={undoAll}
					>
						<Undo2 class="h-3.5 w-3.5" aria-hidden="true" />
						<span>{pendingBatch ? 'Discard' : dirtyCount > 1 ? 'Undo all' : 'Undo'}</span>
					</button>
					<button
						type="button"
						class="focus-ring inline-flex min-h-10 w-full cursor-pointer items-center justify-center gap-[var(--carbon-button-icon-gap)] bg-primary px-3 font-sans text-xs whitespace-nowrap text-primary-foreground transition-colors hover:bg-[var(--button-primary-hover)] disabled:cursor-not-allowed disabled:opacity-50 sm:min-h-8 sm:w-auto"
						disabled={savingAll || anySaving || addingToBatch || !canSave}
						title={anySaving
							? 'Wait for the save in flight to finish'
							: !canSave
								? saveConstraintReason || 'No changed fields can be applied now.'
								: hasUnsavable
									? `Save the fields that can be applied now. ${saveConstraintReason}`.trim()
									: pendingBatch
										? 'Save and apply these edits now; the scheduled batch is not published'
										: 'Save the unsaved changes'}
						onclick={saveAll}
					>
						{#if savingAll}
							<Loader2 class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
						{:else}
							<Save class="h-3.5 w-3.5" aria-hidden="true" />
						{/if}
						<span>
							{!canSave
								? 'Save'
								: pendingBatch
									? hasUnsavable
										? 'Apply available'
										: 'Apply now'
									: hasUnsavable
										? 'Save now'
										: dirtyCount > 1
											? 'Save all'
											: 'Save'}
						</span>
					</button>
				</div>
			</div>
		</div>
	</div>
	<ScheduleChangesDialog
		bind:open={scheduleOpen}
		nextRestartOnly={scheduleNextRestartOnly}
		restoreFocusTo={focusTarget}
		onsubmit={scheduleAll}
	/>
{/if}

<style>
	:global(.schedule-focus-anchor) {
		position: fixed;
		/* Land below the content heading instead of over it. The bar publishes
		   its covered height from the viewport bottom, so the focused chip sits
		   in the gap above the bar (or at the viewport edge when it is gone)
		   without covering the page title or its actions on a narrow screen. */
		bottom: calc(var(--carbon-floating-bar-clearance, 0px) + 0.75rem);
		left: 0.5rem;
		z-index: var(--carbon-z-top);
		width: 1px;
		height: 1px;
		padding: 0;
		margin: 0;
		overflow: hidden;
		clip-path: inset(50%);
		white-space: nowrap;
		border: 0;
		pointer-events: none;
	}
	/* The anchored span is fixed, so it survives the bar's unmount. Mirror the
	   bar's desktop inset (centred, 1.5rem above the viewport edge) instead of
	   staying against the viewport's left edge, where the chip would cover the
	   sidebar footer's "Docker nodes" label. */
	@media (min-width: 48rem) {
		:global(.schedule-focus-anchor) {
			left: 50%;
			transform: translateX(-50%);
			bottom: calc(var(--carbon-floating-bar-clearance, 0px) + 1.5rem);
		}
	}
	/* On a phone the bar can unmount while the toast it triggered stays. A
	   single Sonner toast is 48px tall, sits 12px above the viewport edge and
	   needs an 8px gap, so reserve 48 + 8 + 12 = 68px below the chip. The
	   clearance token still lifts it when the bar remains mounted. This keeps
	   the focused chip above the toast (geometry, not z-index) instead of
	   painting over the confirmation text. */
	@media (max-width: 600px) {
		:global(.schedule-focus-anchor) {
			--carbon-focus-clearance: var(--carbon-floating-bar-clearance, 0px);
			--carbon-focus-inset: var(--carbon-bottom-inset, 0px);
			bottom: calc(max(var(--carbon-focus-clearance), var(--carbon-focus-inset)) + 112px);
		}
	}
	:global(.schedule-focus-anchor:focus),
	:global(.schedule-focus-anchor:focus-visible) {
		width: auto;
		height: auto;
		min-width: 1px;
		min-height: 1.5rem;
		padding: 0.125rem 0.375rem;
		overflow: visible;
		clip-path: none;
		white-space: nowrap;
		border: 1px solid var(--border);
		background: var(--card);
		color: var(--foreground);
		font-size: 0.75rem;
		outline: 2px solid;
		outline-color: var(--ring, currentColor);
		outline-offset: 2px;
	}
</style>
