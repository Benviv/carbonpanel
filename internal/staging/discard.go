// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"gorm.io/gorm"
)

// DiscardRecoverySummary reports how many interrupted staged discards were
// finished at startup.
type DiscardRecoverySummary struct {
	Scanned     int
	Reconciled  int
	NeedsReview int
	// ReviewIDs are the operations that RetryInterruptedDiscards can still finish.
	ReviewIDs []string
}

// RecoverInterruptedDiscards finishes a journaled "discard-update-batch"
// operation that a crash left active. Discard replaces its batch rows before it
// deletes staged bytes, so a crash can leave only unreferenced bytes or a row
// replacement that never ran. Recovery repeats both steps for the recorded
// target, which is idempotent, and releases the lock only after the batch rows
// are discarded. Generic startup recovery keeps this lock because container
// observation cannot prove the batch state.
func RecoverInterruptedDiscards(ctx context.Context, store *storage.Store, log *logger.Logger, resolvers ...*nodestorage.Resolver) (DiscardRecoverySummary, error) {
	var summary DiscardRecoverySummary
	if store == nil {
		return summary, nil
	}
	ops, err := store.ListActiveServerOperations(ctx)
	if err != nil {
		return summary, fmt.Errorf("list interrupted staged discards: %w", err)
	}
	resolver := firstResolver(resolvers)
	for i := range ops {
		op := ops[i]
		if op.Kind != operation.KindDiscardBatch {
			continue
		}
		summary.Scanned++
		if err := finishDiscard(ctx, store, log, op, resolver); err != nil {
			summary.NeedsReview++
			if !errors.Is(err, operation.ErrBindingMoved) {
				summary.ReviewIDs = append(summary.ReviewIDs, op.ID)
			}
			if noteErr := noteDiscardReview(ctx, store, op, err); noteErr != nil && log != nil {
				log.Error("Interrupted staged discard %s for server %s stays locked: %v", op.ID, op.ServerID, noteErr)
			}
			continue
		}
		summary.Reconciled++
	}
	return summary, nil
}

// RetryInterruptedDiscards finishes the discards that RecoverInterruptedDiscards
// had to leave locked, by the same rules. It runs while the panel is in use, so
// it only ever looks at the given ids: the discard of a live request has its own.
func RetryInterruptedDiscards(ctx context.Context, store *storage.Store, log *logger.Logger, resolver *nodestorage.Resolver, ids []string, every time.Duration) {
	operation.RetryEvery(ctx, ids, every, func(ctx context.Context, pending []string) []string {
		var still []string
		for _, id := range pending {
			if retryDiscard(ctx, store, log, resolver, id) {
				still = append(still, id)
			}
		}
		return still
	})
}

// retryDiscard reports whether the discard has to be tried again.
func retryDiscard(ctx context.Context, store *storage.Store, log *logger.Logger, resolver *nodestorage.Resolver, id string) bool {
	op, err := store.GetServerOperation(ctx, id)
	if err != nil {
		return true
	}
	if op.ActiveServer == nil {
		return false
	}
	err = finishDiscard(ctx, store, log, *op, resolver)
	if !errors.Is(err, operation.ErrBindingMoved) {
		return err != nil
	}
	return noteDiscardReview(ctx, store, *op, err) != nil
}

// finishDiscard repeats a recorded discard and releases its lock. Each step can
// be repeated, so a later call finishes what an earlier one could not.
func finishDiscard(ctx context.Context, store *storage.Store, log *logger.Logger, op storage.ServerOperation, resolver *nodestorage.Resolver) error {
	// The staged bytes are on the recorded node, and the server's current node is
	// opened. A moved binding must not touch the batch or release the lock.
	if err := operation.CheckRecordedBinding(ctx, store, op); err != nil {
		return err
	}
	server, err := store.GetServer(ctx, op.ServerID)
	if err != nil {
		return err
	}
	var removed []storage.StagedContentChange
	if err := store.Transaction(ctx, func(tx *storage.Store) error {
		// Once an operator released this lock, the batch can hold new work.
		if err := tx.HoldServerOperation(ctx, op.ID, op.Phase); err != nil {
			return err
		}
		removed, err = discardRecordedRows(ctx, tx, op, server)
		return err
	}); err != nil {
		return err
	}
	if err := removeStagedRows(ctx, store, server, resolver, removed); err != nil {
		return err
	}
	// The node can have been edited before its storage was opened.
	if err := operation.CheckRecordedBinding(ctx, store, op); err != nil {
		return err
	}
	detail := "staged discard reconciled; batch rows were replaced before the lock was released"
	if err := advanceDiscardRecovery(ctx, store, op, detail); err != nil {
		return err
	}
	if log != nil {
		log.Warn("Reconciled interrupted staged discard %s for server %s: %s", op.ID, op.ServerID, detail)
	}
	return nil
}

