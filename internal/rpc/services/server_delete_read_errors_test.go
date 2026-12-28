// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// failFirstServerRead makes the next read of the server row fail with err, and
// only that one: the reads after it see the database as it is.
func failFirstServerRead(t *testing.T, store *storage.Store, err error) {
	t.Helper()
	var reads atomic.Int32
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:fail-first-server-read", func(tx *gorm.DB) {
		if tx.Statement.Table == "servers" && reads.Add(1) == 1 {
			_ = tx.AddError(err)
		}
	}))
}

// deletionFixture is a deletion that was interrupted, as a restart finds it.
type deletionFixture struct {
	svc      *ServerService
	serverID string
	dataPath string
}

// newDeletionFixture records a deletion of one server in the given phase. With
// stored, the server's row is still there.
func newDeletionFixture(t *testing.T, serverID, phase string, stored bool) deletionFixture {
	t.Helper()
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	f := deletionFixture{svc: svc, serverID: serverID, dataPath: filepath.Join(t.TempDir(), "world")}
	svc.removeData = func(string) error {
		t.Fatal("the world of a recorded disposition was removed again")
		return nil
	}
	if stored {
		require.NoError(t, svc.store.CreateServer(ctx, &storage.Server{
			ID: serverID, Name: serverID, NodeID: "test-node", MCVersion: "1.20.1",
			ModLoader: storage.ModLoaderVanilla, Port: 25590, Memory: 2048,
			Status: storage.StatusStopped, DataPath: f.dataPath,
		}))
	}
	disposition, err := svc.store.BeginServerDisposition(ctx, &storage.ServerDisposition{
		ServerID: serverID, Name: serverID, NodeID: "test-node",
		DataPath: f.dataPath, Port: 25590, Mode: storage.DispositionDelete,
	})
	require.NoError(t, err)
	require.NoError(t, svc.store.SetServerDispositionPhase(ctx, disposition.ID, phase))
	return f
}

func (f deletionFixture) delete(ctx context.Context) error {
	_, err := f.svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: f.serverID}))
	return err
}

func (f deletionFixture) requirePhase(t *testing.T, phase string) {
	t.Helper()
	requireDisposition(t, f.svc, f.serverID, storage.DispositionDelete, phase, f.dataPath)
}

func (f deletionFixture) serverStored(t *testing.T) bool {
	t.Helper()
	_, err := f.svc.store.GetServer(context.Background(), f.serverID)
	if err != nil {
		require.ErrorIs(t, err, storage.ErrServerNotFound)
	}
	return err == nil
}

// TestDeleteServerSettlesOnlyForAMissingServer covers the step that finishes a
// deletion whose row is already gone. A failed read is not a missing row: the
// row may still be there, so the deletion is not marked as finished and the
// caller is not told that it succeeded.
func TestDeleteServerSettlesOnlyForAMissingServer(t *testing.T) {
	cause := errors.New("database is locked")
	requireFailedRead := func(t *testing.T, err error) {
		t.Helper()
		var answered *connect.Error
		require.ErrorAs(t, err, &answered)
		require.Equal(t, connect.CodeInternal, answered.Code(), "got: %v", err)
		require.Equal(t, "failed to get server", answered.Message())
	}

	t.Run("failed read of a stored server whose data is settled", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-read-stored", storage.DispositionDataSettled, true)
		failFirstServerRead(t, f.svc.store, cause)

		requireFailedRead(t, f.delete(context.Background()))
		require.True(t, f.serverStored(t), "the row was not deleted")
		f.requirePhase(t, storage.DispositionDataSettled)

		// The deletion is still unfinished, so the next start resumes it.
		finished, err := f.svc.ResumeUnsettledDispositions(context.Background())
		require.NoError(t, err)
		require.Equal(t, 1, finished)
		require.False(t, f.serverStored(t))
		f.requirePhase(t, storage.DispositionSettled)
	})

	t.Run("failed read of a stored server whose earlier deletion is settled", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-read-settled", storage.DispositionSettled, true)
		failFirstServerRead(t, f.svc.store, cause)

		requireFailedRead(t, f.delete(context.Background()))
		require.True(t, f.serverStored(t), "the server is still there, so the delete did not succeed")
	})

	t.Run("failed read of a deleted server whose data is settled", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-read-gone", storage.DispositionDataSettled, false)
		failFirstServerRead(t, f.svc.store, cause)

		requireFailedRead(t, f.delete(context.Background()))
		f.requirePhase(t, storage.DispositionDataSettled)

		// The same request, sent again, finishes it.
		require.NoError(t, f.delete(context.Background()))
		f.requirePhase(t, storage.DispositionSettled)
	})

	t.Run("cancelled while the read runs", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-read-cancelled", storage.DispositionDataSettled, false)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		interruptReadsOf(t, f.svc.store, "servers", cancel)

		err := f.delete(ctx)
		require.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "got: %v", err)
		f.requirePhase(t, storage.DispositionDataSettled)
	})

	t.Run("deleted server whose data is settled", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-gone", storage.DispositionDataSettled, false)

		require.NoError(t, f.delete(context.Background()))
		f.requirePhase(t, storage.DispositionSettled)
	})

	t.Run("deleted server whose deletion is settled", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-settled", storage.DispositionSettled, false)

		require.NoError(t, f.delete(context.Background()), "a repeated delete of a deleted server succeeds")
		f.requirePhase(t, storage.DispositionSettled)
	})

	t.Run("deleted server whose deletion did not reach its data", func(t *testing.T) {
		f := newDeletionFixture(t, "delete-pending", storage.DispositionPending, false)

		err := f.delete(context.Background())
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "got: %v", err)
		f.requirePhase(t, storage.DispositionPending)
	})
}
