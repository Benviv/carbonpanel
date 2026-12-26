// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

// standardCronParser accepts classic 5-field cron expressions ("0 3 * * *").
var standardCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ValidateCronExpr reports whether expr is a parseable 5-field cron expression.
func ValidateCronExpr(expr string) error {
	if expr == "" {
		return fmt.Errorf("cron expression is required for scheduled rollout")
	}
	if _, err := standardCronParser.Parse(expr); err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", expr, err)
	}
	return nil
}

// NextRunAfter returns the first scheduled fire time strictly after ref.
func NextRunAfter(expr string, ref time.Time) (time.Time, error) {
	sched, err := standardCronParser.Parse(expr)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid cron expression %q: %w", expr, err)
	}
	return sched.Next(ref), nil
}

// DiffMaps returns the subset of desired whose values differ from current.
// Keys are ServerConfig JSON field names. A key missing from current counts
// as different; explicit nil is a meaningful value (clear the field).
func DiffMaps(current, desired map[string]any) map[string]any {
	diff := map[string]any{}
	for k, want := range desired {
		have, ok := current[k]
		if !ok || !reflect.DeepEqual(have, want) {
			diff[k] = want
		}
	}
	return diff
}

// stagedConfigStillMatches reports whether the live values of the keys captured
// at stage time are unchanged. An empty base payload is a legacy row.
func stagedConfigStillMatches(live map[string]any, basePayload string) error {
	if strings.TrimSpace(basePayload) == "" {
		return nil
	}
	var expected map[string]any
	if err := json.Unmarshal([]byte(basePayload), &expected); err != nil {
		return fmt.Errorf("staged base payload is corrupt: %w", err)
	}
	for key, want := range expected {
		have, ok := live[key]
		if !ok {
			have = nil
		}
		if !reflect.DeepEqual(have, want) {
			return fmt.Errorf("%w: %s", ErrStagedConfigMoved, key)
		}
	}
	return nil
}

// MergeMaps returns base with every entry of overlay applied on top.
func MergeMaps(base, overlay map[string]any) map[string]any {
	capHint := len(base)
	if len(overlay) <= math.MaxInt-capHint {
		capHint += len(overlay)
	}
	out := make(map[string]any, capHint)
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// ServerConfigToMap renders a ServerConfig as a JSON-field-name map so staged
// payloads can be diffed and merged generically.
func ServerConfigToMap(cfg *ServerConfig) (map[string]any, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// batchConfigRows returns the non-cron config rows waiting in one batch in the
// order they will apply, so a new edit can merge with the row that owns a key.
func batchConfigRows(tx *gorm.DB, batchID string) ([]StagedConfigChange, error) {
	var rows []StagedConfigChange
	if err := tx.Where("batch_id = ? AND status = ? AND apply_mode <> ?",
		batchID, StagedStatusStaged, StagedApplyScheduled).
		Order("created_at asc").
		Order("rowid asc").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read staged config batch: %w", err)
	}
	return rows, nil
}

func validateStagedConfigFields(config *ServerConfig, changes map[string]any) error {
	allowed, err := ServerConfigToMap(config)
	if err != nil {
		return fmt.Errorf("could not inspect server config fields: %w", err)
	}
	for key := range changes {
		if key == "id" || key == "serverId" {
			return fmt.Errorf("server config identity field %q cannot be staged", key)
		}
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("unknown server config field %q", key)
		}
	}
	return nil
}

// ValidateUpdateWindow checks an apply window before any bytes are staged, so
// an invalid at_time/idle request cannot leave an open batch behind.
func ValidateUpdateWindow(window UpdateWindow, applyAt *time.Time, idleMinutes int) error {
	_, err := modeForWindow(window, applyAt, idleMinutes)
	return err
}

// StagedConfigConflictForIDs validates only the config rows this operation will
// actually publish. An independently scheduled row in the same batch owns a
// different base and must not block a due mod update.
func (s *Store) StagedConfigConflictForIDs(ctx context.Context, serverID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var rows []StagedConfigChange
	if err := s.db.WithContext(ctx).
		Where("server_id = ? AND id IN ? AND status = ?", serverID, ids, StagedStatusStaged).
		Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	live := &ServerConfig{}
	err := s.db.WithContext(ctx).Where("server_id = ?", serverID).First(live).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		live = s.CreateDefaultServerConfig(serverID)
	} else if err != nil {
		return err
	}
	base, err := ServerConfigToMap(live)
	if err != nil {
		return err
	}
	for i := range rows {
		if err := stagedConfigStillMatches(base, rows[i].BasePayload); err != nil {
			return err
		}
	}
	return nil
}

// ErrStagedConfigMoved is returned when a live field changed after it was staged.
var ErrStagedConfigMoved = errors.New("staged config field changed since it was recorded")

func configChangesReviewedModRuntime(changes map[string]any) bool {
	for key := range changes {
		switch key {
		case "type", "version", "forgeInstaller", "forgeInstallerUrl", "customJarExec",
			"versionFromModrinthProjects", "modrinthProjects", "modrinthProjectsDefaultVersionType",
			"cfPageUrl", "cfSlug", "cfFileId", "cfFilenameMatcher", "cfModpackZip",
			"modrinthModpack", "modrinthVersion", "modrinthModpackVersionType", "modrinthLoader":
			return true
		}
	}
	return false
}

