<!-- SPDX-License-Identifier: MPL-2.0 -->
<script lang="ts">
	import { onMount, onDestroy, tick } from 'svelte';
	import {
		ArrowRight,
		CalendarClock,
		Check,
		CheckCheck,
		Circle,
		Clock3,
		LoaderCircle,
		RotateCcw,
		Save,
		Trash2,
		X
	} from '@lucide/svelte';
	import CarbonButton from '$lib/components/carbon/CarbonButton.svelte';
	import CarbonTag from '$lib/components/carbon/CarbonTag.svelte';
	import CarbonTile from '$lib/components/carbon/CarbonTile.svelte';
	import {
		DEFAULT_IDLE_MINUTES,
		localDateTimeValue,
		scheduleWindowDetail,
		scheduleWindowHeadline,
		unixFromLocalInput,
		type ScheduleChoice,
		type ScheduleWindowDraft
	} from '$lib/features/servers/schedule-window';
	import { publishDemoState } from './feedback';
	import {
		applyBatch,
		defaultDraftViewDistance,
		defaultLiveViewDistance,
		sampleChange,
		sampleViewDistances,
		stageBatch,
		windowError,
		windowReached,
		type SampleBatch,
		type WindowSimulation
	} from './staging-model';

	let root = $state<HTMLDivElement>();
	let ready = $state(false);
	let liveDistance = $state(defaultLiveViewDistance);
	let draftDistance = $state(defaultDraftViewDistance);
	let choice = $state<ScheduleChoice>('next_restart');
	let applyAtLocal = $state('');
	let idleMinutes = $state(DEFAULT_IDLE_MINUTES);
	let staged = $state<SampleBatch>();
	let applied = $state<SampleBatch>();
	let applying = $state('');
	let dialog = $state<'schedule' | 'review' | null>(null);
	let actionError = $state('');
	let attempted = $state(false);
	let announcement = $state('Sample ready');
	let simulation = $state<WindowSimulation>({
		players: 2,
		emptyMinutes: 0,
		now: 0,
		restart: false
	});
	let timers: ReturnType<typeof setTimeout>[] = [];
	let settingsHeading = $state<HTMLElement | null>(null);
	let settingSelect = $state<HTMLSelectElement | null>(null);
	let scheduledHeading = $state<HTMLElement | null>(null);
	let appliedHeading = $state<HTMLElement | null>(null);
	let dialogLayer = $state<HTMLDialogElement | null>(null);
	let dialogCard = $state<HTMLElement | null>(null);
	let dialogHeading = $state<HTMLElement | null>(null);
	let dialogError = $state<HTMLElement | null>(null);
	let emptyNotice = $state<HTMLElement | null>(null);
	let returnFocus = $state<HTMLElement | null>(null);

	const applySteps = ['Save world', 'Publish changes', 'Restart server'];
	let applyStep = $derived(
		applying === 'Saving world' ? 0 : applying === 'Publishing changes' ? 1 : 2
	);
	let draft = $derived(sampleChange(draftDistance, liveDistance));
	let windowDraft = $derived<ScheduleWindowDraft>({
		choice,
		applyAtUnix: choice === 'at_time' ? unixFromLocalInput(applyAtLocal) : 0,
		idleMinutes: choice === 'idle' ? Number(idleMinutes) : 0
	});
	let scheduleIssue = $derived(windowError(windowDraft));
	let phase = $derived(applying ? 'applying' : staged ? 'staged' : applied ? 'applied' : 'review');
	let saveReason =
		'The server is not confirmed stopped. Schedule these configuration changes instead of applying them now.';

	onMount(() => {
		ready = true;
		simulation.now = Date.now();
	});
	onDestroy(() => cancelTimers());
	$effect(() => {
		if (ready) publishDemoState(root, 'staging', phase);
	});
	$effect(() => {
		if (!dialog || !dialogLayer) return;
		if (typeof dialogLayer.showModal === 'function' && !dialogLayer.open) {
			dialogLayer.showModal();
		}
		const previousOverflow = document.documentElement.style.overflow;
		document.documentElement.style.overflow = 'hidden';
		return () => {
			document.documentElement.style.overflow = previousOverflow;
			if (dialogLayer?.open && typeof dialogLayer.close === 'function') {
				dialogLayer.close();
			}
		};
	});

	function cancelTimers() {
		timers.forEach(clearTimeout);
		timers = [];
	}
	function isFocusable(element: HTMLElement | null): element is HTMLElement {
		return (
			!!element &&
			element.isConnected &&
			!(element as HTMLButtonElement).disabled &&
			element.getAttribute('aria-hidden') !== 'true' &&
			!element.closest('[hidden],[inert]')
		);
	}
	function activeElement(): HTMLElement | null {
		const rootNode = root?.getRootNode();
		const active =
			typeof ShadowRoot !== 'undefined' && rootNode instanceof ShadowRoot
				? rootNode.activeElement
				: document.activeElement;
		return active instanceof HTMLElement ? active : null;
	}
	function restoreDialogFocus(fallback: HTMLElement | null) {
		void tick().then(() => {
			if (isFocusable(returnFocus)) {
				returnFocus.focus();
				return;
			}
			if (isFocusable(fallback)) {
				fallback.focus();
				return;
			}
			if (staged) scheduledHeading?.focus();
			else settingsHeading?.focus();
		});
	}
	function openSchedule() {
		if (!draft || staged || applying) return;
		actionError = '';
		attempted = false;
		choice = 'next_restart';
		applyAtLocal = '';
		idleMinutes = DEFAULT_IDLE_MINUTES;
		returnFocus = activeElement();
		dialog = 'schedule';
		void tick().then(() => dialogHeading?.focus());
	}
	function openReview() {
		if (!staged || applying) return;
		actionError = '';
		attempted = false;
		choice = staged.window.choice;
		applyAtLocal =
			staged.window.choice === 'at_time' ? localDateTimeValue(staged.window.applyAtUnix) : '';
		idleMinutes =
			staged.window.choice === 'idle' ? staged.window.idleMinutes : DEFAULT_IDLE_MINUTES;
		returnFocus = activeElement();
		dialog = 'review';
		void tick().then(() => dialogHeading?.focus());
	}
	function closeDialog() {
		if (applying) return;
		const fallback = dialog === 'review' && !staged ? settingsHeading : null;
		dialog = null;
		actionError = '';
		attempted = false;
		restoreDialogFocus(fallback);
	}
	function focusError() {
		void tick().then(() => dialogError?.focus());
	}
	function submitSchedule() {
		if (!draft || applying) return;
		attempted = true;
		const issue = windowError(windowDraft);
		if (issue) {
			actionError = issue;
			focusError();
			return;
		}
		try {
			staged = stageBatch([draft], windowDraft);
			applied = undefined;
			dialog = null;
			actionError = '';
			attempted = false;
			draftDistance = liveDistance;
			simulation = { players: 2, emptyMinutes: 0, now: Date.now(), restart: false };
			announcement = 'Scheduled. The live server was not changed.';
			void tick().then(() => scheduledHeading?.focus());
		} catch (cause) {
			actionError = cause instanceof Error ? cause.message : 'The sample could not be scheduled.';
			focusError();
		}
	}
	function saveSchedule() {
		if (!staged || applying) {
			closeDialog();
			return;
		}
		attempted = true;
		const issue = windowError(windowDraft);
		if (issue) {
			actionError = issue;
			focusError();
			return;
		}
		staged = { ...staged, window: { ...windowDraft } };
		dialog = null;
		actionError = '';
		attempted = false;
		announcement = 'Schedule updated. The live server was not changed.';
		restoreDialogFocus(null);
	}
	function removeScheduledChange() {
		if (!staged || applying) return;
		staged = undefined;
		applied = undefined;
		actionError = '';
		announcement = 'Scheduled change removed. The live server was not changed.';
		void tick().then(() => emptyNotice?.focus());
	}
	function undo() {
		if (staged || applying) return;
		draftDistance = liveDistance;
		announcement = 'Unsaved change reverted.';
		void tick().then(() => settingSelect?.focus());
	}
	function nextSample() {
		applied = undefined;
		draftDistance = liveDistance;
		announcement = 'Ready for another sample change.';
		void tick().then(() => settingSelect?.focus());
	}
	function reset() {
		cancelTimers();
		liveDistance = defaultLiveViewDistance;
		draftDistance = defaultDraftViewDistance;
		choice = 'next_restart';
		applyAtLocal = '';
		idleMinutes = DEFAULT_IDLE_MINUTES;
		staged = undefined;
		applied = undefined;
		applying = '';
		dialog = null;
		actionError = '';
		attempted = false;
		simulation = { players: 2, emptyMinutes: 0, now: Date.now(), restart: false };
		announcement = 'Sample reset';
	}
	function simulateWindow() {
		if (!staged || applying) return;
		const nextSimulation: WindowSimulation =
			staged.window.choice === 'next_restart'
				? { ...simulation, restart: true }
				: staged.window.choice === 'idle'
					? {
							players: 0,
							emptyMinutes: staged.window.idleMinutes,
							now: Date.now(),
							restart: false
						}
					: {
							players: simulation.players,
							emptyMinutes: 0,
							now: staged.window.applyAtUnix * 1000,
							restart: false
						};
		simulation = nextSimulation;
		if (!windowReached(staged, nextSimulation)) {
			actionError = 'This sample window is not reached yet.';
			return;
		}
		beginApply();
	}
	function beginApply() {
		if (!staged || applying) return;
		const snapshot = staged;
		actionError = '';
		applying = 'Saving world';
		announcement = 'Publishing the scheduled update.';
		timers.push(
			setTimeout(() => {
				applying = 'Publishing changes';
			}, 350)
		);
		timers.push(
			setTimeout(() => {
				applying = 'Restarting server';
			}, 700)
		);
		timers.push(
			setTimeout(() => {
				liveDistance = applyBatch(liveDistance, snapshot);
				draftDistance = liveDistance;
				applied = snapshot;
				staged = undefined;
				applying = '';
				announcement = 'Scheduled update applied.';
				void tick().then(() => appliedHeading?.focus());
			}, 1100)
		);
	}
	function dialogKeydown(event: KeyboardEvent) {
		if (event.key === 'Escape') {
			event.preventDefault();
			closeDialog();
			return;
		}
		if (event.key !== 'Tab' || !dialogCard) return;
		const focusables = [
			...dialogCard.querySelectorAll<HTMLElement>(
				'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
			)
		].filter((element) => element.getClientRects().length > 0);
		if (!focusables.length) return;
		const first = focusables[0];
		const last = focusables[focusables.length - 1];
		const active = activeElement();
		if (!active || !focusables.includes(active)) {
			event.preventDefault();
			(event.shiftKey ? last : first).focus();
		} else if (event.shiftKey && (active === first || !dialogCard.contains(active))) {
			event.preventDefault();
			last.focus();
		} else if (!event.shiftKey && active === last) {
			event.preventDefault();
			first.focus();
		}
	}
	function applyWindowLabel(batch: SampleBatch) {
		return scheduleWindowHeadline(batch.window);
	}
	function applyWindowDetail(batch: SampleBatch) {
		return scheduleWindowDetail(batch.window);
	}
