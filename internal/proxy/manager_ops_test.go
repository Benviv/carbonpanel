// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package proxy

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func newManagerUnitTest(t *testing.T, cfg config.ProxyConfig) (*Manager, *storage.Store) {
	t.Helper()

	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:           fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName),
			AutoMigrate:    true,
			MaxConnections: 5,
		},
	})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	m := &Manager{
		proxies: make(map[int]Proxier),
		store:   store,
		config:  &cfg,
		logger:  logger.New(),
	}
	return m, store
}

func TestManagerInitializesDirectKnocksWithUnfinishedDeletes(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Proxy: config.ProxyConfig{BindHost: "127.0.0.1"}}
	_, store := newManagerUnitTest(t, cfg.Proxy)
	cases := []struct {
		id      string
		mode    string
		phase   string
		listens bool
	}{
		{id: "ordinary", listens: true},
		{id: "pending-delete", mode: storage.DispositionDelete, phase: storage.DispositionPending, listens: true},
		{id: "data-settled-delete", mode: storage.DispositionDelete, phase: storage.DispositionDataSettled},
		{id: "data-settled-keep", mode: storage.DispositionKeepData, phase: storage.DispositionDataSettled},
		{id: "data-settled-detach", mode: storage.DispositionDetach, phase: storage.DispositionDataSettled, listens: true},
		{id: "finalized-delete", mode: storage.DispositionDelete, phase: storage.DispositionSettled, listens: true},
	}
	for i, tc := range cases {
		require.NoError(t, store.CreateServer(ctx, &storage.Server{
			ID: tc.id, Name: tc.id, Port: 25570 + i, DataPath: t.TempDir(), Status: storage.StatusDeepSleep,
		}))
		if tc.mode != "" {
			row, err := store.BeginServerDisposition(ctx, &storage.ServerDisposition{ServerID: tc.id, Mode: tc.mode})
			require.NoError(t, err)
			require.NoError(t, store.SetServerDispositionPhase(ctx, row.ID, tc.phase))
		}
		removed, err := store.HasDataSettledServerRemoval(ctx, tc.id)
		require.NoError(t, err)
		require.Equal(t, !tc.listens, removed, tc.id)
	}

	manager := NewManagerWithListeners(store, cfg, logger.New(), ListenerFactory{
		TCP: func(network, address string) (net.Listener, error) {
			host, _, err := net.SplitHostPort(address)
			require.NoError(t, err)
			require.Equal(t, "127.0.0.1", host)
			return net.Listen(network, "127.0.0.1:0")
		},
	})
	t.Cleanup(func() { _ = manager.Stop() })
	assertKnocks := func() {
		t.Helper()
		for _, tc := range cases {
			require.Equal(t, tc.listens, manager.GetDirectKnockManager().HasKnock(tc.id), tc.id)
		}
	}

	require.NoError(t, manager.Start())
	assertKnocks()
	require.NoError(t, manager.Stop())
	manager.InitDirectKnocks()
	assertKnocks()
}

func TestManager_HandlersAndRunning(t *testing.T) {
	m, _ := newManagerUnitTest(t, config.ProxyConfig{})

	if m.IsRunning() {
		t.Error("running with no proxies")
	}
	called := 0
	m.SetWakeHandler(func(_ context.Context, _ string) error { called++; return nil })
	m.SetActivityHandler(func(_ string) { called++ })
	m.SetSleepWakeHandler(func(_ context.Context, _ string) error { called++; return nil })
	_ = called
	if m.wakeHandler == nil || m.activityHandler == nil || m.sleepWakeHandler == nil {
		t.Error("handlers not installed")
	}
}

func TestManager_GenerateHostname(t *testing.T) {
	m, _ := newManagerUnitTest(t, config.ProxyConfig{BaseURL: "mc.example.com"})

	if got := m.generateHostname(&storage.Server{ProxyHostname: "custom.example.com"}); got != "custom.example.com" {
		t.Errorf("custom = %q", got)
	}
	if got := m.generateHostname(&storage.Server{ID: "abc", Name: "My Survival"}); got != "my-survival.mc.example.com" {
		t.Errorf("pattern = %q", got)
	}

	m.config.BaseURL = ""
	if got := m.generateHostname(&storage.Server{ID: "abc"}); got != "server-abc.minecraft.mc" {
		t.Errorf("fallback = %q", got)
	}
}

