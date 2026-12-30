// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrDuplicateStagedTarget refuses a second live content row with the same
// normalized target inside one batch. Publication records one live post-image
// per target, so two rows would make an interrupted APPLYING snapshot
// unverifiable and permanently refuse recovery.
var ErrDuplicateStagedTarget = errors.New("staged target already exists in this batch")

// ErrModpackBatchConflict refuses a modpack row together with a separately
// staged file or reviewed-mod row in one batch. A modpack expands to arbitrary
// pack paths, so admission cannot prove the two will not write the same live
// target; requiring a separate batch is the smallest safe closure.
var ErrModpackBatchConflict = errors.New("a modpack update cannot share a batch with separately staged file or mod content")

func rejectDuplicateStagedTarget(tx *gorm.DB, row *StagedContentChange, batchID string) error {
	var rows []StagedContentChange
	if err := tx.Select("id", "target_path").
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Find(&rows).Error; err != nil {
		return err
	}
	target := NormalizedStagedTarget(row.TargetPath)
	for _, existing := range rows {
		if existing.ID == row.ID || NormalizedStagedTarget(existing.TargetPath) != target {
			continue
		}
		return fmt.Errorf("%w: %q is already staged in batch %s as row %s; discard that item before staging it again",
			ErrDuplicateStagedTarget, row.TargetPath, batchID, existing.ID)
	}
	return nil
}

func rejectModpackBatchMix(tx *gorm.DB, row *StagedContentChange, batchID string) error {
	if row.Kind != StagedKindModpack && row.Kind != StagedKindFile && row.Kind != StagedKindMod {
		return nil
	}
	var rows []StagedContentChange
	if err := tx.Select("id", "kind").
		Where("batch_id = ? AND status = ? AND id <> ?", batchID, StagedStatusStaged, row.ID).
		Find(&rows).Error; err != nil {
		return err
	}
	for _, existing := range rows {
		mixed := (row.Kind == StagedKindModpack && (existing.Kind == StagedKindFile || existing.Kind == StagedKindMod)) ||
			((row.Kind == StagedKindFile || row.Kind == StagedKindMod) && existing.Kind == StagedKindModpack)
		if !mixed {
			continue
		}
		return fmt.Errorf("%w: batch %s already has %s row %s; discard it or apply it in a separate batch before staging this %s row",
			ErrModpackBatchConflict, batchID, existing.Kind, existing.ID, row.Kind)
	}
	return nil
}

// CheckReviewedContentWindow checks admission before the caller fetches payloads.
// PrepareReviewedContentBatch and AddStagedContentToBatch enforce it at writes.
func (s *Store) CheckReviewedContentWindow(ctx context.Context, serverID string, window UpdateWindow, applyAt *time.Time, idleMinutes int) error {
	tx := s.db.WithContext(ctx)
	batch, err := openUpdateBatch(tx, serverID)
	if err != nil || batch == nil {
		return err
	}
	return checkReviewedContentWindow(tx, batch, window, applyAt, idleMinutes)
}

func checkReviewedContentWindow(tx *gorm.DB, batch *ServerUpdateBatch, window UpdateWindow, applyAt *time.Time, idleMinutes int) error {
	if err := requireNoBatchCronConfig(tx, batch.ID); err != nil {
		return err
	}
	if batchWindowMatches(batch, window, applyAt, idleMinutes) {
		return nil
	}
	content, err := hasBatchContent(tx, batch.ID)
	if err != nil {
		return err
	}
	configs, err := hasBatchConfig(tx, batch.ID)
	if err != nil {
		return err
	}
	if content || configs {
		return batchWindowConflict(batch, window, applyAt, idleMinutes)
	}
	return nil
}

// AddStagedContentToBatch inserts only into the reviewed, still-open batch
// with the same window and no independently scheduled config row.
func (s *Store) AddStagedContentToBatch(ctx context.Context, row *StagedContentChange, batchID string, window UpdateWindow, applyAt *time.Time, idleMinutes int) error {
	if row == nil || row.ServerID == "" || row.Kind == "" || row.Action == "" || row.TargetPath == "" {
		return fmt.Errorf("staged content requires a server, kind, action, and target")
	}
	if row.Action != StagedActionDelete && row.StagePath == "" {
		return fmt.Errorf("staged content file is required")
	}
	switch row.Kind {
	case StagedKindMod, StagedKindDatapack, StagedKindFile, StagedKindModpack, StagedKindModule:
	default:
		return fmt.Errorf("unknown staged content kind %q", row.Kind)
	}
	switch row.Action {
	case StagedActionInstall, StagedActionReplace, StagedActionDelete:
	default:
		return fmt.Errorf("unknown staged content action %q", row.Action)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if row.ID == "" {
			row.ID = uuid.New().String()
		}
		row.BatchID = batchID
		row.Status = StagedStatusStaged
		if err := ensureStagedModApprovalAdmission(row); err != nil {
			return err
		}
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		if err := rejectDuplicateStagedTarget(tx, row, batchID); err != nil {
			return err
		}
		if err := rejectModpackBatchMix(tx, row, batchID); err != nil {
			return err
		}
		if err := requireBatchAdmission(tx, row.ServerID); err != nil {
			return err
		}
		batch, err := openUpdateBatch(tx, row.ServerID)
		if err != nil {
			return err
		}
		if batch == nil || batch.ID != batchID || !batchWindowMatches(batch, window, applyAt, idleMinutes) {
			return fmt.Errorf("%w: chosen batch %s closed or changed window before staging", ErrUpdateBatchConflict, batchID)
		}
		if err := requireNoBatchCronConfig(tx, batchID); err != nil {
			return err
		}
		if err := ensureReviewedModRuntimeAdmission(tx, row, batch.ID); err != nil {
			return err
		}
		if row.Kind == StagedKindMod && row.ExpectedLiveSha512 != "" &&
			(row.ReviewedRuntimeLoader != "" || row.ReviewedRuntimeVersion != "") {
			return tx.Model(row).Updates(map[string]any{
				"reviewed_runtime_loader":  row.ReviewedRuntimeLoader,
				"reviewed_runtime_version": row.ReviewedRuntimeVersion,
			}).Error
		}
		return nil
	})
}

