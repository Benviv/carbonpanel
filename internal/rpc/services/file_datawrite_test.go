// SPDX-License-Identifier: MPL-2.0
package services

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A staged publication holds the server data-write exclusion from before its
// snapshot through rollback. Every direct and staged panel file write shares
// that gate and must be refused instead of racing the snapshot.
func TestDirectAndStagedFileWritesAreRefusedDuringStagedPublication(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()

	dataRoot := t.TempDir()
	server := &storage.Server{
		ID: "file-write-gate", Name: "File write gate", NodeID: "local",
		Status: storage.StatusStopped, DataPath: dataRoot,
	}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(dataRoot, "live.jar"), []byte("installed"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dataRoot, "obsolete.jar"), []byte("obsolete"), 0o644))

	um := upload.NewManager(t.TempDir(), time.Minute, 10<<20, logger.New())
	t.Cleanup(um.Stop)
	session, err := um.InitSession("upload.jar", 3, 3)
	require.NoError(t, err)
	_, err = um.WriteChunk(session.ID, 0, []byte("new"))
	require.NoError(t, err)

	files := NewFileService(store, nil, um, nil, logger.New())
	t.Cleanup(files.Stop)

	fence, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err)
	t.Cleanup(fence.Release)

	assertRefused := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		require.Contains(t, err.Error(), "staged update is applying")
	}

	_, err = files.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{
		ServerId: server.ID, Path: "live.jar", Content: []byte("panel-edit"),
	}))
	assertRefused(t, err)
	body, readErr := os.ReadFile(filepath.Join(dataRoot, "live.jar"))
	require.NoError(t, readErr)
	require.Equal(t, "installed", string(body))

	_, err = files.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{
		ServerId: server.ID, Path: "live.jar", Content: []byte("staged-edit"), Stage: true,
	}))
	assertRefused(t, err)
	rows, listErr := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, listErr)
	require.Empty(t, rows)

	_, err = files.SaveUploadedFile(ctx, connect.NewRequest(&v1.SaveUploadedFileRequest{
		ServerId: server.ID, UploadSessionId: session.ID, DestinationPath: ".", Filename: "uploaded.jar",
	}))
	assertRefused(t, err)
	require.NoFileExists(t, filepath.Join(dataRoot, "uploaded.jar"))

	_, err = files.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{
		ServerId: server.ID, Path: "obsolete.jar",
	}))
	assertRefused(t, err)
	require.FileExists(t, filepath.Join(dataRoot, "obsolete.jar"))

	_, err = files.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{
		ServerId: server.ID, Paths: []string{"obsolete.jar"}, Stage: true,
	}))
	assertRefused(t, err)
	rows, listErr = store.ListStagedContent(ctx, server.ID)
	require.NoError(t, listErr)
	require.Empty(t, rows)

	_, err = files.RenameFile(ctx, connect.NewRequest(&v1.RenameFileRequest{
		ServerId: server.ID, Path: "live.jar", NewName: "renamed.jar",
	}))
	assertRefused(t, err)
	require.FileExists(t, filepath.Join(dataRoot, "live.jar"))
	require.NoFileExists(t, filepath.Join(dataRoot, "renamed.jar"))

	_, err = files.CreateFolder(ctx, connect.NewRequest(&v1.CreateFolderRequest{
		ServerId: server.ID, Path: "newdir",
	}))
	assertRefused(t, err)
	require.NoDirExists(t, filepath.Join(dataRoot, "newdir"))

	fence.Release()

	_, err = files.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{
		ServerId: server.ID, Path: "live.jar", Content: []byte("panel-edit"),
	}))
	require.NoError(t, err)
	body, readErr = os.ReadFile(filepath.Join(dataRoot, "live.jar"))
	require.NoError(t, readErr)
	require.Equal(t, "panel-edit", string(body))
}

// A bulk staged delete holds one module.TryBeginServerDataWrite lease across
// every row, so neither a staged publication nor an archive export can sneak in
// between items.
func TestStagedBulkDeleteHoldsOneDataWriteLease(t *testing.T) {
	ctx := context.Background()
	store, server, um := newContentStageFixture(t, "staged-bulk-delete", storage.StatusStopped)
	files := NewFileService(store, nil, um, nil, logger.New())
	t.Cleanup(files.Stop)

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	var once sync.Once
	const callbackName = "fixture:block-first-staged-delete"
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register(callbackName, func(tx *gorm.DB) {
		row, ok := tx.Statement.Dest.(*storage.StagedContentChange)
		if !ok || row.Action != storage.StagedActionDelete {
			return
		}
		once.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})
	}))
	t.Cleanup(func() { _ = store.DB().Callback().Create().Remove(callbackName) })

	done := make(chan error, 1)
	go func() {
		_, err := files.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{
			ServerId: server.ID, Paths: []string{"a.txt", "b.txt"}, Stage: true,
		}))
		done <- err
	}()
	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("staged delete never reached its first row")
	}

	_, err := module.TryBeginServerStagedPublication(server.ID)
	require.ErrorIs(t, err, module.ErrServerDataWrite, "staged publication must be blocked during bulk staged delete")
	_, err = module.TryBeginServerModuleArchive(server.ID)
	require.ErrorIs(t, err, module.ErrServerDataWrite, "archive export must be blocked during bulk staged delete")

	release()
	require.NoError(t, <-done, "the whole bulk delete must finish under one lease")

	pub, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err, "data-write lease must be released after bulk staged delete finishes")
	pub.Release()

	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
}

// A batch conflict during a staged file write is an admission precondition,
// not an internal failure, and keeps the operator-facing reason.
func TestStageContentBatchConflictIsFailedPrecondition(t *testing.T) {
	ctx := context.Background()
	store, server, um := newContentStageFixture(t, "staged-conflict-code", storage.StatusStopped)
	_, err := store.StageConfigChange(ctx, server.ID, map[string]any{"motd": "nightly"}, storage.StagedApplyScheduled, "0 3 * * *")
	require.NoError(t, err)
	files := NewFileService(store, nil, um, nil, logger.New())
	t.Cleanup(files.Stop)

	_, err = files.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{
		ServerId: server.ID, Paths: []string{"a.txt"}, Stage: true,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.Contains(t, err.Error(), "independently scheduled config row")
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
}
