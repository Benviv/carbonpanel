// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The two moments of a migration in which these tests change something: before
// it holds the server's lifecycle transition, right after it read the target
// node, and while it runs, right after it read the server's config.
const (
	whileChecking = "nodes"
	whileRunning  = "server_configs"
)

// onFirstRead runs change once, right after the first read of a table.
func onFirstRead(t *testing.T, store *db.Store, table string, change func()) {
	t.Helper()
	done := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:change_after_read", func(tx *gorm.DB) {
		if done || tx.Statement.Table != table {
			return
		}
		done = true
		change()
	}))
	t.Cleanup(func() { require.True(t, done, "nothing was changed") })
}

func TestMigrateServerKeepsWhatWasSavedMeanwhile(t *testing.T) {
	for name, moment := range map[string]string{"while it checks": whileChecking, "while it runs": whileRunning} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newRunningMigrationFixture(t)
			onFirstRead(t, f.store, moment, func() {
				_, err := f.store.SetServerRuntime(ctx, "server-1", db.ServerRuntime{MCVersion: "1.21.4", ModLoader: db.ModLoaderFabric}, nil)
				require.NoError(t, err)
				require.NoError(t, f.store.UpdateServerFields(ctx, "server-1", map[string]any{"name": "Renamed", "auto_start": true}))
			})
			res, err := f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{Id: "server-1", TargetNodeId: "node-2", Force: boolPtr(true)}))
			require.NoError(t, err)

			got, err := f.store.GetServer(ctx, "server-1")
			require.NoError(t, err)
			require.Equal(t, "node-2", got.NodeID)
			require.Equal(t, "new-2", got.ContainerID)
			require.Equal(t, db.StatusRunning, got.Status)
			require.Equal(t, "1.21.4", got.MCVersion)
			require.Equal(t, db.ModLoaderFabric, got.ModLoader)
			require.Equal(t, "Renamed", got.Name)
			require.True(t, got.AutoStart)
			config, err := f.store.GetServerConfig(ctx, "server-1")
			require.NoError(t, err)
			require.Equal(t, "1.21.4", *config.Version)
			require.Equal(t, "1.21.4", res.Msg.Server.McVersion)
		})
	}
}

// A container that was replaced while the migration checked its target is the
// one to stop and to remove, not the one that was there before.
func TestMigrateServerUsesTheContainerThatIsThere(t *testing.T) {
	ctx := context.Background()
	f := newRunningMigrationFixture(t)
	require.NoError(t, f.store.UpdateServerContainerID(ctx, "server-1", "replaced"))
	onFirstRead(t, f.store, whileChecking, func() {
		require.NoError(t, f.store.UpdateServerContainerID(ctx, "server-1", "old-1"))
	})
	require.NoError(t, f.migrate(t))
	require.True(t, f.source.has("POST /containers/old-1/stop"), "the world was copied while the server ran")
	require.True(t, f.source.has("DELETE /containers/old-1"))
	got, err := f.store.GetServer(ctx, "server-1")
	require.NoError(t, err)
	require.Equal(t, "new-2", got.ContainerID)
}

// What the migration works with is read once nothing else can change it.
func TestMigrateServerReadsTheServerUnderItsTransition(t *testing.T) {
	f := newMigrationFixture(t)
	reads, held := 0, false
	require.NoError(t, f.store.DB().Callback().Query().After("gorm:query").Register("test:second_read", func(tx *gorm.DB) {
		if tx.Statement.Table != "servers" {
			return
		}
		if reads++; reads == 2 {
			transition, err := docker.TryBeginServerTransition("server-1")
			held = err != nil
			transition.Release()
		}
	}))
	_, err := f.svc.MigrateServer(context.Background(), connect.NewRequest(&v1.MigrateServerRequest{Id: "server-1", TargetNodeId: "node-2", Force: boolPtr(true)}))
	require.NoError(t, err)
	require.True(t, held, "the server was read again before the transition was held")
}

