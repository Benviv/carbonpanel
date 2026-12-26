// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

func TestUpdateBatchWindowEditsTheReviewedBatch(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-window", Name: "batch-window", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)

	when := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "later"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)

	before, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.True(t, before.Msg.GetOpen())

	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:          server.ID,
		Updates:           map[string]string{"motd": "must-not-be-written"},
		UpdateBatchWindow: true,
		Window:            v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
	}))
	require.Error(t, err, "a schedule edit cannot smuggle config values")

	idle := int32(10)
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           idle,
		ExpectedBatchId:       before.Msg.GetBatchId(),
		ExpectedBatchRevision: before.Msg.GetRevision(),
	}))
	require.NoError(t, err)
	reviewed, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE, reviewed.Msg.GetWindow())
	require.EqualValues(t, 10, reviewed.Msg.GetIdleMinutes())
	require.Len(t, reviewed.Msg.GetItems(), 1, "the reviewed item survives the schedule edit")
	require.EqualValues(t, 2, reviewed.Msg.GetRevision())

	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       reviewed.Msg.GetBatchId(),
		ExpectedBatchRevision: reviewed.Msg.GetRevision(),
	}))
	require.NoError(t, err)

	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           idle,
		ExpectedBatchId:       reviewed.Msg.GetBatchId(),
		ExpectedBatchRevision: reviewed.Msg.GetRevision(),
	}))
	require.Error(t, err, "a stale revision cannot overwrite a concurrent schedule edit")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestStageConfigRefusesStaleAddAfterConcurrentWindowRetarget(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-stale-add", Name: "batch-stale-add", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)

	_, err := svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"motd": "first"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       "",
		ExpectedBatchRevision: 0,
	}))
	require.NoError(t, err)
	reviewed, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.True(t, reviewed.Msg.GetOpen())
	expectedBatchID := reviewed.Msg.GetBatchId()
	expectedRevision := reviewed.Msg.GetRevision()

	// A second editor retargets the same batch to idle while this form still
	// holds the old window and revision.
	idle := int32(8)
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           idle,
		ExpectedBatchId:       expectedBatchID,
		ExpectedBatchRevision: expectedRevision,
	}))
	require.NoError(t, err)

	// The stale add is refused and does not silently retarget the batch.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"difficulty": "hard"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       expectedBatchID,
		ExpectedBatchRevision: expectedRevision,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	afterRefusal, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE, afterRefusal.Msg.GetWindow())
	require.EqualValues(t, 8, afterRefusal.Msg.GetIdleMinutes())
	require.Len(t, afterRefusal.Msg.GetItems(), 1, "the refused add joined nothing")

	// A fresh revision that still carries the old window is refused by the
	// join-only check instead of retargeting the reviewed batch.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"difficulty": "hard"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       afterRefusal.Msg.GetBatchId(),
		ExpectedBatchRevision: afterRefusal.Msg.GetRevision(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// Joining the authoritative window with the reviewed revision succeeds.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"difficulty": "hard"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           idle,
		ExpectedBatchId:       afterRefusal.Msg.GetBatchId(),
		ExpectedBatchRevision: afterRefusal.Msg.GetRevision(),
	}))
	require.NoError(t, err)
	joined, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.Len(t, joined.Msg.GetItems(), 2)
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE, joined.Msg.GetWindow())
}

func TestGetUpdateBatchMarksLegacyCronAndRefusesRetarget(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-legacy", Name: "batch-legacy", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)

	_, err := store.StageConfigChange(ctx, server.ID, map[string]any{"motd": "cron"}, storage.StagedApplyScheduled, "0 3 * * *")
	require.NoError(t, err)

	got, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.True(t, got.Msg.GetOpen())
	require.True(t, got.Msg.GetLegacyCron())

	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:          server.ID,
		UpdateBatchWindow: true,
		Window:            v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:   got.Msg.GetBatchId(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestUpdateBatchListsAndDiscardsWithoutTouchingLiveFiles(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	data := t.TempDir()
	server := &storage.Server{ID: "batch-ui", Name: "batch-ui", DataPath: data, Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("live"), 0o644))

	when := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	staged, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "later"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	content, err := stageContentBytes(ctx, store, server, nil, storage.StagedKindFile, storage.StagedActionReplace, "keep.txt", "keep.txt", []byte("staged"))
	require.NoError(t, err)

	got, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.True(t, got.Msg.GetOpen())
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_AT_TIME, got.Msg.GetWindow())
	require.Equal(t, when.Unix(), got.Msg.GetApplyAtUnix())
	require.Len(t, got.Msg.GetItems(), 2)

	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ItemId:                content.ID,
		ExpectedBatchId:       got.Msg.GetBatchId(),
		ExpectedBatchRevision: got.Msg.GetRevision(),
	}))
	require.NoError(t, err)
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "live", string(body))
	require.Empty(t, stagedFiles(t, data))

	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ItemId:                staged.ID,
		ExpectedBatchId:       got.Msg.GetBatchId(),
		ExpectedBatchRevision: got.Msg.GetRevision(),
	}))
	require.NoError(t, err)
	after, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.False(t, after.Msg.GetOpen())

	// Both discards release their lease and record completion only after the
	// batch rows are replaced and the staged bytes are gone.
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active)
	ops, err := store.ListServerOperations(ctx)
	require.NoError(t, err)
	discards := 0
	for _, op := range ops {
		if op.Kind != operation.KindDiscardBatch {
			continue
		}
		discards++
		require.Equal(t, storage.ServerOperationComplete, op.Phase)
	}
	require.Equal(t, 2, discards)
	require.Empty(t, stagedFiles(t, data))
}