// PrepareReviewedContentBatch commits the window before content is written,
// serializing the counterpart check and any window change with config staging.
func (s *Store) PrepareReviewedContentBatch(ctx context.Context, serverID string, window UpdateWindow, applyAt *time.Time, idleMinutes int) (*ServerUpdateBatch, error) {
	return s.setOpenBatchWindow(ctx, serverID, window, applyAt, idleMinutes, true)
}

// SetOpenBatchWindow moves an open batch and its pending non-cron configs.
// Callers must already hold batch admission/journal ownership; if no open
// batch exists, ensureOpenBatch creates one.
func (s *Store) SetOpenBatchWindow(ctx context.Context, serverID string, window UpdateWindow, applyAt *time.Time, idleMinutes int) (*ServerUpdateBatch, error) {
	return s.setOpenBatchWindow(ctx, serverID, window, applyAt, idleMinutes, false)
}

func (s *Store) setOpenBatchWindow(ctx context.Context, serverID string, window UpdateWindow, applyAt *time.Time, idleMinutes int, reviewed bool) (*ServerUpdateBatch, error) {
	mode, err := modeForWindow(window, applyAt, idleMinutes)
	if err != nil {
		return nil, err
	}
	var batch *ServerUpdateBatch
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		batch, _, err = ensureOpenBatch(tx, serverID, window)
		if err != nil {
			return err
		}
		if reviewed {
			if err := requireBatchAdmission(tx, serverID); err != nil {
				return err
			}
			if err := checkReviewedContentWindow(tx, batch, window, applyAt, idleMinutes); err != nil {
				return err
			}
			if err := requireNoPendingReviewedModRuntimeChanges(tx, serverID, batch.ID); err != nil {
				return err
			}
		}
		return setBatchWindow(tx, batch, window, mode, applyAt, idleMinutes)
	})
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// NormalizedStagedTarget matches the publication-time target identity: case,
// separator and trailing-separator aliases name the same live file.
func NormalizedStagedTarget(value string) string {
	return strings.TrimSuffix(strings.ToLower(path.Clean(strings.ReplaceAll(value, "\\", "/"))), "/")
}

// ensureStagedModApprovalAdmission enforces durable operator approval on
// reviewed mod replacements. A reviewed row must carry the SHA-512 its staged
// bytes were verified against when it was admitted; a legacy row without that
// durable proof is refused instead of deriving approval from a mutable sidecar.
func ensureStagedModApprovalAdmission(row *StagedContentChange) error {
	if row == nil || row.Kind != StagedKindMod || row.ExpectedLiveSha512 == "" {
		return nil
	}
	if !validSHA512Hex(row.ApprovedSha512) {
		if row.ApprovedSha512 == "" {
			return ErrStagedModApprovalMissing
		}
		return ErrStagedModApprovalInvalid
	}
	row.ApprovedSha512 = strings.ToLower(row.ApprovedSha512)
	return validateStagedApprovedReleaseIdentity(row)
}

// ensureReviewedModRuntimeAdmission refuses a reviewed mod row while the same
// batch already carries a pending runtime configuration change the review was
// not verified against. It also records the normalized effective runtime
// target on the row, or refuses a caller-supplied target that no longer
// matches, so publication can revalidate the exact target the candidate was
// verified against.
func ensureReviewedModRuntimeAdmission(tx *gorm.DB, row *StagedContentChange, batchID string) error {
	if row == nil || row.Kind != StagedKindMod || row.ExpectedLiveSha512 == "" {
		return nil
	}
	if err := requireNoPendingReviewedModRuntimeChanges(tx, row.ServerID, batchID); err != nil {
		return err
	}
	loader, game, err := reviewedRuntimeTargetTx(tx, row.ServerID)
	if err != nil {
		if errors.Is(err, ErrReviewedModRuntimeUnknown) {
			return fmt.Errorf("%w: %v; review the update when the Docker runtime target is known", ErrStagedModRuntimeTargetChanged, err)
		}
		return err
	}
	if row.ReviewedRuntimeLoader != "" || row.ReviewedRuntimeVersion != "" {
		if row.ReviewedRuntimeLoader != string(loader) || row.ReviewedRuntimeVersion != game {
			return fmt.Errorf("%w: candidate was reviewed for %s/%s but the effective target is %s/%s; review the update again",
				ErrStagedModRuntimeTargetChanged, row.ReviewedRuntimeLoader, row.ReviewedRuntimeVersion, loader, game)
		}
		return nil
	}
	row.ReviewedRuntimeLoader = string(loader)
	row.ReviewedRuntimeVersion = game
	return nil
}

// hasStagedReviewedModCandidates reports whether the server has a staged
// reviewed mod replacement whose live digest precondition identifies a provider
// candidate.
func hasStagedReviewedModCandidates(tx *gorm.DB, serverID string) (bool, error) {
	var rows []StagedContentChange
	if err := tx.Select("expected_live_sha512").
		Where("server_id = ? AND kind = ? AND status = ?", serverID, StagedKindMod, StagedStatusStaged).
		Find(&rows).Error; err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.ExpectedLiveSha512 != "" {
			return true, nil
		}
	}
	return false, nil
}

// HasStagedReviewedModCandidates reports whether a reviewed mod replacement is
// staged for the server. Callers use it before changing the Docker runtime
// target, which would invalidate the review context.
func (s *Store) HasStagedReviewedModCandidates(ctx context.Context, serverID string) (bool, error) {
	return hasStagedReviewedModCandidates(s.db.WithContext(ctx), serverID)
}

