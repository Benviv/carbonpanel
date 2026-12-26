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
