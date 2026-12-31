// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newMoveStore holds a server on node-a that leases a pair of ports there, and
// an empty node-b.
func newMoveStore(t *testing.T) (*Store, *Server) {
	t.Helper()
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range []string{"node-a", "node-b"} {
		require.NoError(t, store.CreateNode(ctx, &Node{ID: id, Name: id, Host: "tcp://" + id + ":2375"}))
	}
	server := &Server{ID: "srv", Name: "before", NodeID: "node-a", ContainerID: "old", Status: StatusError,
		StatusReason: "crashed", MCVersion: "1.21.1", ModLoader: ModLoaderPaper, DataPath: "/srv/srv"}
	port, _, err := store.ReserveBackendPortPair(ctx, server.NodeID, server.ID, nil)
	require.NoError(t, err)
	server.Port = port
	require.NoError(t, store.CreateServer(ctx, server))
	return store, server
}

func requireLeasesOn(t *testing.T, store *Store, nodeID string) {
	t.Helper()
	leases, err := store.ListBackendPortLeases(context.Background())
	require.NoError(t, err)
	require.Len(t, leases, 2)
	for _, lease := range leases {
		require.Equal(t, nodeID, lease.NodeID)
	}
}

func TestMoveServerToNodeWritesOnlyWhatAMoveChanges(t *testing.T) {
	ctx := context.Background()
	store, server := newMoveStore(t)
	// Saved after the caller read the row. The config row is behind it.
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{
		"name": "after", "mc_version": "1.21.4", "status_reason": "stopped for the move",
	}))

	// Two writes can fall on one tick of the clock, so the row is made older.
	saved := time.Now().Add(-time.Hour)
	require.NoError(t, store.DB().Model(&Server{}).Where("id = ?", server.ID).UpdateColumn("updated_at", saved).Error)

	started := time.Now().UTC().Truncate(time.Second)
	moved := *server
	moved.NodeID, moved.ContainerID, moved.Status, moved.StatusReason, moved.LastStarted = "node-b", "", StatusRunning, "", &started
	got, err := store.MoveServerToNode(ctx, &moved)
	require.NoError(t, err)

	row, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, row, got, "the row that was committed is returned")
	require.Equal(t, "node-b", row.NodeID)
	require.Empty(t, row.ContainerID)
	require.Equal(t, StatusRunning, row.Status)
	require.Empty(t, row.StatusReason)
	require.True(t, started.Equal(*row.LastStarted))
	require.Equal(t, "after", row.Name)
	require.Equal(t, "1.21.4", row.MCVersion)
	require.True(t, row.UpdatedAt.After(saved))
	config, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.21.4", *config.Version)
	requireLeasesOn(t, store, "node-b")
}

func TestMoveServerToNodeRefusesAsAWhole(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		before  func(t *testing.T, store *Store)
		wantErr error
	}{
		{name: "the node was deleted", wantErr: ErrNodeNotFound, before: func(t *testing.T, store *Store) {
			require.NoError(t, store.DeleteNode(ctx, "node-b"))
		}},
		{name: "the node has another server on the port", wantErr: ErrPortLeaseHeld, before: func(t *testing.T, store *Store) {
			_, _, err := store.ReserveBackendPortPair(ctx, "node-b", "other", nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.ReleaseBackendPorts(ctx, "other")) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, server := newMoveStore(t)
			tc.before(t, store)
			want, err := store.GetServer(ctx, server.ID)
			require.NoError(t, err)

			moved := *server
			moved.NodeID, moved.ContainerID = "node-b", "new"
			_, err = store.MoveServerToNode(ctx, &moved)
			require.ErrorIs(t, err, tc.wantErr)

			row, err := store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, want, row)
			var leases int64
			require.NoError(t, store.DB().Model(&BackendPortLease{}).
				Where("server_id = ? AND node_id = ?", server.ID, "node-a").Count(&leases).Error)
			require.EqualValues(t, 2, leases)
		})
	}

	t.Run("the save fails", func(t *testing.T) {
		store, server := newMoveStore(t)
		require.NoError(t, store.DB().Exec(`CREATE TRIGGER fail_save BEFORE UPDATE ON servers
			BEGIN SELECT RAISE(ABORT, 'injected failure'); END`).Error)
		server.NodeID = "node-b"
		_, err := store.MoveServerToNode(ctx, server)
		require.ErrorContains(t, err, "injected failure")
		requireLeasesOn(t, store, "node-a")
	})

	t.Run("the server was deleted", func(t *testing.T) {
		store, server := newMoveStore(t)
		require.NoError(t, store.DeleteServer(ctx, server.ID))
		server.NodeID = "node-b"
		_, err := store.MoveServerToNode(ctx, server)
		require.ErrorIs(t, err, ErrServerNotFound)
		_, err = store.GetServer(ctx, server.ID)
		require.ErrorIs(t, err, ErrServerNotFound, "the move brought the server back")
	})
}

