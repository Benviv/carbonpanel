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
	require.True(t, row.UpdatedAt.After(server.UpdatedAt))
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
