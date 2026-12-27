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
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storage "github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// worldReadIDs names the rows a world handler reads. A case that wants a
// missing row replaces one of them, or removes the row.
type worldReadIDs struct {
	entry, revision, server, level, job string
}

// newWorldReadErrorFixture stores every row the handlers under test read, so
// a handler that answers "not found" is wrong unless the case removed the row.
func newWorldReadErrorFixture(t *testing.T) (*WorldService, *storage.Store, worldReadIDs) {
	t.Helper()
	ctx := context.Background()
	store := newWorldRPCStore(t)
	root := t.TempDir()
	libraryRoot := filepath.Join(root, "library")
	server, revision := seedWorldRPC(t, store, filepath.Join(root, "server"), libraryRoot, 7)
	ids := worldReadIDs{entry: revision.WorldEntryID, revision: revision.ID, server: server.ID, level: "world", job: "job-read-errors"}
	require.NoError(t, store.CreateWorldEntry(ctx, &storage.WorldEntry{
		ID: ids.entry, Name: "Read errors", Edition: "java", CurrentRevisionID: ids.revision,
	}))
	require.NoError(t, store.CreateWorldBinding(ctx, &storage.WorldBinding{
		ID: "bind-read-errors", ServerID: ids.server, LevelName: ids.level, RevisionID: ids.revision,
		NodeID: server.NodeID, Generation: 7,
	}))
	require.NoError(t, store.CreateWorldImportJob(ctx, &storage.WorldImportJob{
		ID: ids.job, RequestID: "req-read-errors", WorldEntryID: ids.entry, Phase: "succeeded",
	}))
	return newWorldRPCService(t, store, libraryRoot, &worldTestLifecycle{}), store, ids
}