func ensureNoStagedReviewedModCandidatesTx(tx *gorm.DB, serverID string) error {
	has, err := hasStagedReviewedModCandidates(tx, serverID)
	if err != nil {
		return err
	}
	if has {
		return ErrStagedModVersionChange
	}
	return nil
}

func validSHA512Hex(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == sha512.Size
}

func validateStagedApprovedReleaseIdentity(row *StagedContentChange) error {
	if row == nil {
		return ErrStagedModApprovalIdentityMissing
	}
	row.ApprovedProvider = strings.ToLower(strings.TrimSpace(row.ApprovedProvider))
	row.ApprovedProjectID = strings.TrimSpace(row.ApprovedProjectID)
	row.ApprovedVersionID = strings.TrimSpace(row.ApprovedVersionID)
	row.ApprovedFilename = strings.TrimSpace(row.ApprovedFilename)
	if row.ApprovedProvider == "" || row.ApprovedProjectID == "" || row.ApprovedVersionID == "" || row.ApprovedFilename == "" {
		return ErrStagedModApprovalIdentityMissing
	}
	if strings.ContainsAny(row.ApprovedFilename, "/\\") ||
		!strings.HasSuffix(strings.ToLower(row.ApprovedFilename), ".jar") {
		return fmt.Errorf("%w: approved filename %q is not a bare JAR name", ErrStagedModApprovalInvalid, row.ApprovedFilename)
	}
	return nil
}

// AddStagedContent joins the server's one open batch and records a content
// edit. It does not copy bytes or touch the live tree; the caller writes the
// staged file first. A new batch uses the next-restart window and does not
// retarget a batch that is already open.
//
// This is the unfenced seam: it joins whichever batch is open and keeps
// replace/refresh semantics for repeated modpack stages (target "modpack"),
// while still rejecting duplicate normalized targets for non-modpack rows and
// refusing modpack/file batch mixes. A caller that holds a reviewed batch
// identity must use AddStagedContentExpectingRevision instead.
func (s *Store) AddStagedContent(ctx context.Context, row *StagedContentChange) (*StagedContentChange, error) {
	return s.addStagedContent(ctx, row, nil, nil)
}

// AddStagedContentExpectingRevision records a content edit only when the open
// batch is still the one the caller reviewed. An empty expected batch id with
// revision zero means no open batch was reviewed, so a batch that appeared
// before the stage is refused too. A repeated stage for the same target in the
// same batch is refused instead of creating a second unreviewed row; the
// unfenced AddStagedContent path keeps its replace/refresh behaviour.
func (s *Store) AddStagedContentExpectingRevision(ctx context.Context, row *StagedContentChange, expectedBatchID string, expectedRevision int64) (*StagedContentChange, error) {
	return s.addStagedContent(ctx, row, &expectedBatchID, &expectedRevision)
}

