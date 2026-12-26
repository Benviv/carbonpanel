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
)

func TestBatchSealPublicationAndAdmissionGuards(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	server := &Server{ID: "srv-seal", Name: "Seal", Status: StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	row, err := store.AddStagedContent(ctx, &StagedContentChange{
		ServerID: server.ID, Kind: StagedKindMod, Action: StagedActionInstall,
		TargetPath: "mods/a.jar", StagePath: ".carbon-panel/staged/a/a.jar", FileName: "a.jar",
	})
	require.NoError(t, err)

	claimed, err := store.ClaimUpdateBatchForPublication(ctx, row.BatchID)
	require.NoError(t, err)
	require.True(t, claimed)

	// Second claim while sealed is a no-op.
	claimedAgain, err := store.ClaimUpdateBatchForPublication(ctx, row.BatchID)
	require.NoError(t, err)
	require.False(t, claimedAgain)

	// Admission refuses new staged items while sealed.
	_, err = store.AddStagedContent(ctx, &StagedContentChange{
		ServerID: server.ID, Kind: StagedKindMod, Action: StagedActionInstall,
		TargetPath: "mods/b.jar", StagePath: ".carbon-panel/staged/b/b.jar", FileName: "b.jar",
	})
	require.ErrorIs(t, err, ErrUpdateBatchConflict)

	// Release clears seal before publication.
	require.NoError(t, store.ReleaseUpdateBatchSeal(ctx, row.BatchID))
	row2, err := store.AddStagedContent(ctx, &StagedContentChange{
		ServerID: server.ID, Kind: StagedKindMod, Action: StagedActionInstall,
		TargetPath: "mods/b.jar", StagePath: ".carbon-panel/staged/b/b.jar", FileName: "b.jar",
	})
	require.NoError(t, err)
	require.Equal(t, row.BatchID, row2.BatchID)

	// Published batches stay sealed even if ReleaseUpdateBatchSeal is called.
	require.NoError(t, store.MarkUpdateBatchPublished(ctx, row.BatchID))
	require.NoError(t, store.ReleaseUpdateBatchSeal(ctx, row.BatchID))
	_, err = store.AddStagedContent(ctx, &StagedContentChange{
		ServerID: server.ID, Kind: StagedKindMod, Action: StagedActionInstall,
		TargetPath: "mods/c.jar", StagePath: ".carbon-panel/staged/c/c.jar", FileName: "c.jar",
	})
	require.ErrorIs(t, err, ErrUpdateBatchConflict)

	count, err := store.CountBatchContentByStatus(ctx, row.BatchID, StagedStatusStaged)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
}

func TestHasCompletedServerOperationForRequestMatchesWholeID(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	server := &Server{ID: "srv-req", Name: "Req", Status: StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	op, _, err := store.BeginServerOperation(ctx, server.ID, "node", "c1", "req-1:restart", "restart", "digest")
	require.NoError(t, err)
	require.NoError(t, store.AdvanceServerOperation(ctx, op.ID, ServerOperationPrepared, ServerOperationComplete, "done"))

	ok, err := store.HasCompletedServerOperationForRequest(ctx, server.ID, "req-1")
	require.NoError(t, err)
	require.True(t, ok)

	prefix, err := store.HasCompletedServerOperationForRequest(ctx, server.ID, "req")
	require.NoError(t, err)
	require.False(t, prefix)

	blank, err := store.HasCompletedServerOperationForRequest(ctx, server.ID, "   ")
	require.NoError(t, err)
	require.False(t, blank)
}

func TestListPendingRestartStagedConfigsExcludesVerifiedBatchRows(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	server := &Server{ID: "srv-cfg-pend", Name: "Cfg", Status: StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	cfg, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "hello"}, UpdateWindowNextRestart, nil, 0)
	require.NoError(t, err)
	_, err = store.ApplyStagedConfigChange(ctx, cfg.ID)
	require.NoError(t, err)

	past := time.Now().Add(-time.Minute)
	pending, err := store.ListPendingRestartStagedConfigs(ctx, server.ID, &past)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, cfg.ID, pending[0].ID)

	// Mark publication verified with this config id included (atomically marks batch published).
	pub, err := store.BeginUpdatePublication(ctx, cfg.BatchID, server.ID, "baseline")
	require.NoError(t, err)
	require.NoError(t, store.RecordUpdatePublicationSnapshot(ctx, cfg.BatchID, pub.Attempt, "[]"))
	require.NoError(t, store.RecordUpdatePublicationDispatch(ctx, cfg.BatchID, pub.Attempt, `["`+cfg.ID+`"]`, "[]"))
	require.NoError(t, store.MarkUpdatePublicationVerified(ctx, cfg.BatchID, pub.Attempt, "replacement"))

	pendingAfter, err := store.ListPendingRestartStagedConfigs(ctx, server.ID, &past)
	require.NoError(t, err)
	require.Empty(t, pendingAfter)

	// Stale attempt must fail even after the publication is verified.
	err = store.MarkUpdatePublicationVerified(ctx, cfg.BatchID, pub.Attempt-1, "stale-replacement")
	require.ErrorIs(t, err, ErrPublicationStaleAttempt)
	err = store.AbandonUpdatePublication(ctx, cfg.BatchID, pub.Attempt-1)
	require.ErrorIs(t, err, ErrPublicationStaleAttempt)
	err = store.AbandonPreflightDispatch(ctx, cfg.BatchID, pub.Attempt-1)
	require.ErrorIs(t, err, ErrPublicationStaleAttempt)
	_, err = store.ListPendingRestartStagedConfigs(ctx, "", &past)
	require.Error(t, err)
}