// failedReadLogs returns the lines readError logged.
func failedReadLogs(svc *WorldService) []string {
	var lines []string
	for _, line := range svc.log.GetRecentLogs() {
		if strings.Contains(line, "Failed to get ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestWorldHandlersReportAFailedReadByItsCause covers every read in world.go
// that is answered through readError. The reads that BindWorld makes through the
// binder have their own test. A read that fails says nothing about
// whether the row exists: only a missing row gets the not-found answer, a
// finished context keeps its own code, and an error of the store is logged
// and reported as a failed read without its cause.
func TestWorldHandlersReportAFailedReadByItsCause(t *testing.T) {
	checkCompatibility := func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
		_, err := svc.CheckCompatibility(ctx, connect.NewRequest(&v1.CheckCompatibilityRequest{
			RevisionId: ids.revision, ServerId: ids.server,
		}))
		return err
	}
	readers := []struct {
		name  string
		table string
		// what is the row as the log line and the Internal error name it.
		what string
		// missing is the answer for a row that is not stored.
		missingCode connect.Code
		missing     string
		remove      func(t *testing.T, store *storage.Store, ids *worldReadIDs)
		call        func(ctx context.Context, svc *WorldService, ids worldReadIDs) error
	}{
		{
			name: "GetWorldEntry", table: "world_entries", what: "world entry",
			missingCode: connect.CodeNotFound, missing: "world entry not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.entry = "absent" },
			call: func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
				_, err := svc.GetWorldEntry(ctx, connect.NewRequest(&v1.GetWorldEntryRequest{WorldEntryId: ids.entry}))
				return err
			},
		},
		{
			name: "GetRevision", table: "world_revisions", what: "revision",
			missingCode: connect.CodeNotFound, missing: "revision not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.revision = "absent" },
			call: func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
				_, err := svc.GetRevision(ctx, connect.NewRequest(&v1.GetRevisionRequest{RevisionId: ids.revision}))
				return err
			},
		},
		{
			name: "GetBinding", table: "world_bindings", what: "world binding",
			missingCode: connect.CodeNotFound, missing: "no active world binding",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.level = "absent" },
			call: func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
				_, err := svc.GetBinding(ctx, connect.NewRequest(&v1.GetBindingRequest{ServerId: ids.server, LevelName: ids.level}))
				return err
			},
		},
		{
			name: "GetImportJob", table: "world_import_jobs", what: "import job",
			missingCode: connect.CodeNotFound, missing: "import job not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.job = "absent" },
			call: func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
				_, err := svc.GetImportJob(ctx, connect.NewRequest(&v1.GetImportJobRequest{JobId: ids.job}))
				return err
			},
		},
		{
			name: "CheckCompatibility revision", table: "world_revisions", what: "revision",
			missingCode: connect.CodeNotFound, missing: "revision not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.revision = "absent" },
			call:   checkCompatibility,
		},
		{
			name: "CheckCompatibility server", table: "servers", what: "server",
			missingCode: connect.CodeNotFound, missing: "server not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.server = "absent" },
			call:   checkCompatibility,
		},
		{
			// A server with no stored configuration is refused before
			// readError, with its own code and text. Neither changes here.
			name: "CheckCompatibility server configuration", table: "server_configs", what: "server world configuration",
			missingCode: connect.CodeFailedPrecondition, missing: "server world configuration is missing",
			remove: func(t *testing.T, store *storage.Store, ids *worldReadIDs) {
				require.NoError(t, store.DB().Where("server_id = ?", ids.server).Delete(&storage.ServerConfig{}).Error)
			},
			call: checkCompatibility,
		},
		{
			name: "BindWorld", table: "servers", what: "server",
			missingCode: connect.CodeNotFound, missing: "server not found",
			remove: func(_ *testing.T, _ *storage.Store, ids *worldReadIDs) { ids.server = "absent" },
			call: func(ctx context.Context, svc *WorldService, ids worldReadIDs) error {
				_, err := svc.BindWorld(ctx, connect.NewRequest(&v1.BindWorldRequest{
					ServerId: ids.server, LevelName: ids.level, RevisionId: ids.revision, RequestId: "bind-read-errors",
				}))
				return err
			},
		},
	}
	finished := []struct {
		name string
		err  error
		want connect.Code
	}{
		{name: "cancelled", err: context.Canceled, want: connect.CodeCanceled},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: connect.CodeDeadlineExceeded},
	}
	// over uses no hook. The store refuses a context that is already over, so
	// the handler sees the store's own error for it, at its first read.
	over := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want connect.Code
	}{
		{name: "context already cancelled", want: connect.CodeCanceled, ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
		{name: "deadline already passed", want: connect.CodeDeadlineExceeded, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
		}},
	}

	for _, r := range readers {
		t.Run(r.name+"/missing row", func(t *testing.T) {
			svc, store, ids := newWorldReadErrorFixture(t)
			r.remove(t, store, &ids)

			err := r.call(context.Background(), svc, ids)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, r.missingCode, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, r.missing, rpcErr.Message())
			assert.Empty(t, failedReadLogs(svc), "a missing row is not a failed read")
		})
		for _, f := range finished {
			t.Run(r.name+"/"+f.name, func(t *testing.T) {
				svc, store, ids := newWorldReadErrorFixture(t)
				reads := failReadsOf(t, store, r.table, f.err)

				err := r.call(context.Background(), svc, ids)
				var rpcErr *connect.Error
				require.ErrorAs(t, err, &rpcErr)
				assert.Equal(t, f.want, rpcErr.Code(), "error: %v", err)
				assert.Equal(t, f.err.Error(), rpcErr.Message())
				assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that failed")
				assert.Empty(t, failedReadLogs(svc), "a finished context is the caller's, not a fault to log")
			})
		}
		for _, o := range over {
			t.Run(r.name+"/"+o.name, func(t *testing.T) {
				svc, _, ids := newWorldReadErrorFixture(t)
				ctx, cancel := o.ctx()
				defer cancel()

				err := r.call(ctx, svc, ids)
				require.Error(t, err)
				assert.Equal(t, o.want, connect.CodeOf(err), "error: %v", err)
				assert.Empty(t, failedReadLogs(svc), "a finished context is the caller's, not a fault to log")
			})
		}
		// The context ends while the read runs, and the database driver reports
		// the interrupted query with an error of its own.
		t.Run(r.name+"/interrupted by a cancelled context", func(t *testing.T) {
			svc, store, ids := newWorldReadErrorFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := interruptReadsOf(t, store, r.table, cancel)

			err := r.call(ctx, svc, ids)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeCanceled, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, context.Canceled.Error(), rpcErr.Message())
			assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that was interrupted")
			assert.Empty(t, failedReadLogs(svc), "a finished context is the caller's, not a fault to log")
		})
		t.Run(r.name+"/database error", func(t *testing.T) {
			svc, store, ids := newWorldReadErrorFixture(t)
			cause := errors.New("database is locked")
			reads := failReadsOf(t, store, r.table, cause)

			err := r.call(context.Background(), svc, ids)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeInternal, rpcErr.Code(), "error: %v", err)
			// The caller is told that the read failed, not that the row is
			// missing, and does not see the store's own error.
			assert.Equal(t, "failed to get "+r.what, rpcErr.Message())
			assert.NotContains(t, err.Error(), cause.Error())
			assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that failed")
			// The cause goes to the log, once.
			logged := failedReadLogs(svc)
			require.Len(t, logged, 1, "log: %v", svc.log.GetRecentLogs())
			assert.True(t, strings.HasSuffix(logged[0], "ERROR: Failed to get "+r.what+": "+cause.Error()), "log: %s", logged[0])
		})
	}
}

// TestWorldReadErrorWithoutALogger covers a service that has no logger. The
// rest of world.go allows for one, so a failed read must still be answered.
func TestWorldReadErrorWithoutALogger(t *testing.T) {
	_, store, ids := newWorldReadErrorFixture(t)
	failReadsOf(t, store, "world_entries", errors.New("database is locked"))
	svc := &WorldService{store: store}

	_, err := svc.GetWorldEntry(context.Background(), connect.NewRequest(&v1.GetWorldEntryRequest{WorldEntryId: ids.entry}))
	var rpcErr *connect.Error
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, connect.CodeInternal, rpcErr.Code(), "error: %v", err)
	assert.Equal(t, "failed to get world entry", rpcErr.Message())
}