// ensureDirectRuntimeSaveAllowed closes the non-staged SaveServerConfig window
// under a staged reviewed mod. A runtime-relevant diff is refused unless the
// effective Docker target is provably unchanged; otherwise a direct save could
// move the loader or game version after the candidate was reviewed.
func ensureDirectRuntimeSaveAllowed(tx *gorm.DB, next *ServerConfig) error {
	if next == nil || next.ServerID == "" {
		return nil
	}
	hasStaged, err := hasStagedReviewedModCandidates(tx, next.ServerID)
	if err != nil || !hasStaged {
		return err
	}
	var live ServerConfig
	liveMissing := false
	if err := tx.Where("server_id = ?", next.ServerID).First(&live).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			liveMissing = true
		} else {
			return err
		}
	}
	if !liveMissing {
		current, err := ServerConfigToMap(&live)
		if err != nil {
			return err
		}
		desired, err := ServerConfigToMap(next)
		if err != nil {
			return err
		}
		if !configChangesReviewedModRuntime(DiffMaps(current, desired)) {
			return nil
		}
	}
	var server Server
	serverErr := tx.Where("id = ?", next.ServerID).First(&server).Error
	if serverErr == nil {
		var oldConfig *ServerConfig
		if !liveMissing {
			oldConfig = &live
		}
		oldLoader, oldGame, oldErr := oldConfig.EffectiveRuntimeTarget(&server)
		newLoader, newGame, newErr := next.EffectiveRuntimeTarget(&server)
		if oldErr == nil && newErr == nil && oldLoader == newLoader && oldGame == newGame {
			return nil
		}
		// When no ServerConfig row existed yet and DockerOverrides did not
		// supply a complete target, allow restoring a matching default row
		// while refusing any move away from the server row's loader/version.
		if liveMissing && oldErr != nil && newErr == nil &&
			NormalizeModLoaderForType(newLoader) == NormalizeModLoaderForType(server.ModLoader) &&
			newGame == server.MCVersion {
			return nil
		}
	} else if !errors.Is(serverErr, gorm.ErrRecordNotFound) {
		return serverErr
	}
	return fmt.Errorf("%w: apply or discard the staged reviewed mod update before changing the Docker runtime target", ErrStagedModVersionChange)
}

// RequireNoPendingReviewedModRuntimeChanges protects publication of legacy
// mixed batches. The insert path checks inside its admission transaction.
func (s *Store) RequireNoPendingReviewedModRuntimeChanges(ctx context.Context, serverID, batchID string) error {
	return requireNoPendingReviewedModRuntimeChanges(s.db.WithContext(ctx), serverID, batchID)
}

func requireNoPendingReviewedModRuntimeChanges(tx *gorm.DB, serverID, batchID string) error {
	// The restart selection publishes the claimed batch plus legacy unbatched
	// on-restart rows. A legacy unbatched runtime change would otherwise be
	// applied after the reviewed jar without ever being compared with the
	// reviewed target. Unbatched timed, idle and independently scheduled rows
	// are not part of this restart.
	q := tx.Select("payload").Where(
		"server_id = ? AND status = ? AND apply_mode <> ?",
		serverID, StagedStatusStaged, StagedApplyScheduled,
	)
	if batchID != "" {
		// Keep every non-cron row owned by the reviewed batch, and add only
		// legacy unbatched on-restart rows. Unbatched timed rows publish on
		// their own schedule and are not part of this restart.
		q = q.Where("(batch_id = ? OR ((batch_id = '' OR batch_id IS NULL) AND apply_mode = ?))", batchID, StagedApplyOnRestart)
	} else {
		q = q.Where("(batch_id = '' OR batch_id IS NULL) AND apply_mode = ?", StagedApplyOnRestart)
	}
	var configs []StagedConfigChange
	if err := q.Find(&configs).Error; err != nil {
		return err
	}
	for _, cfg := range configs {
		var changes map[string]any
		if err := json.Unmarshal([]byte(cfg.Payload), &changes); err != nil {
			return fmt.Errorf("cannot verify staged config compatibility: %w", err)
		}
		if changes == nil {
			return errors.New("cannot verify staged config compatibility: payload must be a JSON object")
		}
		if configChangesReviewedModRuntime(changes) {
			return fmt.Errorf("%w: apply or discard the pending runtime configuration change before reviewing mod updates", ErrStagedModVersionChange)
		}
	}
	// Runtime patches (mc_version, mod_loader, loader_version, docker_image)
	// are always next-restart scoped, so check the claimed batch plus legacy
	// unbatched rows here before publication can apply them alongside a
	// reviewed mod candidate.
	rq := tx.Select("payload").Where("server_id = ? AND status = ?", serverID, StagedStatusStaged)
	if batchID != "" {
		rq = rq.Where("(batch_id = ? OR batch_id = '' OR batch_id IS NULL)", batchID)
	} else {
		rq = rq.Where("(batch_id = '' OR batch_id IS NULL)")
	}
	var runtimes []StagedRuntimeChange
	if err := rq.Find(&runtimes).Error; err != nil {
		return err
	}
	for _, rt := range runtimes {
		var patch map[string]any
		if err := json.Unmarshal([]byte(rt.Payload), &patch); err != nil {
			return fmt.Errorf("cannot verify staged runtime compatibility: %w", err)
		}
		if patch == nil {
			return errors.New("cannot verify staged runtime compatibility: payload must be a JSON object")
		}
		if runtimePatchChangesReviewedModTarget(patch) {
			return fmt.Errorf("%w: apply or discard the pending runtime change before reviewing mod updates", ErrStagedModVersionChange)
		}
	}
	return nil
}