// discardRecordedRows discards the recorded batch or item and returns the content
// rows whose staged bytes are left to remove.
func discardRecordedRows(ctx context.Context, store *storage.Store, op storage.ServerOperation, server *storage.Server) ([]storage.StagedContentChange, error) {
	scope, id, ok := operation.DiscardTarget(op)
	if !ok {
		// A row written before the target was recorded cannot name the batch it
		// owned, so recovery must not guess. Release the lock only when no
		// staged content or config row remains; otherwise keep the operation
		// locked for review instead of completing over still-staged work.
		staged, err := serverHasStagedWork(ctx, store, server.ID)
		if err != nil {
			return nil, err
		}
		if staged {
			return nil, fmt.Errorf("discard journal %s has no recorded target and server %s still has staged work", op.ID, server.ID)
		}
		return nil, nil
	}
	switch scope {
	case operation.DiscardTargetBatch:
		batch, err := store.GetUpdateBatch(ctx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, fmt.Errorf("update batch %s for server %s no longer exists", id, server.ID)
			}
			return nil, err
		}
		if batch.ServerID != server.ID {
			return nil, fmt.Errorf("update batch %s is not on server %s", id, server.ID)
		}
		if reason, err := retainedBatchReason(ctx, store, batch); err != nil {
			return nil, err
		} else if reason != "" {
			return nil, fmt.Errorf("refusing to discard retained update batch: %s", reason)
		}
		if err := store.DiscardUpdateBatchState(ctx, id); err != nil {
			return nil, err
		}
		return store.ListDiscardedBatchContent(ctx, id)
	case operation.DiscardTargetItem:
		row, contentErr := store.GetStagedContent(ctx, id)
		if contentErr == nil {
			if row.ServerID != server.ID {
				return nil, fmt.Errorf("staged content %s is not on server %s", id, server.ID)
			}
			discarded, err := store.DiscardStagedContent(ctx, id)
			if err != nil {
				return nil, err
			}
			return []storage.StagedContentChange{*discarded}, store.CloseUpdateBatchIfEmpty(ctx, discarded.BatchID)
		}
		if !errors.Is(contentErr, gorm.ErrRecordNotFound) {
			return nil, contentErr
		}
		// A staged config change has no bytes; it is discarded in place.
		configs, err := store.ListStagedConfigChanges(ctx, server.ID, "")
		if err != nil {
			return nil, err
		}
		for _, cfg := range configs {
			if cfg.ID != id {
				continue
			}
			if cfg.Status == storage.StagedStatusDiscarded {
				return nil, store.CloseUpdateBatchIfEmpty(ctx, cfg.BatchID)
			}
			if cfg.Status != storage.StagedStatusStaged {
				return nil, fmt.Errorf("staged config %s is %s", id, cfg.Status)
			}
			if err := store.DiscardStagedConfigChange(ctx, id); err != nil {
				return nil, err
			}
			return nil, store.CloseUpdateBatchIfEmpty(ctx, cfg.BatchID)
		}
		runtimes, err := store.ListStagedRuntimeChanges(ctx, server.ID, "")
		if err != nil {
			return nil, err
		}
		for _, runtimeRow := range runtimes {
			if runtimeRow.ID != id {
				continue
			}
			if runtimeRow.Status == storage.StagedStatusDiscarded {
				return nil, store.CloseUpdateBatchIfEmpty(ctx, runtimeRow.BatchID)
			}
			if runtimeRow.Status != storage.StagedStatusStaged {
				return nil, fmt.Errorf("staged runtime %s is %s", id, runtimeRow.Status)
			}
			if err := store.DiscardStagedRuntimeChange(ctx, id); err != nil {
				return nil, err
			}
			return nil, store.CloseUpdateBatchIfEmpty(ctx, runtimeRow.BatchID)
		}
		routing, err := store.GetStagedRoutingChange(ctx, id)
		if errors.Is(err, storage.ErrStagedItemNotFound) {
			return nil, fmt.Errorf("staged item %s is not in a batch for server %s: %w", id, server.ID, contentErr)
		}
		if err != nil {
			return nil, err
		}
		if routing.ServerID != server.ID {
			return nil, fmt.Errorf("staged routing %s is not on server %s", id, server.ID)
		}
		if routing.Status == storage.StagedStatusDiscarded {
			return nil, store.CloseUpdateBatchIfEmpty(ctx, routing.BatchID)
		}
		// This takes an applied item too, as the request does. The item is only
		// marked: the server keeps the routing that was applied.
		return nil, store.DiscardStagedRoutingChange(ctx, id)
	default:
		return nil, nil
	}
}

