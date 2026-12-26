// SPDX-License-Identifier: MPL-2.0
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
	buildPolicyConfig,
	buildUpdateSelections,
	currentUpdateSelectionIds,
	DEFAULT_POLICY_STATE,
	modSelectionKey,
	policyFromPersistedTask,
	policyScheduleStatusLabel,
	pruneUpdateSelections,
	updateCandidateFingerprint,
	updateStateClass,
	type ModLike
} from './mod-update-ui';

const available: ModLike = {
	id: 'mod-1',
	fileName: 'mod.jar',
	updatePreview: {
		state: 'available',
		installedSha512: 'installed-hash',
		candidateVersionId: 'version-2',
		candidateSha512: 'candidate-hash',
		candidateFilename: 'mod-2.jar'
	}
};

test('installed mod update selection only includes checked available previews', () => {
	const mods: ModLike[] = [
		available,
		{
			id: 'mod-2',
			fileName: 'review.jar',
			updatePreview: { state: 'review_required', candidateSha512: 'x' }
		},
		{ id: 'mod-3', fileName: 'plain.jar' }
	];
	const fingerprints = { 'mod-1': updateCandidateFingerprint(available.updatePreview) };
	assert.deepEqual(buildUpdateSelections(mods, ['mod-1'], fingerprints), [
		{
			modId: 'mod-1',
			fileName: 'mod.jar',
			installedSha512: 'installed-hash',
			candidateVersionId: 'version-2',
			candidateSha512: 'candidate-hash',
			candidateFilename: 'mod-2.jar'
		}
	]);
	assert.deepEqual(
		buildUpdateSelections(mods, ['mod-2', 'mod-3'], {
			'mod-2': updateCandidateFingerprint(mods[1].updatePreview),
			'mod-3': ''
		}),
		[]
	);
});

function withPreview(changes: Partial<NonNullable<ModLike['updatePreview']>>): ModLike {
	return {
		...available,
		updatePreview: { ...available.updatePreview, ...changes }
	};
}

test('a recorded candidate fingerprint stages only while the reviewed release is still offered', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	assert.deepEqual(buildUpdateSelections([available], ['mod-1'], { 'mod-1': fingerprint }), [
		{
			modId: 'mod-1',
			fileName: 'mod.jar',
			installedSha512: 'installed-hash',
			candidateVersionId: 'version-2',
			candidateSha512: 'candidate-hash',
			candidateFilename: 'mod-2.jar'
		}
	]);
});

test('a refreshed candidate version, digest or filename invalidates the selection', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	for (const changes of [
		{ candidateVersionId: 'version-3' },
		{ candidateSha512: 'other-hash' },
		{ candidateFilename: 'mod-3.jar' }
	]) {
		assert.deepEqual(
			buildUpdateSelections([withPreview(changes)], ['mod-1'], { 'mod-1': fingerprint }),
			[],
			`${Object.keys(changes)[0]} change must not stage the unreviewed candidate`
		);
	}
});

test('a row leaving the available state invalidates the selection', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	assert.deepEqual(
		buildUpdateSelections([withPreview({ state: 'review_required' })], ['mod-1'], {
			'mod-1': fingerprint
		}),
		[]
	);
});

test('a same-fingerprint non-available row is excluded by both staging helpers', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const fingerprints = { 'mod-1': fingerprint };
	const unavailable = withPreview({ state: 'unavailable' });
	assert.equal(
		updateCandidateFingerprint(unavailable.updatePreview),
		fingerprint,
		'only the state guard can keep this row out'
	);
	assert.deepEqual(currentUpdateSelectionIds([unavailable], ['mod-1'], fingerprints), []);
	assert.deepEqual(buildUpdateSelections([unavailable], ['mod-1'], fingerprints), []);
	// The same recorded identity still stages while the row is available.
	assert.deepEqual(currentUpdateSelectionIds([available], ['mod-1'], fingerprints), ['mod-1']);
	assert.deepEqual(buildUpdateSelections([available], ['mod-1'], fingerprints), [
		{
			modId: 'mod-1',
			fileName: 'mod.jar',
			installedSha512: 'installed-hash',
			candidateVersionId: 'version-2',
			candidateSha512: 'candidate-hash',
			candidateFilename: 'mod-2.jar'
		}
	]);
});

