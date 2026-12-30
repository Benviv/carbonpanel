// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A stopped-server timed batch has no container work, so its file commit could
// otherwise run beside an archive export reading the same data tree. The
// archive fence must make the publication refuse deterministically and leave
// the batch staged for the next sweep.
func TestStagedApplyDoesNotInterleaveWithArchiveExport(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "archive-race", Name: "archive-race", DataPath: data, Status: storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))

	when := time.Now().Add(-time.Minute).UTC()
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowAtTime, &when, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	fence, err := module.TryBeginServerModuleArchive(server.ID)
	require.NoError(t, err)
	defer fence.Release()

	err = ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		t.Fatal("a stopped-server batch with file-only work must not publish a container plan")
		return nil
	})
	require.ErrorIs(t, err, module.ErrModuleArchiveExport)

	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the export's tree must not change under it")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the refused batch stays staged for the next sweep")
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	// The same batch applies normally once the export fence is gone.
	fence.Release()
	require.NoError(t, ApplyBatch(ctx, store, nil, server, *batch, nil))
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

// The publication owns the data path for the whole batch, not just the file
// copy: archive export and direct writes must be refused while container
// publication runs and until the undo path has finished.
func TestStagedApplyOwnsDataPathThroughPublish(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "archive-race-owner", Name: "archive-race-owner", DataPath: data,
		Status: storage.StatusRunning, ContainerID: "container-1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))

	when := time.Now().Add(-time.Minute).UTC()
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowAtTime, &when, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	err = ApplyBatch(ctx, store, nil, server, *batch, func(_ context.Context, got *storage.Server, plan Plan) error {
		require.True(t, plan.Restart, "a running server publishes a restart for file-only work")
		_, archiveErr := module.TryBeginServerModuleArchive(got.ID)
		require.ErrorIs(t, archiveErr, module.ErrStagedPublication)
		_, writeErr := module.TryBeginServerDataWrite(got.ID)
		require.ErrorIs(t, writeErr, module.ErrStagedPublication)
		return nil
	})
	require.NoError(t, err)

	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

// A next-restart batch is committed directly by StartServer/RestartServer and
// the scheduler, not only by the timed sweep. That commit must take the same
// data-path publication claim, so a direct panel write that already owns the
// tree makes it refuse with the lifecycle error and leaves the batch staged
// instead of overlaying the writer's files.
func TestNextRestartCommitDoesNotInterleaveWithDirectDataWrite(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "next-restart-write-race", Name: "next-restart-write-race", DataPath: data,
		Status: storage.StatusRunning, ContainerID: "container-1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")

	write, err := module.TryBeginServerDataWrite(server.ID)
	require.NoError(t, err)

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.Nil(t, undo)
	require.ErrorIs(t, err, module.ErrServerDataWrite)

	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the direct write's tree must not change under it")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the refused next-restart batch stays staged")
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, storage.StagedStatusStaged, rows[0].Status)

	// The same commit proceeds once the direct write has released the path.
	write.Release()
	undo, err = CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	require.NoError(t, undo.Undo())
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body))
}

// The claim has to cover the whole next-restart commit, including the staged
// module preflight, so a direct panel write is refused while the commit runs.
// It must also be released on the success path: a later direct write proceeds.
func TestNextRestartCommitOwnsDataPathUntilItReturns(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "next-restart-owner", Name: "next-restart-owner", DataPath: data,
		Status: storage.StatusRunning, ContainerID: "container-1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "mod-next-restart", Name: "extension", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Memory: 512,
	}).Error)
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	_, err := StageModuleChange(ctx, store, server, "mod-next-restart", "restart", true,
		map[string]ModuleField{"memory": {Base: 512, Value: 1024}})
	require.NoError(t, err)

	var writeErr error
	undo, err := CommitNextRestartFiles(ctx, store, server, func(context.Context, string) error {
		return nil
	}, func(_ context.Context, moduleID string) error {
		require.Equal(t, "mod-next-restart", moduleID)
		_, writeErr = module.TryBeginServerDataWrite(server.ID)
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, undo)
	require.ErrorIs(t, writeErr, module.ErrStagedPublication)

	_, writeErr = module.TryBeginServerDataWrite(server.ID)
	require.ErrorIs(t, writeErr, module.ErrStagedPublication, "the commit keeps its claim until undo or finish")
	require.NoError(t, undo.Undo())

	write, err := module.TryBeginServerDataWrite(server.ID)
	require.NoError(t, err, "undo releases the commit claim")
	write.Release()
}