// StageConfigChange records changes as a diff vs the live config. It works
// regardless of the instance's operational state — nothing is applied here.
func (s *Store) StageConfigChange(ctx context.Context, serverID string, changes map[string]any, mode StagedApplyMode, cronExpr string) (*StagedConfigChange, error) {
	return s.stageConfigChange(ctx, serverID, changes, stageConfigOptions{Mode: mode, CronExpr: cronExpr})
}

// StageServerConfigUpdate records a config diff on the server's one open batch
// and sets that batch's apply window. Other staged rows in the batch adopt
// the same window. The live config and the container are left unchanged.
//
// This is the unfenced test seam: it retargets an existing batch without a
// reviewed revision. Production callers must use
// StageServerConfigUpdateExpectingRevision; TestUnfencedStageServerConfigUpdate
// RemainsTestOnly fails if a non-test file calls this method.
func (s *Store) StageServerConfigUpdate(ctx context.Context, serverID string, changes map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int) (*StagedConfigChange, error) {
	staged, _, err := s.stageServerConfigUpdate(ctx, serverID, changes, window, applyAt, idleMinutes, nil, nil)
	return staged, err
}

// StageServerConfigUpdateExpectingRevision adds a config diff to the server's
// one open batch only when that batch is still the one the caller reviewed.
// The batch id and revision are checked together: a replacement batch whose
// revision also happens to be zero is refused instead of being retargeted. An
// empty expected batch id means the caller reviewed no open batch, so a batch
// that appeared before the stage is refused too.
func (s *Store) StageServerConfigUpdateExpectingRevision(ctx context.Context, serverID string, changes map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedConfigChange, error) {
	staged, _, err := s.stageServerConfigUpdate(ctx, serverID, changes, window, applyAt, idleMinutes, &expectedBatchID, &expectedRevision)
	return staged, err
}

// StageServerConfigUpdateExpectingRevisionReceipt is the production staging
// entry point for callers that must continue on the exact batch this mutation
// committed. The receipt is captured inside the staging transaction, so it
// cannot name a replacement batch created by another surface afterwards.
func (s *Store) StageServerConfigUpdateExpectingRevisionReceipt(ctx context.Context, serverID string, changes map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedConfigChange, UpdateBatchReceipt, error) {
	return s.stageServerConfigUpdate(ctx, serverID, changes, window, applyAt, idleMinutes, &expectedBatchID, &expectedRevision)
}

func (s *Store) stageServerConfigUpdate(ctx context.Context, serverID string, changes map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID *string, expectedRevision *int64) (*StagedConfigChange, UpdateBatchReceipt, error) {
	mode, err := modeForWindow(window, applyAt, idleMinutes)
	if err != nil {
		return nil, UpdateBatchReceipt{}, err
	}
	var receipt UpdateBatchReceipt
	staged, err := s.stageConfigChange(ctx, serverID, changes, stageConfigOptions{
		Mode:             mode,
		ApplyAt:          applyAt,
		IdleMinutes:      idleMinutes,
		Window:           window,
		SetBatchWindow:   true,
		JoinOnly:         expectedRevision != nil,
		ExpectedBatchID:  expectedBatchID,
		ExpectedRevision: expectedRevision,
		Receipt:          &receipt,
	})
	if err != nil {
		return nil, UpdateBatchReceipt{}, err
	}
	return staged, receipt, nil
}

// checkReviewedBatch compares the open batch with the identity the caller
// reviewed. It runs after ensureOpenBatch's write, in the same transaction, so
// a replacement or retarget cannot slip between the check and the stage.
func checkReviewedBatch(batch *ServerUpdateBatch, created bool, expectedBatchID string, expectedRevision *int64) error {
	if expectedBatchID == "" {
		if !created {
			return fmt.Errorf("%w: an open batch appeared since it was reviewed", ErrUpdateBatchConflict)
		}
		if expectedRevision != nil && *expectedRevision != 0 {
			return fmt.Errorf("%w: no open batch was reviewed", ErrUpdateBatchConflict)
		}
		return nil
	}
	if created || batch.ID != expectedBatchID {
		return fmt.Errorf("%w: batch %s is not the reviewed batch %s", ErrUpdateBatchConflict, batch.ID, expectedBatchID)
	}
	if expectedRevision != nil && batch.Revision != *expectedRevision {
		return fmt.Errorf("%w: batch %s changed since it was reviewed", ErrUpdateBatchConflict, batch.ID)
	}
	return nil
}

type stageConfigOptions struct {
	Mode           StagedApplyMode
	CronExpr       string
	ApplyAt        *time.Time
	IdleMinutes    int
	Window         UpdateWindow
	SetBatchWindow bool
	// JoinOnly refuses a window mismatch instead of retargeting an existing
	// batch. It is used when a caller is adding to a batch it reviewed.
	JoinOnly bool
	// ExpectedBatchID is the reviewed batch identity. nil skips the fence; an
	// empty value expects no open batch.
	ExpectedBatchID *string
	// ExpectedRevision is the reviewed batch revision; nil skips the check.
	ExpectedRevision *int64
	// Receipt, when set, receives the open batch identity committed by this
	// transaction. It is written before the transaction returns, so it cannot
	// name a replacement batch another surface creates afterwards.
	Receipt *UpdateBatchReceipt
}

