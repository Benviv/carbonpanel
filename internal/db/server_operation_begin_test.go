// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// openOperationStores opens two handles on one WAL database file: the store
// under test and a competing writer with its own connection, as a second
// request in the same panel has. The journal already holds a finished
// operation of srv-1 under another key, and one of another server under
// key-1, so neither half of a request's identity is new by itself.
func openOperationStores(t *testing.T) (store, competing *Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	open := func(maxConnections int) *Store {
		opened, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
			Path: path, AutoMigrate: true, MaxConnections: maxConnections,
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = opened.Close() })
		return opened
	}
	store = open(5)
	// One connection, so the busy timeout set below is the one every
	// competing statement uses. Zero makes a refused write return at once.
	competing = open(1)
	require.NoError(t, competing.DB().Exec("PRAGMA busy_timeout = 0").Error)

	require.NoError(t, store.CreateServer(ctx, &Server{
		ID: "srv-1", Name: "srv-1", ModLoader: ModLoaderFabric, MCVersion: "1.21.1",
	}))
	earlier, _, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-0", "backup", "digest-0")
	require.NoError(t, err)
	require.NoError(t, store.AdvanceServerOperation(ctx, earlier.ID, ServerOperationPrepared, ServerOperationFailed, ""))
	_, _, err = store.BeginServerOperation(ctx, "srv-2", "node-1", "cont-2", "key-1", "restore", "digest-1")
	require.NoError(t, err)
	return store, competing
}

// afterOperationRead runs fn once, straight after the next read of the
// operation journal by store returns: the first read inside a transaction
// when inTransaction is set, and the first read of any kind when it is not.
func afterOperationRead(t *testing.T, store *Store, inTransaction bool, fn func(read *gorm.DB)) *atomic.Bool {
	t.Helper()
	var armed, fired atomic.Bool
	armed.Store(true)
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:after_operation_read", func(tx *gorm.DB) {
		if tx.Statement.Table != "server_operations" {
			return
		}
		if _, transaction := tx.Statement.ConnPool.(gorm.TxCommitter); inTransaction && !transaction {
			return
		}
		if armed.CompareAndSwap(true, false) {
			fired.Store(true)
			fn(tx)
		}
	}))
	return &fired
}

// competingWrite commits a change to an unrelated row. The value differs on
// every call: SQLite writes nothing for an update that leaves a row as it was.
func competingWrite(competing *gorm.DB, name string) error {
	return competing.Exec("UPDATE servers SET name = ? WHERE id = ?", name, "srv-1").Error
}

func beginRestore(ctx context.Context, store *Store) (*ServerOperation, bool, error) {
	return store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "restore", "digest-1")
}

func beginBackup(ctx context.Context, store *Store) (*ServerOperation, bool, error) {
	return store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-2", "backup", "digest-2")
}

// A write that another connection sends while BeginServerOperation is between
// its lookup and its insert does not fail the operation: it cannot commit
// there. The competing connection does not wait, so it is turned away; with
// the store's busy timeout it would wait for the operation to be recorded.
func TestBeginServerOperationIsNotFailedByAWriteDuringItsLookup(t *testing.T) {
	ctx := context.Background()
	store, competing := openOperationStores(t)

	var competingErr error
	fired := afterOperationRead(t, store, true, func(*gorm.DB) {
		competingErr = competingWrite(competing.DB(), "during")
	})

	op, reused, err := beginRestore(ctx, store)
	require.True(t, fired.Load(), "the competing write must run inside the transaction")
	require.NoError(t, err, "the competing write returned: %v", competingErr)
	require.False(t, reused)

	stored, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Equal(t, ServerOperationPrepared, stored.Phase)
	require.NotNil(t, stored.ActiveServer)
	// The lookup already runs under the writer lock, so the other connection
	// could not commit behind it.
	require.ErrorContains(t, competingErr, "database is locked")
	require.NoError(t, competingWrite(competing.DB(), "after"), "the writer lock must be released when the operation is recorded")
}