func (s *Store) addStagedContent(ctx context.Context, row *StagedContentChange, expectedBatchID *string, expectedRevision *int64) (*StagedContentChange, error) {
	if row == nil || row.ServerID == "" || row.Kind == "" || row.Action == "" || row.TargetPath == "" {
		return nil, fmt.Errorf("staged content requires a server, kind, action, and target")
	}
	if row.Action != StagedActionDelete && row.StagePath == "" {
		return nil, fmt.Errorf("staged content file is required")
	}
	switch row.Kind {
	case StagedKindMod, StagedKindDatapack, StagedKindFile, StagedKindModpack, StagedKindModule:
	default:
		return nil, fmt.Errorf("unknown staged content kind %q", row.Kind)
	}
	switch row.Action {
	case StagedActionInstall, StagedActionReplace, StagedActionDelete:
	default:
		return nil, fmt.Errorf("unknown staged content action %q", row.Action)
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, created, err := ensureOpenBatch(tx, row.ServerID, UpdateWindowNextRestart)
		if err != nil {
			return err
		}
		if expectedBatchID != nil {
			if err := checkReviewedBatch(batch, created, *expectedBatchID, expectedRevision); err != nil {
				return err
			}
		}
		if err := requireBatchAdmission(tx, row.ServerID); err != nil {
			return err
		}
		if err := requireNoBatchCronConfig(tx, batch.ID); err != nil {
			return err
		}
		// Only the reviewed/fenced path refuses a repeated target. The unfenced
		// seam keeps its historical replace/refresh behaviour: a scheduled
		// modpack update stages the constant target "modpack" again in the same
		// open batch instead of failing as an unreviewed duplicate.
		if expectedBatchID != nil {
			alreadyStaged, err := hasStagedTarget(tx, batch.ID, row.Kind, row.TargetPath)
			if err != nil {
				return err
			}
			if alreadyStaged {
				return fmt.Errorf("%w: %s %s is already staged in batch %s; discard it before staging again", ErrUpdateBatchConflict, row.Kind, row.TargetPath, batch.ID)
			}
		}
		// Legacy config-only rows used apply-mode spellings as their batch
		// window. Once any cron row is gone, content can use the normal
		// next-restart batch path alongside compatible config.
		if batch.Window != string(UpdateWindowNextRestart) && batchWindowMatches(batch, UpdateWindowNextRestart, nil, 0) {
			if err := setBatchWindow(tx, batch, UpdateWindowNextRestart, StagedApplyOnRestart, nil, 0); err != nil {
				return err
			}
		}
		if row.ID == "" {
			row.ID = uuid.New().String()
		}
		row.BatchID = batch.ID
		row.Status = StagedStatusStaged
		if err := ensureStagedModApprovalAdmission(row); err != nil {
			return err
		}
		if err := ensureReviewedModRuntimeAdmission(tx, row, batch.ID); err != nil {
			return err
		}
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		if expectedBatchID != nil || row.Kind != StagedKindModpack {
			if err := rejectDuplicateStagedTarget(tx, row, batch.ID); err != nil {
				return err
			}
		}
		if err := rejectModpackBatchMix(tx, row, batch.ID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return row, nil
}

// GetStagedContent loads one content row, including discarded rows.
func (s *Store) GetStagedContent(ctx context.Context, id string) (*StagedContentChange, error) {
	var row StagedContentChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListStagedContent returns content still waiting to be applied.
func (s *Store) ListStagedContent(ctx context.Context, serverID string) ([]StagedContentChange, error) {
	var rows []StagedContentChange
	err := s.db.WithContext(ctx).
		Where("server_id = ? AND status = ?", serverID, StagedStatusStaged).
		Order("created_at asc").
		Find(&rows).Error
	return rows, err
}

// DiscardStagedContent marks a staged row discarded. It is idempotent for a row
// that is already discarded, so startup reconciliation can repeat it. The
// caller removes any staged bytes after this returns; this does not touch the
// filesystem.
func (s *Store) DiscardStagedContent(ctx context.Context, id string) (*StagedContentChange, error) {
	var row StagedContentChange
	err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if err != nil {
		return nil, err
	}
	if row.Status == StagedStatusDiscarded {
		return &row, nil
	}
	if row.Status != StagedStatusStaged {
		return nil, fmt.Errorf("staged content %s is %s", id, row.Status)
	}
	row.Status = StagedStatusDiscarded
	if err := s.db.WithContext(ctx).Save(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// DiscardUpdateBatchState replaces every staged content and config row in one
// batch with discarded and closes the batch in a single transaction. Recovery
// repeats this, so it is idempotent. Callers remove staged bytes afterwards.
// Replacing the rows before deleting any byte means a crash can leave only
// unreferenced staged bytes, never a staged DELETE row that a later apply would
// publish onto the live tree.
func (s *Store) DiscardUpdateBatchState(ctx context.Context, batchID string) error {
	if batchID == "" {
		return errors.New("batch id is required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return discardUpdateBatchStateTx(tx, batchID)
	})
}

func retainedUpdateBatchReasonTx(tx *gorm.DB, batchID string) (string, error) {
	var batch ServerUpdateBatch
	if err := tx.Where("id = ?", batchID).First(&batch).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if batch.PublishedAt != nil {
		return fmt.Sprintf("batch %s is already published and awaiting cleanup", batch.ID), nil
	}
	if batch.SealedAt != nil {
		return fmt.Sprintf("batch %s is sealed for an active or incomplete publication", batch.ID), nil
	}
	var applied int64
	if err := tx.Model(&StagedContentChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusApplied).
		Count(&applied).Error; err != nil {
		return "", err
	}
	if applied > 0 {
		return fmt.Sprintf("batch %s still has %d applied content row(s) awaiting resolution", batch.ID, applied), nil
	}
	return "", nil
}

func discardUpdateBatchStateTx(tx *gorm.DB, batchID string) error {
	if reason, err := retainedUpdateBatchReasonTx(tx, batchID); err != nil {
		return err
	} else if reason != "" {
		return fmt.Errorf("%w: %s", ErrUpdateBatchConflict, reason)
	}
	applied, err := batchHasAppliedRuntimeEngineChange(tx, batchID)
	if err != nil {
		return err
	}
	if applied {
		return fmt.Errorf("%w: batch %s carries an applied runtime engine change; recreate the container (start, restart, or manual recreate) before discarding the batch", ErrUpdateBatchConflict, batchID)
	}
	if err := tx.Model(&StagedContentChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Update("status", StagedStatusDiscarded).Error; err != nil {
		return err
	}
	if err := tx.Model(&StagedConfigChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Update("status", StagedStatusDiscarded).Error; err != nil {
		return err
	}
	if err := tx.Model(&StagedRuntimeChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Update("status", StagedStatusDiscarded).Error; err != nil {
		return err
	}
	if err := tx.Model(&StagedRoutingChange{}).
		Where("batch_id = ? AND status IN ?", batchID, []StagedStatus{StagedStatusStaged, StagedStatusApplied}).
		Update("status", StagedStatusDiscarded).Error; err != nil {
		return err
	}
	return tx.Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ?", batchID, UpdateBatchOpen).
		Updates(map[string]any{"status": UpdateBatchDiscarded, "open_key": nil}).Error
}

// DiscardOpenUpdateBatchExpecting drops the whole reviewed batch only when it
// is still the server's open batch at the reviewed revision. The identity check
// and the row replacement share one transaction, so a replacement batch cannot
// be deleted by a stale Overview.
func (s *Store) DiscardOpenUpdateBatchExpecting(ctx context.Context, serverID, batchID string, expectedRevision int64) error {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return fmt.Errorf("%w: a batch id is required", ErrUpdateBatchConflict)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if batch == nil {
			return fmt.Errorf("%w: server %s has no open batch", ErrUpdateBatchConflict, serverID)
		}
		if batch.ID != batchID {
			return fmt.Errorf("%w: batch %s is not the reviewed batch %s", ErrUpdateBatchConflict, batch.ID, batchID)
		}
		if batch.Revision != expectedRevision {
			return fmt.Errorf("%w: batch %s changed since it was reviewed", ErrUpdateBatchConflict, batch.ID)
		}
		return discardUpdateBatchStateTx(tx, batchID)
	})
}

// ErrStagedItemNotFound reports a discard whose reviewed item is missing from
// the expected batch.
var ErrStagedItemNotFound = errors.New("staged item not found")

// DiscardBatchItemExpecting drops one reviewed item and closes the batch when
// it becomes empty. The batch identity/revision check, the item replacement and
// the empty-batch close share one transaction. A non-nil return carries the
// discarded content row whose staged bytes are removed after the commit.
func (s *Store) DiscardBatchItemExpecting(ctx context.Context, serverID, batchID, itemID string, expectedRevision int64) (*StagedContentChange, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil, fmt.Errorf("%w: a batch id is required", ErrUpdateBatchConflict)
	}
	var removed *StagedContentChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if batch == nil {
			return fmt.Errorf("%w: server %s has no open batch", ErrUpdateBatchConflict, serverID)
		}
		if batch.ID != batchID {
			return fmt.Errorf("%w: batch %s is not the reviewed batch %s", ErrUpdateBatchConflict, batch.ID, batchID)
		}
		if batch.Revision != expectedRevision {
			return fmt.Errorf("%w: batch %s changed since it was reviewed", ErrUpdateBatchConflict, batch.ID)
		}

		var content StagedContentChange
		err = tx.Where("id = ?", itemID).First(&content).Error
		switch {
		case err == nil:
			if content.ServerID != serverID || content.BatchID != batchID || content.Status != StagedStatusStaged {
				return ErrStagedItemNotFound
			}
			if err := tx.Model(&StagedContentChange{}).
				Where("id = ? AND status = ?", itemID, StagedStatusStaged).
				Update("status", StagedStatusDiscarded).Error; err != nil {
				return err
			}
			removed = &content
		case errors.Is(err, gorm.ErrRecordNotFound):
			var config StagedConfigChange
			err = tx.Where("id = ?", itemID).First(&config).Error
			if err == nil {
				if config.ServerID != serverID || config.BatchID != batchID || config.Status != StagedStatusStaged {
					return ErrStagedItemNotFound
				}
				if err := tx.Model(&StagedConfigChange{}).
					Where("id = ? AND status = ?", itemID, StagedStatusStaged).
					Update("status", StagedStatusDiscarded).Error; err != nil {
					return err
				}
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				var runtime StagedRuntimeChange
				err = tx.Where("id = ?", itemID).First(&runtime).Error
				switch {
				case err == nil:
					if runtime.ServerID != serverID || runtime.BatchID != batchID {
						return ErrStagedItemNotFound
					}
					switch runtime.Status {
					case StagedStatusStaged:
						if err := tx.Model(&StagedRuntimeChange{}).
							Where("id = ? AND status = ?", itemID, StagedStatusStaged).
							Update("status", StagedStatusDiscarded).Error; err != nil {
							return err
						}
					case StagedStatusApplied:
						engine, err := runtimePayloadEngineChanged(runtime.Payload)
						if err != nil {
							return err
						}
						if engine {
							return fmt.Errorf("%w: runtime item %s was already applied; recreate the container (start, restart, or manual recreate) before discarding it", ErrUpdateBatchConflict, itemID)
						}
						// A name-only applied row has no container spec mismatch, so it
						// can be discarded like a staged item.
						if err := tx.Model(&StagedRuntimeChange{}).
							Where("id = ? AND status = ?", itemID, StagedStatusApplied).
							Update("status", StagedStatusDiscarded).Error; err != nil {
							return err
						}
					default:
						return ErrStagedItemNotFound
					}
				case errors.Is(err, gorm.ErrRecordNotFound):
					var routing StagedRoutingChange
					if err := tx.Where("id = ?", itemID).First(&routing).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return ErrStagedItemNotFound
						}
						return err
					}
					if routing.ServerID != serverID || routing.BatchID != batchID {
						return ErrStagedItemNotFound
					}
					switch routing.Status {
					case StagedStatusStaged, StagedStatusApplied:
						if err := tx.Model(&StagedRoutingChange{}).
							Where("id = ? AND status IN ?", itemID, []StagedStatus{StagedStatusStaged, StagedStatusApplied}).
							Update("status", StagedStatusDiscarded).Error; err != nil {
							return err
						}
					default:
						return ErrStagedItemNotFound
					}
				default:
					return err
				}
			} else {
				return err
			}
		default:
			return err
		}

		return closeBatchIfNoPendingWork(tx, batchID)
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// ListDiscardedBatchContent returns discarded content rows in one batch that
// still record staged bytes, so recovery can remove what a crash left behind.
func (s *Store) ListDiscardedBatchContent(ctx context.Context, batchID string) ([]StagedContentChange, error) {
	var rows []StagedContentChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ? AND stage_path <> ''", batchID, StagedStatusDiscarded).
		Order("created_at asc").
		Find(&rows).Error
	return rows, err
}

// ListDiscardedContentWithStagePath returns every discarded content row that
// still records staged bytes, across all batches and servers. A failed byte
// removal leaves this row as the durable cleanup marker; startup sweeps it so
// the removal does not depend on a journal row still existing. Ordering is
// deterministic so a bounded sweep starts at the same place after a restart.
func (s *Store) ListDiscardedContentWithStagePath(ctx context.Context) ([]StagedContentChange, error) {
	var rows []StagedContentChange
	err := s.db.WithContext(ctx).
		Where("status = ? AND stage_path <> ''", StagedStatusDiscarded).
		Order("server_id asc").
		Order("created_at asc").
		Order("id asc").
		Find(&rows).Error
	return rows, err
}

// ClearStagedContentStagePath forgets the staged bytes path of a discarded row
// after they were removed, so later startups do not rescan it. It does not
// change the row status.
func (s *Store) ClearStagedContentStagePath(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("staged content id is required")
	}
	return s.db.WithContext(ctx).Model(&StagedContentChange{}).
		Where("id = ? AND status = ?", id, StagedStatusDiscarded).
		Update("stage_path", "").Error
}

// ListOpenUpdateBatches returns every batch that can still receive or apply updates.
func (s *Store) ListOpenUpdateBatches(ctx context.Context) ([]ServerUpdateBatch, error) {
	var rows []ServerUpdateBatch
	err := s.db.WithContext(ctx).Where("status = ?", UpdateBatchOpen).Order("created_at asc").Find(&rows).Error
	return rows, err
}

// GetUpdateBatch loads one batch record, including a closed one, so a caller can
// verify which server owns an id before mutating it.
func (s *Store) GetUpdateBatch(ctx context.Context, id string) (*ServerUpdateBatch, error) {
	var batch ServerUpdateBatch
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&batch).Error; err != nil {
		return nil, err
	}
	return &batch, nil
}

// OpenUpdateBatch returns the server's open batch, or nil when there is none.
func (s *Store) OpenUpdateBatch(ctx context.Context, serverID string) (*ServerUpdateBatch, error) {
	return openUpdateBatch(s.db.WithContext(ctx), serverID)
}

// HasPendingStagedBatch reports whether the server's open update batch still
// holds staged config, content or runtime work. A backup restore replaces the
// server's data outside that batch, and with it the staged content files kept
// in that data, so callers must refuse while this is true instead of silently
// invalidating reviewed work.
func (s *Store) HasPendingStagedBatch(ctx context.Context, serverID string) (bool, error) {
	tx := s.db.WithContext(ctx)
	batch, err := openUpdateBatch(tx, serverID)
	if err != nil || batch == nil {
		return false, err
	}
	config, err := hasBatchConfig(tx, batch.ID)
	if err != nil || config {
		return config, err
	}
	content, err := hasBatchContent(tx, batch.ID)
	if err != nil || content {
		return content, err
	}
	return hasPendingBatchRuntime(tx, batch.ID)
}

func openUpdateBatch(tx *gorm.DB, serverID string) (*ServerUpdateBatch, error) {
	var batch ServerUpdateBatch
	err := tx.Where("open_key = ? AND status = ?", serverID, UpdateBatchOpen).First(&batch).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &batch, nil
}

// ErrUpdateBatchConflict signals a batch cannot admit the requested stage.
var ErrUpdateBatchConflict = errors.New("staged update batch conflict")

// ErrNoOpenUpdateBatch reports a schedule edit when the server has no staged
// batch left to retarget.
var ErrNoOpenUpdateBatch = errors.New("no open update batch")

// ensureOpenBatch starts with a write so admission reads and subsequent writes
// share the same SQLite writer transaction, even when the batch already exists.
// created reports whether this call inserted the batch, so a join can tell a
// brand-new batch (whose full window is about to be set) from an existing one.
func ensureOpenBatch(tx *gorm.DB, serverID string, window UpdateWindow) (*ServerUpdateBatch, bool, error) {
	batch := ServerUpdateBatch{
		ID: uuid.NewString(), ServerID: serverID, OpenKey: &serverID,
		Window: string(window), Status: UpdateBatchOpen,
	}
	res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "open_key"}}, DoNothing: true}).Create(&batch)
	if res.Error != nil {
		return nil, false, res.Error
	}
	open, err := openUpdateBatch(tx, serverID)
	if err != nil {
		return nil, false, err
	}
	if open == nil {
		return nil, false, fmt.Errorf("%w: could not find the open batch for server %s", ErrUpdateBatchConflict, serverID)
	}
	return open, res.RowsAffected == 1, nil
}