func modeForWindow(window UpdateWindow, applyAt *time.Time, idleMinutes int) (StagedApplyMode, error) {
	switch window {
	case UpdateWindowNextRestart:
		return StagedApplyOnRestart, nil
	case UpdateWindowAtTime:
		if applyAt == nil || applyAt.IsZero() {
			return "", fmt.Errorf("apply time is required")
		}
		return StagedApplyAtTime, nil
	case UpdateWindowIdle:
		if idleMinutes <= 0 {
			return "", fmt.Errorf("idle minutes must be positive")
		}
		return StagedApplyIdle, nil
	default:
		return "", fmt.Errorf("unknown update window %q", window)
	}
}

func (s *Store) stageConfigChange(ctx context.Context, serverID string, changes map[string]any, opts stageConfigOptions) (*StagedConfigChange, error) {
	mode := opts.Mode
	cronExpr := opts.CronExpr
	if serverID == "" {
		return nil, fmt.Errorf("server id is required")
	}
	if len(changes) == 0 {
		return nil, fmt.Errorf("no changes supplied")
	}
	switch mode {
	case StagedApplyOnRestart, StagedApplyAtTime, StagedApplyIdle:
	case StagedApplyScheduled:
		if err := ValidateCronExpr(cronExpr); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("apply mode must be %q, %q, %q, or %q", StagedApplyOnRestart, StagedApplyScheduled, StagedApplyAtTime, StagedApplyIdle)
	}
	if mode == StagedApplyAtTime && (opts.ApplyAt == nil || opts.ApplyAt.IsZero()) {
		return nil, fmt.Errorf("apply time is required")
	}
	if mode == StagedApplyIdle && opts.IdleMinutes <= 0 {
		return nil, fmt.Errorf("idle minutes must be positive")
	}

	if _, err := s.GetServer(ctx, serverID); err != nil {
		return nil, fmt.Errorf("server not found")
	}

	window := opts.Window
	if window == "" {
		window = UpdateWindowNextRestart
		if mode == StagedApplyScheduled {
			window = UpdateWindow(mode)
		}
	}
	staged := &StagedConfigChange{
		ID:          uuid.New().String(),
		ServerID:    serverID,
		ApplyMode:   mode,
		CronExpr:    cronExpr,
		ApplyAt:     opts.ApplyAt,
		IdleMinutes: opts.IdleMinutes,
		Status:      StagedStatusStaged,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, created, err := ensureOpenBatch(tx, serverID, window)
		if err != nil {
			return err
		}
		if opts.ExpectedBatchID != nil {
			if err := checkReviewedBatch(batch, created, *opts.ExpectedBatchID, opts.ExpectedRevision); err != nil {
				return err
			}
		} else if opts.ExpectedRevision != nil && batch.Revision != *opts.ExpectedRevision {
			return fmt.Errorf("%w: batch %s changed since it was reviewed", ErrUpdateBatchConflict, batch.ID)
		}
		if err := requireBatchAdmission(tx, serverID); err != nil {
			return err
		}
		live := &ServerConfig{}
		err = tx.Where("server_id = ?", serverID).First(live).Error
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("failed to read current server config: %w", err)
			}
			live = createDefaultServerConfig(tx, serverID)
		}
		current, err := ServerConfigToMap(live)
		if err != nil {
			return fmt.Errorf("failed to read current server config: %w", err)
		}
		if err := validateStagedConfigFields(live, changes); err != nil {
			return err
		}

		// A second edit to the same batch must not add a duplicate row for a
		// key the batch already carries: deleting the older row would leave the
		// newer row expecting a value that never lands. Merge into the newest
		// staged row that owns the key; keys the batch does not carry yet get
		// one new row based on the live value.
		rows, err := batchConfigRows(tx, batch.ID)
		if err != nil {
			return err
		}
		payloads := make([]map[string]any, len(rows))
		latestByKey := map[string]int{}
		for i := range rows {
			if strings.TrimSpace(rows[i].Payload) == "" {
				// A legacy placeholder row carries no diff; leave it out of the
				// merge instead of failing every later stage in the batch.
				payloads[i] = map[string]any{}
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(rows[i].Payload), &payload); err != nil {
				return fmt.Errorf("staged payload is corrupt: %w", err)
			}
			payloads[i] = payload
			for key := range payload {
				latestByKey[key] = i
			}
		}
		rowUpdates := map[int]map[string]any{}
		newDiff := map[string]any{}
		for key, value := range changes {
			if index, ok := latestByKey[key]; ok {
				currentValue, present := payloads[index][key]
				if !present || !reflect.DeepEqual(currentValue, value) {
					if rowUpdates[index] == nil {
						rowUpdates[index] = map[string]any{}
					}
					rowUpdates[index][key] = value
				}
				continue
			}
			if currentValue, ok := current[key]; ok && reflect.DeepEqual(currentValue, value) {
				continue
			}
			newDiff[key] = value
		}
		changedKeys := make([]string, 0, len(newDiff))
		for key := range newDiff {
			changedKeys = append(changedKeys, key)
		}
		for _, update := range rowUpdates {
			for key := range update {
				changedKeys = append(changedKeys, key)
			}
		}
		if len(changedKeys) > 0 {
			if err := configPatchRuntimeConflict(tx, batch.ID, changedKeys); err != nil {
				return err
			}
			changedMap := make(map[string]any, len(changedKeys))
			for _, key := range changedKeys {
				changedMap[key] = true
			}
			if configChangesReviewedModRuntime(changedMap) {
				if err := ensureNoStagedReviewedModCandidatesTx(tx, serverID); err != nil {
					return err
				}
			}
		}
		if len(rowUpdates) == 0 && len(newDiff) == 0 {
			if len(rows) == 0 {
				return fmt.Errorf("no differences vs current config")
			}
			// Every requested value is already staged. This is an idempotent
			// add, not an error, and it must not create a duplicate row.
			staged = &rows[len(rows)-1]
		}

		content, err := hasBatchContent(tx, batch.ID)
		if err != nil {
			return err
		}
		runtimePending, err := hasPendingBatchRuntime(tx, batch.ID)
		if err != nil {
			return err
		}
		routingPending, err := hasPendingBatchRouting(tx, batch.ID)
		if err != nil {
			return err
		}
		if mode == StagedApplyScheduled {
			if runtimePending {
				return fmt.Errorf("%w: open batch %s has a staged or applied runtime engine change; runtime changes can only wait for the next restart and cannot join a cron config", ErrUpdateBatchConflict, batch.ID)
			}
			if routingPending {
				return fmt.Errorf("%w: open batch %s has a staged routing change; routing changes can only wait for the next restart and cannot join a cron config", ErrUpdateBatchConflict, batch.ID)
			}
			if content {
				return fmt.Errorf("%w: open batch %s has staged content; apply or discard that content before staging cron config", ErrUpdateBatchConflict, batch.ID)
			}
			pending, err := hasBatchConfig(tx, batch.ID)
			if err != nil {
				return err
			}
			if pending {
				return fmt.Errorf("%w: open batch %s already has staged config waiting on window %q; apply or discard that config before staging cron config", ErrUpdateBatchConflict, batch.ID, batch.Window)
			}
			// An empty batch carries no content and no config, so its window can
			// be retargeted to isolate the cron config. A batch with content or
			// pending config was refused above and must never be retargeted.
			if UpdateWindow(batch.Window) != UpdateWindow(StagedApplyScheduled) {
				if err := setBatchWindow(tx, batch, UpdateWindow(StagedApplyScheduled), StagedApplyScheduled, nil, 0); err != nil {
					return err
				}
			}
		} else {
			if mode != StagedApplyOnRestart && runtimePending {
				return fmt.Errorf("%w: open batch %s has a staged or applied runtime engine change; runtime changes can only wait for the next restart", ErrUpdateBatchConflict, batch.ID)
			}
			cron, err := hasBatchCronConfig(tx, batch.ID)
			if err != nil {
				return err
			}
			if cron {
				return fmt.Errorf("%w: open batch %s has an independently scheduled config row; apply or discard that config before staging another change", ErrUpdateBatchConflict, batch.ID)
			}
			if !batchWindowMatches(batch, window, opts.ApplyAt, opts.IdleMinutes) {
				if opts.JoinOnly && !created {
					return batchWindowConflict(batch, window, opts.ApplyAt, opts.IdleMinutes)
				}
				if content || routingPending {
					return batchWindowConflict(batch, window, opts.ApplyAt, opts.IdleMinutes)
				}
				if !opts.SetBatchWindow {
					pending, err := hasBatchConfig(tx, batch.ID)
					if err != nil {
						return err
					}
					if pending {
						return batchWindowConflict(batch, window, opts.ApplyAt, opts.IdleMinutes)
					}
				}
				if err := setBatchWindow(tx, batch, window, mode, opts.ApplyAt, opts.IdleMinutes); err != nil {
					return err
				}
			}
		}
		for index, update := range rowUpdates {
			payloads[index] = MergeMaps(payloads[index], update)
			payload, err := json.Marshal(payloads[index])
			if err != nil {
				return err
			}
			if err := tx.Model(&StagedConfigChange{}).
				Where("id = ? AND status = ?", rows[index].ID, StagedStatusStaged).
				Update("payload", string(payload)).Error; err != nil {
				return err
			}
			rows[index].Payload = string(payload)
			staged = &rows[index]
		}
		if len(newDiff) > 0 {
			payload, err := json.Marshal(newDiff)
			if err != nil {
				return err
			}
			baseSnap := make(map[string]any, len(newDiff))
			for key := range newDiff {
				if value, ok := current[key]; ok {
					baseSnap[key] = value
				} else {
					baseSnap[key] = nil
				}
			}
			basePayload, err := json.Marshal(baseSnap)
			if err != nil {
				return err
			}
			staged = &StagedConfigChange{
				ID:          uuid.New().String(),
				ServerID:    serverID,
				ApplyMode:   mode,
				CronExpr:    cronExpr,
				ApplyAt:     opts.ApplyAt,
				IdleMinutes: opts.IdleMinutes,
				Status:      StagedStatusStaged,
				BatchID:     batch.ID,
				Payload:     string(payload),
				BasePayload: string(basePayload),
			}
			if err := tx.Create(staged).Error; err != nil {
				return err
			}
		}
		if opts.Receipt != nil {
			*opts.Receipt = UpdateBatchReceipt{BatchID: batch.ID, Revision: batch.Revision}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return staged, nil
}