test('an installed digest change invalidates the reviewed selection in both helpers', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const reinstalled = withPreview({ installedSha512: 'other-installed-hash' });
	assert.deepEqual(
		currentUpdateSelectionIds([reinstalled], ['mod-1'], { 'mod-1': fingerprint }),
		[]
	);
	assert.deepEqual(buildUpdateSelections([reinstalled], ['mod-1'], { 'mod-1': fingerprint }), []);
});

test('a selection without a recorded fingerprint cannot stage', () => {
	assert.deepEqual(currentUpdateSelectionIds([available], ['mod-1'], {}), []);
	assert.deepEqual(buildUpdateSelections([available], ['mod-1'], {}), []);
});

test('current selection ids keep only rows whose candidate still matches the review', () => {
	const unchanged: ModLike = { ...available, id: 'mod-1', fileName: 'unchanged.jar' };
	const changed: ModLike = {
		...withPreview({ candidateVersionId: 'version-3' }),
		id: 'mod-2',
		fileName: 'changed.jar'
	};
	const fingerprints = {
		'mod-1': updateCandidateFingerprint(unchanged.updatePreview),
		'mod-2': updateCandidateFingerprint(available.updatePreview)
	};
	assert.deepEqual(
		currentUpdateSelectionIds([unchanged, changed], ['mod-1', 'mod-2'], fingerprints),
		['mod-1']
	);
	assert.deepEqual(currentUpdateSelectionIds([unchanged, changed], ['mod-1', 'mod-2'], {}), []);
});

test('the candidate fingerprint distinguishes version, digest and filename', () => {
	const base = updateCandidateFingerprint(available.updatePreview);
	assert.notEqual(
		base,
		updateCandidateFingerprint({ ...available.updatePreview, candidateVersionId: 'v3' })
	);
	assert.notEqual(
		base,
		updateCandidateFingerprint({ ...available.updatePreview, candidateSha512: 's3' })
	);
	assert.notEqual(
		base,
		updateCandidateFingerprint({ ...available.updatePreview, candidateFilename: 'f3.jar' })
	);
	assert.notEqual(
		base,
		updateCandidateFingerprint({ ...available.updatePreview, installedSha512: 'i3' })
	);
	assert.equal(updateCandidateFingerprint(null), '');
});

test('pruning clears a changed available candidate with a notice and drops withdrawn rows quietly', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const unchanged: ModLike = { ...available, id: 'mod-1' };
	const changed: ModLike = {
		...withPreview({ candidateVersionId: 'version-3' }),
		id: 'mod-2',
		fileName: 'changed.jar'
	};
	// A withdrawn row can carry a different installed file and candidate too.
	// It is cleared silently; only availability plus an identity change is a
	// reviewed-candidate change worth a notice.
	const withdrawn: ModLike = {
		...withPreview({
			state: 'unavailable',
			installedSha512: 'reinstalled-hash',
			candidateVersionId: 'version-4',
			candidateSha512: 'other-candidate-hash',
			candidateFilename: 'mod-4.jar'
		}),
		id: 'mod-3',
		fileName: 'withdrawn.jar'
	};
	const prune = pruneUpdateSelections(
		[unchanged, changed, withdrawn],
		['mod-1', 'mod-2', 'mod-3'],
		{ 'mod-1': fingerprint, 'mod-2': fingerprint, 'mod-3': fingerprint },
		true
	);
	assert.deepEqual(prune.kept, ['mod-1']);
	assert.deepEqual(prune.changed, ['mod-2']);
	assert.deepEqual(prune.missing, []);
	assert.deepEqual(prune.fingerprints, { 'mod-1': fingerprint });
});

test('a check that withdraws availability clears the reviewed selection silently', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const prune = pruneUpdateSelections(
		[withPreview({ state: 'unavailable' })],
		['mod-1'],
		{ 'mod-1': fingerprint },
		true
	);
	assert.deepEqual(prune.kept, []);
	assert.deepEqual(prune.changed, []);
	assert.deepEqual(prune.missing, []);
	assert.deepEqual(prune.fingerprints, {});
});

