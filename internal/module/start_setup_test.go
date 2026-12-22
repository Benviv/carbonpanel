// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"gorm.io/gorm"
)

const startSetupContainer = "setup-sidecar"

// startSetupFixture is a sidecar that needs a proxy route and an init command
// after its container starts.
type startSetupFixture struct {
	daemon *moduleDaemon
	store  *storage.Store
	cli    *docker.Client
	proxy  *proxy.Manager
	cfg    *config.Config
	// execs receives the request for each command the daemon is asked to run.
	execs chan string
	// failStop makes the daemon refuse to stop or kill the container.
	failStop atomic.Bool
	// failRunningWrite makes the write that records a finished start fail.
	failRunningWrite atomic.Bool
	module           *storage.Module
}

func newStartSetupFixture(t *testing.T) *startSetupFixture {
	t.Helper()
	f := &startSetupFixture{daemon: newModuleDaemon(), execs: make(chan string, 8)}
	f.daemon.setRunning(startSetupContainer, "/carbon-panel-module-setup", 19132)
	f.daemon.setContainerStateLocked(startSetupContainer, "exited", false)
	engine := f.daemon.handler()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+startSetupContainer+"/exec") {
			body, _ := io.ReadAll(r.Body)
			// A stop first asks the sidecar to stop itself; that is not setup.
			if !strings.Contains(string(body), `"rcon-cli"`) {
				f.execs <- string(body)
			}
			http.Error(w, `{"message":"the fixture only records commands"}`, http.StatusInternalServerError)
			return
		}
		if f.failStop.Load() && (strings.HasSuffix(r.URL.Path, "/stop") || strings.HasSuffix(r.URL.Path, "/kill")) {
			http.Error(w, `{"message":"cannot stop container"}`, http.StatusInternalServerError)
			return
		}
		engine(w, r)
	}))
	t.Cleanup(api.Close)

	f.store = setupTestStore(t)
	t.Cleanup(func() { _ = f.store.Close() })
	log := logger.New()
	var err error
	if f.cli, err = docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), log); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.cli.Close() })

	f.cfg = &config.Config{
		Module: config.ModuleConfig{Enabled: true},
		Proxy:  config.ProxyConfig{Enabled: true, BindHost: "127.0.0.1"},
		Docker: config.DockerConfig{NetworkName: "test-net"},
	}
	server, mod := seedRunningSidecar(t, f.store, "mod-setup", startSetupContainer)
	if err := f.store.DB().Model(server).Update("proxy_hostname", "play.example.com").Error; err != nil {
		t.Fatal(err)
	}
	mod.Status = storage.ModuleStatusStopped
	mod.InitCommand = "setup"
	mod.Ports = []*v1.ModulePort{{Name: "bedrock", HostPort: 19132, ContainerPort: 19132, Protocol: "udp", ProxyEnabled: true}}
	if err := f.store.UpdateModule(context.Background(), mod); err != nil {
		t.Fatal(err)
	}
	f.module = mod

	if err := f.store.DB().Callback().Update().Before("gorm:update").
		Register("fixture:fail_running_write", func(tx *gorm.DB) {
			row, ok := tx.Statement.Dest.(*storage.Module)
			if ok && row.Status == storage.ModuleStatusRunning && f.failRunningWrite.Load() {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
		}); err != nil {
		t.Fatal(err)
	}
	return f
}

// newManager returns a module manager with an empty proxy over the fixture's
// stored state. A second one stands for the panel after a restart.
func (f *startSetupFixture) newManager(t *testing.T) *Manager {
	t.Helper()
	routes := proxy.NewManagerWithListeners(f.store, f.cfg, logger.New(), proxy.ListenerFactory{
		// Any free loopback port, so the test cannot collide with a listener.
		UDP: func(network string, _ *net.UDPAddr) (*net.UDPConn, error) {
			return net.ListenUDP(network, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		},
	}, &mockDockerClient{inspectFunc: func(context.Context, string) (container.InspectResponse, error) {
		return container.InspectResponse{NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"test-net": {IPAddress: netip.MustParseAddr("172.28.0.25")},
			},
		}}, nil
	}})
	t.Cleanup(func() { _ = routes.Stop() })
	f.proxy = routes
	return NewManager(f.store, f.cli, nil, f.cfg, f.proxy, logger.New())
}

