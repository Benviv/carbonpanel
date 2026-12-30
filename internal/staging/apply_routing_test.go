// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRoutingStageServer(t *testing.T, store *storage.Store, id, hostname, listenerID string) *storage.Server {
	t.Helper()
	server := &storage.Server{
		ID:              id,
		Name:            id,
		Status:          storage.StatusStopped,
		DataPath:        t.TempDir(),
		ProxyHostname:   hostname,
		ProxyListenerID: listenerID,
	}
	require.NoError(t, store.CreateServer(context.Background(), server))
	return server
}

func createStageListener(t *testing.T, store *storage.Store, id string, port int) {
	t.Helper()
	require.NoError(t, store.CreateProxyListener(context.Background(), &storage.ProxyListener{
		ID: id, Name: id, Port: port, Enabled: true,
	}))
}

// A next-restart batch that only carries routing is committed by the restart
// path without touching files. It must claim the staged route and request the
// container recreation the listener move needs; Undo restores the old route.
func TestCommitNextRestartAppliesStagedRouting(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	createStageListener(t, store, "secondary", 25566)
	server := newRoutingStageServer(t, store, "routing-commit", "play.example.com", "primary")

	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	staged, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname":    "new.example.com",
		"proxy_listener_id": "secondary",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, 0)
	require.NoError(t, err)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	assert.True(t, undo.runtimeRecreate, "moving the route to another listener needs a replacement container")
	require.Len(t, undo.routing, 1)

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Equal(t, "new.example.com", live.ProxyHostname)
	assert.Equal(t, "secondary", live.ProxyListenerID)
	assert.Equal(t, "new.example.com", server.ProxyHostname, "the caller's row reflects the committed route")

	row, err := store.GetStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StagedStatusApplied, row.Status)

	require.NoError(t, undo.undo())
	restored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Equal(t, "play.example.com", restored.ProxyHostname)
	assert.Equal(t, "primary", restored.ProxyListenerID)
	row, err = store.GetStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StagedStatusStaged, row.Status, "rollback returns the item to the batch")
}

// A direct edit after staging moves the base. The restart commit must refuse
// instead of overwriting it, and the batch stays staged for review.
func TestApplyBatchMarksRoutingChangedBeforePublish(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	server := newRoutingStageServer(t, store, "routing-plan", "old.example.com", "primary")
	server.Status = storage.StatusRunning
	require.NoError(t, store.DB().Model(&storage.Server{}).Where("id = ?", server.ID).Update("status", server.Status).Error)

	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	_, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname":    "new.example.com",
		"proxy_listener_id": "primary",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, 0)
	require.NoError(t, err)
	batch, err := store.GetUpdateBatch(ctx, batchID)
	require.NoError(t, err)

	var plan Plan
	require.NoError(t, ApplyBatch(ctx, store, nil, server, *batch, func(_ context.Context, _ *storage.Server, got Plan) error {
		plan = got
		return nil
	}))
	assert.True(t, plan.RoutingChanged, "the publisher needs to refresh the listener")
	assert.True(t, plan.Restart)
}

func TestCommitNextRestartRefusesMovedStagedRouting(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	server := newRoutingStageServer(t, store, "routing-moved", "play.example.com", "primary")

	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	staged, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname": "new.example.com",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, 0)
	require.NoError(t, err)

	require.NoError(t, store.DB().Model(&storage.Server{}).
		Where("id = ?", server.ID).
		Update("proxy_hostname", "direct.example.com").Error)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.ErrorIs(t, err, storage.ErrRoutingClaimMoved)
	require.Nil(t, undo)

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Equal(t, "direct.example.com", live.ProxyHostname)
	row, err := store.GetStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StagedStatusStaged, row.Status)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch, "a refused commit leaves the batch for the next restart")
}

// A listener disabled after staging can no longer receive the route. The
// commit must refuse honestly rather than mark the item applied.
func TestCommitNextRestartRefusesDisabledStagedListener(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	server := newRoutingStageServer(t, store, "routing-disabled", "", "")

	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	staged, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname":    "new.example.com",
		"proxy_listener_id": "primary",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, 0)
	require.NoError(t, err)

	require.NoError(t, store.DB().Model(&storage.ProxyListener{}).
		Where("id = ?", "primary").Update("enabled", false).Error)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.ErrorContains(t, err, `staged routing listener primary is disabled`)
	require.Nil(t, undo)

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Empty(t, live.ProxyHostname, "the live route must stay unchanged")
	row, err := store.GetStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StagedStatusStaged, row.Status)
}

func TestCompensateRecoveredPublicationRestagesAppliedRouting(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)
	createStageListener(t, store, "primary", 25565)
	createStageListener(t, store, "secondary", 25566)
	server := newRoutingStageServer(t, store, "routing-recovery", "play.example.com", "primary")

	staged, err := store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname":    "recovered.example.com",
		"proxy_listener_id": "secondary",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = store.ApplyStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	acc, err := openAccessor(ctx, store, server, nil)
	require.NoError(t, err)
	defer func() { _ = acc.Close() }()
	require.NoError(t, compensateRecoveredPublication(ctx, store, server, batch, acc))
	restored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Equal(t, "play.example.com", restored.ProxyHostname)
	assert.Equal(t, "primary", restored.ProxyListenerID)
	row, err := store.GetStagedRoutingChange(ctx, staged.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StagedStatusStaged, row.Status)
}
