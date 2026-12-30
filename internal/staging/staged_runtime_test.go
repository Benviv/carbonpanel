// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/require"
)

func runtimeStagingServer(t *testing.T, store *storage.Store, id, data string) *storage.Server {
	t.Helper()
	ctx := context.Background()
	server := &storage.Server{
		ID: id, Name: "Before", DataPath: data, NodeID: "local",
		Status: storage.StatusRunning, ContainerID: "container-" + id,
		MCVersion: "1.21.1", ModLoader: storage.ModLoaderFabric, LoaderVersion: "0.16.10",
		DockerImage: "java21",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	cfg := store.CreateDefaultServerConfig(id)
	require.NoError(t, store.SaveServerConfig(ctx, cfg))
	return server
}

func TestCommitNextRestartRuntimeNameOnlyDoesNotRecreate(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-name-only", data)
	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "After",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	require.False(t, undo.RuntimeRecreate(), "display metadata must not request a container recreate")
	require.False(t, undo.ContentReady())

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "After", live.Name)

	require.NoError(t, undo.Undo())
	restored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "Before", restored.Name)
	rows, err := store.ListStagedRuntimeChanges(ctx, server.ID, storage.StagedStatusStaged)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestCommitNextRestartRuntimeEngineChangeRequestsRecreate(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-engine", data)
	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMCVersion:     "1.20.6",
		storage.RuntimeFieldLoaderVersion: "",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	require.True(t, undo.RuntimeRecreate(), "version and pin changes need the replacement path")

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.20.6", live.MCVersion)
	require.Empty(t, live.LoaderVersion)
	require.Equal(t, "1.20.6", server.MCVersion, "the caller's server pointer follows the commit")

	cfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg.Version)
	require.Equal(t, "1.20.6", *cfg.Version)

	require.NoError(t, undo.Undo())
	restored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.21.1", restored.MCVersion)
	require.Equal(t, "0.16.10", restored.LoaderVersion)
}

func TestCommitNextRestartRuntimeMemoryRequestsRecreateAndUndoRestores(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-memory", data)
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"memory": 2048}))
	server.Memory = 2048
	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMemory: 2045,
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	require.True(t, undo.RuntimeRecreate(), "a memory change needs the replacement path")
	require.Equal(t, 2045, server.Memory, "the caller's server pointer follows the commit")

	live, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, 2045, live.Memory)
	cfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg.MaxMemory)
	require.NotEmpty(t, *cfg.MaxMemory, "the memory mirror follows the applied value")

	require.NoError(t, undo.Undo())
	restored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, 2048, restored.Memory, "compensation restores the reviewed live memory")
	rows, err := store.ListStagedRuntimeChanges(ctx, server.ID, storage.StagedStatusStaged)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the memory change remains staged for a later retry")
}

func TestCommitNextRestartRuntimePreflightRefusesMovedFieldBeforeFiles(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-preflight", data)
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Scheduled",
	}, storage.UpdateWindowNextRestart, nil, 0, batchID, 0)
	require.NoError(t, err)
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"name": "Manual"}))

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.ErrorIs(t, err, storage.ErrStagedRuntimeMoved)
	require.Nil(t, undo)
	body, readErr := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(body), "runtime preflight runs before live files are committed")
	live, getErr := store.GetServer(ctx, server.ID)
	require.NoError(t, getErr)
	require.Equal(t, "Manual", live.Name, "the manual value wins")
}

func TestFinishNextRestartBatchWaitsForRuntime(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-finish", data)
	_, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Later",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)

	require.NoError(t, FinishNextRestartBatch(ctx, store, server.ID))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "a staged runtime row keeps the next-restart batch open")

	_, _, err = store.ApplyStagedRuntimeChange(ctx, mustRuntimeRow(t, store, server.ID).ID)
	require.NoError(t, err)
	require.NoError(t, FinishNextRestartBatch(ctx, store, server.ID))
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

func TestFinishNextRestartBatchKeepsUnconsumedAppliedEngineMarker(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-finish-marker", data)
	row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMCVersion: "1.20.6",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = store.ApplyStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)

	require.NoError(t, FinishNextRestartBatch(ctx, store, server.ID))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "an unconsumed applied engine row keeps the marker batch open")

	_, err = store.ConsumeAppliedRuntimeEngineChanges(ctx, server.ID)
	require.NoError(t, err)
	require.NoError(t, FinishNextRestartBatch(ctx, store, server.ID))
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

func TestCompensateRecoveredPublicationRestagesAppliedRuntime(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := runtimeStagingServer(t, store, "runtime-recovery", data)
	row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldName: "Recovered",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = store.ApplyStagedRuntimeChange(ctx, row.ID)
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
	require.Equal(t, "Before", restored.Name)
	rows, err := store.ListStagedRuntimeChanges(ctx, server.ID, storage.StagedStatusStaged)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "Recovered", func() string {
		var patch map[string]any
		require.NoError(t, json.Unmarshal([]byte(rows[0].Payload), &patch))
		value, _ := patch[storage.RuntimeFieldName].(string)
		return value
	}())
}

func mustRuntimeRow(t *testing.T, store *storage.Store, serverID string) storage.StagedRuntimeChange {
	t.Helper()
	rows, err := store.ListStagedRuntimeChanges(context.Background(), serverID, storage.StagedStatusStaged)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}
