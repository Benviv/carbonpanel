// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A window edit reads the open batch and then writes it, in one transaction.
// When another connection commits between the two, SQLite refuses the write
// with "database is locked" at once: the busy timeout does not retry a stale
// snapshot. The request is sound and the same request succeeds when it is sent
// again, so the caller must not be told that its arguments are invalid.
//
// The shared in-memory store of the other tests cannot show this, because it
// has no write-ahead log. This test opens a database file twice, as the test
// of SaveServerConfig in internal/db does, and makes the competing commit from
// inside the transaction, so nothing depends on timing.
func TestBatchWindowEditReportsADatabaseLockAsInternal(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	open := func() *storage.Store {
		store, err := storage.NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
			Path: path, AutoMigrate: true, MaxConnections: 5,
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	store := open()
	competing := open()
	svc := NewConfigService(store, &config.Config{}, nil, nil, logger.New())

	server := &storage.Server{ID: "window-lock", Name: "window-lock", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	when := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "later"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	reviewed, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, reviewed)

	var commits atomic.Int32
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register("test:competing-commit", func(tx *gorm.DB) {
		if tx.Statement.Table != "server_update_batches" || !commits.CompareAndSwap(0, 1) {
			return
		}
		// The commit must change a row: one that rewrites the same values adds
		// nothing to the log and leaves the edit's snapshot current.
		if err := competing.DB().Exec("UPDATE servers SET name = ? WHERE id = ?", "renamed-meanwhile", server.ID).Error; err != nil {
			_ = tx.AddError(fmt.Errorf("the competing commit failed: %w", err))
		}
	}))
	edit := func() error {
		_, err := svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
			ServerId:              server.ID,
			UpdateBatchWindow:     true,
			Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE,
			IdleMinutes:           10,
			ExpectedBatchId:       reviewed.ID,
			ExpectedBatchRevision: reviewed.Revision,
		}))
		return err
	}

	err = edit()
	var refusal *connect.Error
	require.ErrorAs(t, err, &refusal)
	require.EqualValues(t, 1, commits.Load(), "the other connection committed inside the edit")
	assert.Contains(t, refusal.Message(), "database is locked")
	assert.NotContains(t, refusal.Message(), "competing commit failed")
	assert.Equal(t, connect.CodeInternal, refusal.Code())

	unchanged, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	assert.Equal(t, string(storage.UpdateWindowAtTime), unchanged.Window)
	assert.Equal(t, reviewed.Revision, unchanged.Revision)

	require.NoError(t, edit(), "the same request succeeds once no commit lands inside it")
	edited, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, edited)
	assert.Equal(t, string(storage.UpdateWindowIdle), edited.Window)
}

// A genuine lock is Internal whatever the store wrapped it in. Every other
// error keeps the code it had, including one that only carries the words.
func TestStageErrorCodeReportsOnlyADriverLockAsInternal(t *testing.T) {
	ctx := context.Background()
	// A second writer on a database file with no busy timeout is refused at
	// once with the driver's own "database is locked".
	locks, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "locks.db")+"?_pragma=busy_timeout(0)&_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = locks.Close() })
	holder, err := locks.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Close() })
	refused, err := locks.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = refused.Close() })
	_, err = holder.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, locked := refused.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.ErrorContains(t, locked, "database is locked (5)")

	cases := []struct {
		name string
		err  error
		want connect.Code
	}{
		{name: "a lock", err: locked, want: connect.CodeInternal},
		{name: "a lock the store wrapped", err: fmt.Errorf("stage config: %w", locked), want: connect.CodeInternal},
		{name: "the same words from another source", err: errors.New("database is locked (5) (SQLITE_BUSY)"), want: connect.CodeInvalidArgument},
		{name: "a refused value", err: errors.New("idle minutes must be positive"), want: connect.CodeInvalidArgument},
		{name: "a batch conflict", err: fmt.Errorf("%w: batch b changed since it was reviewed", storage.ErrUpdateBatchConflict), want: connect.CodeFailedPrecondition},
		{name: "no open batch", err: fmt.Errorf("%w: server s", storage.ErrNoOpenUpdateBatch), want: connect.CodeFailedPrecondition},
		{name: "a reviewed mod blocks the change", err: storage.ErrStagedModVersionChange, want: connect.CodeFailedPrecondition},
		{name: "a missing server", err: errors.New("server not found"), want: connect.CodeNotFound},
		{name: "a failed store step", err: errors.New("failed to read config"), want: connect.CodeInternal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stageErrorCode(tc.err), "error: %v", tc.err)
		})
	}
}