// ListStagedConfigChanges returns staged records for a server, newest first.
// Pass an empty status to list every status.
func (s *Store) ListStagedConfigChanges(ctx context.Context, serverID string, status StagedStatus) ([]*StagedConfigChange, error) {
	var out []*StagedConfigChange
	q := s.db.WithContext(ctx).Where("server_id = ?", serverID).Order("created_at DESC")
	if status != "" {
		q = q.Where("status = ?", string(status))
	}
	if err := q.Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// GetStagedConfigChange fetches a single staged record by id.
func (s *Store) GetStagedConfigChange(ctx context.Context, id string) (*StagedConfigChange, error) {
	var staged StagedConfigChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&staged).Error; err != nil {
		return nil, fmt.Errorf("staged config change not found")
	}
	return &staged, nil
}

// DiscardStagedConfigChange moves a staged record to discarded.
func (s *Store) DiscardStagedConfigChange(ctx context.Context, id string) error {
	staged, err := s.GetStagedConfigChange(ctx, id)
	if err != nil {
		return err
	}
	if staged.Status != StagedStatusStaged {
		return fmt.Errorf("only staged changes can be discarded")
	}
	staged.Status = StagedStatusDiscarded
	return s.db.WithContext(ctx).Save(staged).Error
}

// StagedConfigConflict reports whether a live field moved after a staged row
// in the batch was recorded. It does not write the live config.
func (s *Store) StagedConfigConflict(ctx context.Context, serverID, batchID string) error {
	var rows []StagedConfigChange
	if err := s.db.WithContext(ctx).
		Where("server_id = ? AND batch_id = ? AND status = ?", serverID, batchID, StagedStatusStaged).
		Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	live := &ServerConfig{}
	err := s.db.WithContext(ctx).Where("server_id = ?", serverID).First(live).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		live = s.CreateDefaultServerConfig(serverID)
	} else if err != nil {
		return err
	}
	base, err := ServerConfigToMap(live)
	if err != nil {
		return err
	}
	for i := range rows {
		if err := stagedConfigStillMatches(base, rows[i].BasePayload); err != nil {
			return err
		}
	}
	return nil
}