func TestManager_RemoveRouteByHostnameGuards(t *testing.T) {
	m, _ := newManagerUnitTest(t, config.ProxyConfig{})

	// No proxies / disabled / empty hostname are all safe no-ops.
	if err := m.RemoveRouteByHostname("x.example.com", ""); err != nil {
		t.Errorf("no proxies: %v", err)
	}
	m.config.Enabled = true
	if err := m.RemoveRouteByHostname("", ""); err != nil {
		t.Errorf("empty hostname: %v", err)
	}
	if err := m.RemoveRouteByHostname("x.example.com", "no-such-listener"); err != nil {
		t.Errorf("unknown listener: %v", err)
	}
	if routes := m.GetRoutes(); len(routes) != 0 {
		t.Errorf("routes = %v", routes)
	}
}

func TestManager_AllocateProxyPort(t *testing.T) {
	cfg := config.ProxyConfig{PortRangeMin: 40000, PortRangeMax: 40001}
	m, store := newManagerUnitTest(t, cfg)

	if err := store.DB().Create(&storage.Server{ID: "srv-1", Name: "s1", DataPath: t.TempDir(), ProxyPort: 40000}).Error; err != nil {
		t.Fatalf("failed to insert server: %v", err)
	}

	port, err := m.AllocateProxyPort("srv-2")
	if err != nil || port != 40001 {
		t.Errorf("allocate = %d, %v; want 40001", port, err)
	}
	// Own port does not block self: re-allocation returns the same port.
	port, err = m.AllocateProxyPort("srv-1")
	if err != nil || port != 40000 {
		t.Errorf("self allocate = %d, %v; want 40000", port, err)
	}

	if err := store.DB().Create(&storage.Server{ID: "srv-2", Name: "s2", DataPath: t.TempDir(), ProxyPort: 40001}).Error; err != nil {
		t.Fatalf("failed to insert server: %v", err)
	}
	if _, err := m.AllocateProxyPort("srv-3"); err == nil {
		t.Error("exhausted range allocated without error")
	}
}

type testRouteProxier struct {
	routes map[string]*Route
}

func (f *testRouteProxier) Start() error { return nil }
func (f *testRouteProxier) Stop() error  { return nil }
func (f *testRouteProxier) AddRoute(serverID, hostname, backendHost string, backendPort int) {
	f.routes[hostname] = &Route{ServerID: serverID, Hostname: hostname, BackendHost: backendHost, BackendPort: backendPort}
}
func (f *testRouteProxier) RemoveRoute(hostname string) {
	delete(f.routes, hostname)
}
func (f *testRouteProxier) UpdateRoute(hostname, backendHost string, backendPort int) {
	if r, ok := f.routes[hostname]; ok {
		r.BackendHost = backendHost
		r.BackendPort = backendPort
	}
}
func (f *testRouteProxier) SetRouteHibernated(hostname string, hibernated bool) {}
func (f *testRouteProxier) SetRouteDown(hostname string, down bool)             {}
func (f *testRouteProxier) GetRoutes() map[string]*Route                        { return f.routes }
func (f *testRouteProxier) IsRunning() bool                                     { return true }

func TestManager_UpdateServerRoute_StatusErrorRemovesRoute(t *testing.T) {
	cfg := config.ProxyConfig{Enabled: true}
	m, store := newManagerUnitTest(t, cfg)
	m.serverHostnames = make(map[string]string)

	listener := &storage.ProxyListener{
		ID:      "plist-1",
		Port:    25565,
		Enabled: true,
	}
	if err := store.CreateProxyListener(context.Background(), listener); err != nil {
		t.Fatalf("failed to create listener: %v", err)
	}

	fake := &testRouteProxier{routes: make(map[string]*Route)}
	m.proxies[25565] = fake

	// Pre-populate route
	hostname := "crash.mc.example.com"
	fake.AddRoute("srv-crash", hostname, "172.20.0.10", 25565)
	if len(fake.GetRoutes()) != 1 {
		t.Fatalf("expected 1 route, got %d", len(fake.GetRoutes()))
	}

	server := &storage.Server{
		ID:              "srv-crash",
		Name:            "CrashServer",
		ProxyHostname:   hostname,
		ProxyListenerID: listener.ID,
		Status:          storage.StatusError,
	}
	if err := store.CreateServer(context.Background(), server); err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	if err := m.UpdateServerRoute(server); err != nil {
		t.Fatalf("UpdateServerRoute failed: %v", err)
	}

	if len(fake.GetRoutes()) != 0 {
		t.Fatalf("expected route to be removed on StatusError, got %+v", fake.GetRoutes())
	}
}

