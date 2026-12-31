// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
)

func TestRemoveStagedBytesOnlyRemovesTheRowsOwnDirectory(t *testing.T) {
	root := t.TempDir()
	acc, err := nodestorage.NewLocal(root)
	require.NoError(t, err)
	defer func() { _ = acc.Close() }()
	require.NoError(t, acc.WriteFile(".carbon-panel/staged/row-1/file.jar", []byte("x")))

	for _, stagePath := range []string{
		".carbon-panel/undo/batch/manifest.json",
		".carbon-panel/staged",
		".carbon-panel/staged/row-1/nested/file.jar",
		"outside/staged/row-1/file.jar",
	} {
		require.Error(t, RemoveStagedBytes(acc, stagePath), "refuse %s", stagePath)
	}
	if _, err := acc.Stat(".carbon-panel/staged/row-1/file.jar"); err != nil {
		t.Fatal("a refused path removed staged bytes it does not own", err)
	}
	require.NoError(t, RemoveStagedBytes(acc, ".carbon-panel/staged/row-1/file.jar"))
	if _, err := acc.Stat(".carbon-panel/staged/row-1"); !os.IsNotExist(err) {
		t.Fatalf("staged row directory survived removal: %v", err)
	}
	// Repeating the removal is what makes crash reconciliation idempotent.
	require.NoError(t, RemoveStagedBytes(acc, ".carbon-panel/staged/row-1/file.jar"))
}

func TestRecoverInterruptedDiscardFinishesAnItemBeforeReleasing(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "discard-recover", Name: "discard-recover", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "live.txt"), []byte("live"), 0o644))
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ServerID:   server.ID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionDelete,
		TargetPath: "live.txt",
		FileName:   "live.txt",
	})
	require.NoError(t, err)
	// Simulate a crash between the discard's row replacement and its completion.
	_, _, err = store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-item", operation.KindDiscardBatch, operation.DiscardItemPayload(row.ID))
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.Reconciled)
	require.Zero(t, summary.NeedsReview)

	discarded, err := store.GetStagedContent(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusDiscarded, discarded.Status)
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active)
	if _, err := os.Stat(filepath.Join(data, "live.txt")); err != nil {
		t.Fatalf("discard recovery removed live data: %v", err)
	}
}

func TestRecoverInterruptedDiscardWithoutTargetStaysLockedWhileWorkIsStaged(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "discard-legacy-staged", Name: "discard-legacy-staged", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ServerID:   server.ID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionDelete,
		TargetPath: "live.txt",
	})
	require.NoError(t, err)
	// A journal row from before the target was recorded cannot name its batch.
	op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-legacy", operation.KindDiscardBatch, "unrecorded-target")
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Zero(t, summary.Reconciled)
	require.Equal(t, 1, summary.NeedsReview)

	active, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Equal(t, storage.ServerOperationPrepared, active.Phase)
	require.NotNil(t, active.ActiveServer)
	require.Contains(t, active.LastError, "still has staged work")
	staged, err := store.GetStagedContent(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusStaged, staged.Status)
}

func TestRecoverInterruptedDiscardWithoutTargetCompletesWhenNothingIsStaged(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "discard-legacy-empty", Name: "discard-legacy-empty", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-legacy", operation.KindDiscardBatch, "unrecorded-target")
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.Reconciled)
	require.Zero(t, summary.NeedsReview)

	finished, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Equal(t, storage.ServerOperationComplete, finished.Phase)
	require.Nil(t, finished.ActiveServer)
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active)
}