// requireBatchAdmission refuses to change the batch while a publish, a discard
// or a backup restore owns the server. A restore checks the batch once it owns
// the server and relies on this refusal to keep that answer true while its
// operation is active. Staging calls this after its transaction's first write,
// so the check and the insert cannot straddle the start of such an operation.
// UpdateOpenBatchWindow calls it before its first write and adds no work.
func requireBatchAdmission(tx *gorm.DB, serverID string) error {
	var active []ServerOperation
	if err := tx.Where("active_server = ? AND kind IN ?", serverID, []string{"apply-batch", "discard-update-batch", "restore"}).
		Limit(1).Find(&active).Error; err != nil {
		return err
	}
	if len(active) != 0 {
		return fmt.Errorf("%w: server operation %s (%s) is active; retry after it finishes or is resolved", ErrUpdateBatchConflict, active[0].ID, active[0].Kind)
	}
	open, err := openUpdateBatch(tx, serverID)
	if err != nil {
		return err
	}
	if open != nil && open.PublishedAt != nil {
		return fmt.Errorf("%w: open batch %s is already published and awaiting cleanup; retry after cleanup finishes", ErrUpdateBatchConflict, open.ID)
	}
	if open != nil && open.SealedAt != nil {
		return fmt.Errorf("%w: open batch %s is sealed for an active or incomplete publication; retry after it resolves", ErrUpdateBatchConflict, open.ID)
	}
	return nil
}

