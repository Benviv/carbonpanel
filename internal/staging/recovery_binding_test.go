// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const recordedDaemon = "daemon-recorded"

type daemonID string

func (d daemonID) DaemonID(context.Context) (string, error) { return string(d), nil }

// observeThen answers, and runs then after the answer was given.
type observeThen struct {
	observed operation.Observed
	then     func()
}

func (o observeThen) Observe(context.Context, string, string) (operation.Observed, error) {
	if o.then != nil {
		o.then()
	}
	return o.observed, nil
}

// remotePublication is a staged publication that was left uncertain on a
// shared-storage node, for a server that had no container before.
type remotePublication struct {
	store   *storage.Store
	server  *storage.Server
	batchID string
	opID    string
}

// markedStorage is a new shared storage root that node-1 may use.
func markedStorage(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testmount.Mark(t, root, "node-1")
	return root
}

func newRemotePublication(t *testing.T) *remotePublication {
	t.Helper()
	ctx := context.Background()
	store, data := newStageStore(t)
	testmount.Mark(t, filepath.Dir(data), "node-1")
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "remote-publication", "")
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "node-1", Name: "node-1", Host: "tcp://first:2375", Enabled: true,
		StorageRoot: filepath.Dir(data), DaemonID: recordedDaemon,
	}))
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"node_id": "node-1"}))
	server.NodeID = "node-1"
	require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("publisher timed out"))
	}))
	ops, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.EqualValues(t, 1, ops[0].EndpointGeneration)
	require.Equal(t, recordedDaemon, ops[0].DaemonID)
	return &remotePublication{store: store, server: server, batchID: batchID, opID: ops[0].ID}
}

// editNode points the node at another machine with its own storage.
func (p *remotePublication) editNode(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	node, err := p.store.GetNode(ctx, "node-1")
	require.NoError(t, err)
	node.Host = "tcp://second:2375"
	node.StorageRoot = markedStorage(t)
	require.NoError(t, p.store.UpdateNode(ctx, node))
}

func (p *remotePublication) resolve(t *testing.T) {
	t.Helper()
	require.NoError(t, p.store.ResolveServerOperation(context.Background(), p.opID, "resolved by the operator"))
}

func (p *remotePublication) answer(generation int64, daemon string, containerID string) operation.Observed {
	return operation.Observed{
		Exists: containerID != "", Running: containerID != "", ContainerID: containerID,
		NodeID: "node-1", EndpointGeneration: generation, Daemon: daemonID(daemon),
	}
}

func (p *remotePublication) requireHeld(t *testing.T, held bool) {
	t.Helper()
	op, err := p.store.GetServerOperation(context.Background(), p.opID)
	require.NoError(t, err)
	require.Equal(t, held, op.ActiveServer != nil, "last error: %s", op.LastError)
}