func TestRecoverInterruptedDiscardRefusesForeignBatch(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	owner := &storage.Server{ID: "discard-batch-owner", Name: "discard-batch-owner", DataPath: t.TempDir(), Status: storage.StatusStopped}
	other := &storage.Server{ID: "discard-batch-other", Name: "discard-batch-other", DataPath: t.TempDir(), Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, owner))
	require.NoError(t, store.CreateServer(ctx, other))
	stagePath := ".carbon-panel/staged/foreign-row/foreign.jar"
	require.NoError(t, os.MkdirAll(filepath.Join(owner.DataPath, ".carbon-panel", "staged", "foreign-row"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(owner.DataPath, filepath.FromSlash(stagePath)), []byte("staged"), 0o644))
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ID:         "foreign-row",
		ServerID:   owner.ID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionInstall,
		TargetPath: "mods/foreign.jar",
		StagePath:  stagePath,
		FileName:   "foreign.jar",
	})
	require.NoError(t, err)
	// A corrupt or forged payload points another server's journal at this batch.
	op, _, err := store.BeginServerOperation(ctx, other.ID, other.NodeID, other.ContainerID, "discard-foreign", operation.KindDiscardBatch, operation.DiscardBatchPayload(row.BatchID))
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Zero(t, summary.Reconciled)
	require.Equal(t, 1, summary.NeedsReview)

	active, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, active.ActiveServer)
	require.Contains(t, active.LastError, "is not on server")
	batch, err := store.GetUpdateBatch(ctx, row.BatchID)
	require.NoError(t, err)
	require.Equal(t, storage.UpdateBatchOpen, batch.Status)
	unstaged, err := store.GetStagedContent(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusStaged, unstaged.Status)
	if _, err := os.Stat(filepath.Join(owner.DataPath, filepath.FromSlash(stagePath))); err != nil {
		t.Fatalf("foreign batch's staged bytes were removed: %v", err)
	}
}

func TestRecoverInterruptedDiscardRefusesBatchWithAppliedRow(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "discard-applied-batch", Name: "discard-applied-batch", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ServerID:   server.ID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionDelete,
		TargetPath: "live.txt",
		FileName:   "live.txt",
	})
	require.NoError(t, err)
	require.NoError(t, store.MarkStagedContentApplied(ctx, row.ID))

	op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-applied", operation.KindDiscardBatch, operation.DiscardBatchPayload(row.BatchID))
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Zero(t, summary.Reconciled)
	require.Equal(t, 1, summary.NeedsReview)

	active, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, active.ActiveServer)
	require.Contains(t, active.LastError, "applied content row(s)")
	batch, err := store.GetUpdateBatch(ctx, row.BatchID)
	require.NoError(t, err)
	require.Equal(t, storage.UpdateBatchOpen, batch.Status)
}

func TestRecoverInterruptedDiscardRefusesSealedAndPublishedBatches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, ctx context.Context, store *storage.Store, batchID string)
		wantError string
	}{
		{
			name: "sealed",
			setup: func(t *testing.T, ctx context.Context, store *storage.Store, batchID string) {
				require.NoError(t, store.SealUpdateBatch(ctx, batchID))
			},
			wantError: "sealed for an active or incomplete publication",
		},
		{
			name: "published",
			setup: func(t *testing.T, ctx context.Context, store *storage.Store, batchID string) {
				require.NoError(t, store.MarkUpdateBatchPublished(ctx, batchID))
			},
			wantError: "already published and awaiting cleanup",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, data := newStageStore(t)
			server := &storage.Server{ID: "discard-" + tc.name, Name: "discard-" + tc.name, DataPath: data, Status: storage.StatusStopped}
			require.NoError(t, store.CreateServer(ctx, server))
			row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
				ServerID:   server.ID,
				Kind:       storage.StagedKindFile,
				Action:     storage.StagedActionDelete,
				TargetPath: "live.txt",
				FileName:   "live.txt",
			})
			require.NoError(t, err)
			tc.setup(t, ctx, store, row.BatchID)

			op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-"+tc.name, operation.KindDiscardBatch, operation.DiscardBatchPayload(row.BatchID))
			require.NoError(t, err)

			summary, err := RecoverInterruptedDiscards(ctx, store, nil)
			require.NoError(t, err)
			require.Equal(t, 1, summary.Scanned)
			require.Zero(t, summary.Reconciled)
			require.Equal(t, 1, summary.NeedsReview)

			active, err := store.GetServerOperation(ctx, op.ID)
			require.NoError(t, err)
			require.NotNil(t, active.ActiveServer)
			require.Contains(t, active.LastError, tc.wantError)
			batch, err := store.GetUpdateBatch(ctx, row.BatchID)
			require.NoError(t, err)
			require.Equal(t, storage.UpdateBatchOpen, batch.Status)
		})
	}
}