// An installation from before nodes existed names its own daemon by an alias
// and can have no row for it. A migration from there has to be able to go back.
func TestMoveServerToNodeAcceptsALocalAliasWithoutARow(t *testing.T) {
	ctx := context.Background()
	store, server := newMoveStore(t)
	server.NodeID = "default"
	got, err := store.MoveServerToNode(ctx, server)
	require.NoError(t, err)
	require.Equal(t, "default", got.NodeID)
	requireLeasesOn(t, store, "default")
}

// TestDeleteNodeRefusesWhatArrivesLate puts a server or a module on a node in
// the last moment before its row is deleted.
func TestDeleteNodeRefusesWhatArrivesLate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		arrive  func(store *Store, server *Server) error
		leave   func(store *Store) error
		wantErr string
	}{
		{name: "server", wantErr: "cannot delete node with 1 active servers", arrive: func(store *Store, server *Server) error {
			return store.UpdateServerFields(ctx, server.ID, map[string]any{"node_id": "node-b"})
		}},
		{name: "module", wantErr: "cannot delete node with 1 active modules", arrive: func(store *Store, server *Server) error {
			return store.DB().Create(&Module{ID: "mod", Name: "map", ServerID: server.ID, TemplateID: "tpl", NodeID: "node-b"}).Error
		}},
		{name: "server that leaves again", wantErr: "try again", arrive: func(store *Store, server *Server) error {
			return store.UpdateServerFields(ctx, server.ID, map[string]any{"node_id": "node-b"})
		}, leave: func(store *Store) error {
			return store.UpdateServerFields(ctx, "srv", map[string]any{"node_id": "node-a"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, server := newMoveStore(t)
			deletes := store.DB().Callback().Delete()
			require.NoError(t, deletes.Before("gorm:begin_transaction").Register("test:arrive", func(tx *gorm.DB) {
				if tx.Statement.Table == "nodes" {
					require.NoError(t, tc.arrive(store, server))
				}
			}))
			require.NoError(t, deletes.After("gorm:commit_or_rollback_transaction").Register("test:leave", func(tx *gorm.DB) {
				if tc.leave != nil && tx.Statement.Table == "nodes" {
					require.NoError(t, tc.leave(store))
				}
			}))
			require.ErrorContains(t, store.DeleteNode(ctx, "node-b"), tc.wantErr)
			_, err := store.GetNode(ctx, "node-b")
			require.NoError(t, err, "the node is gone")
		})
	}
}

// A row from a release without the is_local column holds NULL there.
func TestDeleteNodeAcceptsAnOlderRow(t *testing.T) {
	ctx := context.Background()
	store, _ := newMoveStore(t)
	require.NoError(t, store.DB().Exec("UPDATE nodes SET is_local = NULL WHERE id = 'node-b'").Error)
	require.NoError(t, store.DeleteNode(ctx, "node-b"))
	_, err := store.GetNode(ctx, "node-b")
	require.ErrorIs(t, err, ErrNodeNotFound)
}

func TestDeleteNodeReportsAFailedDelete(t *testing.T) {
	ctx := context.Background()
	store, _ := newMoveStore(t)
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON nodes
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`).Error)
	require.ErrorContains(t, store.DeleteNode(ctx, "node-b"), "injected failure")
}