// A change that the target was not checked against ends the migration.
func TestMigrateServerRefusesWhatItDidNotCheck(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change map[string]any
		code   connect.Code
	}{
		{name: "another node", change: map[string]any{"node_id": "node-3"}, code: connect.CodeAborted},
		{name: "more memory", change: map[string]any{"memory": 8192}, code: connect.CodeAborted},
		{name: "deleted", code: connect.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMigrationFixture(t)
			var want *db.Server
			onFirstRead(t, f.store, whileChecking, func() {
				if tc.change == nil {
					require.NoError(t, f.store.DeleteServer(ctx, "server-1"))
					return
				}
				require.NoError(t, f.store.UpdateServerFields(ctx, "server-1", tc.change))
				var err error
				want, err = f.store.GetServer(ctx, "server-1")
				require.NoError(t, err)
			})
			_, err := f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{Id: "server-1", TargetNodeId: "node-2"}))
			require.Equal(t, tc.code, connect.CodeOf(err), "%v", err)
			require.Empty(t, f.worldFiles(t, f.worldB), "the world was copied")
			got, err := f.store.GetServer(ctx, "server-1")
			if tc.change == nil {
				require.ErrorIs(t, err, db.ErrServerNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
			transition, err := docker.TryBeginServerTransition("server-1")
			require.NoError(t, err, "the refusal kept the server's transition")
			transition.Release()
		})
	}
}

func TestMigrateServerDoesNotBringBackADeletedServer(t *testing.T) {
	ctx := context.Background()
	f := newRunningMigrationFixture(t)
	onFirstRead(t, f.store, whileRunning, func() { require.NoError(t, f.store.DeleteServer(ctx, "server-1")) })
	err := f.migrate(t)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%v", err)
	_, err = f.store.GetServer(ctx, "server-1")
	require.ErrorIs(t, err, db.ErrServerNotFound)
	require.True(t, f.target.has("DELETE /containers/new-2"), "the target container was left behind")
}

// refusingRouter refuses every route and records the hostname it was given.
type refusingRouter struct {
	serverRouter
	hostname string
	before   func()
}

func (r *refusingRouter) UpdateServerRoute(server *db.Server) error {
	r.hostname = server.ProxyHostname
	r.before()
	return errors.New("listener refused the route")
}

// TestMigrateServerRouteFailure covers the last step that can still fail after
// the server's row names the target.
func TestMigrateServerRouteFailure(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T, before func(f *runningMigrationFixture)) (*runningMigrationFixture, *refusingRouter) {
		t.Helper()
		f := newRunningMigrationFixture(t)
		require.NoError(t, f.store.UpdateServerFields(ctx, "server-1", map[string]any{"proxy_hostname": "old.example.com"}))
		require.NoError(t, f.store.ReplaceAdditionalPortLeases(ctx, "node-1", "server-1", []db.HostPort{{Port: 30100, Protocol: "udp"}}))
		router := &refusingRouter{before: func() { before(f) }}
		f.svc.proxy = router
		return f, router
	}
	requireOn := func(t *testing.T, f *runningMigrationFixture, nodeID, containerID string) *db.Server {
		t.Helper()
		got, err := f.store.GetServer(ctx, "server-1")
		require.NoError(t, err)
		require.Equal(t, nodeID, got.NodeID)
		require.Equal(t, containerID, got.ContainerID)
		leases, err := f.store.ListBackendPortLeases(ctx)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, nodeID, leases[0].NodeID)
		return got
	}

	t.Run("goes back and keeps what was saved meanwhile", func(t *testing.T) {
		f, router := start(t, func(f *runningMigrationFixture) {
			require.NoError(t, f.store.UpdateServerFields(ctx, "server-1", map[string]any{"name": "Renamed"}))
		})
		before, err := f.store.GetServer(ctx, "server-1")
		require.NoError(t, err)
		onFirstRead(t, f.store, whileRunning, func() {
			require.NoError(t, f.store.UpdateServerFields(ctx, "server-1", map[string]any{"proxy_hostname": "new.example.com"}))
		})
		require.ErrorContains(t, f.migrate(t), "route cutover failed; rolled back")
		require.Equal(t, "new.example.com", router.hostname, "the route was set from an older row")
		got := requireOn(t, f, "node-1", "old-1")
		require.Equal(t, "new.example.com", got.ProxyHostname)
		require.Equal(t, "Renamed", got.Name)
		require.Equal(t, before.LastStarted, got.LastStarted)
		require.True(t, f.target.has("DELETE /containers/new-2"))
		require.True(t, f.source.has("POST /containers/old-1/start"))
	})
}
