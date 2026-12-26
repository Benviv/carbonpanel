// SPDX-License-Identifier: MPL-2.0

// Pure helpers for the manual installed-mod review and staging flow. Keeping
// the selection construction here makes the operator-visible contract testable
// without mounting the whole Mods tab.

export interface UpdatePreviewLike {
	state?: string;
	installedSha512?: string;
	candidateVersionId?: string;
	candidateSha512?: string;
	candidateFilename?: string;
}

export interface ModLike {
	id: string;
	fileName: string;
	enabled?: boolean;
	updatePreview?: UpdatePreviewLike | null;
}

export interface UpdateSelection {
	modId: string;
	fileName: string;
	enabled?: boolean;
	installedSha512: string;
	candidateVersionId: string;
	candidateSha512: string;
	candidateFilename: string;
}

// ListMods derives mod.id from serverId + fileName, so an active copy under
// mods/ and a disabled copy under mods_disabled/ with the same filename share
// mod.id. Key UI rows and selection state by id + enabled state when enabled
// is present while preserving raw mod.id for fixtures that omit it.
export function modSelectionKey(mod: Pick<ModLike, 'id' | 'enabled'>): string {
	if (mod.enabled === undefined) return mod.id;
	return `${mod.id}\u0000${mod.enabled ? 'enabled' : 'disabled'}`;
}

export function updateStateClass(state: string | undefined): string {
	switch (state) {
		case 'available':
			return 'border-success bg-success/10 text-success-text';
		case 'current':
			return 'border-border bg-card text-muted-foreground';
		case 'unknown_source':
		case 'unavailable':
			return 'border-destructive bg-destructive/10 text-destructive-text';
		default:
			return 'border-border bg-card text-foreground';
	}
}

// Identity of the candidate the operator actually reviewed: the offered row
// (version id, SHA-512 and filename) together with the installed bytes. A
// refresh that changes either half requires a fresh review; the RPC refuses
// installation drift, but it must not be staged under the earlier review.
export function updateCandidateFingerprint(preview?: UpdatePreviewLike | null): string {
	if (!preview) return '';
	return [
		preview.candidateVersionId ?? '',
		preview.candidateSha512 ?? '',
		preview.candidateFilename ?? '',
		preview.installedSha512 ?? ''
	].join('\u0000');
}

// A selection survives a refresh only while the row is still available and the
// currently offered candidate is the one that was reviewed.
export function currentUpdateSelectionIds(
	mods: ModLike[],
	selectedKeys: string[],
	selectedFingerprints: Record<string, string>
): string[] {
	const byKey = new Map(mods.map((mod) => [modSelectionKey(mod), mod]));
	return selectedKeys.filter((key) => {
		const recorded = selectedFingerprints[key];
		if (recorded === undefined) return false;
		const mod = byKey.get(key);
		return (
			mod?.updatePreview?.state === 'available' &&
			updateCandidateFingerprint(mod.updatePreview) === recorded
		);
	});
}

export function buildUpdateSelections(
	mods: ModLike[],
	selectedKeys: string[],
	selectedFingerprints: Record<string, string>
): UpdateSelection[] {
	return mods
		.filter((mod) => {
			const key = modSelectionKey(mod);
			if (!selectedKeys.includes(key) || mod.updatePreview?.state !== 'available') return false;
			const recorded = selectedFingerprints[key];
			return recorded !== undefined && updateCandidateFingerprint(mod.updatePreview) === recorded;
		})
		.map((mod) => ({
			modId: mod.id,
			fileName: mod.fileName,
			...(mod.enabled !== undefined ? { enabled: mod.enabled } : {}),
			installedSha512: mod.updatePreview!.installedSha512 ?? '',
			candidateVersionId: mod.updatePreview!.candidateVersionId ?? '',
			candidateSha512: mod.updatePreview!.candidateSha512 ?? '',
			candidateFilename: mod.updatePreview!.candidateFilename ?? ''
		}));
}

export interface UpdateSelectionPrune {
	kept: string[];
	fingerprints: Record<string, string>;
	/** Rows whose offered release or installed bytes changed since review. */
	changed: string[];
	/** Rows that are no longer listed, or were never fingerprinted. */
	missing: string[];
}

// Reconcile a selection with a fresh listing. Only a check supplies previews;
// a plain reload must not read their absence as "every candidate changed". With
// previews, a still-available row whose identity changed is reported as changed
// so the operator is told to review it again, while a row that is no longer
// available is cleared silently because the check summary already explains why.
// A vanished row is dropped silently. Without previews only vanished rows are
// dropped and the recorded fingerprints are kept for the next check.
export function pruneUpdateSelections(
	mods: ModLike[],
	selectedKeys: string[],
	selectedFingerprints: Record<string, string>,
	previewsSupplied: boolean
): UpdateSelectionPrune {
	const byKey = new Map(mods.map((mod) => [modSelectionKey(mod), mod]));
	const kept: string[] = [];
	const fingerprints: Record<string, string> = {};
	const changed: string[] = [];
	const missing: string[] = [];
	for (const key of selectedKeys) {
		const recorded = selectedFingerprints[key];
		const mod = byKey.get(key);
		if (!mod || recorded === undefined) {
			missing.push(key);
			continue;
		}
		if (previewsSupplied) {
			if (mod.updatePreview?.state !== 'available') continue;
			if (updateCandidateFingerprint(mod.updatePreview) !== recorded) {
				changed.push(key);
				continue;
			}
		}
		kept.push(key);
		fingerprints[key] = recorded;
	}
	return { kept, fingerprints, changed, missing };
}