// A server without a hostname has no route of its own. Applying its row must not
// remove or change a route another server serves under the name the panel would generate
// for this one.
func TestManager_UpdateServerRoute_WithoutHostnameKeepsOtherServersRoute(t *testing.T) {
	ctx := context.Background()
	for _, status := range []storage.ServerStatus{
		storage.StatusError, storage.StatusStopped, storage.StatusStopping,
		storage.StatusStarting, storage.StatusRunning, storage.StatusPaused, storage.StatusDeepSleep,
	} {
		t.Run(string(status), func(t *testing.T) {
			m, store := newManagerUnitTest(t, config.ProxyConfig{Enabled: true, BaseURL: "mc.example.com"})
			listener := &storage.ProxyListener{ID: "plist-shared", Port: 25565, Enabled: true}
			if err := store.CreateProxyListener(ctx, listener); err != nil {
				t.Fatalf("failed to create listener: %v", err)
			}
			fake := &testRouteProxier{routes: make(map[string]*Route)}
			m.proxies[listener.Port] = fake
			fake.AddRoute("srv-owner", "survival.mc.example.com", "172.20.0.10", 25565)
			fake.AddRoute("srv-direct", "left-behind.mc.example.com", "172.20.0.11", 25565)

			server := &storage.Server{ID: "srv-direct", Name: "Survival", Port: 25570, ProxyListenerID: listener.ID, Status: status}
			if err := m.UpdateServerRoute(server); err != nil {
				t.Fatalf("UpdateServerRoute failed: %v", err)
			}
			if route := fake.GetRoutes()["survival.mc.example.com"]; route == nil ||
				route.ServerID != "srv-owner" || route.BackendHost != "172.20.0.10" || route.BackendPort != 25565 {
				t.Errorf("another server's route was removed or changed: %+v", route)
			}
			if _, ok := fake.GetRoutes()["left-behind.mc.example.com"]; ok {
				t.Errorf("the server's own old route is still served: %+v", fake.GetRoutes())
			}
		})
	}
}

