// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// snapshotWithSaveHook takes a pre-update snapshot of a new server. The save of
// its record runs through hook, which gets the write and a function that ends
// the caller. It returns the caller's context and the warnings that were logged.
func snapshotWithSaveHook(t *testing.T, name string, hook func(tx *gorm.DB, callerGoes func())) (context.Context, *Engine, *storage.Store, *storage.Server, *storage.ServerSnapshot, []string) {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	serverDir := filepath.Join(t.TempDir(), "server")
	writeSnapshotTree(t, serverDir)
	server := &storage.Server{ID: uuid.New().String(), Name: name, DataPath: serverDir, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register("test:snapshot_record_save", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*storage.ServerSnapshot); ok {
			hook(tx, cancel)
		}
	}))

	log := logger.New()
	engine := NewEngine(store, nil, nil, log, Config{BackupDir: t.TempDir()})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, name)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.FileExists(t, snap.FilePath)
	assert.FileExists(t, snap.FilePath+".sha256")

	var warned []string
	for _, line := range log.GetRecentLogs() {
		if strings.Contains(line, "WARN") {
			warned = append(warned, line)
		}
	}
	return ctx, engine, store, server, snap, warned
}

// A snapshot whose record cannot be saved is still archived and returned, and
// the update goes on. The log says, before the update changes anything, what
// that means: a rollback cannot find the snapshot and retention will not remove
// its archive. It names the archive, which a person can still unpack.
func TestSnapshot_SaysWhenItsRecordCannotBeSaved(t *testing.T) {
	refused := errors.New("the database refused the write")
	ctx, engine, store, server, snap, warned := snapshotWithSaveHook(t, "record-unsaved", func(tx *gorm.DB, _ func()) {
		_ = tx.AddError(refused)
	})

	_, err := store.GetSnapshot(ctx, snap.ID)
	require.Error(t, err, "the record was saved after all")
	// What the warning says is so: a rollback does not find this snapshot.
	assert.ErrorContains(t, engine.Rollback(ctx, server, snap.ID), "failed to get snapshot "+snap.ID)

	require.Len(t, warned, 1, "warnings: %v", warned)
	for _, want := range []string{
		"Pre-update snapshot " + snap.ID + " for server record-unsaved was archived but its record could not be saved",
		refused.Error(),
		"an automatic rollback cannot restore this server if the update fails",
		"retention will not remove the archive",
		"can be unpacked by hand and has to be removed by hand: " + snap.FilePath,
	} {
		assert.Contains(t, warned[0], want)
	}
}

// The archive is finished when its record is saved, so the record is saved even
// when the caller has gone by then. Otherwise the archive would be on disk with
// nothing to roll back to it or to remove it. What the caller that has gone can
// do with the snapshot is as before: a rollback under its context stops at its
// first read.
func TestSnapshot_SavesItsRecordAfterTheCallerHasGone(t *testing.T) {
	// The caller ends when the archive is made and its record is about to be
	// written. The write then takes a moment.
	ctx, engine, store, server, snap, warned := snapshotWithSaveHook(t, "caller-gone", func(_ *gorm.DB, callerGoes func()) {
		callerGoes()
		time.Sleep(100 * time.Millisecond)
	})
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the caller did not end")

	saved, err := store.GetSnapshot(context.Background(), snap.ID)
	require.NoError(t, err, "the record of a finished archive was not saved")
	assert.Equal(t, snap.FilePath, saved.FilePath)
	assert.Empty(t, warned)

	properties := filepath.Join(server.DataPath, "server.properties")
	require.NoError(t, os.WriteFile(properties, []byte("changed"), 0o644))
	require.ErrorIs(t, engine.Rollback(ctx, server, snap.ID), context.Canceled)
	after, err := os.ReadFile(properties)
	require.NoError(t, err)
	assert.Equal(t, "changed", string(after), "a caller that has gone rolled the data folder back")
}

// The save does not go on for good without its caller: a write that hangs is
// given up at the limit, and the warning says what that leaves.
func TestSnapshot_ASaveWithoutItsCallerEndsAtTheLimit(t *testing.T) {
	defer func(limit time.Duration) { recordSaveLimit = limit }(recordSaveLimit)
	recordSaveLimit = 200 * time.Millisecond

	_, _, store, _, snap, warned := snapshotWithSaveHook(t, "save-hangs", func(tx *gorm.DB, callerGoes func()) {
		callerGoes()
		select {
		case <-tx.Statement.Context.Done():
			_ = tx.AddError(tx.Statement.Context.Err())
		case <-time.After(10 * time.Second):
			_ = tx.AddError(errors.New("the save was not given up"))
		}
	})

	_, err := store.GetSnapshot(context.Background(), snap.ID)
	require.Error(t, err, "the record was saved after all")
	require.Len(t, warned, 1, "warnings: %v", warned)
	assert.Contains(t, warned[0], "its record could not be saved: "+context.Canceled.Error())
	assert.Contains(t, warned[0], snap.FilePath)
}

// The limit is for a save without its caller. A caller who stays waits for a
// slow save as long as before.
func TestSnapshot_ASaveWithItsCallerIsNotCutAtTheLimit(t *testing.T) {
	defer func(limit time.Duration) { recordSaveLimit = limit }(recordSaveLimit)
	recordSaveLimit = 50 * time.Millisecond

	ctx, _, store, _, snap, warned := snapshotWithSaveHook(t, "save-slow", func(tx *gorm.DB, _ func()) {
		select {
		case <-tx.Statement.Context.Done():
			_ = tx.AddError(tx.Statement.Context.Err())
		case <-time.After(400 * time.Millisecond):
		}
	})

	_, err := store.GetSnapshot(ctx, snap.ID)
	require.NoError(t, err, "a slow save was cut although its caller stayed")
	assert.Empty(t, warned)
}