// ListNextRestartConfigSnapshot returns the on-restart config rows one restart
// may act on. A non-empty batchID admits that owned batch plus legacy rows from
// before batches existed. Applied rows newer than lastStarted are included so a
// caller can roll a crashed attempt back when its container was never replaced.
func (s *Store) ListNextRestartConfigSnapshot(ctx context.Context, serverID, batchID string, lastStarted *time.Time) ([]*StagedConfigChange, error) {
	if serverID == "" {
		return nil, errors.New("server id is required")
	}
	q := s.db.WithContext(ctx).
		Where("server_id = ? AND apply_mode = ?", serverID, StagedApplyOnRestart)
	if batchID != "" {
		q = q.Where("batch_id = ? OR batch_id = '' OR batch_id IS NULL", batchID)
	} else {
		q = q.Where("batch_id = '' OR batch_id IS NULL")
	}
	if lastStarted == nil {
		q = q.Where("status = ? OR status = ?", StagedStatusStaged, StagedStatusApplied)
	} else {
		q = q.Where(
			"status = ? OR (status = ? AND (applied_at IS NULL OR applied_at > ?))",
			StagedStatusStaged, StagedStatusApplied, *lastStarted,
		)
	}
	var rows []*StagedConfigChange
	err := q.Order("created_at asc").Find(&rows).Error
	return rows, err
}

// ListPendingRestartStagedConfigs returns applied on-restart config rows newer
// than lastStarted that still owe a container publication.
func (s *Store) ListPendingRestartStagedConfigs(ctx context.Context, serverID string, lastStarted *time.Time) ([]*StagedConfigChange, error) {
	if serverID == "" {
		return nil, errors.New("server id is required")
	}
	q := s.db.WithContext(ctx).
		Table("staged_config_changes AS c").
		Select("c.*").
		Joins("LEFT JOIN server_update_batches AS b ON b.id = c.batch_id").
		Joins("LEFT JOIN server_update_publications AS p ON p.batch_id = c.batch_id").
		Where("c.server_id = ? AND c.apply_mode = ? AND c.status = ? AND c.applied_at IS NOT NULL",
			serverID, StagedApplyOnRestart, StagedStatusApplied).
		Where(`c.batch_id = '' OR c.batch_id IS NULL OR b.published_at IS NULL
			OR c.applied_at > b.published_at
			OR (p.phase IN ? AND c.id NOT IN (
				SELECT value FROM json_each(CASE WHEN COALESCE(p.applied_config_ids, '') = '' THEN '[]' ELSE p.applied_config_ids END)
			))`, []PublicationPhase{PublicationVerified, PublicationCleaned})
	if lastStarted != nil {
		q = q.Where("c.applied_at > ?", *lastStarted)
	}
	var rows []*StagedConfigChange
	err := q.Order("c.applied_at asc").Find(&rows).Error
	return rows, err
}