func TestManager_UpdateServerRoute_ConvergesStagedRouting(t *testing.T) {
	ctx := context.Background()
	cfg := config.ProxyConfig{Enabled: true}
	m, store := newManagerUnitTest(t, cfg)
	m.serverHostnames = make(map[string]string)

	remote := &storage.Node{
		ID:           "node-converge",
		Name:         "converge-node",
		Host:         "tcp://10.0.0.5:2376",
		AdvertisedIP: "10.0.0.5",
		Enabled:      true,
		Status:       storage.NodeStatusOnline,
	}
	if err := store.CreateNode(ctx, remote); err != nil {
		t.Fatalf("failed to create node: %v", err)
	}
	listenerA := &storage.ProxyListener{ID: "plist-converge-a", Port: 25565, Enabled: true}
	listenerB := &storage.ProxyListener{ID: "plist-converge-b", Port: 25566, Enabled: true}
	for _, listener := range []*storage.ProxyListener{listenerA, listenerB} {
		if err := store.CreateProxyListener(ctx, listener); err != nil {
			t.Fatalf("failed to create listener: %v", err)
		}
	}
	proxyA := &testRouteProxier{routes: make(map[string]*Route)}
	proxyB := &testRouteProxier{routes: make(map[string]*Route)}
	m.proxies[listenerA.Port] = proxyA
	m.proxies[listenerB.Port] = proxyB

	const oldHostname = "old.mc.example.com"
	const newHostname = "new.mc.example.com"
	server := &storage.Server{
		ID:              "srv-converge",
		Name:            "Converge",
		NodeID:          remote.ID,
		Status:          storage.StatusRunning,
		Port:            25572,
		ProxyHostname:   oldHostname,
		ProxyListenerID: listenerA.ID,
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	// The live listener still serves the route the staged batch is about to
	// replace; the store row is the only place a rename starts from.
	proxyA.AddRoute(server.ID, oldHostname, "10.0.0.5", 25572)

	// Staged apply of a hostname change claims the new row before publishing.
	renamed, err := store.ClaimServerRouting(ctx, server.ID, newHostname, listenerA.ID, oldHostname, listenerA.ID)
	if err != nil {
		t.Fatalf("claim renamed routing: %v", err)
	}
	if err := m.UpdateServerRoute(renamed); err != nil {
		t.Fatalf("UpdateServerRoute(renamed) failed: %v", err)
	}
	if _, ok := proxyA.GetRoutes()[oldHostname]; ok {
		t.Errorf("old hostname %q is still served after the rename", oldHostname)
	}
	if route := proxyA.GetRoutes()[newHostname]; route == nil || route.ServerID != server.ID {
		t.Errorf("new hostname %q is not served on listener A: %+v", newHostname, proxyA.GetRoutes())
	}

	// A staged listener move keeps the hostname but must reprogram the listener.
	moved, err := store.ClaimServerRouting(ctx, server.ID, newHostname, listenerB.ID, newHostname, listenerA.ID)
	if err != nil {
		t.Fatalf("claim moved routing: %v", err)
	}
	if err := m.UpdateServerRoute(moved); err != nil {
		t.Fatalf("UpdateServerRoute(moved) failed: %v", err)
	}
	if _, ok := proxyA.GetRoutes()[newHostname]; ok {
		t.Errorf("hostname %q is still served on the old listener", newHostname)
	}
	if route := proxyB.GetRoutes()[newHostname]; route == nil || route.ServerID != server.ID {
		t.Errorf("hostname %q is not served on the moved listener: %+v", newHostname, proxyB.GetRoutes())
	}

	// A staged disable clears hostname and listener together; every route the
	// server owns must stop proxying.
	disabled, err := store.ClaimServerRouting(ctx, server.ID, "", "", newHostname, listenerB.ID)
	if err != nil {
		t.Fatalf("claim disabled routing: %v", err)
	}
	if err := m.UpdateServerRoute(disabled); err != nil {
		t.Fatalf("UpdateServerRoute(disabled) failed: %v", err)
	}
	if routes := proxyA.GetRoutes(); len(routes) != 0 {
		t.Errorf("listener A still serves routes after disable: %+v", routes)
	}
	if routes := proxyB.GetRoutes(); len(routes) != 0 {
		t.Errorf("listener B still serves routes after disable: %+v", routes)
	}

	// Replaying the same applied row is a no-op, not an error.
	if err := m.UpdateServerRoute(disabled); err != nil {
		t.Fatalf("replayed disable failed: %v", err)
	}
}

func TestManager_RemoveServerRoute_WithDeletedServerUsesCache(t *testing.T) {
	cfg := config.ProxyConfig{Enabled: true}
	m, store := newManagerUnitTest(t, cfg)
	m.serverHostnames = make(map[string]string)

	fake := &testRouteProxier{routes: make(map[string]*Route)}
	m.proxies[25565] = fake

	hostname := "vanished.mc.example.com"
	fake.AddRoute("srv-deleted", hostname, "172.20.0.11", 25565)

	// Populate the cache as UpdateServerRoute would
	m.serverHostnames["srv-deleted"] = hostname

	// Ensure server does NOT exist in store
	_, err := store.GetServer(context.Background(), "srv-deleted")
	if err == nil {
		t.Fatal("expected server to not exist in store")
	}

	// RemoveServerRoute must succeed using the cached hostname even when DB lookup fails
	if err := m.RemoveServerRoute("srv-deleted"); err != nil {
		t.Fatalf("RemoveServerRoute failed on deleted server: %v", err)
	}

	if len(fake.GetRoutes()) != 0 {
		t.Fatalf("expected route to be removed from proxies via cache, got %+v", fake.GetRoutes())
	}
}
