// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// stagedDiscard is an interrupted discard of one staged file for a server on a
// shared-storage node.
type stagedDiscard struct {
	store  *storage.Store
	server *storage.Server
	row    *storage.StagedContentChange
	opID   string
}

func newStagedDiscard(t *testing.T, target func(row *storage.StagedContentChange) string) *stagedDiscard {
	t.Helper()
	ctx := context.Background()
	store, data := newStageStore(t)
	testmount.Mark(t, filepath.Dir(data), "node-1")
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "node-1", Name: "node-1", Host: "tcp://first:2375", Enabled: true, StorageRoot: filepath.Dir(data),
	}))
	d := &stagedDiscard{store: store, server: &storage.Server{
		ID: "discard-retry", Name: "discard-retry", DataPath: data, Status: storage.StatusStopped, NodeID: "node-1",
	}}
	require.NoError(t, store.CreateServer(ctx, d.server))
	d.row = d.stage(t, "row-1")
	d.opID = d.begin(t, "discard-1", target(d.row))
	return d
}

func wholeBatch(row *storage.StagedContentChange) string {
	return operation.DiscardBatchPayload(row.BatchID)
}

func oneItem(row *storage.StagedContentChange) string { return operation.DiscardItemPayload(row.ID) }

func (d *stagedDiscard) bytes(id string) string {
	return filepath.Join(d.server.DataPath, ".carbon-panel", "staged", id, "mod.jar")
}

func (d *stagedDiscard) stage(t *testing.T, id string) *storage.StagedContentChange {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(d.bytes(id)), 0o755))
	require.NoError(t, os.WriteFile(d.bytes(id), []byte("staged"), 0o644))
	_, err := d.store.AddStagedContent(context.Background(), &storage.StagedContentChange{
		ID: id, ServerID: d.server.ID, Kind: storage.StagedKindFile, Action: storage.StagedActionInstall,
		TargetPath: "mods/" + id + ".jar", StagePath: ".carbon-panel/staged/" + id + "/mod.jar", FileName: "mod.jar",
	})
	require.NoError(t, err)
	row, err := d.store.GetStagedContent(context.Background(), id)
	require.NoError(t, err)
	return row
}

func (d *stagedDiscard) begin(t *testing.T, request, payload string) string {
	t.Helper()
	ctx := context.Background()
	op, _, err := d.store.BeginServerOperation(ctx, d.server.ID, "node-1", "", request, operation.KindDiscardBatch, payload)
	require.NoError(t, err)
	require.NoError(t, d.store.AdvanceServerOperation(ctx, op.ID, op.Phase, storage.ServerOperationExecuting, ""))
	return op.ID
}

func (d *stagedDiscard) nodes(t *testing.T, readable bool) {
	t.Helper()
	from, to := "nodes", "nodes_away"
	if readable {
		from, to = to, from
	}
	require.NoError(t, d.store.DB().Exec("ALTER TABLE "+from+" RENAME TO "+to).Error)
}

func (d *stagedDiscard) editNode(t *testing.T, edit func(*storage.Node)) {
	t.Helper()
	node, err := d.store.GetNode(context.Background(), "node-1")
	require.NoError(t, err)
	edit(node)
	require.NoError(t, d.store.UpdateNode(context.Background(), node))
}

// release is what an operator does with the forced resolve on the command line.
func (d *stagedDiscard) release(t *testing.T) {
	t.Helper()
	require.NoError(t, d.store.ResolveServerOperation(context.Background(), d.opID, "released by the operator"))
}

func (d *stagedDiscard) pass() bool {
	return retryDiscard(context.Background(), d.store, nil, nil, d.opID)
}

func (d *stagedDiscard) operation(t *testing.T) *storage.ServerOperation {
	t.Helper()
	op, err := d.store.GetServerOperation(context.Background(), d.opID)
	require.NoError(t, err)
	return op
}

func (d *stagedDiscard) requireRow(t *testing.T, id string, status storage.StagedStatus) {
	t.Helper()
	row, err := d.store.GetStagedContent(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, status, row.Status)
}

