// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDiscardAndCloseRefuseRetainedUpdateBatch(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name      string
		prepare   func(t *testing.T, store *Store, batchID string, rowID string)
		wantError string
	}{
		{
			name: "sealed",
			prepare: func(t *testing.T, store *Store, batchID, _ string) {
				require.NoError(t, store.DB().Model(&ServerUpdateBatch{}).Where("id = ?", batchID).Update("sealed_at", &now).Error)
			},
			wantError: "sealed for an active or incomplete publication",
		},
		{
			name: "published",
			prepare: func(t *testing.T, store *Store, batchID, _ string) {
				require.NoError(t, store.DB().Model(&ServerUpdateBatch{}).Where("id = ?", batchID).Update("published_at", &now).Error)
			},
			wantError: "already published and awaiting cleanup",
		},
		{
			name: "applied_content",
			prepare: func(t *testing.T, store *Store, batchID, _ string) {
				applied, err := store.AddStagedContent(context.Background(), stagedDatapackRow("srv-retained-applied_content", "applied.zip"))
				require.NoError(t, err)
				require.Equal(t, batchID, applied.BatchID)
				require.NoError(t, store.MarkStagedContentApplied(context.Background(), applied.ID))
			},
			wantError: "applied content row(s) awaiting resolution",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			serverID := "srv-retained-" + tc.name
			store := newStagedTestStore(t, serverID)
			row, err := store.AddStagedContent(ctx, stagedDatapackRow(serverID, "pending.zip"))
			require.NoError(t, err)
			batch, err := store.OpenUpdateBatch(ctx, serverID)
			require.NoError(t, err)
			require.NotNil(t, batch)

			tc.prepare(t, store, batch.ID, row.ID)

			err = store.DiscardUpdateBatchState(ctx, batch.ID)
			require.ErrorIs(t, err, ErrUpdateBatchConflict)
			require.Contains(t, err.Error(), tc.wantError)

			err = store.DiscardOpenUpdateBatchExpecting(ctx, serverID, batch.ID, batch.Revision)
			require.ErrorIs(t, err, ErrUpdateBatchConflict)
			require.Contains(t, err.Error(), tc.wantError)

			stillStaged, err := store.GetStagedContent(ctx, row.ID)
			require.NoError(t, err)
			require.Equal(t, StagedStatusStaged, stillStaged.Status, "refused whole-batch discard must leave staged rows untouched")

			open, err := store.OpenUpdateBatch(ctx, serverID)
			require.NoError(t, err)
			require.NotNil(t, open)
			require.Equal(t, batch.ID, open.ID)

			// Discarding the last staged item must not close a retained batch.
			_, err = store.DiscardBatchItemExpecting(ctx, serverID, batch.ID, row.ID, batch.Revision)
			require.NoError(t, err)
			open, err = store.OpenUpdateBatch(ctx, serverID)
			require.NoError(t, err)
			require.NotNil(t, open, "closing the last staged item must leave a retained batch open")
			require.Equal(t, batch.ID, open.ID)

			require.NoError(t, store.DB().Transaction(func(tx *gorm.DB) error {
				return closeBatchIfNoPendingWork(tx, batch.ID)
			}))
			open, err = store.OpenUpdateBatch(ctx, serverID)
			require.NoError(t, err)
			require.NotNil(t, open, "closeBatchIfNoPendingWork must leave a retained batch open")
		})
	}
}