// Of two operations on one server that overlap, one is recorded and the other
// is not, whichever of them reaches the journal first.
func TestBeginServerOperationRecordsOneOfTwoOverlappingOperations(t *testing.T) {
	ctx := context.Background()

	t.Run("the other arrives during the lookup", func(t *testing.T) {
		store, competing := openOperationStores(t)
		// The competing connection does not wait, so here the other operation
		// is turned away by the writer lock. Sent again, it is refused.
		otherErr := errors.New("the other operation never arrived")
		fired := afterOperationRead(t, store, true, func(*gorm.DB) { _, _, otherErr = beginBackup(ctx, competing) })

		first, _, err := beginRestore(ctx, store)
		require.True(t, fired.Load(), "the other operation must arrive inside the transaction")
		require.NoError(t, err)
		require.ErrorContains(t, otherErr, "database is locked")

		_, _, err = beginBackup(ctx, competing)
		require.ErrorIs(t, err, ErrActiveOperation)
		active, err := store.ListActiveServerOperations(ctx)
		require.NoError(t, err)
		require.Len(t, active, 2)
		require.Equal(t, first.ID, active[1].ID)
	})

	t.Run("the other is recorded first", func(t *testing.T) {
		store, competing := openOperationStores(t)
		var other *ServerOperation
		var otherErr error
		fired := afterOperationRead(t, store, false, func(*gorm.DB) { other, _, otherErr = beginBackup(ctx, competing) })

		_, _, err := beginRestore(ctx, store)
		require.True(t, fired.Load())
		require.NoError(t, otherErr)
		require.ErrorIs(t, err, ErrActiveOperation)

		active, listErr := store.ListActiveServerOperations(ctx)
		require.NoError(t, listErr)
		require.Len(t, active, 2)
		require.Equal(t, other.ID, active[1].ID)
	})
}

// The same request sent twice at once is one operation: the second sender
// gets the recorded row back, and the row is left as it was.
func TestBeginServerOperationReusesARequestRecordedWhileItBegins(t *testing.T) {
	ctx := context.Background()
	store, competing := openOperationStores(t)

	recordedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var other *ServerOperation
	var otherErr error
	fired := afterOperationRead(t, store, false, func(*gorm.DB) {
		if other, _, otherErr = beginRestore(ctx, competing); otherErr == nil {
			otherErr = competing.DB().Exec("UPDATE server_operations SET updated_at = ? WHERE id = ?", recordedAt, other.ID).Error
		}
	})

	op, reused, err := beginRestore(ctx, store)
	require.True(t, fired.Load())
	require.NoError(t, otherErr)
	require.NoError(t, err)
	require.True(t, reused)
	require.Equal(t, other.ID, op.ID)

	stored, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.True(t, stored.UpdatedAt.Equal(recordedAt), "updated_at = %s, want %s", stored.UpdatedAt, recordedAt)
}

// A write that another connection has in progress when a new operation
// begins does not fail the operation. The test cannot see whether the
// operation waited for the lock or found it free; without the lock taken
// first it fails at its insert while the write is still held.
func TestBeginServerOperationIsNotFailedByAWriteInProgress(t *testing.T) {
	ctx := context.Background()
	store, competing := openOperationStores(t)

	held := competing.DB().Begin()
	require.NoError(t, held.Error)
	finished := false
	t.Cleanup(func() {
		if !finished {
			_ = held.Rollback().Error
		}
	})
	require.NoError(t, competingWrite(held, "held"))

	// The held write is committed when the operation reaches the first write
	// of its transaction, which is where it asks for the writer lock.
	var armed atomic.Bool
	armed.Store(true)
	asking := make(chan struct{})
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register("test:before_operation_write", func(*gorm.DB) {
		if armed.CompareAndSwap(true, false) {
			close(asking)
		}
	}))
	result := make(chan error, 1)
	go func() {
		_, _, err := beginRestore(ctx, store)
		result <- err
	}()

	select {
	case <-asking:
	case err := <-result:
		t.Fatalf("BeginServerOperation failed while the write was in progress: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("BeginServerOperation neither asked for the writer lock nor returned")
	}
	finished = true
	require.NoError(t, held.Commit().Error)
	require.NoError(t, <-result)
}

// A repeat of a recorded request only reads, so it is answered while another
// connection holds the writer lock.
func TestBeginServerOperationAnswersARepeatWhileAWriteIsInProgress(t *testing.T) {
	ctx := context.Background()
	store, competing := openOperationStores(t)
	op, _, err := beginRestore(ctx, store)
	require.NoError(t, err)

	held := competing.DB().Begin()
	require.NoError(t, held.Error)
	t.Cleanup(func() { _ = held.Rollback().Error })
	require.NoError(t, competingWrite(held, "held"))

	again, reused, err := beginRestore(ctx, store)
	require.NoError(t, err)
	require.True(t, reused)
	require.Equal(t, op.ID, again.ID)

	_, _, err = store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "restore", "digest-changed")
	require.ErrorContains(t, err, "idempotency key conflicts")
}

// A journal that cannot be read is not taken for a request that is new.
func TestBeginServerOperationReturnsAJournalReadError(t *testing.T) {
	ctx := context.Background()
	store, _ := openOperationStores(t)
	unreadable := errors.New("journal unreadable")
	fired := afterOperationRead(t, store, false, func(read *gorm.DB) { _ = read.AddError(unreadable) })

	op, reused, err := beginRestore(ctx, store)
	require.True(t, fired.Load())
	require.ErrorIs(t, err, unreadable)
	require.False(t, reused)
	require.Empty(t, op.ID)
	require.NoError(t, store.AssertNoServerOperation(ctx, "srv-1"))
}