func (d *stagedDiscard) requireFinished(t *testing.T) {
	t.Helper()
	op := d.operation(t)
	require.Nil(t, op.ActiveServer, "last error: %s", op.LastError)
	require.Equal(t, storage.ServerOperationComplete, op.Phase)
	d.requireRow(t, d.row.ID, storage.StagedStatusDiscarded)
	batch, err := d.store.GetUpdateBatch(context.Background(), d.row.BatchID)
	require.NoError(t, err)
	require.Equal(t, storage.UpdateBatchDiscarded, batch.Status)
	require.NoFileExists(t, d.bytes(d.row.ID))
}

// onQuery runs then once, after the nth read of table from now.
func onQuery(t *testing.T, store *storage.Store, table string, nth int, then func()) {
	t.Helper()
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:on_"+table, func(tx *gorm.DB) {
		if tx.Statement.Table != table {
			return
		}
		if nth--; nth == 0 {
			then()
		}
	}))
}

// The node row of an interrupted discard cannot be read at startup. Once it can,
// the discard is finished and the lock released, without a restart.
func TestInterruptedDiscardIsFinishedOnceItsNodeRowIsReadable(t *testing.T) {
	for name, target := range map[string]func(*storage.StagedContentChange) string{"batch": wholeBatch, "item": oneItem} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			d := newStagedDiscard(t, target)
			d.nodes(t, false)
			summary, err := RecoverInterruptedDiscards(ctx, d.store, nil)
			require.NoError(t, err)
			require.Equal(t, []string{d.opID}, summary.ReviewIDs)
			noted := d.operation(t)
			require.NotNil(t, noted.ActiveServer)
			require.Contains(t, noted.LastError, "could not be read")

			// A pass that proves nothing leaves the row as it is.
			require.True(t, d.pass())
			require.Equal(t, noted, d.operation(t))
			d.requireRow(t, d.row.ID, storage.StagedStatusStaged)

			d.nodes(t, true)
			RetryInterruptedDiscards(ctx, d.store, nil, nil, summary.ReviewIDs, 5*time.Millisecond)
			require.NoError(t, ctx.Err(), "the retry did not finish")
			d.requireFinished(t)
		})
	}
}

// The storage is away when the rows are discarded. The bytes are removed, and
// the lock released, by the pass that can reach it.
func TestInterruptedDiscardIsFinishedOnceItsStorageIsBack(t *testing.T) {
	for name, target := range map[string]func(*storage.StagedContentChange) string{"batch": wholeBatch, "item": oneItem} {
		t.Run(name, func(t *testing.T) {
			d := newStagedDiscard(t, target)
			d.editNode(t, func(node *storage.Node) { node.StorageRoot = "" })
			summary, err := RecoverInterruptedDiscards(context.Background(), d.store, nil)
			require.NoError(t, err)
			require.Equal(t, []string{d.opID}, summary.ReviewIDs)
			noted := d.operation(t)
			require.True(t, d.pass())
			require.Equal(t, noted, d.operation(t), "a pass that settles nothing leaves the operation as it is")
			d.requireRow(t, d.row.ID, storage.StagedStatusDiscarded)
			require.FileExists(t, d.bytes(d.row.ID))
			require.NotNil(t, d.operation(t).ActiveServer)

			d.editNode(t, func(node *storage.Node) { node.StorageRoot = filepath.Dir(d.server.DataPath) })
			require.False(t, d.pass())
			d.requireFinished(t)
		})
	}
}

// The retry runs while the panel is in use. An operator can release the lock on
// the command line, and work staged after that is not what the discard was for.
func TestRetryDiscardLeavesWorkStagedAfterARelease(t *testing.T) {
	for name, target := range map[string]func(*storage.StagedContentChange) string{"batch": wholeBatch, "item": oneItem} {
		t.Run(name+" released before the pass", func(t *testing.T) {
			d := newStagedDiscard(t, target)
			d.release(t)
			d.stage(t, "row-2")
			require.False(t, d.pass())
			d.requireRow(t, "row-1", storage.StagedStatusStaged)
			d.requireRow(t, "row-2", storage.StagedStatusStaged)
		})
		t.Run(name+" released during the pass", func(t *testing.T) {
			d := newStagedDiscard(t, target)
			onQuery(t, d.store, "servers", 2, func() {
				d.release(t)
				d.stage(t, "row-2")
			})
			require.True(t, d.pass())
			d.requireRow(t, "row-1", storage.StagedStatusStaged)
			d.requireRow(t, "row-2", storage.StagedStatusStaged)
			require.FileExists(t, d.bytes("row-1"))
			require.FileExists(t, d.bytes("row-2"))
			require.False(t, d.pass())
			require.Equal(t, storage.ServerOperationRecovered, d.operation(t).Phase)
		})
	}
}