export interface PolicyFormState {
	enabled: boolean;
	cron: string;
	timezone: string;
	excludedProjects: string;
	maxPerRun: number;
	/** Undefined means the persisted policy omitted skip_when_running. */
	skipWhenRunning: boolean | undefined;
	window: 'next_restart' | 'idle';
	idleMinutes: number;
	/** True when persisted JSON was unreadable/malformed (fails closed). */
	malformed?: boolean;
}

// Mirrors scheduler.DefaultModUpdatesPerRun. A persisted policy that omits the
// field uses the same budget the scheduler actually applies.
export const DEFAULT_POLICY_STATE: PolicyFormState = {
	enabled: false,
	cron: '0 3 * * *',
	timezone: 'UTC',
	excludedProjects: '',
	maxPerRun: 10,
	skipWhenRunning: true,
	window: 'next_restart',
	idleMinutes: 15
};

// The persisted config is the opt-in authority. Malformed data fails closed
// (enabled:false, malformed:true) while preserving valid task schedule fields;
// a missing legacy config stays an unset policy. Task status is not used as an
// enablement fallback.
export function policyFromPersistedTask(
	task: { config?: string; status?: number; cronExpr?: string; timezone?: string } | null
): PolicyFormState {
	if (!task) return { ...DEFAULT_POLICY_STATE };
	const scheduleDefaults = {
		cron: task.cronExpr || DEFAULT_POLICY_STATE.cron,
		timezone: task.timezone || DEFAULT_POLICY_STATE.timezone
	};
	try {
		const parsed: unknown = JSON.parse(task.config || '{}');
		if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
			return { ...DEFAULT_POLICY_STATE, ...scheduleDefaults, enabled: false, malformed: true };
		}
		const config = parsed as Record<string, unknown>;
		const rawWindow = typeof config.window === 'string' ? config.window.trim().toLowerCase() : '';
		return {
			enabled: config.enabled === true,
			...scheduleDefaults,
			excludedProjects: Array.isArray(config.excluded_projects)
				? config.excluded_projects.join(', ')
				: '',
			maxPerRun: Number(config.max_updates_per_run) || DEFAULT_POLICY_STATE.maxPerRun,
			skipWhenRunning:
				typeof config.skip_when_running === 'boolean'
					? config.skip_when_running
					: config.skip_when_running === null
						? false
						: config.skip_when_running === undefined
							? undefined
							: true,
			window: rawWindow === 'idle' ? 'idle' : 'next_restart',
			idleMinutes: Number(config.idle_minutes) || DEFAULT_POLICY_STATE.idleMinutes
		};
	} catch {
		// Malformed policy JSON is not evidence of an opt-in. Fail closed and
		// let the operator explicitly re-enable the schedule.
		return { ...DEFAULT_POLICY_STATE, ...scheduleDefaults, enabled: false, malformed: true };
	}
}

export function policyScheduleStatusLabel(
	status: number | undefined,
	taskStatus: { ENABLED: number; PAUSED: number; DISABLED: number },
	malformed = false
): string {
	const suffix = malformed ? ' (policy unreadable; opt-in off)' : '';
	if (status === taskStatus.ENABLED) return `Enabled${suffix}`;
	if (status === taskStatus.PAUSED) return `Paused${suffix}`;
	if (status === taskStatus.DISABLED) return `Disabled${suffix}`;
	return 'Not scheduled';
}

export function isCurrentServer(capturedServerId: string, currentServerId: string): boolean {
	return capturedServerId === currentServerId;
}

export type PolicyConfigInput = Pick<
	PolicyFormState,
	'enabled' | 'excludedProjects' | 'maxPerRun' | 'skipWhenRunning'
> &
	Partial<Pick<PolicyFormState, 'window' | 'idleMinutes'>>;

export function buildPolicyConfig(form: PolicyConfigInput): string {
	const config: {
		enabled: boolean;
		excluded_projects: string[];
		max_updates_per_run: number;
		skip_when_running?: boolean;
		window: 'next_restart' | 'idle';
		idle_minutes: number;
	} = {
		enabled: form.enabled,
		excluded_projects: form.excludedProjects
			.split(',')
			.map((item) => item.trim())
			.filter(Boolean),
		max_updates_per_run: form.maxPerRun,
		window: form.window ?? 'next_restart',
		idle_minutes: form.window === 'idle' ? (form.idleMinutes ?? 15) : 0
	};
	if (form.skipWhenRunning !== undefined) {
		config.skip_when_running = form.skipWhenRunning;
	}
	return JSON.stringify(config);
}
