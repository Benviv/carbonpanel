// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
)

type recordingObserve struct {
	calls int
}

func (r *recordingObserve) Observe(context.Context, string, string) (operation.Observed, error) {
	r.calls++
	return operation.Observed{Exists: true, ContainerID: "container-1", Running: true}, nil
}

func newMovedNodeServer(t *testing.T, store *storage.Store, serverID, data, nodeID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: nodeID, Name: nodeID, Host: "tcp://" + nodeID + ":2375", Enabled: true,
	}))
	require.NoError(t, store.CreateServer(ctx, &storage.Server{
		ID: serverID, Name: serverID, DataPath: data, Status: storage.StatusRunning,
		NodeID: nodeID, ContainerID: "container-1",
	}))
}

// TestRecoverInterruptedPublicationRefusesMovedNode proves staged publication
// recovery observes only the node the publisher recorded. The observation is
// resolved through the server's current node, so a moved binding must hold the
// lock before any container identity can be accepted or compensated.
func TestRecoverInterruptedPublicationRefusesMovedNode(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	newMovedNodeServer(t, store, "srv-moved", data, "node-new")

	op, _, err := store.BeginServerOperation(ctx, "srv-moved", "node-old", "container-1", "request-apply", "apply-batch", "digest-apply")
	require.NoError(t, err)
	require.NoError(t, store.AdvanceServerOperation(ctx, op.ID, storage.ServerOperationPrepared, storage.ServerOperationExecuting, ""))

	observer := &recordingObserve{}
	summary, err := RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.NeedsReview)
	require.Zero(t, summary.Completed)
	require.Zero(t, summary.Retried)
	require.Zero(t, observer.calls, "a moved binding must not be observed through the new node")

	got, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ActiveServer, "the operation lock must stay held")
	require.Contains(t, got.LastError, "different node")
	require.Contains(t, got.LastError, "staged publication retained")
}

// TestRecoverInterruptedPublicationRefusesLegacyJournalOnRemoteNode covers a
// journal that predates recorded binding columns on a server since assigned to
// a remote node: it cannot be placed on that daemon, so staging must not
// complete it after operation recovery has already held it.
func TestRecoverInterruptedPublicationRefusesLegacyJournalOnRemoteNode(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	newMovedNodeServer(t, store, "srv-legacy-moved", data, "node-legacy-remote")

	serverID := "srv-legacy-moved"
	op := &storage.ServerOperation{
		ID: "legacy-apply-batch", ServerID: serverID, RequestKey: "request-legacy",
		Kind: "apply-batch", PayloadHash: "digest-legacy", Phase: storage.ServerOperationExecuting,
		ActiveServer: &serverID,
	}
	require.NoError(t, store.DB().Create(op).Error)

	observer := &recordingObserve{}
	summary, err := RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.NeedsReview)
	require.Zero(t, summary.Completed)
	require.Zero(t, observer.calls, "an unplaceable journal must not be observed through a remote node")

	got, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ActiveServer, "the operation lock must stay held")
	require.Contains(t, got.LastError, "no recorded binding")
}

// TestRecoverInterruptedDiscardRefusesMovedNode proves discard reconciliation
// does not release the lock or touch staged bytes through a node the operation
// was not recorded against.
func TestRecoverInterruptedDiscardRefusesMovedNode(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	newMovedNodeServer(t, store, "srv-discard-moved", data, "node-new-discard")

	op, _, err := store.BeginServerOperation(ctx, "srv-discard-moved", "node-old", "container-1", "request-discard", operation.KindDiscardBatch, "unrecorded-target")
	require.NoError(t, err)
	require.NoError(t, store.AdvanceServerOperation(ctx, op.ID, storage.ServerOperationPrepared, storage.ServerOperationExecuting, ""))

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.NeedsReview)
	require.Zero(t, summary.Reconciled)

	got, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ActiveServer, "the operation lock must stay held")
	require.True(t, strings.Contains(got.LastError, "different node"), "LastError = %q, want the node change", got.LastError)
}

