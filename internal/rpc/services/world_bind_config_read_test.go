// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// TestBindWorldReportsAFailedConfigurationReadByItsCause covers each place
// where a bind reads the configured level. The configuration is stored in every
// case, so only a read that finds no row may call it missing. The answers are
// those of CheckCompatibility, which reads the same row.
func TestBindWorldReportsAFailedConfigurationReadByItsCause(t *testing.T) {
	places := []struct {
		name string
		// read is the read of server_configs that fails, counted from 1. The
		// third read of a new bind is the compatibility preflight, which does
		// not need the row.
		read int32
		// replay repeats the request ID of a bind with an unknown outcome.
		replay bool
		// journaled marks a read made after the operation was recorded.
		journaled bool
	}{
		{name: "at admission", read: 1},
		{name: "after the server transition", read: 2},
		{name: "under the journal", read: 4, journaled: true},
		{name: "replay", read: 1, replay: true},
	}
	failures := []struct {
		name      string
		err       error
		interrupt bool
		wantCode  connect.Code
		wantText  string
		wantLog   string
	}{
		{name: "missing row", err: gorm.ErrRecordNotFound, wantCode: connect.CodeFailedPrecondition, wantText: "server world configuration is missing"},
		{name: "cancelled", err: context.Canceled, wantCode: connect.CodeCanceled, wantText: "context canceled"},
		{name: "deadline exceeded", err: context.DeadlineExceeded, wantCode: connect.CodeDeadlineExceeded, wantText: "context deadline exceeded"},
		// The database driver's own error for a query that its context cut short.
		{name: "interrupted by a cancelled context", err: errors.New("interrupted (9)"), interrupt: true, wantCode: connect.CodeCanceled, wantText: "context canceled"},
		{
			name: "database error", err: errors.New("database is locked"), wantCode: connect.CodeInternal,
			wantText: "failed to get server world configuration",
			wantLog:  "ERROR: Failed to get server world configuration: database is locked",
		},
	}
	for _, place := range places {
		for _, failure := range failures {
			t.Run(place.name+"/"+failure.name, func(t *testing.T) {
				store := newWorldRPCStore(t)
				root := t.TempDir()
				libraryRoot := filepath.Join(root, "library")
				server, revision := seedWorldRPC(t, store, filepath.Join(root, "data"), libraryRoot, 7)
				life := &worldTestLifecycle{running: true, failStart: place.replay}
				svc := newWorldRPCService(t, store, libraryRoot, life)
				bind := func(ctx context.Context) error {
					_, err := svc.BindWorld(ctx, connect.NewRequest(&v1.BindWorldRequest{
						ServerId: server.ID, RevisionId: revision.ID, RequestId: "bind-config-read",
					}))
					return err
				}
				if place.replay {
					require.NoError(t, bind(context.Background()), "an unknown outcome is an answer")
				}
				stopsBefore := life.stops
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var reads atomic.Int32
				require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:fail-config-read", func(tx *gorm.DB) {
					if tx.Statement.Table == "server_configs" && reads.Add(1) == place.read {
						if failure.interrupt {
							cancel()
						}
						_ = tx.AddError(failure.err)
					}
				}))

				err := bind(ctx)
				var rpcErr *connect.Error
				require.ErrorAs(t, err, &rpcErr)
				assert.Equal(t, failure.wantCode, rpcErr.Code(), "error: %v", err)
				assert.Equal(t, failure.wantText, rpcErr.Message())
				assert.Equal(t, place.read, reads.Load(), "the bind stops at the read that failed")
				assert.Equal(t, stopsBefore, life.stops, "the bind must not reach the server")
				logged := failedReadLogs(svc)
				if failure.wantLog == "" {
					assert.Empty(t, logged)
				} else if assert.Len(t, logged, 1) {
					assert.True(t, strings.HasSuffix(logged[0], failure.wantLog), "log: %s", logged[0])
				}

				var ops []storage.ServerOperation
				require.NoError(t, store.DB().Where("server_id = ?", server.ID).Find(&ops).Error)
				switch {
				case place.replay:
					require.Len(t, ops, 1)
					assert.Equal(t, storage.ServerOperationExecuting, ops[0].Phase, "a replay leaves the operation as it was")
				case place.journaled:
					// The journal releases the server and keeps the cause.
					require.Len(t, ops, 1)
					assert.Equal(t, storage.ServerOperationFailed, ops[0].Phase)
					assert.Nil(t, ops[0].ActiveServer)
					wantNote := "failed to get server world configuration: " + failure.err.Error()
					if errors.Is(failure.err, gorm.ErrRecordNotFound) {
						wantNote = "server world configuration not found: server config not found"
					}
					assert.Equal(t, wantNote, ops[0].LastError)
					// Only that one read fails, so a repeat of the request gets
					// the recorded failure.
					err := bind(context.Background())
					require.ErrorAs(t, err, &rpcErr)
					assert.Equal(t, connect.CodeFailedPrecondition, rpcErr.Code(), "error: %v", err)
					assert.Contains(t, rpcErr.Message(), wantNote)
				default:
					assert.Empty(t, ops, "nothing is recorded before the journal")
				}
			})
		}
	}
}