// failStart starts the module with the final write failing.
func (f *startSetupFixture) failStart(t *testing.T, m *Manager) {
	t.Helper()
	f.failRunningWrite.Store(true)
	if err := m.StartModule(context.Background(), f.module.ID); err == nil {
		t.Fatal("a start whose final write failed reported success")
	}
	f.failRunningWrite.Store(false)
	if starts := f.daemon.startCount(); starts != 1 {
		t.Fatalf("container starts = %d, want one", starts)
	}
	f.requireUnfinished(t)
}

func (f *startSetupFixture) row(t *testing.T) *storage.Module {
	t.Helper()
	row, err := f.store.GetModule(context.Background(), f.module.ID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *startSetupFixture) requireUnfinished(t *testing.T) {
	t.Helper()
	if routes := f.proxy.GetRoutes(); len(routes) != 0 {
		t.Fatalf("routes = %+v, want none before the setup is finished", routes)
	}
	// Finishing a start records its time in the same call that schedules the
	// init command, so an unset time means no command is on its way.
	if row := f.row(t); row.LastStarted != nil {
		t.Fatalf("last started = %v, want the start unfinished", row.LastStarted)
	}
}

func (f *startSetupFixture) requireFinished(t *testing.T) {
	t.Helper()
	select {
	case command := <-f.execs:
		if !strings.Contains(command, `"setup"`) {
			t.Fatalf("command = %s, want the init command", command)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the init command did not run")
	}
	if routes := f.proxy.GetRoutes(); len(routes) != 1 {
		t.Fatalf("routes = %+v, want the module's route", routes)
	}
	row := f.row(t)
	if row.Status != storage.ModuleStatusRunning || row.LastStarted == nil || row.PendingStartContainerID != "" {
		t.Fatalf("module = status %s, last started %v, pending %q", row.Status, row.LastStarted, row.PendingStartContainerID)
	}
}

func TestStartHookFinishesInterruptedStart(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		between func(t *testing.T, f *startSetupFixture, m *Manager) *Manager
	}{
		{"directly", func(_ *testing.T, _ *startSetupFixture, m *Manager) *Manager { return m }},
		{"after the reconciler recorded it as running", func(t *testing.T, f *startSetupFixture, m *Manager) *Manager {
			if outcome, err := m.ReconcileModule(ctx, f.module.ID); err != nil || outcome != ReconcileAdopted {
				t.Fatalf("ReconcileModule = %s, %v", outcome, err)
			}
			return m
		}},
		{"after a panel restart", func(t *testing.T, f *startSetupFixture, _ *Manager) *Manager {
			restarted := f.newManager(t)
			if err := restarted.Start(); err != nil {
				t.Fatal(err)
			}
			return restarted
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			manager := f.newManager(t)
			f.failStart(t, manager)
			manager = tc.between(t, f, manager)

			// The hook holds the row it loaded when the event arrived.
			if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
				t.Fatalf("hook after the interrupted start: %v", err)
			}
			f.requireFinished(t)
			finished := *f.row(t).LastStarted

			if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
				t.Fatalf("hook after the finished start: %v", err)
			}
			if again := *f.row(t).LastStarted; !again.Equal(finished) {
				t.Fatalf("a hook on a finished start repeated the setup at %v", again)
			}
			if starts := f.daemon.startCount(); starts != 1 {
				t.Fatalf("container starts = %d, want one", starts)
			}
		})
	}
}

func TestStartHookReportsSetupItCannotFinish(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	manager := f.newManager(t)
	f.failStart(t, manager)

	f.failRunningWrite.Store(true)
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err == nil {
		t.Fatal("the hook reported success with the setup unfinished")
	}
	f.requireUnfinished(t)

	f.failRunningWrite.Store(false)
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)
}