func hasBatchContent(tx *gorm.DB, batchID string) (bool, error) {
	var count int64
	err := tx.Model(&StagedContentChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).Count(&count).Error
	return count > 0, err
}

// hasStagedTarget reports whether the batch already carries a staged row for
// this kind and live path. The reviewed/fenced path uses it so a second stage
// cannot quietly add a competing row the reviewer never saw; the unfenced seam
// intentionally keeps its replace/refresh behaviour.
func hasStagedTarget(tx *gorm.DB, batchID, kind, targetPath string) (bool, error) {
	var count int64
	err := tx.Model(&StagedContentChange{}).
		Where("batch_id = ? AND kind = ? AND target_path = ? AND status = ?", batchID, kind, targetPath, StagedStatusStaged).
		Count(&count).Error
	return count > 0, err
}

func hasBatchConfig(tx *gorm.DB, batchID string) (bool, error) {
	var count int64
	err := tx.Model(&StagedConfigChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).Count(&count).Error
	return count > 0, err
}

// closeBatchIfNoPendingWork closes the batch once no staged item remains and
// no applied engine row still owes a replacement. A full runtime revert uses
// the same outcome as discarding the last item instead of leaving an empty open
// batch behind.
func closeBatchIfNoPendingWork(tx *gorm.DB, batchID string) error {
	if reason, err := retainedUpdateBatchReasonTx(tx, batchID); err != nil {
		return err
	} else if reason != "" {
		return nil
	}
	content, err := hasBatchContent(tx, batchID)
	if err != nil {
		return err
	}
	config, err := hasBatchConfig(tx, batchID)
	if err != nil {
		return err
	}
	runtime, err := hasPendingBatchRuntime(tx, batchID)
	if err != nil {
		return err
	}
	routing, err := hasPendingBatchRouting(tx, batchID)
	if err != nil {
		return err
	}
	if content || config || runtime || routing {
		return nil
	}
	return tx.Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ?", batchID, UpdateBatchOpen).
		Updates(map[string]any{"status": UpdateBatchDiscarded, "open_key": nil}).Error
}

