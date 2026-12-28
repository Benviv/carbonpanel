// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// failReadsOf makes every store read of table fail with err and counts them.
// The rows stay where they are: only the read fails, which is what an expired
// deadline, a cancelled request or a database fault looks like to a handler.
func failReadsOf(t *testing.T, store *storage.Store, table string, err error) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:fail-read-"+table, func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			reads.Add(1)
			_ = tx.AddError(err)
		}
	}))
	return &reads
}

// newProxyReadErrorFixture stores one server and one listener, so a handler
// that answers "not found" for either is wrong unless the test removed it.
func newProxyReadErrorFixture(t *testing.T) (*ProxyService, *storage.Store) {
	t.Helper()
	store := newRoutingRPCFixture(t, "read-errors", "old.example.com", "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	require.NoError(t, store.SetSystemSetting(context.Background(), minecraft.SettingVelocitySecret, "fixture-secret"))
	return NewProxyService(store, nil, nil, nil, &config.Config{}, nil, logger.New()), store
}

// TestProxyHandlersReportAFailedReadByItsCause covers every handler in
// proxy.go that reads a server or a listener by ID before it acts. A read that
// fails says nothing about whether the row exists, so only a missing row is
// NotFound, and an error of the store is reported as a failed read without
// its cause.
func TestProxyHandlersReportAFailedReadByItsCause(t *testing.T) {
	handlers := []struct {
		name  string
		table string
		// failed is the whole text of the Internal error for this read.
		failed string
		// missing is the whole text of the answer for a row that is not stored.
		missing string
		call    func(ctx context.Context, svc *ProxyService, serverID, listenerID string) error
	}{
		{name: "GetServerRouting", table: "servers", failed: "failed to get server", missing: "server not found", call: func(ctx context.Context, svc *ProxyService, serverID, _ string) error {
			_, err := svc.GetServerRouting(ctx, connect.NewRequest(&v1.GetServerRoutingRequest{ServerId: serverID}))
			return err
		}},
		{name: "UpdateServerRouting", table: "servers", failed: "failed to get server", missing: "server not found", call: func(ctx context.Context, svc *ProxyService, serverID, _ string) error {
			_, err := svc.UpdateServerRouting(ctx, connect.NewRequest(&v1.UpdateServerRoutingRequest{
				ServerId: serverID, ProxyHostname: "new.example.com",
			}))
			return err
		}},
		{name: "StageServerRouting", table: "servers", failed: "failed to get server", missing: "server not found", call: func(ctx context.Context, svc *ProxyService, serverID, _ string) error {
			_, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
				ServerId: serverID, ProxyHostname: "new.example.com",
			}))
			return err
		}},
		{name: "SyncVelocitySecretToServer", table: "servers", failed: "failed to get server", missing: "server not found: absent", call: func(ctx context.Context, svc *ProxyService, serverID, _ string) error {
			_, err := svc.SyncVelocitySecretToServer(ctx, connect.NewRequest(&v1.SyncVelocitySecretToServerRequest{ServerId: serverID}))
			return err
		}},
		{name: "UpdateProxyListener", table: "proxy_listeners", failed: "failed to get proxy listener", missing: "listener not found", call: func(ctx context.Context, svc *ProxyService, _, listenerID string) error {
			_, err := svc.UpdateProxyListener(ctx, connect.NewRequest(&v1.UpdateProxyListenerRequest{
				Id: listenerID, Name: "renamed", Enabled: true,
			}))
			return err
		}},
		{name: "DeleteProxyListener", table: "proxy_listeners", failed: "failed to get proxy listener", missing: "listener not found", call: func(ctx context.Context, svc *ProxyService, _, listenerID string) error {
			_, err := svc.DeleteProxyListener(ctx, connect.NewRequest(&v1.DeleteProxyListenerRequest{Id: listenerID}))
			return err
		}},
	}
	failures := []struct {
		name string
		err  error
		want connect.Code
	}{
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: connect.CodeDeadlineExceeded},
		{name: "cancelled", err: context.Canceled, want: connect.CodeCanceled},
		{name: "database error", err: errors.New("database is locked"), want: connect.CodeInternal},
	}

	for _, h := range handlers {
		for _, f := range failures {
			t.Run(h.name+"/"+f.name, func(t *testing.T) {
				svc, store := newProxyReadErrorFixture(t)
				reads := failReadsOf(t, store, h.table, f.err)

				err := h.call(context.Background(), svc, "read-errors", "primary")
				require.Error(t, err)
				assert.Equal(t, f.want, connect.CodeOf(err), "error: %v", err)
				assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that failed")
				if f.want == connect.CodeInternal {
					// The caller is told that the read failed, not that the row
					// is missing, and does not see the store's own error.
					var rpcErr *connect.Error
					require.ErrorAs(t, err, &rpcErr)
					assert.Equal(t, h.failed, rpcErr.Message())
					assert.NotContains(t, err.Error(), f.err.Error())
					// The cause goes to the log, once.
					logged := svc.log.GetRecentLogs()
					require.Len(t, logged, 1)
					assert.True(t, strings.HasSuffix(logged[0], "ERROR: F"+strings.TrimPrefix(h.failed, "f")+": "+f.err.Error()), "log: %s", logged[0])
				} else {
					assert.Empty(t, svc.log.GetRecentLogs(), "a finished context is the caller's, not a fault to log")
				}
			})
		}
		// The context ends while the read runs, and the database driver reports
		// the interrupted query with an error of its own.
		t.Run(h.name+"/interrupted by a cancelled context", func(t *testing.T) {
			svc, store := newProxyReadErrorFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := interruptReadsOf(t, store, h.table, cancel)

			err := h.call(ctx, svc, "read-errors", "primary")
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeCanceled, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, context.Canceled.Error(), rpcErr.Message())
			assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that was interrupted")
			assert.Empty(t, svc.log.GetRecentLogs(), "a finished context is the caller's, not a fault to log")
		})
		t.Run(h.name+"/missing row", func(t *testing.T) {
			svc, _ := newProxyReadErrorFixture(t)

			err := h.call(context.Background(), svc, "absent", "absent")
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeNotFound, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, h.missing, rpcErr.Message())
			assert.Empty(t, svc.log.GetRecentLogs(), "a missing row is not a failed read")
		})
	}
}

// TestUpdateServerRoutingReportsAFinishedContext uses no hook. The store
// refuses a context that is already over, so the handler sees what a slow
// request sees when its deadline passes before the first read. The server is
// stored the whole time.
func TestUpdateServerRoutingReportsAFinishedContext(t *testing.T) {
	cases := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want connect.Code
	}{
		{name: "deadline exceeded", want: connect.CodeDeadlineExceeded, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
		}},
		{name: "cancelled", want: connect.CodeCanceled, ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			svc, store := newProxyReadErrorFixture(t)
			ctx, cancel := tt.ctx()
			defer cancel()

			_, err := svc.UpdateServerRouting(ctx, connect.NewRequest(&v1.UpdateServerRoutingRequest{
				ServerId: "read-errors", ProxyHostname: "new.example.com",
			}))
			require.Error(t, err)
			assert.Equal(t, tt.want, connect.CodeOf(err), "error: %v", err)

			got, err := store.GetServer(context.Background(), "read-errors")
			require.NoError(t, err)
			assert.Equal(t, "old.example.com", got.ProxyHostname)
		})
	}
}
