// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// The repeated-target fence belongs to the reviewed/fenced seam only. The
// unfenced seam keeps its replace/refresh behaviour, because a scheduled
// modpack update stages the constant target "modpack" again in the same batch.
func TestStagedContentDedupeIsFencedOnly(t *testing.T) {
	ctx := context.Background()
	store := newStagedTestStore(t, "srv-content-dedupe")

	modpackRow := func(fileName string) *StagedContentChange {
		return &StagedContentChange{
			ServerID:   "srv-content-dedupe",
			Kind:       StagedKindModpack,
			Action:     StagedActionReplace,
			TargetPath: "modpack",
			StagePath:  ".carbon-panel/staged/" + fileName + "/tree",
			FileName:   fileName,
		}
	}
	first, err := store.AddStagedContent(ctx, modpackRow("first"))
	require.NoError(t, err)
	second, err := store.AddStagedContent(ctx, modpackRow("second"))
	require.NoError(t, err, "a second unfenced modpack stage must refresh the already-staged pack")
	require.NotEqual(t, first.ID, second.ID)

	batch, err := store.OpenUpdateBatch(ctx, "srv-content-dedupe")
	require.NoError(t, err)
	require.NotNil(t, batch)
	rows, err := store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2, "both unfenced modpack stages stay in the batch")

	datapackRow := func(fileName string) *StagedContentChange {
		return &StagedContentChange{
			ServerID:   "srv-content-dedupe",
			Kind:       StagedKindDatapack,
			Action:     StagedActionInstall,
			TargetPath: "world/datapacks/" + fileName,
			StagePath:  ".carbon-panel/staged/" + fileName + "/" + fileName,
			FileName:   fileName,
		}
	}
	_, err = store.AddStagedContentExpectingRevision(ctx, datapackRow("pack.zip"), batch.ID, batch.Revision)
	require.NoError(t, err)
	_, err = store.AddStagedContentExpectingRevision(ctx, datapackRow("pack.zip"), batch.ID, batch.Revision)
	require.ErrorIs(t, err, ErrUpdateBatchConflict, "the fenced seam still refuses a repeated target")

	rows, err = store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 3, "the refused fenced stage added no row")
}

// A restore checks the batch once it owns the server, so nothing may join or
// retarget that batch until its operation is released. Every staging entry
// point has its own call to the shared admission check.
func TestStagingRefusedDuringRestoreOperation(t *testing.T) {
	entryPoints := map[string]func(context.Context, *Store, string, *ServerUpdateBatch) error{
		"config": func(ctx context.Context, store *Store, serverID string, _ *ServerUpdateBatch) error {
			_, err := store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, StagedApplyOnRestart, "")
			return err
		},
		"content": func(ctx context.Context, store *Store, serverID string, _ *ServerUpdateBatch) error {
			_, err := store.AddStagedContent(ctx, stagedDatapackRow(serverID, "second.zip"))
			return err
		},
		"runtime": func(ctx context.Context, store *Store, serverID string, batch *ServerUpdateBatch) error {
			_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, serverID, map[string]any{"memory": 3072},
				UpdateWindowNextRestart, nil, 0, batch.ID, batch.Revision)
			return err
		},
		"routing": func(ctx context.Context, store *Store, serverID string, batch *ServerUpdateBatch) error {
			_, err := store.StageServerRoutingUpdateExpectingRevision(ctx, serverID, map[string]any{routingFieldHostname: "new.example.com"},
				UpdateWindowNextRestart, nil, 0, batch.ID, batch.Revision)
			return err
		},
		"window": func(ctx context.Context, store *Store, serverID string, batch *ServerUpdateBatch) error {
			_, err := store.UpdateOpenBatchWindow(ctx, serverID, batch.ID, UpdateWindowIdle, nil, 5, batch.Revision)
			return err
		},
	}
	for name, stage := range entryPoints {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			t.Cleanup(func() { _ = store.Close() })
			createRoutingTestListener(t, store, "primary", 25565)
			server := createRoutingTestServer(t, store, "restore-admission", "play.example.com", "primary")

			// The restore's operation is recorded here directly, so its own
			// check of the batch does not run and the batch stays open under it.
			_, err := store.AddStagedContent(ctx, stagedDatapackRow(server.ID, "first.zip"))
			require.NoError(t, err)
			batch, err := store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, batch)

			op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, "", "request-restore", "restore", "digest")
			require.NoError(t, err)
			require.ErrorIs(t, stage(ctx, store, server.ID, batch), ErrUpdateBatchConflict)

			require.NoError(t, store.AdvanceServerOperation(ctx, op.ID, op.Phase, ServerOperationComplete, ""))
			require.NoError(t, stage(ctx, store, server.ID, batch), "staging resumes once the restore is done")
		})
	}
}

// A restore replaces the data that holds staged content files, so staged content
// is pending work for it, like staged config. Content that is no longer staged
// is not, even while its batch is still open.
func TestHasPendingStagedBatchCountsStagedContent(t *testing.T) {
	ctx := context.Background()
	const serverID, otherID = "srv-pending-content", "srv-pending-content-other"
	store := newStagedTestStore(t, serverID)
	require.NoError(t, store.CreateServer(ctx, &Server{ID: otherID, Name: "other"}))

	_, err := store.AddStagedContent(ctx, stagedDatapackRow(otherID, "other.zip"))
	require.NoError(t, err)
	pending, err := store.HasPendingStagedBatch(ctx, serverID)
	require.NoError(t, err)
	require.False(t, pending, "another server's batch is not this server's work")

	row, err := store.AddStagedContent(ctx, stagedDatapackRow(serverID, "pack.zip"))
	require.NoError(t, err)
	pending, err = store.HasPendingStagedBatch(ctx, serverID)
	require.NoError(t, err)
	require.True(t, pending, "staged content is pending work")

	for _, status := range []StagedStatus{StagedStatusApplied, StagedStatusDiscarded} {
		require.NoError(t, store.DB().Model(&StagedContentChange{}).Where("id = ?", row.ID).Update("status", status).Error)
		batch, err := store.OpenUpdateBatch(ctx, serverID)
		require.NoError(t, err)
		require.NotNil(t, batch, "the batch is still open")
		pending, err = store.HasPendingStagedBatch(ctx, serverID)
		require.NoError(t, err)
		require.False(t, pending, "%s content is not pending work", status)
	}
}

// A content read that fails is not an answer that nothing is staged.
func TestHasPendingStagedBatchReportsContentReadError(t *testing.T) {
	ctx := context.Background()
	const serverID = "srv-pending-content-error"
	store := newStagedTestStore(t, serverID)

	_, err := store.AddStagedContent(ctx, stagedDatapackRow(serverID, "pack.zip"))
	require.NoError(t, err)
	require.NoError(t, store.DB().Migrator().DropTable(&StagedContentChange{}))

	pending, err := store.HasPendingStagedBatch(ctx, serverID)
	require.Error(t, err)
	require.False(t, pending)
}

func stagedDatapackRow(serverID, fileName string) *StagedContentChange {
	return &StagedContentChange{
		ServerID:   serverID,
		Kind:       StagedKindDatapack,
		Action:     StagedActionInstall,
		TargetPath: "world/datapacks/" + fileName,
		StagePath:  ".carbon-panel/staged/" + fileName + "/" + fileName,
		FileName:   fileName,
	}
}