// moveToCanonicalLocalNode assigns a server to a node row that is marked local
// and has its own ID, and clears the binding of its active journal. The result
// is a journal with no recorded node on a server that never left the
// controller's own daemon.
func moveToCanonicalLocalNode(t *testing.T, store *storage.Store, serverID string) {
	t.Helper()
	require.NoError(t, store.CreateNode(context.Background(), &storage.Node{
		ID: "node-canonical-local", Name: "canonical local", Host: "unix:///var/run/docker.sock", IsLocal: true, Enabled: true,
	}))
	require.NoError(t, store.DB().Model(&storage.Server{}).Where("id = ?", serverID).
		Update("node_id", "node-canonical-local").Error)
	cleared := store.DB().Model(&storage.ServerOperation{}).Where("active_server = ?", serverID).
		Updates(map[string]any{"node_id": "", "endpoint_generation": 0, "daemon_id": ""})
	require.NoError(t, cleared.Error)
	require.EqualValues(t, 1, cleared.RowsAffected)
}

// TestRecoverInterruptedPublicationUnboundJournalOnLocalNode proves a journal
// with no recorded node reaches the container identity checks when the server's
// node row is local.
func TestRecoverInterruptedPublicationUnboundJournalOnLocalNode(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "srv-unbound", "container-1")
	err := ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("docker request timed out before acceptance was observed"))
	})
	require.Error(t, err)
	moveToCanonicalLocalNode(t, store, server.ID)

	observer := &recordingObserve{}
	summary, err := RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, observer.calls)
	require.Equal(t, 1, summary.Retried)
	require.Zero(t, summary.NeedsReview)
	requireCompensated(t, ctx, store, server, batchID)
}

// TestRecoverInterruptedDiscardUnboundJournalOnLocalNode proves a discard with
// no recorded node is finished when the server's node row is local.
func TestRecoverInterruptedDiscardUnboundJournalOnLocalNode(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, _, batchID := seededPublicBatch(t, ctx, store, data, "srv-unbound-discard", "container-1")
	staged, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.Len(t, staged, 1)
	stagedFile := filepath.Join(data, filepath.FromSlash(staged[0].StagePath))
	require.FileExists(t, stagedFile)
	_, _, err = store.BeginServerOperation(ctx, server.ID, "", server.ContainerID, "discard-batch", operation.KindDiscardBatch, operation.DiscardBatchPayload(batchID))
	require.NoError(t, err)
	moveToCanonicalLocalNode(t, store, server.ID)

	summary, err := RecoverInterruptedDiscards(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Reconciled)
	require.Zero(t, summary.NeedsReview)

	discarded, err := store.GetStagedContent(ctx, staged[0].ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusDiscarded, discarded.Status)
	require.NoFileExists(t, stagedFile)
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active)
}

// TestRecoverInterruptedStagedOperationKeepsLockOnUnreadableNode proves neither
// staged recovery path goes ahead when the server's node row cannot be read.
func TestRecoverInterruptedStagedOperationKeepsLockOnUnreadableNode(t *testing.T) {
	for _, kind := range []string{"apply-batch", operation.KindDiscardBatch} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			store, data := newStageStore(t)
			server, _, batchID := seededPublicBatch(t, ctx, store, data, "srv-unreadable", "container-1")
			op, _, err := store.BeginServerOperation(ctx, server.ID, "", server.ContainerID, "request-1", kind, operation.DiscardBatchPayload(batchID))
			require.NoError(t, err)
			moveToCanonicalLocalNode(t, store, server.ID)
			require.NoError(t, store.DB().Migrator().DropTable(&storage.Node{}))

			observer := &recordingObserve{}
			publications, err := RecoverInterruptedPublications(ctx, store, observer, nil)
			require.NoError(t, err)
			discards, err := RecoverInterruptedDiscards(ctx, store, nil)
			require.NoError(t, err)
			require.Equal(t, 1, publications.NeedsReview+discards.NeedsReview)
			require.Zero(t, observer.calls)

			got, err := store.GetServerOperation(ctx, op.ID)
			require.NoError(t, err)
			require.NotNil(t, got.ActiveServer, "the operation lock must stay held")
			require.Contains(t, got.LastError, "could not be read")
			rows, err := store.ListBatchContent(ctx, batchID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, storage.StagedStatusStaged, rows[0].Status)
		})
	}
}