test('a withdrawn row with a different identity clears silently without a notice', () => {
	// Every field the fingerprint covers has moved, yet the row is no longer
	// offered. The check summary explains the withdrawal, so this must not be
	// reported as "the release changed".
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const withdrawn = withPreview({
		state: 'unavailable',
		installedSha512: 'reinstalled-hash',
		candidateVersionId: 'version-4',
		candidateSha512: 'other-candidate-hash',
		candidateFilename: 'mod-4.jar'
	});
	assert.notEqual(updateCandidateFingerprint(withdrawn.updatePreview), fingerprint);
	const prune = pruneUpdateSelections([withdrawn], ['mod-1'], { 'mod-1': fingerprint }, true);
	assert.deepEqual(prune.kept, []);
	assert.deepEqual(prune.changed, []);
	assert.deepEqual(prune.missing, []);
	assert.deepEqual(prune.fingerprints, {});
	// Even if stale ids were passed on, staging stays empty.
	assert.deepEqual(currentUpdateSelectionIds([withdrawn], ['mod-1'], { 'mod-1': fingerprint }), []);
	assert.deepEqual(buildUpdateSelections([withdrawn], ['mod-1'], { 'mod-1': fingerprint }), []);
});

test('a reload without previews keeps reviewed candidates and drops only deleted mods', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	// listMods without checkUpdates returns rows without previews.
	const plain: ModLike = { id: 'mod-1', fileName: 'mod.jar' };
	const prune = pruneUpdateSelections(
		[plain],
		['mod-1', 'mod-deleted'],
		{ 'mod-1': fingerprint, 'mod-deleted': fingerprint },
		false
	);
	assert.deepEqual(prune.kept, ['mod-1']);
	assert.deepEqual(prune.changed, []);
	assert.deepEqual(prune.missing, ['mod-deleted']);
	assert.deepEqual(prune.fingerprints, { 'mod-1': fingerprint });
});

test('each preview state has the intended presentation treatment', () => {
	const classes = ['available', 'current', 'unknown_source', 'unavailable', 'review_required'].map(
		updateStateClass
	);
	assert.equal(new Set(classes).size, 4, 'review_required shares the neutral treatment');
	assert.match(classes[0], /text-success-text/);
	assert.match(classes[2], /text-destructive-text/);
});

test('buildUpdateSelections preserves enabled state when present and omits it when absent', () => {
	const fingerprint = updateCandidateFingerprint(available.updatePreview);
	const enabledMod: ModLike = { ...available, id: 'shared-id', enabled: true };
	const disabledMod: ModLike = { ...available, id: 'shared-id', enabled: false };
	const enabledKey = modSelectionKey(enabledMod);
	const disabledKey = modSelectionKey(disabledMod);
	assert.notEqual(enabledKey, disabledKey, 'same-id active and disabled copies stay distinct');

	// Selecting only the active copy must not select the disabled copy.
	const onlyEnabled = buildUpdateSelections([enabledMod, disabledMod], [enabledKey], {
		[enabledKey]: fingerprint
	});
	assert.equal(onlyEnabled.length, 1);
	assert.equal(onlyEnabled[0].enabled, true);

	const selections = buildUpdateSelections(
		[enabledMod, disabledMod, available],
		[enabledKey, disabledKey, 'mod-1'],
		{ [enabledKey]: fingerprint, [disabledKey]: fingerprint, 'mod-1': fingerprint }
	);
	assert.equal(selections[0].enabled, true);
	assert.equal(selections[1].enabled, false);
	assert.equal(Object.hasOwn(selections[2], 'enabled'), false);
});

test('a disabled first save reloads unchecked and idle duration is persisted', () => {
	const disabled = policyFromPersistedTask({
		config: JSON.stringify({ enabled: false, window: ' IDLE ', idle_minutes: 30 }),
		status: 1
	});
	assert.equal(disabled.enabled, false, 'the persisted opt-in must beat task status');
	assert.equal(disabled.window, 'idle');
	assert.equal(disabled.idleMinutes, 30);
	const fromConfig = buildPolicyConfig({ ...disabled, maxPerRun: disabled.maxPerRun });
	const parsed = JSON.parse(fromConfig);
	assert.deepEqual(parsed, {
		enabled: false,
		excluded_projects: [],
		max_updates_per_run: 10,
		window: 'idle',
		idle_minutes: 30
	});
	assert.equal(
		Object.hasOwn(parsed, 'skip_when_running'),
		false,
		'an untouched omitted setting must not be re-saved as an explicit true'
	);
	assert.deepEqual(policyFromPersistedTask(null), DEFAULT_POLICY_STATE);
});