// ListBatchConfig returns staged config rows still waiting in one batch, oldest first.
func (s *Store) ListBatchConfig(ctx context.Context, batchID string) ([]*StagedConfigChange, error) {
	var rows []*StagedConfigChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Order("created_at asc").
		Order("rowid asc").
		Find(&rows).Error
	return rows, err
}

// The staged row is claimed with a write before this check. SQLite therefore
// serializes this config write with the world's durable operation admission.
func guardStagedWorldLevel(tx *gorm.DB, serverID string, diff map[string]any) error {
	for field := range diff {
		if !worldLevelConfigField(field) {
			continue
		}
		active, err := hasActiveWorldBind(tx, serverID)
		if err != nil {
			return err
		}
		if active {
			return ErrActiveOperation
		}
		break
	}
	return nil
}

func worldLevelConfigField(field string) bool {
	return strings.EqualFold(field, "level") || strings.EqualFold(field, "customServerProperties")
}

func hasActiveWorldBind(tx *gorm.DB, serverID string) (bool, error) {
	var active int64
	err := tx.Model(&ServerOperation{}).Where("active_server = ? AND kind = ?", serverID, "world-bind").Count(&active).Error
	return active != 0, err
}

// ApplyStagedConfigChange merges a staged diff into the live ServerConfig and
// flips the record to applied. Callers decide when to invoke it (restart hook
// or cron tick); container recreation stays the caller's responsibility.
func (s *Store) ApplyStagedConfigChange(ctx context.Context, id string) (*StagedConfigChange, error) {
	var applied *StagedConfigChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&StagedConfigChange{}).
			Where("id = ? AND status = ?", id, string(StagedStatusStaged)).
			UpdateColumn("status", "applying")
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return fmt.Errorf("only staged changes can be applied")
		}

		var staged StagedConfigChange
		if err := tx.Where("id = ?", id).First(&staged).Error; err != nil {
			return fmt.Errorf("staged config change not found: %w", err)
		}

		var diff map[string]any
		if err := json.Unmarshal([]byte(staged.Payload), &diff); err != nil {
			return fmt.Errorf("staged payload is corrupt: %w", err)
		}
		if diff == nil {
			return fmt.Errorf("staged payload must be a JSON object")
		}
		if configChangesReviewedModRuntime(diff) {
			if err := ensureNoStagedReviewedModCandidatesTx(tx, staged.ServerID); err != nil {
				return err
			}
		}
		if err := guardStagedWorldLevel(tx, staged.ServerID, diff); err != nil {
			return err
		}

		live := &ServerConfig{}
		err := tx.Where("server_id = ?", staged.ServerID).First(live).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			live = createDefaultServerConfig(tx, staged.ServerID)
		} else if err != nil {
			return fmt.Errorf("failed to read live server config: %w", err)
		}
		if err := validateStagedConfigFields(live, diff); err != nil {
			return err
		}

		base, err := ServerConfigToMap(live)
		if err != nil {
			return err
		}
		if err := stagedConfigStillMatches(base, staged.BasePayload); err != nil {
			return err
		}

		// Capture the previous values of every key touched by diff (SCH-1)
		prevDiff := make(map[string]any, len(diff))
		for k := range diff {
			if v, ok := base[k]; ok {
				prevDiff[k] = v
			} else {
				prevDiff[k] = nil
			}
		}
		prevBytes, err := json.Marshal(prevDiff)
		if err != nil {
			return fmt.Errorf("failed to serialize previous config state: %w", err)
		}
		staged.PreviousPayload = string(prevBytes)

		merged, err := json.Marshal(MergeMaps(base, diff))
		if err != nil {
			return err
		}
		next := &ServerConfig{}
		if err := json.Unmarshal(merged, next); err != nil {
			return fmt.Errorf("merged config is invalid: %w", err)
		}
		// Preserve identity fields regardless of what the payload contained.
		next.ID = live.ID
		next.ServerID = live.ServerID
		if err := tx.Save(next).Error; err != nil {
			return fmt.Errorf("failed to save merged server config: %w", err)
		}

		now := time.Now()
		staged.Status = StagedStatusApplied
		staged.AppliedAt = &now
		if err := tx.Save(&staged).Error; err != nil {
			return fmt.Errorf("failed to mark staged config as applied: %w", err)
		}
		applied = &staged
		return nil
	})
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// RollbackStagedConfigChange reverts an applied staged config change by restoring the
// previous values of all modified fields back onto the live ServerConfig, and marking
// the staged record as rolled_back (SCH-1).
func (s *Store) RollbackStagedConfigChange(ctx context.Context, id string) (*StagedConfigChange, error) {
	var rolledBack *StagedConfigChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&StagedConfigChange{}).
			Where("id = ? AND status = ?", id, string(StagedStatusApplied)).
			UpdateColumn("status", "rolling_back")
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return fmt.Errorf("only applied changes can be rolled back")
		}

		var staged StagedConfigChange
		if err := tx.Where("id = ?", id).First(&staged).Error; err != nil {
			return fmt.Errorf("staged config change not found: %w", err)
		}

		if staged.PreviousPayload == "" {
			return fmt.Errorf("staged config change has no recorded previous state to roll back to")
		}

		if err := restoreStagedConfigPrevious(tx, &staged); err != nil {
			return err
		}

		now := time.Now()
		staged.Status = StagedStatusRolledBack
		staged.RolledBackAt = &now
		if err := tx.Save(&staged).Error; err != nil {
			return fmt.Errorf("failed to mark staged config as rolled back: %w", err)
		}
		rolledBack = &staged
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rolledBack, nil
}