</script>

<div class="fragment-root staging-demo" data-carbon-theme="dark" bind:this={root}>
	<fieldset disabled={!ready}>
		<header class="demo-heading">
			<div class="demo-identity">
				<span class="demo-eyebrow">SERVER SETTINGS</span>
				<div class="server-title-row">
					<h3>Weekend survival</h3>
					<span class="engine-pill engine-pill-teal">Paper</span>
					<span class="engine-pill">MC 1.21.1</span>
				</div>
				<p>Local Docker node · 20.0 TPS</p>
			</div>
			<div class="demo-heading-actions">
				<CarbonTag type={applying ? 'blue' : 'green'}>
					{applying ? 'Applying' : 'Running'}
				</CarbonTag>
				<button class="demo-reset" onclick={reset} aria-label="Reset example" title="Reset example">
					<RotateCcw size={15} aria-hidden="true" />
				</button>
			</div>
		</header>

		<!-- The live panel shows its pending Scheduled update before Runtime
		     metrics and Configuration. Keep the sample in the same place while
		     the batch waits so the relative direction in the hint stays true. -->
		{#if staged && !applying}
			<CarbonTile
				class="sample-card pending"
				data-testid="sample-scheduled-update"
				aria-labelledby="sample-scheduled-title"
			>
				<div class="card-head">
					<div class="card-title-row">
						<span class="card-icon"><CalendarClock size={18} aria-hidden="true" /></span>
						<div>
							<h4
								id="sample-scheduled-title"
								class="card-title"
								tabindex="-1"
								bind:this={scheduledHeading}
							>
								Scheduled update
							</h4>
							<p class="card-count" data-testid="sample-scheduled-count">
								{staged.items.length}
								{staged.items.length === 1 ? 'change' : 'changes'} waiting. The live server is unchanged.
							</p>
						</div>
					</div>
					<CarbonTag type="blue" size="sm">Staged</CarbonTag>
				</div>
				<div class="card-window">
					<p class="card-window-label">
						<Clock3 size={14} aria-hidden="true" /><span>Apply window</span>
					</p>
					<p class="card-window-fact" data-testid="sample-scheduled-window">
						{applyWindowLabel(staged)}
					</p>
					<p class="card-window-detail">{applyWindowDetail(staged)}</p>
				</div>
				<div class="card-actions">
					<CarbonButton kind="secondary" size="sm" aria-haspopup="dialog" onclick={openReview}>
						Review schedule
					</CarbonButton>
				</div>
			</CarbonTile>
		{/if}

		<section class="settings-surface" aria-labelledby="sample-settings-title">
			<div class="settings-head">
				<div class="settings-title">
					<span class="demo-eyebrow">CONFIGURATION</span>
					<h4 id="sample-settings-title" tabindex="-1" bind:this={settingsHeading}>
						Server Configuration
					</h4>
				</div>
			</div>
			<div class="setting-row">
				<div class="setting-copy">
					<label for="sample-view-distance">View distance</label>
					<p>
						Chunks loaded around each player. Live server:
						<strong>{liveDistance} chunks</strong>{#if staged}
							· Scheduled:
							<strong>{staged.items[0].after}</strong>{/if}
					</p>
				</div>
				<select
					id="sample-view-distance"
					class="setting-select"
					bind:this={settingSelect}
					bind:value={draftDistance}
					disabled={!!staged || !!applying || !!applied}
					title={staged
						? 'Sample restriction: review or apply the scheduled update before editing this example again.'
						: undefined}
				>
					{#each sampleViewDistances as distance (distance)}
						<option value={distance}>{distance} chunks</option>
					{/each}
				</select>
			</div>
			{#if staged}
				<p class="settings-hint">
					This example shows one setting. In Carbon Panel, you can add other changes to the same
					batch.
				</p>
			{:else if !draft && !applied && !applying}
				<p class="settings-hint" role="status">
					No unsaved changes. Choose a different view distance to try the workflow again.
				</p>
			{/if}
		</section>

		{#if draft && !staged && !applying}
			<section class="unsaved-bar" role="group" aria-label="Unsaved changes">
				<div class="unsaved-copy">
					<div class="unsaved-title">
						<h4>Unsaved changes</h4>
						<span>1 section</span>
					</div>
					<span class="section-chip">Server Configuration</span>
				</div>
				<div class="unsaved-actions" role="group" aria-label="Unsaved changes actions">
					<button
						class="bar-button schedule-cta"
						type="button"
						aria-haspopup="dialog"
						title="Stage these changes and choose when they apply"
						onclick={openSchedule}
					>
						<CalendarClock size={14} aria-hidden="true" />
						<span>Schedule changes</span>
					</button>
					<button class="bar-button" type="button" title="Revert to the saved value" onclick={undo}>
						<RotateCcw size={14} aria-hidden="true" />
						<span>Undo</span>
					</button>
					<button
						class="bar-button primary"
						type="button"
						disabled
						title={saveReason}
						aria-describedby="sample-save-reason"
					>
						<Save size={14} aria-hidden="true" />
						<span>Save</span>
					</button>
					<span id="sample-save-reason" class="sr-only">{saveReason}</span>
				</div>
			</section>
		{/if}

		{#if applying}
			<CarbonTile class="sample-card" aria-labelledby="sample-progress-title">
				<div class="card-head">
					<div class="card-title-row">
						<span class="card-icon"><LoaderCircle size={18} aria-hidden="true" /></span>
						<div>
							<h4 id="sample-progress-title" class="card-title">Publishing scheduled update</h4>
							<p class="card-count">{applying} · sample server</p>
						</div>
					</div>
					<CarbonTag type="blue" size="sm">Applying</CarbonTag>
				</div>
				<div class="apply-progress">
					<div
						class="apply-meter"
						role="progressbar"
						aria-label="Apply progress"
						aria-valuemin="0"
						aria-valuemax="3"
						aria-valuenow={applyStep + 1}
					>
						<span style={`width:${((applyStep + 1) / 3) * 100}%`}></span>
					</div>
					<ol class="apply-steps">
						{#each applySteps as label, index (label)}
							<li class:active={index === applyStep} class:complete={index < applyStep}>
								{#if index < applyStep}
									<Check size={15} aria-hidden="true" />
								{:else if index === applyStep}
									<LoaderCircle size={15} aria-hidden="true" />
								{:else}
									<Circle size={15} aria-hidden="true" />
								{/if}
								<span>{label}</span>
							</li>
						{/each}
					</ol>
				</div>
			</CarbonTile>
		{:else if applied}
			<CarbonTile class="sample-card" aria-labelledby="sample-applied-title">
				<div class="card-head">
					<div class="card-title-row">
						<span class="card-icon success"><CheckCheck size={18} aria-hidden="true" /></span>
						<div>
							<h4
								id="sample-applied-title"
								class="card-title"
								tabindex="-1"
								bind:this={appliedHeading}
							>
								Changes applied
							</h4>
							<p class="card-count">
								{applied.items.length}
								{applied.items.length === 1 ? 'change' : 'changes'} published. The sample server restarted
								once.
							</p>
						</div>
					</div>
					<CarbonTag type="green" size="sm">Applied</CarbonTag>
				</div>
				<dl class="applied-diff">
					<div>
						<dt>View distance</dt>
						<dd>
							<span>{applied.items[0].before}</span>
							<ArrowRight size={13} aria-hidden="true" />
							<strong class="after">{applied.items[0].after}</strong>
						</dd>
					</div>
					<div>
						<dt>Apply window</dt>
						<dd>{applyWindowLabel(applied)}</dd>
					</div>
				</dl>
				<div class="card-actions">
					<CarbonButton kind="secondary" size="sm" onclick={nextSample}>
						Schedule another change
					</CarbonButton>
				</div>
			</CarbonTile>
		{/if}

		<dl class="runtime-strip" aria-label="Runtime metrics (sample)">
			<div>
				<dt>Players</dt>
				<dd class="is-healthy">2<small>/ 20</small></dd>
			</div>
			<div>
				<dt>CPU</dt>
				<dd>14<small>%</small></dd>
				<div class="telemetry-track telemetry-track-sm" aria-hidden="true">
					<span class="telemetry-fill telemetry-fill-cpu" style="width:14%"></span>
				</div>
			</div>
			<div>
				<dt>Memory</dt>
				<dd>3.2<small>/ 6 GiB</small></dd>
				<div class="telemetry-track telemetry-track-sm" aria-hidden="true">
					<span class="telemetry-fill telemetry-fill-ram" style="width:53%"></span>
				</div>
			</div>
		</dl>

		{#if staged && !applying}
			<section class="demo-controls" aria-label="Simulated apply window">
				<div>
					<span class="demo-eyebrow">PREVIEW CONTROL</span>
					<p>
						{#if staged.window.choice === 'next_restart'}
							Commit the batch with a simulated next restart.
						{:else if staged.window.choice === 'idle'}
							Simulate the server reaching {staged.window.idleMinutes} empty minutes.
						{:else}
							Move the sample clock to the chosen local time.
						{/if}
					</p>
				</div>
				<CarbonButton size="sm" onclick={simulateWindow}>
					{#if staged.window.choice === 'next_restart'}
						Simulate next restart
					{:else if staged.window.choice === 'idle'}
						Simulate empty window
					{:else}
						Advance to scheduled time
					{/if}
					<ArrowRight size={14} aria-hidden="true" />
				</CarbonButton>
			</section>
		{/if}

		{#if actionError && !dialog}
			<p class="sample-error" role="alert">{actionError}</p>
		{/if}

		{#if dialog}
			<dialog
				class="dialog-layer"
				bind:this={dialogLayer}
				oncancel={(event) => {
					event.preventDefault();
					closeDialog();
				}}
				onclick={(event) => {
					if (event.target === event.currentTarget) closeDialog();
				}}
			>
				<div
					class="dialog-card"
					role="dialog"
					aria-modal="true"
					aria-labelledby="sample-dialog-title"
					aria-describedby="sample-dialog-desc"
					tabindex="-1"
					bind:this={dialogCard}
					onkeydown={dialogKeydown}
				>
					<header class="dialog-head">
						<span class="dialog-icon"><CalendarClock size={18} aria-hidden="true" /></span>
						<div>
							<h4 id="sample-dialog-title" tabindex="-1" bind:this={dialogHeading}>
								{dialog === 'review' ? 'Review schedule' : 'Schedule changes'}
							</h4>
							<p id="sample-dialog-desc">
								{dialog === 'review'
									? 'Review the staged change, remove it if needed, or change when it applies.'
									: 'Choose when the unsaved configuration changes apply. Nothing is written to the live server yet.'}
							</p>
						</div>
						<button
							class="dialog-close"
							type="button"
							aria-label="Close dialog"
							onclick={closeDialog}
						>
							<X size={16} aria-hidden="true" />
						</button>
					</header>

					<div class="dialog-body">
						{#if dialog === 'review'}
							{#if staged}
								<section class="review-section" aria-labelledby="sample-review-heading">
									<div class="review-head">
										<h5 id="sample-review-heading" class="review-title">
											Changes in this schedule
										</h5>
										<CarbonTag type="blue" size="sm">
											{staged.items.length}
											{staged.items.length === 1 ? 'change' : 'changes'}
										</CarbonTag>
									</div>
									<ul class="review-list" aria-label="Scheduled changes under review">
										{#each staged.items as item (item.id)}
											<li class="review-row">
												<div class="review-copy">
													<span class="review-label">{item.section}</span>
													<p class="review-summary">{item.summary}</p>
													<p class="review-diff">
														<span>{item.before}</span>
														<ArrowRight size={12} aria-hidden="true" />
														<strong>{item.after}</strong>
													</p>
												</div>
												<CarbonButton
													kind="ghost"
													size="sm"
													iconOnly
													aria-label="Remove scheduled change: View distance"
													title="Remove scheduled change"
													onclick={removeScheduledChange}
												>
													<Trash2 size={14} aria-hidden="true" />
												</CarbonButton>
											</li>
										{/each}
									</ul>
								</section>
							{:else}
								<p class="review-empty" role="status" tabindex="-1" bind:this={emptyNotice}>
									No scheduled changes remain. The live server was not changed.
								</p>
							{/if}
						{/if}

						{#if dialog === 'review' && !staged}
							<!-- The empty review keeps the dialog open; the footer only offers Close. -->
						{:else}
							<form
								id="sample-schedule-form"
								novalidate
								onsubmit={(event) => {
									event.preventDefault();
									if (dialog === 'review') saveSchedule();
									else submitSchedule();
								}}
							>
								<fieldset>
									<legend>When should these changes apply?</legend>
									<div class="window-choices" role="radiogroup" aria-label="Apply window">
										<label class:selected={choice === 'next_restart'}>
											<input
												type="radio"
												name="sample-apply-window"
												value="next_restart"
												bind:group={choice}
											/>
											<span class="choice-icon" aria-hidden="true"><RotateCcw size={16} /></span>
											<span class="choice-copy">
												<strong>Next restart</strong>
												<span>The batch waits for the next start or restart.</span>
											</span>
										</label>
										<label class:selected={choice === 'idle'}>
											<input
												type="radio"
												name="sample-apply-window"
												value="idle"
												bind:group={choice}
											/>
											<span class="choice-icon" aria-hidden="true"><Clock3 size={16} /></span>
											<span class="choice-copy">
												<strong>When empty</strong>
												<span>Wait until nobody has been online for a while.</span>
											</span>
										</label>
										<label class:selected={choice === 'at_time'}>
											<input
												type="radio"
												name="sample-apply-window"
												value="at_time"
												bind:group={choice}
											/>
											<span class="choice-icon" aria-hidden="true">
												<CalendarClock size={16} />
											</span>
											<span class="choice-copy">
												<strong>Pick a time</strong>
												<span>Publish once at a local date and time.</span>
											</span>
										</label>
									</div>
								</fieldset>

								{#if choice === 'idle'}
									<label class="window-field">
										<span>Minutes with nobody online</span>
										<input type="number" min="1" step="1" bind:value={idleMinutes} />
										<small>A player joining resets the wait.</small>
									</label>
								{:else if choice === 'at_time'}
									<label class="window-field">
										<span>Local date and time</span>
										<input
											type="datetime-local"
											bind:value={applyAtLocal}
											placeholder="Choose a time"
										/>
										<small>
											Saved as UTC{#if windowDraft.applyAtUnix}
												· {new Date(windowDraft.applyAtUnix * 1000).toUTCString()}{/if}. The panel's
											timezone is used for this picker.
										</small>
									</label>
								{/if}

								{#if actionError || (attempted && scheduleIssue)}
									<p class="dialog-error" role="alert" tabindex="-1" bind:this={dialogError}>
										{actionError || scheduleIssue}
									</p>
								{/if}

								<details class="consequences">
									<summary>What happens when this runs?</summary>
									<p>
										Staging leaves the live configuration, files, and server state unchanged. At the
										window, a running server saves and restarts once. If publishing fails, the
										previous configuration is restored and the batch stays staged for review.
									</p>
								</details>
							</form>
						{/if}
					</div>

					<footer class="dialog-footer">
						{#if dialog === 'review' && !staged}
							<CarbonButton kind="secondary" size="lg" onclick={closeDialog}>Close</CarbonButton>
						{:else}
							<CarbonButton kind="secondary" size="lg" onclick={closeDialog}>Cancel</CarbonButton>
							<CarbonButton kind="primary" size="lg" type="submit" form="sample-schedule-form">
								{dialog === 'review' ? 'Save schedule' : 'Schedule changes'}
							</CarbonButton>
						{/if}
					</footer>
				</div>
			</dialog>
		{/if}

		<div class="sr-only" role="status">{announcement}</div>
	</fieldset>
</div>