// serverHasStagedWork reports whether any content or config row for the server
// is still waiting to be applied. Recovery that cannot name the batch it owns
// may release the lock only when this is false.
func serverHasStagedWork(ctx context.Context, store *storage.Store, serverID string) (bool, error) {
	content, err := store.ListStagedContent(ctx, serverID)
	if err != nil {
		return false, err
	}
	if len(content) > 0 {
		return true, nil
	}
	configs, err := store.ListStagedConfigChanges(ctx, serverID, storage.StagedStatusStaged)
	if err != nil {
		return false, err
	}
	if len(configs) > 0 {
		return true, nil
	}
	runtimes, err := store.ListStagedRuntimeChanges(ctx, serverID, storage.StagedStatusStaged)
	if err != nil {
		return false, err
	}
	return len(runtimes) > 0, nil
}

func removeStagedRows(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, rows []storage.StagedContentChange) error {
	var acc nodestorage.Accessor
	defer func() {
		if acc != nil {
			_ = acc.Close()
		}
	}()
	for i := range rows {
		if rows[i].StagePath == "" {
			continue
		}
		if acc == nil {
			var err error
			acc, err = openAccessor(ctx, store, server, resolver)
			if err != nil {
				return err
			}
		}
		if err := RemoveStagedBytes(acc, rows[i].StagePath); err != nil {
			return err
		}
	}
	return nil
}

func retainedBatchReason(ctx context.Context, store *storage.Store, batch *storage.ServerUpdateBatch) (string, error) {
	if batch == nil {
		return "", nil
	}
	if batch.PublishedAt != nil {
		return fmt.Sprintf("batch %s is already published and awaiting cleanup", batch.ID), nil
	}
	if batch.SealedAt != nil {
		return fmt.Sprintf("batch %s is sealed for an active or incomplete publication", batch.ID), nil
	}
	applied, err := store.CountBatchContentByStatus(ctx, batch.ID, storage.StagedStatusApplied)
	if err != nil {
		return "", err
	}
	if applied > 0 {
		return fmt.Sprintf("batch %s still has %d applied content row(s) awaiting resolution", batch.ID, applied), nil
	}
	return "", nil
}

func noteDiscardReview(ctx context.Context, store *storage.Store, op storage.ServerOperation, cause error) error {
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	detail := fmt.Sprintf("staged discard is not reconciled; confirm the batch on server %s before retrying: %v", op.ServerID, cause)
	return store.NoteActiveServerOperation(noteCtx, op.ID, detail)
}

func advanceDiscardRecovery(ctx context.Context, store *storage.Store, op storage.ServerOperation, detail string) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return store.AdvanceServerOperation(recoveryCtx, op.ID, op.Phase, storage.ServerOperationComplete, detail)
}

// StagedBytesDir returns the staged directory owned by one content row. A path
// outside .carbon-panel/staged is refused so recovery never removes anything
// the row does not own.
func StagedBytesDir(stagePath string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(stagePath, "\\", "/"))
	if !strings.HasPrefix(clean, stagedContentRoot+"/") {
		return "", fmt.Errorf("staged bytes path %q is outside %s", stagePath, stagedContentRoot)
	}
	dir := path.Dir(clean)
	if dir == stagedContentRoot || strings.Contains(strings.TrimPrefix(dir, stagedContentRoot+"/"), "/") {
		return "", fmt.Errorf("staged bytes path %q is not a staged row directory", stagePath)
	}
	return dir, nil
}

// RemoveStagedBytes removes the staged directory a content row owns. A missing
// directory is not an error, so discard and its startup reconciliation can
// repeat it.
func RemoveStagedBytes(acc nodestorage.Accessor, stagePath string) error {
	dir, err := StagedBytesDir(stagePath)
	if err != nil {
		return err
	}
	if err := acc.RemoveAll(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