// requireUntouched checks that nothing the publication wrote was undone or
// finished, so an operator can still decide.
func (p *remotePublication) requireUntouched(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	body, err := os.ReadFile(filepath.Join(p.server.DataPath, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	require.FileExists(t, filepath.Join(p.server.DataPath, ".carbon-panel", "undo", p.batchID, "manifest.json"))
	open, err := p.store.OpenUpdateBatch(ctx, p.server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	configs, err := p.store.ListStagedConfigChanges(ctx, p.server.ID, storage.StagedStatusApplied)
	require.NoError(t, err)
	require.Len(t, configs, 1)
	content, err := p.store.ListBatchContent(ctx, p.batchID)
	require.NoError(t, err)
	require.Len(t, content, 1)
	require.Equal(t, storage.StagedStatusStaged, content[0].Status)
	server, err := p.store.GetServer(ctx, p.server.ID)
	require.NoError(t, err)
	require.Empty(t, server.ContainerID)
}

// onOperation runs then once, when the store next reads (after it) or updates
// (before it) an operation row.
func onOperation(t *testing.T, store *storage.Store, update bool, then func()) {
	t.Helper()
	done := false
	run := func(tx *gorm.DB) {
		if !done && tx.Statement.Table == "server_operations" {
			done = true
			then()
		}
	}
	callbacks := store.DB().Callback()
	if update {
		require.NoError(t, callbacks.Update().Before("gorm:begin_transaction").Register("test:on_operation", run))
		return
	}
	require.NoError(t, callbacks.Query().After("gorm:query").Register("test:on_operation", run))
}

// An observation decides whether a staged publication is finished or undone, so
// it counts only for the daemon the publication was sent to, and only while the
// server is still bound to it.
func TestRecoverInterruptedPublicationNeedsTheRecordedDaemon(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observer func(t *testing.T, p *remotePublication) operation.Observer
		held     bool
	}{
		{
			name: "another daemon reports no container",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(2, "daemon-other", ""), then: func() { p.editNode(t) }}
			},
			held: true,
		},
		{
			name: "another daemon reports a container",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(2, "daemon-other", "replacement"), then: func() { p.editNode(t) }}
			},
			held: true,
		},
		{
			name: "the node is edited after its daemon reported no container",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(1, recordedDaemon, ""), then: func() { p.editNode(t) }}
			},
			held: true,
		},
		{
			name: "the node is edited after its daemon reported a container",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(1, recordedDaemon, "replacement"), then: func() { p.editNode(t) }}
			},
			held: true,
		},
		{
			name: "the node is edited before the undo opens its storage",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(1, recordedDaemon, ""), then: func() {
					onOperation(t, p.store, false, func() { p.editNode(t) })
				}}
			},
			held: true,
		},
		{
			name: "the daemon does not answer",
			observer: func(*testing.T, *remotePublication) operation.Observer {
				return fixedObserve{err: errors.New("node unreachable")}
			},
			held: true,
		},
		{
			name:     "nothing can observe it",
			observer: func(*testing.T, *remotePublication) operation.Observer { return nil },
			held:     true,
		},
		{
			name: "an operator resolves the operation while the daemon answers",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(1, recordedDaemon, ""), then: func() { p.resolve(t) }}
			},
			held: false,
		},
		{
			name: "an operator resolves the operation before the undo opens its storage",
			observer: func(t *testing.T, p *remotePublication) operation.Observer {
				return observeThen{observed: p.answer(1, recordedDaemon, ""), then: func() {
					onOperation(t, p.store, false, func() { p.resolve(t) })
				}}
			},
			held: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRemotePublication(t)
			summary, err := RecoverInterruptedPublications(context.Background(), p.store, tc.observer(t, p), nil)
			require.NoError(t, err)
			require.Equal(t, PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, summary)
			p.requireHeld(t, tc.held)
			p.requireUntouched(t)
		})
	}
}

// The binding is compared in the release itself. An edit after the batch was
// settled keeps the lock.
func TestRecoverInterruptedPublicationReleasesOnlyForTheCheckedBinding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		containerID string
		noBatch     bool
	}{
		{name: "undone"},
		{name: "completed", containerID: "replacement"},
		{name: "already settled", containerID: "replacement", noBatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newRemotePublication(t)
			if tc.noBatch {
				require.NoError(t, p.store.CloseUpdateBatch(ctx, p.batchID, storage.UpdateBatchApplied))
			}
			onOperation(t, p.store, true, func() { p.editNode(t) })
			summary, err := RecoverInterruptedPublications(ctx, p.store, observeThen{observed: p.answer(1, recordedDaemon, tc.containerID)}, nil)
			require.NoError(t, err)
			require.Equal(t, PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, summary)
			p.requireHeld(t, true)
		})
	}
}

// The same daemon at a new address still settles its publication.
func TestRecoverInterruptedPublicationAcceptsTheSameDaemonAtANewAddress(t *testing.T) {
	ctx := context.Background()
	p := newRemotePublication(t)
	observer := observeThen{observed: p.answer(2, recordedDaemon, ""), then: func() {
		node, err := p.store.GetNode(ctx, "node-1")
		require.NoError(t, err)
		node.Host = "tcp://renamed:2375"
		require.NoError(t, p.store.UpdateNode(ctx, node))
	}}
	summary, err := RecoverInterruptedPublications(ctx, p.store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, PublicationRecoverySummary{Scanned: 1, Retried: 1}, summary)
	requireCompensated(t, ctx, p.store, p.server, p.batchID)
}