func restoreStagedConfigPrevious(tx *gorm.DB, staged *StagedConfigChange) error {
	if staged.PreviousPayload == "" {
		return fmt.Errorf("staged config change has no recorded previous state to roll back to")
	}

	var prevDiff map[string]any
	if err := json.Unmarshal([]byte(staged.PreviousPayload), &prevDiff); err != nil {
		return fmt.Errorf("previous staged payload is corrupt: %w", err)
	}
	if prevDiff == nil {
		return fmt.Errorf("previous staged payload must be a JSON object")
	}
	if err := guardStagedWorldLevel(tx, staged.ServerID, prevDiff); err != nil {
		return err
	}
	// Rolling back a runtime config change is a version/loader change too. It
	// must not invalidate reviewed mod candidates that were staged after the
	// original change was applied.
	if configChangesReviewedModRuntime(prevDiff) {
		if err := ensureNoStagedReviewedModCandidatesTx(tx, staged.ServerID); err != nil {
			return err
		}
	}

	live := &ServerConfig{}
	err := tx.Where("server_id = ?", staged.ServerID).First(live).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		live = createDefaultServerConfig(tx, staged.ServerID)
	} else if err != nil {
		return fmt.Errorf("failed to read live server config: %w", err)
	}

	base, err := ServerConfigToMap(live)
	if err != nil {
		return err
	}
	merged, err := json.Marshal(MergeMaps(base, prevDiff))
	if err != nil {
		return err
	}
	next := &ServerConfig{}
	if err := json.Unmarshal(merged, next); err != nil {
		return fmt.Errorf("rolled back config is invalid: %w", err)
	}
	// Preserve identity fields regardless of what the payload contained.
	next.ID = live.ID
	next.ServerID = live.ServerID
	if err := tx.Save(next).Error; err != nil {
		return fmt.Errorf("failed to save rolled back server config: %w", err)
	}
	return nil
}

// RevertStagedConfigApplyToStaged restores an applied config change to staged so a
// failed batch publication can be retried. Unlike RollbackStagedConfigChange it
// leaves the record in the open batch's staged set instead of marking it rolled back.
func (s *Store) RevertStagedConfigApplyToStaged(ctx context.Context, id string) (*StagedConfigChange, error) {
	var reverted *StagedConfigChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&StagedConfigChange{}).
			Where("id = ? AND status = ?", id, string(StagedStatusApplied)).
			UpdateColumn("status", "rolling_back")
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return fmt.Errorf("only applied changes can be reverted for retry")
		}

		var staged StagedConfigChange
		if err := tx.Where("id = ?", id).First(&staged).Error; err != nil {
			return fmt.Errorf("staged config change not found: %w", err)
		}
		if err := restoreStagedConfigPrevious(tx, &staged); err != nil {
			return err
		}

		staged.Status = StagedStatusStaged
		staged.AppliedAt = nil
		staged.RolledBackAt = nil
		staged.PreviousPayload = ""
		if err := tx.Save(&staged).Error; err != nil {
			return fmt.Errorf("failed to mark staged config as staged: %w", err)
		}
		reverted = &staged
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reverted, nil
}

// RestageOpenBatchRolledBackConfigs reconciles existing open batches whose config rows
// were left rolled_back by a failed publication attempt, making them retryable again.
// It leaves independently scheduled rows and configs outside open batches alone.
func (s *Store) RestageOpenBatchRolledBackConfigs(ctx context.Context, batchID string) error {
	if batchID == "" {
		return nil
	}
	var batch ServerUpdateBatch
	if err := s.db.WithContext(ctx).Where("id = ? AND status = ?", batchID, UpdateBatchOpen).First(&batch).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	var rows []StagedConfigChange
	if err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ? AND apply_mode <> ?", batchID, StagedStatusRolledBack, StagedApplyScheduled).
		Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		row := rows[i]
		res := s.db.WithContext(ctx).Model(&StagedConfigChange{}).
			Where("id = ? AND status = ?", row.ID, string(StagedStatusRolledBack)).
			Updates(map[string]any{
				"status":           string(StagedStatusStaged),
				"applied_at":       nil,
				"rolled_back_at":   nil,
				"previous_payload": "",
			})
		if res.Error != nil {
			return res.Error
		}
	}
	return nil
}

// ListDueScheduledStagedChanges returns staged + scheduled records whose cron
// expression has fired at least once since creation and which are therefore
// due for a one-shot apply. Malformed expressions are skipped.
func (s *Store) ListDueScheduledStagedChanges(ctx context.Context, now time.Time) ([]*StagedConfigChange, error) {
	var candidates []*StagedConfigChange
	if err := s.db.WithContext(ctx).
		Where("status = ? AND apply_mode = ?", string(StagedStatusStaged), string(StagedApplyScheduled)).
		Find(&candidates).Error; err != nil {
		return nil, err
	}

	var due []*StagedConfigChange
	for _, c := range candidates {
		next, err := NextRunAfter(c.CronExpr, c.CreatedAt)
		if err != nil {
			continue
		}
		if !next.After(now) {
			due = append(due, c)
		}
	}
	return due, nil
}
