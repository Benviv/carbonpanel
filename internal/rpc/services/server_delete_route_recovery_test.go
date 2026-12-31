// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/internal/reconciler"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
)

func TestProxyStartupDoesNotRepublishAnUnfinishedServerDelete(t *testing.T) {
	ctx := context.Background()
	fixture := newRunningMigrationFixture(t)
	svc, store := fixture.svc, fixture.store
	server, err := store.GetServer(ctx, "server-1")
	require.NoError(t, err)

	listener := &db.ProxyListener{ID: "recovery-listener", Name: "Recovery", Port: 25570, Enabled: true}
	require.NoError(t, store.CreateProxyListener(ctx, listener))
	server.ProxyHostname, server.ProxyListenerID = "deleting.fixture.test", listener.ID
	require.NoError(t, store.UpdateServer(ctx, server))
	holdPortLease(t, svc, server)

	siblingPath := filepath.Join(t.TempDir(), "sibling")
	siblingWorld := writeServerMarker(t, siblingPath)
	sibling := &db.Server{
		ID: "sibling", Name: "Sibling", NodeID: server.NodeID, Port: 25593,
		DataPath: siblingPath, Status: db.StatusRunning, ContainerID: "sibling-container",
		ProxyHostname: "sibling.fixture.test", ProxyListenerID: listener.ID,
	}
	require.NoError(t, store.CreateServer(ctx, sibling))

	cfg := &config.Config{Proxy: config.ProxyConfig{Enabled: true, BindHost: "127.0.0.1"}}
	startProxy := func() *proxy.Manager {
		t.Helper()
		manager := proxy.NewManagerWithListeners(store, cfg, svc.log, proxy.ListenerFactory{
			TCP: func(network, address string) (net.Listener, error) {
				host, _, err := net.SplitHostPort(address)
				require.NoError(t, err)
				require.Equal(t, "127.0.0.1", host)
				return net.Listen(network, "127.0.0.1:0")
			},
		}, svc.docker.GetDockerClient())
		t.Cleanup(func() { _ = manager.Stop() })
		require.NoError(t, manager.Start())
		svc.proxy = manager
		return manager
	}
	assertRoutes := func(manager *proxy.Manager, targetPresent bool) {
		t.Helper()
		routes := manager.GetRoutes()
		if targetPresent {
			require.Contains(t, routes, server.ProxyHostname)
			require.Equal(t, server.ID, routes[server.ProxyHostname].ServerID)
		} else {
			require.NotContains(t, routes, server.ProxyHostname)
		}
		require.Contains(t, routes, sibling.ProxyHostname)
		require.Equal(t, sibling.ID, routes[sibling.ProxyHostname].ServerID)
	}

	initial := startProxy()
	assertRoutes(initial, true)
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER d53_refuse_row_delete
        BEFORE DELETE ON servers WHEN OLD.id = 'server-1'
        BEGIN SELECT RAISE(ABORT, 'fixture refuses only the target row'); END`).Error)
	request := connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})
	_, err = svc.DeleteServer(ctx, request)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	require.True(t, fixture.source.has("DELETE /containers/old-1"))
	require.NoDirExists(t, fixture.worldA)
	require.Equal(t, 1, portLeaseCount(t, svc, server.ID))
	disposition, err := store.LatestServerDisposition(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, disposition)
	require.Equal(t, db.DispositionDataSettled, disposition.Phase)
	require.True(t, disposition.WorldRemoved)
	assertRoutes(initial, false)
	require.NoError(t, initial.Stop())

	freshWorld := writeServerMarker(t, fixture.worldA)
	fixture.source.mu.Lock()
	daemonCalls := len(fixture.source.calls)
	fixture.source.mu.Unlock()

	restarted := startProxy()
	// The SQLite trigger still refuses the row delete. No stale route may
	// appear before recovery runs or remain after it fails again.
	assertRoutes(restarted, false)
	finished, err := svc.ResumeUnsettledDispositions(ctx)
	require.NoError(t, err)
	require.Zero(t, finished)
	assertRoutes(restarted, false)
	require.Equal(t, 1, portLeaseCount(t, svc, server.ID))
	_, err = store.GetServer(ctx, server.ID)
	require.NoError(t, err)

	operations, err := store.ListRecentServerOperations(ctx, server.ID, 1)
	require.NoError(t, err)
	require.Len(t, operations, 1)
	require.Equal(t, "delete", operations[0].Kind)
	require.Equal(t, db.ServerOperationFailed, operations[0].Phase)
	require.NoError(t, store.AssertNoServerOperation(ctx, server.ID))

	// The reconciliation sweep starts after RPC resumption. A missing
	// container on the surviving running row must not cause a recreation.
	node := &missingDeleteRecoveryContainer{}
	engine := reconciler.New(store, node, restarted, nil, nil, svc.log, reconciler.Config{})
	require.NoError(t, engine.ReconcileServer(ctx, server.ID))
	require.Zero(t, node.recreated, "reconciliation must not recreate a container already deleted")
	require.Zero(t, node.observed, "reconciliation must not resolve a container already deleted")
	assertRoutes(restarted, false)

	require.NoError(t, store.DB().Exec("DROP TRIGGER d53_refuse_row_delete").Error)
	finished, err = svc.ResumeUnsettledDispositions(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, finished)
	requireRowGone(t, svc, server.ID)
	require.Zero(t, portLeaseCount(t, svc, server.ID))
	settled, err := store.LatestServerDisposition(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, disposition.ID, settled.ID)
	require.Equal(t, db.DispositionSettled, settled.Phase)
	assertRoutes(restarted, false)
	require.FileExists(t, freshWorld)
	require.FileExists(t, siblingWorld)
	fixture.source.mu.Lock()
	actualCalls := len(fixture.source.calls)
	fixture.source.mu.Unlock()
	require.Equal(t, daemonCalls, actualCalls, "recovery must not call Docker again")
}

type missingDeleteRecoveryContainer struct {
	reconciler.Client
	observed  int
	recreated int
}

func (c *missingDeleteRecoveryContainer) GetClientStrict(string) (reconciler.Client, error) {
	return c, nil
}

func (c *missingDeleteRecoveryContainer) ResolveContainer(context.Context, string) (*container.Summary, error) {
	c.observed++
	return nil, docker.ErrContainerNotResolved
}

func (c *missingDeleteRecoveryContainer) RecreateContainer(context.Context, string, *db.Server, *db.ServerConfig) (*docker.RecreateContainerResult, error) {
	c.recreated++
	return &docker.RecreateContainerResult{NewContainerID: "recreated"}, nil
}

func (c *missingDeleteRecoveryContainer) StartContainer(context.Context, string) error { return nil }