// CloseUpdateBatchIfEmpty closes a batch as discarded once no staged item of any
// kind is left in it. Recovery of an item discard uses it, so it applies the
// same rule as the discard request.
func (s *Store) CloseUpdateBatchIfEmpty(ctx context.Context, batchID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return closeBatchIfNoPendingWork(tx, batchID)
	})
}

// HasBatchCronConfig reports whether a legacy independently scheduled cron
// row still owns the batch. The UI must not present it as a normal window.
func (s *Store) HasBatchCronConfig(ctx context.Context, batchID string) (bool, error) {
	return hasBatchCronConfig(s.db.WithContext(ctx), batchID)
}

func hasBatchCronConfig(tx *gorm.DB, batchID string) (bool, error) {
	var count int64
	err := tx.Model(&StagedConfigChange{}).
		Where("batch_id = ? AND status = ? AND apply_mode = ?", batchID, StagedStatusStaged, StagedApplyScheduled).Count(&count).Error
	return count > 0, err
}

func requireNoBatchCronConfig(tx *gorm.DB, batchID string) error {
	cron, err := hasBatchCronConfig(tx, batchID)
	if err != nil {
		return err
	}
	if cron {
		return fmt.Errorf("%w: open batch %s has an independently scheduled config row; apply or discard that config before staging content", ErrUpdateBatchConflict, batchID)
	}
	return nil
}

func sameApplyInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func batchWindowMatches(batch *ServerUpdateBatch, window UpdateWindow, applyAt *time.Time, idleMinutes int) bool {
	stored := UpdateWindow(batch.Window)
	switch stored {
	case UpdateWindow(StagedApplyOnRestart), UpdateWindow(StagedApplyScheduled):
		// Older config-only batches used the first row's apply mode as the
		// window. A cron row has its own trigger; it defines no timed window.
		stored = UpdateWindowNextRestart
	}
	return stored == window && batch.IdleMinutes == idleMinutes && sameApplyInstant(batch.ApplyAt, applyAt)
}

func batchWindowConflict(batch *ServerUpdateBatch, window UpdateWindow, applyAt *time.Time, idleMinutes int) error {
	return fmt.Errorf("%w: open batch %s has window %q (at %v, idle %d) with reviewed changes; refusing conflicting window %q (at %v, idle %d)",
		ErrUpdateBatchConflict, batch.ID, batch.Window, batch.ApplyAt, batch.IdleMinutes, window, applyAt, idleMinutes)
}

// SetBatchIdleSince records when the current idle stretch started.
// A nil value clears it, which is what a player joining does.
func (s *Store) SetBatchIdleSince(ctx context.Context, id string, since *time.Time) error {
	return s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).Where("id = ?", id).Update("idle_since", since).Error
}