test('an omitted skip_when_running setting keeps its absent meaning', () => {
	const persisted = { enabled: true };
	const state = policyFromPersistedTask({ config: JSON.stringify(persisted), status: 1 });

	assert.equal(state.skipWhenRunning, undefined, 'the absent setting must remain distinguishable');
	assert.equal(state.skipWhenRunning === true, false, 'the effective stored value is false');

	const roundTrip = JSON.parse(buildPolicyConfig(state));
	assert.equal(roundTrip.enabled, true);
	assert.equal(
		Object.hasOwn(roundTrip, 'skip_when_running'),
		false,
		'saving must not turn the absent setting into an explicit true value'
	);
});

test('an explicit skip_when_running choice survives a save round trip', () => {
	for (const choice of [true, false]) {
		const state = policyFromPersistedTask({
			config: JSON.stringify({ enabled: true, skip_when_running: choice }),
			status: 1
		});
		assert.equal(state.skipWhenRunning, choice, 'an explicit stored value is loaded as-is');
		const saved = JSON.parse(buildPolicyConfig(state));
		assert.equal(saved.skip_when_running, choice, `an explicit ${choice} must still be persisted`);
	}
	const nullSkip = policyFromPersistedTask({
		config: JSON.stringify({ enabled: true, skip_when_running: null }),
		status: 1
	});
	assert.equal(nullSkip.skipWhenRunning, false, 'null matches Go false zero value');
});

test('an absent persisted max uses the scheduler default and round-trips it', () => {
	const state = policyFromPersistedTask({ config: JSON.stringify({ enabled: true }) });
	assert.equal(state.enabled, true);
	assert.equal(state.maxPerRun, 10, 'the scheduler applies 10 when the field is absent');
	const saved = JSON.parse(buildPolicyConfig(state));
	assert.equal(
		saved.max_updates_per_run,
		10,
		're-saving an absent field must keep the applied budget'
	);
});

test('malformed persisted policy fails closed and legacy empty config stays unset', () => {
	const statuses = { ENABLED: 1, DISABLED: 2, PAUSED: 3 };
	const malformed = policyFromPersistedTask({
		config: '{not-json',
		status: 1,
		cronExpr: '15 4 * * *',
		timezone: 'Europe/London'
	});
	assert.equal(malformed.enabled, false, 'task status is not evidence of an opt-in');
	assert.equal(malformed.malformed, true);
	assert.equal(malformed.cron, '15 4 * * *', 'valid schedule fields are preserved');
	assert.equal(malformed.timezone, 'Europe/London');
	assert.equal(
		policyScheduleStatusLabel(1, statuses, malformed.malformed),
		'Enabled (policy unreadable; opt-in off)'
	);
	assert.equal(
		policyScheduleStatusLabel(3, statuses, malformed.malformed),
		'Paused (policy unreadable; opt-in off)'
	);
	assert.equal(
		policyScheduleStatusLabel(2, statuses, malformed.malformed),
		'Disabled (policy unreadable; opt-in off)'
	);
	assert.equal(policyScheduleStatusLabel(1, statuses, false), 'Enabled');
	const nonObject = policyFromPersistedTask({
		config: '[]',
		status: 1,
		cronExpr: '30 2 * * *',
		timezone: 'America/New_York'
	});
	assert.equal(nonObject.enabled, false);
	assert.equal(nonObject.malformed, true);
	assert.equal(nonObject.cron, '30 2 * * *');
	assert.equal(nonObject.timezone, 'America/New_York');
	const legacyEmpty = policyFromPersistedTask({ config: '', status: 1 });
	assert.equal(legacyEmpty.enabled, false, 'an empty legacy config stays a valid unset policy');
	assert.equal(legacyEmpty.malformed, undefined);
	assert.equal(legacyEmpty.maxPerRun, 10);
	const malformedSkip = policyFromPersistedTask({
		config: JSON.stringify({ enabled: true, skip_when_running: 'yes' }),
		status: 1
	});
	assert.equal(
		malformedSkip.skipWhenRunning,
		true,
		'a malformed value keeps the previous behaviour'
	);
	assert.equal(JSON.parse(buildPolicyConfig(malformedSkip)).skip_when_running, true);
});

test('policy config is opt-in, trims blank project IDs, and keeps maxPerRun', () => {
	const config = JSON.parse(
		buildPolicyConfig({
			enabled: true,
			excludedProjects: ' project-a, ,project-b ',
			maxPerRun: 3,
			skipWhenRunning: true
		})
	);
	assert.deepEqual(config.excluded_projects, ['project-a', 'project-b']);
	assert.equal(config.max_updates_per_run, 3);
	assert.equal(config.skip_when_running, true);
	assert.equal(config.window, 'next_restart');
});