// A failure after CommitNextRestartFiles has taken the data-path claim must
// still release it. A staged module denied by the preflight refuses the commit
// after acquisition, so the deferred release has to run before returning;
// otherwise every later direct write and archive export stays blocked on a
// batch that was never published.
func TestNextRestartCommitReleasesDataPathOnPreflightDenial(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "next-restart-preflight-error", Name: "next-restart-preflight-error", DataPath: data,
		Status: storage.StatusRunning, ContainerID: "container-1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "mod-denied", Name: "extension", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Memory: 512,
	}).Error)
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	_, err := StageModuleChange(ctx, store, server, "mod-denied", "restart", true,
		map[string]ModuleField{"memory": {Base: 512, Value: 1024}})
	require.NoError(t, err)

	denial := errors.New("host-extension approval is missing")
	var held error
	undo, err := CommitNextRestartFiles(ctx, store, server, func(context.Context, string) error {
		t.Fatal("a preflight denial must stop before the recreate callback")
		return nil
	}, func(_ context.Context, moduleID string) error {
		require.Equal(t, "mod-denied", moduleID)
		_, held = module.TryBeginServerDataWrite(server.ID)
		return denial
	})
	require.Nil(t, undo)
	require.ErrorIs(t, err, denial)
	require.ErrorIs(t, held, module.ErrStagedPublication, "the preflight runs while the commit holds the claim")

	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the denial happens before the first live file write")
	live, err := store.GetModule(ctx, "mod-denied")
	require.NoError(t, err)
	require.Equal(t, 512, live.Memory, "the denial leaves the live module row untouched")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the refused batch stays staged")
	require.Equal(t, string(storage.UpdateWindowNextRestart), open.Window)
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2, "file and module rows stay staged")
	for _, row := range rows {
		require.Equal(t, storage.StagedStatusStaged, row.Status)
	}

	write, err := module.TryBeginServerDataWrite(server.ID)
	require.NoError(t, err, "the failed commit must release its claim")
	write.Release()
}

// A direct panel write owns the data path just like an export, so a due batch
// leaves its files staged instead of rewriting the tree under the writer.
func TestStagedApplyDoesNotInterleaveWithDirectDataWrite(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID: "write-race", Name: "write-race", DataPath: data, Status: storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))

	when := time.Now().Add(-time.Minute).UTC()
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowAtTime, &when, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	write, err := module.TryBeginServerDataWrite(server.ID)
	require.NoError(t, err)
	defer write.Release()

	err = ApplyBatch(ctx, store, nil, server, *batch, nil)
	require.ErrorIs(t, err, module.ErrServerDataWrite)

	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the direct write's tree must not change")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the refused batch stays staged for the next sweep")

	write.Release()
	require.NoError(t, ApplyBatch(ctx, store, nil, server, *batch, nil))
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
}

// bakeEndsAfterRead puts the version and loader of the server back once, after
// the next read of a server, as a failed packwiz bake does before it releases
// the data path. The server had the ones of the pack until then.
func bakeEndsAfterRead(t *testing.T, store *storage.Store, server *storage.Server) {
	t.Helper()
	require.NoError(t, store.UpdateServerFields(context.Background(), server.ID, map[string]any{
		"mc_version": "1.21.1", "mod_loader": "neoforge", "loader_version": "",
	}))
	done := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:bake_ends", func(tx *gorm.DB) {
		if done || tx.Statement.Table != "servers" {
			return
		}
		done = true
		require.NoError(t, store.UpdateServerFields(context.Background(), server.ID, map[string]any{
			"mc_version": "1.20.1", "mod_loader": "fabric", "loader_version": "0.16.10",
		}))
	}))
}

// A packwiz bake can end between the read of the server and the claim on its
// data path. The container is then published with the version, loader and
// pinned build that the bake put back, not with the ones it had set.
func TestPublicationUsesTheRuntimeABakePutBack(t *testing.T) {
	want := [3]string{"1.20.1", "fabric", "0.16.10"}
	runtime := func(server *storage.Server) [3]string {
		return [3]string{server.MCVersion, string(server.ModLoader), server.LoaderVersion}
	}
	setup := func(t *testing.T, window storage.UpdateWindow, at *time.Time) (*storage.Store, *storage.Server) {
		t.Helper()
		store, data := newStageStore(t)
		server := &storage.Server{
			ID: "after-bake", Name: "after-bake", DataPath: data, ContainerID: "container", Status: storage.StatusRunning,
		}
		require.NoError(t, store.CreateServer(context.Background(), server))
		batchID := openBatch(t, store, server.ID, window, at, 0)
		stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
		bakeEndsAfterRead(t, store, server)
		return store, server
	}

	t.Run("due batch", func(t *testing.T) {
		when := time.Now().Add(-time.Minute).UTC()
		store, _ := setup(t, storage.UpdateWindowAtTime, &when)
		var published [3]string
		require.NoError(t, Sweep(context.Background(), store, nil, time.Now(), nil, func(_ context.Context, server *storage.Server, _ Plan) error {
			published = runtime(server)
			return nil
		}))
		require.Equal(t, want, published)
	})
	t.Run("next restart", func(t *testing.T) {
		store, server := setup(t, storage.UpdateWindowNextRestart, nil)
		read, err := store.GetServer(context.Background(), server.ID)
		require.NoError(t, err)
		require.Equal(t, [3]string{"1.21.1", "neoforge", ""}, runtime(read))
		commit, err := CommitNextRestartFiles(context.Background(), store, read, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, commit)
		defer commit.Finish()
		require.Equal(t, want, runtime(read))
	})
}

// A server that cannot be read under the claim is not published. The batch
// stays staged and the data path is free again.
func TestPublicationStopsWhenTheServerCannotBeRead(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "unread", Name: "unread", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	failed := errors.New("disk I/O error")
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:unreadable", func(tx *gorm.DB) {
		if tx.Statement.Table == "servers" {
			_ = tx.AddError(failed)
		}
	}))

	for name, publish := range map[string]func() error{
		"due batch": func() error { return ApplyBatch(ctx, store, nil, server, *batch, nil) },
		"next restart": func() error {
			_, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
			return err
		},
	} {
		require.ErrorIs(t, publish(), failed, name)
		body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
		require.NoError(t, err)
		require.Equal(t, "old", string(body), name)
		write, err := module.TryBeginServerDataWrite(server.ID)
		require.NoError(t, err, name)
		write.Release()
	}
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
}