func TestRecoverInterruptedDiscardItemEmptyingSealedBatchKeepsBatchOpen(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "discard-sealed-empty", Name: "discard-sealed-empty", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ServerID:   server.ID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionDelete,
		TargetPath: "live.txt",
		FileName:   "live.txt",
	})
	require.NoError(t, err)
	require.NoError(t, store.SealUpdateBatch(ctx, row.BatchID))

	_, _, err = store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "discard-item-sealed", operation.KindDiscardBatch, operation.DiscardItemPayload(row.ID))
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.Reconciled)
	require.Zero(t, summary.NeedsReview)

	discarded, err := store.GetStagedContent(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusDiscarded, discarded.Status)
	batch, err := store.GetUpdateBatch(ctx, row.BatchID)
	require.NoError(t, err)
	require.Equal(t, storage.UpdateBatchOpen, batch.Status, "emptying a sealed batch must leave it open for recovery")
}

// An item discard interrupted by a crash closes the batch only when nothing of
// any kind is left in it, as the discard request does.
func TestRecoverInterruptedItemDiscardKeepsOtherStagedWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		// other stages one more item and returns a check that it survived.
		other      func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server, batchID string) func()
		wantStatus string
	}{
		{
			name: "a staged routing change",
			other: func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server, batchID string) func() {
				id := stageHostname(t, ctx, store, server, batchID)
				return func() {
					row, err := store.GetStagedRoutingChange(ctx, id)
					require.NoError(t, err)
					require.Equal(t, storage.StagedStatusStaged, row.Status)
				}
			},
			wantStatus: storage.UpdateBatchOpen,
		},
		{
			name: "an applied engine change that still needs its new container",
			other: func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server, batchID string) func() {
				row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
					storage.RuntimeFieldMCVersion: "1.21.4",
				}, storage.UpdateWindowNextRestart, nil, 0, batchID, batchRevision(t, ctx, store, batchID))
				require.NoError(t, err)
				_, _, err = store.ApplyStagedRuntimeChange(ctx, row.ID)
				require.NoError(t, err)
				return func() {
					rows, err := store.ListBatchRuntimeStatus(ctx, batchID, storage.StagedStatusApplied)
					require.NoError(t, err)
					require.Len(t, rows, 1)
				}
			},
			wantStatus: storage.UpdateBatchOpen,
		},
		{
			name: "nothing else",
			other: func(*testing.T, context.Context, *storage.Store, *storage.Server, string) func() {
				return func() {}
			},
			wantStatus: storage.UpdateBatchDiscarded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, _ := newStageStore(t)
			createStageListener(t, store, "primary", 25565)
			server := newRoutingStageServer(t, store, "discard-sibling", "old.example.com", "primary")
			item, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowNextRestart, nil, 0)
			require.NoError(t, err)
			survived := tc.other(t, ctx, store, server, item.BatchID)
			op, _, err := store.BeginServerOperation(ctx, server.ID, "", "", "discard-item", operation.KindDiscardBatch, operation.DiscardItemPayload(item.ID))
			require.NoError(t, err)

			summary, err := RecoverInterruptedDiscards(ctx, store, nil)
			require.NoError(t, err)
			require.Equal(t, 1, summary.Reconciled)

			batch, err := store.GetUpdateBatch(ctx, item.BatchID)
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, batch.Status)
			survived()
			finished, err := store.GetServerOperation(ctx, op.ID)
			require.NoError(t, err)
			require.Nil(t, finished.ActiveServer)
		})
	}
}