func TestDiscardUpdateBatchReportsJournalContentionAsAborted(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "discard-contended", Name: "discard-contended", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	_, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID,
		"staging-holder", "update-mod", operation.Digest("update-mod", server))
	require.NoError(t, err)

	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{ServerId: server.ID}))
	require.Equal(t, connect.CodeAborted, connect.CodeOf(err), "%v", err)
	require.Contains(t, err.Error(), "another operation owns the server")
}

func TestStaleBatchIdentityCannotRetargetOrDeleteReplacement(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-replacement", Name: "batch-replacement", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)

	stage := func(value string, expectedBatchID string, expectedRevision int64) {
		t.Helper()
		_, err := svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
			ServerId:              server.ID,
			Updates:               map[string]string{"motd": value},
			Stage:                 true,
			Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
			ExpectedBatchId:       expectedBatchID,
			ExpectedBatchRevision: expectedRevision,
		}))
		require.NoError(t, err)
	}
	read := func() *v1.GetUpdateBatchResponse {
		t.Helper()
		got, err := svc.GetUpdateBatch(ctx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
		require.NoError(t, err)
		return got.Msg
	}

	// Read batch A at revision zero, then replace it with a different batch B
	// that also starts at revision zero.
	stage("A", "", 0)
	old := read()
	require.NotEmpty(t, old.GetBatchId())
	require.Zero(t, old.GetRevision())
	require.Len(t, old.GetItems(), 1)

	_, err := svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       old.GetBatchId(),
		ExpectedBatchRevision: old.GetRevision(),
	}))
	require.NoError(t, err)

	stage("B", "", 0)
	replacement := read()
	require.NotEmpty(t, replacement.GetBatchId())
	require.NotEqual(t, old.GetBatchId(), replacement.GetBatchId())
	require.Zero(t, replacement.GetRevision(), "the replacement is the revision-zero case")
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART, replacement.GetWindow())
	require.Len(t, replacement.GetItems(), 1)
	oldItemID := old.GetItems()[0].GetId()

	// A stale whole-batch delete must not delete B.
	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       old.GetBatchId(),
		ExpectedBatchRevision: old.GetRevision(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// A stale item delete must not reach B either.
	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ItemId:                oldItemID,
		ExpectedBatchId:       old.GetBatchId(),
		ExpectedBatchRevision: old.GetRevision(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// A stale add must not join B or move its window.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"difficulty": "hard"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       old.GetBatchId(),
		ExpectedBatchRevision: old.GetRevision(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// A stale window edit must not retarget B even though both revisions are
	// zero.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           9,
		ExpectedBatchId:       old.GetBatchId(),
		ExpectedBatchRevision: old.GetRevision(),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// Missing identity fails closed while B is open instead of acting on
	// whatever batch happens to be current.
	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		Updates:               map[string]string{"difficulty": "hard"},
		Stage:                 true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       "",
		ExpectedBatchRevision: 0,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	_, err = svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
		IdleMinutes:           9,
		ExpectedBatchId:       "",
		ExpectedBatchRevision: 0,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	_, err = svc.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       "",
		ExpectedBatchRevision: 0,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	after := read()
	require.Equal(t, replacement.GetBatchId(), after.GetBatchId(), "B is unchanged")
	require.Equal(t, replacement.GetRevision(), after.GetRevision())
	require.Equal(t, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART, after.GetWindow())
	require.Zero(t, after.GetIdleMinutes())
	require.Len(t, after.GetItems(), 1, "no stale delete or add touched B")
	require.Equal(t, replacement.GetItems()[0].GetId(), after.GetItems()[0].GetId())
}

type runtimeBatchAuthorizer struct {
	allow bool
	err   error
}

func (a runtimeBatchAuthorizer) Enforce([]string, string, string, string) (bool, error) {
	return a.allow, a.err
}

func TestRuntimeBatchItemsRequireServerUpdatePermission(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-runtime-auth", Name: "Runtime Auth", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(server.ID)))

	row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Scheduled",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	userCtx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-config-only", Username: "config", Roles: []string{"user"},
	})
	svc.SetEnforcer(runtimeBatchAuthorizer{allow: false})

	_, err = svc.GetUpdateBatch(userCtx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a config-only grant must not expose a runtime item")

	_, err = svc.DiscardUpdateBatch(userCtx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a config-only grant must not discard a runtime batch")

	_, err = svc.DiscardUpdateBatch(userCtx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ItemId:                row.ID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a config-only grant must not discard a runtime item")

	rows, err := store.ListBatchRuntime(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the refused discards leave the item staged")

	svc.SetEnforcer(runtimeBatchAuthorizer{allow: true})
	res, err := svc.GetUpdateBatch(userCtx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetItems(), 1)
	require.Equal(t, "runtime", res.Msg.GetItems()[0].GetKind())
}

func TestAppliedRuntimeItemRequiresServerUpdatePermission(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-applied-runtime-auth", Name: "Applied Runtime Auth", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(server.ID)))

	row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Applied Later",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = store.ApplyStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	applied, err := store.GetStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusApplied, applied.Status, "the fixture row is applied, not staged")
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	userCtx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-config-only", Username: "config", Roles: []string{"user"},
	})
	svc.SetEnforcer(runtimeBatchAuthorizer{allow: false})

	_, err = svc.GetUpdateBatch(userCtx, connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an applied runtime row still needs servers/update to read")

	_, err = svc.UpdateServerConfig(userCtx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an applied runtime row still needs servers/update to reschedule")

	_, err = svc.DiscardUpdateBatch(userCtx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an applied runtime row still needs servers/update to discard the batch")

	_, err = svc.DiscardUpdateBatch(userCtx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ItemId:                row.ID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an applied runtime row still needs servers/update to discard the item")

	unchanged, err := store.GetStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusApplied, unchanged.Status, "the refused calls change nothing")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	require.Equal(t, batch.Revision, open.Revision)
}

func TestUpdateBatchWindowRequiresRuntimePermissionForRuntimeItems(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-runtime-window-auth", Name: "Runtime Window Auth", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(server.ID)))

	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Scheduled",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	userCtx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-config-only", Username: "config", Roles: []string{"user"},
	})
	svc.SetEnforcer(runtimeBatchAuthorizer{allow: false})

	req := &v1.UpdateServerConfigRequest{
		ServerId:              server.ID,
		UpdateBatchWindow:     true,
		Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}
	_, err = svc.UpdateServerConfig(userCtx, connect.NewRequest(req))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a config-only grant must not reschedule a runtime batch")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	require.Equal(t, batch.Revision, open.Revision, "the refused reschedule changes nothing")

	svc.SetEnforcer(runtimeBatchAuthorizer{allow: true})
	_, err = svc.UpdateServerConfig(userCtx, connect.NewRequest(req))
	require.NoError(t, err, "the runtime-domain grant allows the reschedule")
}

func TestConfigOnlyBatchDoesNotNeedRuntimePermission(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "batch-config-auth", Name: "Config Auth", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(server.ID)))
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "later"}, storage.UpdateWindowNextRestart, nil, 0)
	require.NoError(t, err)

	svc.SetEnforcer(runtimeBatchAuthorizer{allow: false})
	res, err := svc.GetUpdateBatch(context.Background(), connect.NewRequest(&v1.GetUpdateBatchRequest{ServerId: server.ID}))
	require.NoError(t, err, "a config-only batch keeps the shared batch endpoint's existing permission")
	require.Len(t, res.Msg.GetItems(), 1)
	require.Equal(t, "config", res.Msg.GetItems()[0].GetKind())

	_, err = svc.DiscardUpdateBatch(context.Background(), connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       res.Msg.GetBatchId(),
		ExpectedBatchRevision: res.Msg.GetRevision(),
	}))
	require.NoError(t, err, "a config-only caller can still discard a config-only batch")
	open, err := store.OpenUpdateBatch(context.Background(), server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}