// A start that cannot read the route's server must not leave a container without
// its route, and a hook that cannot read it must keep the start outstanding.
func TestStartNeedsTheRouteServer(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	manager := f.newManager(t)
	var failServerRead atomic.Bool
	if err := f.store.DB().Callback().Query().Before("gorm:query").
		Register("fixture:fail_server_read", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*storage.Server); ok && failServerRead.Load() {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
		}); err != nil {
		t.Fatal(err)
	}

	failServerRead.Store(true)
	if err := manager.StartModule(ctx, f.module.ID); err == nil {
		t.Fatal("a start that could not read the route's server reported success")
	}
	if starts := f.daemon.startCount(); starts != 0 {
		t.Fatalf("container starts = %d, want none", starts)
	}
	failServerRead.Store(false)

	f.failStart(t, manager)
	failServerRead.Store(true)
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err == nil {
		t.Fatal("the hook reported success without the route's server")
	}
	f.requireUnfinished(t)
	failServerRead.Store(false)
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)
}

// Status polls and settings updates save whole rows they read earlier. Such a
// save must neither drop an outstanding start nor bring back a finished one.
func TestStaleModuleSaveKeepsStartState(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	manager := f.newManager(t)

	beforeStart := f.row(t)
	f.failStart(t, manager)
	duringStart := f.row(t)
	if err := f.store.UpdateModule(ctx, beforeStart); err != nil {
		t.Fatal(err)
	}
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)

	if err := f.store.UpdateModule(ctx, duringStart); err != nil {
		t.Fatal(err)
	}
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
		t.Fatal(err)
	}
	// The stale save also cleared the start time; finishing again would set it.
	if row := f.row(t); row.LastStarted != nil || len(f.execs) != 0 {
		t.Fatalf("the hook repeated a finished start: last started %v, commands %d", row.LastStarted, len(f.execs))
	}
}

func TestFailedStopKeepsStartOutstanding(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	manager := f.newManager(t)
	f.failStart(t, manager)
	f.failStop.Store(true)
	if err := manager.StopModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)
}

func TestStartHookLeavesSettledStartAlone(t *testing.T) {
	ctx := context.Background()

	t.Run("start finished while the hook waited", func(t *testing.T) {
		f := newStartSetupFixture(t)
		manager := f.newManager(t)
		f.failStart(t, manager)
		stale := f.row(t)

		// Hold the gate as a start in progress does, until the hook has read the
		// outstanding setup and can only be waiting.
		transition, err := beginServerModuleMutation(ctx, f.module.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		defer transition.Release()
		read := make(chan struct{}, 1)
		if err := f.store.DB().Callback().Query().After("gorm:query").
			Register("fixture:hook_read", func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*storage.Module); ok {
					select {
					case read <- struct{}{}:
					default:
					}
				}
			}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- manager.ensureModuleStarted(ctx, stale) }()
		select {
		case <-read:
		case <-time.After(10 * time.Second):
			t.Fatal("the hook did not read the module")
		}
		if err := f.store.DB().Model(&storage.Module{}).Where("id = ?", f.module.ID).
			Update("pending_start_container_id", "").Error; err != nil {
			t.Fatal(err)
		}
		transition.Release()

		if err := <-done; err != nil {
			t.Fatal(err)
		}
		f.requireUnfinished(t)
	})

	t.Run("module stopped, then its container started outside the panel", func(t *testing.T) {
		f := newStartSetupFixture(t)
		manager := f.newManager(t)
		f.failStart(t, manager)
		if err := manager.StopModule(ctx, f.module.ID); err != nil {
			t.Fatal(err)
		}
		f.daemon.setRunning(startSetupContainer, "/carbon-panel-module-setup", 19132)

		if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
			t.Fatal(err)
		}
		f.requireUnfinished(t)
	})

	t.Run("container replaced outside the panel", func(t *testing.T) {
		f := newStartSetupFixture(t)
		manager := f.newManager(t)
		f.failStart(t, manager)
		f.daemon.setRunning("replacement", "/carbon-panel-module-setup", 19132)

		if err := manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
			t.Fatal(err)
		}
		if row := f.row(t); row.ContainerID != "replacement" {
			t.Fatalf("container id = %q, want the replacement", row.ContainerID)
		}
		f.requireUnfinished(t)
	})
}