// A routing change is an item like any other: its interrupted discard is
// finished from each point at which the panel can stop, and the lock is released.
func TestRecoverInterruptedRoutingItemDiscard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stopped    func(t *testing.T, ctx context.Context, store *storage.Store, routingID string)
		withConfig bool
		wantStatus string
		applied    bool // the server has the item's hostname
	}{
		{name: "before the row was discarded", wantStatus: storage.UpdateBatchDiscarded},
		{
			name: "after the row was discarded",
			stopped: func(t *testing.T, ctx context.Context, store *storage.Store, routingID string) {
				require.NoError(t, store.DiscardStagedRoutingChange(ctx, routingID))
			},
			wantStatus: storage.UpdateBatchDiscarded,
		},
		{
			name: "after the row was discarded but before the batch was closed",
			stopped: func(t *testing.T, ctx context.Context, store *storage.Store, routingID string) {
				require.NoError(t, store.DB().Model(&storage.StagedRoutingChange{}).Where("id = ?", routingID).
					Update("status", storage.StagedStatusDiscarded).Error)
			},
			wantStatus: storage.UpdateBatchDiscarded,
		},
		{name: "with another item in the batch", withConfig: true, wantStatus: storage.UpdateBatchOpen},
		{
			// The request discards an applied item as well.
			name: "of an applied row",
			stopped: func(t *testing.T, ctx context.Context, store *storage.Store, routingID string) {
				_, _, err := store.ApplyStagedRoutingChange(ctx, routingID)
				require.NoError(t, err)
			},
			wantStatus: storage.UpdateBatchDiscarded,
			applied:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, _ := newStageStore(t)
			createStageListener(t, store, "primary", 25565)
			server := newRoutingStageServer(t, store, "discard-routing", "old.example.com", "primary")
			batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
			routingID := stageHostname(t, ctx, store, server, batchID)
			if tc.withConfig {
				_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowNextRestart, nil, 0)
				require.NoError(t, err)
			}
			op, _, err := store.BeginServerOperation(ctx, server.ID, "", "", "discard-item", operation.KindDiscardBatch, operation.DiscardItemPayload(routingID))
			require.NoError(t, err)
			if tc.stopped != nil {
				tc.stopped(t, ctx, store, routingID)
			}

			summary, err := RecoverInterruptedDiscards(ctx, store, nil)
			require.NoError(t, err)
			require.Equal(t, 1, summary.Reconciled)

			row, err := store.GetStagedRoutingChange(ctx, routingID)
			require.NoError(t, err)
			require.Equal(t, storage.StagedStatusDiscarded, row.Status)
			batch, err := store.GetUpdateBatch(ctx, batchID)
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, batch.Status)
			finished, err := store.GetServerOperation(ctx, op.ID)
			require.NoError(t, err)
			require.Nil(t, finished.ActiveServer)
			live, err := store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			if tc.applied {
				require.Equal(t, "new.example.com", live.ProxyHostname)
			} else {
				require.Equal(t, "old.example.com", live.ProxyHostname)
			}
		})
	}
}

// A discard that names an item of another server, or one that is not there,
// keeps the lock and changes nothing.
func TestRecoverInterruptedRoutingItemDiscardRefusesAnUnownedItem(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	owner := newRoutingStageServer(t, store, "routing-owner", "owner.example.com", "primary")
	other := newRoutingStageServer(t, store, "routing-other", "other.example.com", "primary")
	batchID := openBatch(t, store, owner.ID, storage.UpdateWindowNextRestart, nil, 0)
	routingID := stageHostname(t, ctx, store, owner, batchID)
	foreign, _, err := store.BeginServerOperation(ctx, other.ID, "", "", "discard-foreign", operation.KindDiscardBatch, operation.DiscardItemPayload(routingID))
	require.NoError(t, err)
	missing, _, err := store.BeginServerOperation(ctx, owner.ID, "", "", "discard-missing", operation.KindDiscardBatch, operation.DiscardItemPayload("no-such-item"))
	require.NoError(t, err)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Zero(t, summary.Reconciled)
	require.Equal(t, 2, summary.NeedsReview)

	for id, want := range map[string]string{foreign.ID: "is not on server", missing.ID: "is not in a batch"} {
		held, err := store.GetServerOperation(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, held.ActiveServer)
		require.Contains(t, held.LastError, want)
	}
	row, err := store.GetStagedRoutingChange(ctx, routingID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusStaged, row.Status)
}

func batchRevision(t *testing.T, ctx context.Context, store *storage.Store, batchID string) int64 {
	t.Helper()
	batch, err := store.GetUpdateBatch(ctx, batchID)
	require.NoError(t, err)
	return batch.Revision
}

func stageHostname(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server, batchID string) string {
	t.Helper()
	row, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname": "new.example.com", "proxy_listener_id": "primary",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, batchRevision(t, ctx, store, batchID))
	require.NoError(t, err)
	return row.ID
}