// A discard that a request began after startup is not in the list.
func TestRetryDiscardLeavesALiveDiscardAlone(t *testing.T) {
	d := newStagedDiscard(t, wholeBatch)
	d.release(t)
	live := d.begin(t, "discard-2", wholeBatch(d.row))
	RetryInterruptedDiscards(context.Background(), d.store, nil, nil, []string{d.opID}, time.Millisecond)
	op, err := d.store.GetServerOperation(context.Background(), live)
	require.NoError(t, err)
	require.NotNil(t, op.ActiveServer)
	d.requireRow(t, d.row.ID, storage.StagedStatusStaged)
}

func TestRetryDiscardStopsWhenTheNodeMoved(t *testing.T) {
	move := func(t *testing.T, d *stagedDiscard) {
		d.editNode(t, func(node *storage.Node) {
			node.Host, node.StorageRoot = "tcp://second:2375", markedStorage(t)
		})
	}
	t.Run("before the pass", func(t *testing.T) {
		d := newStagedDiscard(t, wholeBatch)
		move(t, d)
		summary, err := RecoverInterruptedDiscards(context.Background(), d.store, nil)
		require.NoError(t, err)
		require.Empty(t, summary.ReviewIDs, "no later pass can finish it")
		require.False(t, d.pass())
		d.requireRow(t, d.row.ID, storage.StagedStatusStaged)
		require.NotNil(t, d.operation(t).ActiveServer)
	})
	t.Run("before its storage is opened", func(t *testing.T) {
		d := newStagedDiscard(t, wholeBatch)
		onQuery(t, d.store, "servers", 2, func() { move(t, d) })
		require.False(t, d.pass())
		op := d.operation(t)
		require.NotNil(t, op.ActiveServer, "the bytes are still on the recorded node")
		require.Contains(t, op.LastError, "no longer matches the recorded node binding")
		require.FileExists(t, d.bytes(d.row.ID))
	})
}

// An operation that could not be read is not one that was released.
func TestRetryDiscardKeepsAnOperationItCouldNotRead(t *testing.T) {
	d := newStagedDiscard(t, wholeBatch)
	require.NoError(t, d.store.DB().Exec("ALTER TABLE server_operations RENAME TO operations_away").Error)
	require.True(t, d.pass())
	require.NoError(t, d.store.DB().Exec("ALTER TABLE operations_away RENAME TO server_operations").Error)
	require.False(t, d.pass())
	d.requireFinished(t)
}

// The rows and bytes are gone, but the release was not written.
func TestInterruptedDiscardIsReleasedByALaterPass(t *testing.T) {
	d := newStagedDiscard(t, wholeBatch)
	require.NoError(t, d.store.DB().Exec("CREATE TRIGGER refuse BEFORE UPDATE ON server_operations WHEN NEW.phase = 'complete' BEGIN SELECT RAISE(ABORT, 'refused'); END").Error)
	summary, err := RecoverInterruptedDiscards(context.Background(), d.store, nil)
	require.NoError(t, err)
	require.Equal(t, []string{d.opID}, summary.ReviewIDs)
	require.True(t, d.pass())
	require.NotNil(t, d.operation(t).ActiveServer)
	require.NoError(t, d.store.DB().Exec("DROP TRIGGER refuse").Error)
	require.False(t, d.pass())
	d.requireFinished(t)
}

func TestRetryInterruptedDiscardsStopsWithThePanel(t *testing.T) {
	d := newStagedDiscard(t, wholeBatch)
	d.nodes(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RetryInterruptedDiscards(ctx, d.store, nil, nil, []string{d.opID}, time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the retry outlived its context")
	}
	require.NotNil(t, d.operation(t).ActiveServer)
}