func setBatchWindow(tx *gorm.DB, batch *ServerUpdateBatch, window UpdateWindow, mode StagedApplyMode, applyAt *time.Time, idleMinutes int) error {
	changed := !batchWindowMatches(batch, window, applyAt, idleMinutes)
	if batch.Window != string(window) || changed {
		updates := map[string]any{
			"window": string(window), "apply_at": applyAt, "idle_minutes": idleMinutes,
			"revision":   gorm.Expr("revision + 1"),
			"updated_at": time.Now(),
		}
		if changed {
			updates["idle_since"] = nil
		}
		if err := tx.Model(batch).Updates(updates).Error; err != nil {
			return err
		}
		batch.Window, batch.ApplyAt, batch.IdleMinutes = string(window), applyAt, idleMinutes
		batch.Revision++
	}
	// Repair older non-cron rows with a different tuple, leaving matching
	// rows and independent cron schedules untouched.
	var configs []StagedConfigChange
	if err := tx.Where("batch_id = ? AND status = ? AND apply_mode <> ?", batch.ID, StagedStatusStaged, StagedApplyScheduled).
		Find(&configs).Error; err != nil {
		return err
	}
	var stale []string
	for _, config := range configs {
		if config.ApplyMode != mode || config.IdleMinutes != idleMinutes || !sameApplyInstant(config.ApplyAt, applyAt) {
			stale = append(stale, config.ID)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return tx.Model(&StagedConfigChange{}).Where("id IN ?", stale).Updates(map[string]any{
		"apply_mode": string(mode), "apply_at": applyAt, "idle_minutes": idleMinutes,
	}).Error
}

// UpdateOpenBatchWindow changes the one open batch's apply window without
// applying, discarding, or adding a config diff. The caller's batch id and
// revision are always enforced, including zero for a legacy batch, so the first
// optimistic window edit cannot overwrite a concurrent change or a replacement
// batch. A legacy cron row owns its own trigger, so retargeting that batch is
// refused.
func (s *Store) UpdateOpenBatchWindow(ctx context.Context, serverID, expectedBatchID string, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedRevision int64) (*ServerUpdateBatch, error) {
	mode, err := modeForWindow(window, applyAt, idleMinutes)
	if err != nil {
		return nil, err
	}
	expectedBatchID = strings.TrimSpace(expectedBatchID)
	if expectedBatchID == "" {
		return nil, fmt.Errorf("%w: a batch id is required", ErrUpdateBatchConflict)
	}
	var out ServerUpdateBatch
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if batch == nil {
			return fmt.Errorf("%w: server %s", ErrNoOpenUpdateBatch, serverID)
		}
		if err := requireBatchAdmission(tx, serverID); err != nil {
			return err
		}
		if batch.ID != expectedBatchID {
			return fmt.Errorf("%w: batch %s is not the reviewed batch %s", ErrUpdateBatchConflict, batch.ID, expectedBatchID)
		}
		if batch.Revision != expectedRevision {
			return fmt.Errorf("%w: batch %s changed since it was reviewed", ErrUpdateBatchConflict, batch.ID)
		}
		cron, err := hasBatchCronConfig(tx, batch.ID)
		if err != nil {
			return err
		}
		if cron {
			return fmt.Errorf("%w: batch %s has an independently scheduled legacy config row; apply or discard it before changing the window", ErrUpdateBatchConflict, batch.ID)
		}
		if window != UpdateWindowNextRestart {
			runtimePending, err := hasPendingBatchRuntime(tx, batch.ID)
			if err != nil {
				return err
			}
			if runtimePending {
				return fmt.Errorf("%w: batch %s carries a staged or applied runtime engine change; runtime changes can only wait for the next restart", ErrUpdateBatchConflict, batch.ID)
			}
		}
		if err := setBatchWindow(tx, batch, window, mode, applyAt, idleMinutes); err != nil {
			return err
		}
		return tx.Where("id = ?", batch.ID).First(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CloseUpdateBatch finishes the open batch so another one can be recorded.
func (s *Store) CloseUpdateBatch(ctx context.Context, id, status string) error {
	return s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).Where("id = ? AND status = ?", id, UpdateBatchOpen).Updates(map[string]any{
		"status":   status,
		"open_key": nil,
	}).Error
}

// SealUpdateBatch stops admission into a batch whose publication left durable
// applied rows without a confirmed lifecycle outcome. It is idempotent.
func (s *Store) SealUpdateBatch(ctx context.Context, id string) error {
	now := time.Now()
	return s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ? AND sealed_at IS NULL", id, UpdateBatchOpen).
		Update("sealed_at", now).Error
}

// ClaimUpdateBatchForPublication durably seals an open, unacknowledged batch
// before a next-restart attempt copies live files or applies config.
func (s *Store) ClaimUpdateBatchForPublication(ctx context.Context, id string) (bool, error) {
	res := s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ? AND sealed_at IS NULL AND published_at IS NULL", id, UpdateBatchOpen).
		Update("sealed_at", time.Now())
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// ReleaseUpdateBatchSeal clears a seal when an attempt fully compensated and
// left no durable applied evidence. It never clears PublishedAt.
func (s *Store) ReleaseUpdateBatchSeal(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ? AND published_at IS NULL", id, UpdateBatchOpen).
		Update("sealed_at", nil).Error
}

// MarkUpdateBatchPublished records acceptance of the batch's runtime
// publication so retries finish cleanup without republishing.
func (s *Store) MarkUpdateBatchPublished(ctx context.Context, id string) error {
	now := time.Now()
	return s.db.WithContext(ctx).Model(&ServerUpdateBatch{}).
		Where("id = ? AND status = ? AND published_at IS NULL", id, UpdateBatchOpen).
		Updates(map[string]any{"published_at": now, "sealed_at": now}).Error
}

// CountBatchContentByStatus counts one batch's content rows in a status.
func (s *Store) CountBatchContentByStatus(ctx context.Context, batchID string, status StagedStatus) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&StagedContentChange{}).
		Where("batch_id = ? AND status = ?", batchID, status).Count(&count).Error
	return count, err
}

// WindowMatches reports whether the batch window matches the supplied schedule.
func (b *ServerUpdateBatch) WindowMatches(window UpdateWindow, applyAt *time.Time, idleMinutes int) bool {
	if b == nil {
		return false
	}
	return batchWindowMatches(b, window, applyAt, idleMinutes)
}

// ListBatchContent returns staged content still waiting in one batch.
func (s *Store) ListBatchContent(ctx context.Context, batchID string) ([]StagedContentChange, error) {
	var rows []StagedContentChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Order("created_at asc").
		Find(&rows).Error
	return rows, err
}

// MarkStagedContentApplied records that a content row was committed to the live tree.
func (s *Store) MarkStagedContentApplied(ctx context.Context, id string) error {
	now := time.Now()
	res := s.db.WithContext(ctx).Model(&StagedContentChange{}).
		Where("id = ? AND status = ?", id, StagedStatusStaged).
		Updates(map[string]any{"status": StagedStatusApplied, "applied_at": now})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 1 {
		return nil
	}
	var row StagedContentChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return fmt.Errorf("staged content %s is not waiting to be applied", id)
	}
	if row.Status == StagedStatusApplied {
		return nil
	}
	return fmt.Errorf("staged content %s is not waiting to be applied", id)
}

// MarkStagedContentStaged returns an applied content row to staged after a failed publish.
func (s *Store) MarkStagedContentStaged(ctx context.Context, id string) error {
	res := s.db.WithContext(ctx).Model(&StagedContentChange{}).
		Where("id = ? AND status = ?", id, StagedStatusApplied).
		Updates(map[string]any{"status": StagedStatusStaged, "applied_at": nil})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 1 {
		return nil
	}
	var row StagedContentChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return fmt.Errorf("staged content %s is not applied", id)
	}
	if row.Status == StagedStatusStaged {
		return nil
	}
	return fmt.Errorf("staged content %s is not applied", id)
}
