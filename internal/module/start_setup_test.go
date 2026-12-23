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

// startSetupExec is a command the daemon was asked to run, with the setup that
// was in place at that moment.
type startSetupExec struct {
	command string
	pending string
	routes  int
}

// startSetupFixture is a sidecar that needs a proxy route and an init command
// after its container starts.
type startSetupFixture struct {
	daemon *moduleDaemon
	store  *storage.Store
	cli    *docker.Client
	cfg    *config.Config
	// proxy and manager are those of the running panel.
	proxy   *proxy.Manager
	manager *Manager
	execs   chan startSetupExec
	// pendingAtStart is the pending ID stored when the container was started.
	pendingAtStart string
	// failStartReply starts the container but answers with an error.
	failStartReply atomic.Bool
	// failStop makes the daemon refuse to stop or kill the container.
	failStop atomic.Bool
	// failRunningWrite makes the write that records the module as running fail.
	failRunningWrite atomic.Bool
	// failServerRead makes every read of a server fail.
	failServerRead atomic.Bool
	module         *storage.Module
}

func newStartSetupFixture(t *testing.T) *startSetupFixture {
	t.Helper()
	f := &startSetupFixture{daemon: newModuleDaemon(), execs: make(chan startSetupExec, 8)}
	f.daemon.setRunning(startSetupContainer, "/carbon-panel-module-setup", 19132)
	f.daemon.setContainerStateLocked(startSetupContainer, "exited", false)
	engine := f.daemon.handler()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+startSetupContainer+"/exec") {
			body, _ := io.ReadAll(r.Body)
			// A stop first asks the sidecar to stop itself; that is not setup.
			if !strings.Contains(string(body), `"rcon-cli"`) {
				f.execs <- startSetupExec{string(body), f.row(t).PendingStartContainerID, len(f.proxy.GetRoutes())}
			}
			http.Error(w, `{"message":"the fixture only records commands"}`, http.StatusInternalServerError)
			return
		}
		if f.failStop.Load() && (strings.HasSuffix(r.URL.Path, "/stop") || strings.HasSuffix(r.URL.Path, "/kill")) {
			http.Error(w, `{"message":"cannot stop container"}`, http.StatusInternalServerError)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/start") {
			f.pendingAtStart = f.row(t).PendingStartContainerID
			if f.failStartReply.Load() {
				engine(httptest.NewRecorder(), r)
				http.Error(w, `{"message":"the reply was lost"}`, http.StatusInternalServerError)
				return
			}
		}
		engine(w, r)
	}))
	t.Cleanup(api.Close)

	f.store = setupTestStore(t)
	t.Cleanup(func() { _ = f.store.Close() })
	var err error
	if f.cli, err = docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New()); err != nil {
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

	if err := errors.Join(
		f.store.DB().Callback().Update().Before("gorm:update").Register("fixture:fail_running_write", func(tx *gorm.DB) {
			row, ok := tx.Statement.Dest.(*storage.Module)
			if ok && row.Status == storage.ModuleStatusRunning && f.failRunningWrite.Load() {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
		}),
		f.store.DB().Callback().Query().Before("gorm:query").Register("fixture:fail_server_read", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*storage.Server); ok && f.failServerRead.Load() {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
		}),
	); err != nil {
		t.Fatal(err)
	}
	f.startPanel(t)
	return f
}

// startPanel gives the fixture a module manager with an empty proxy over the
// stored state. A second call stands for the panel after a restart.
func (f *startSetupFixture) startPanel(t *testing.T) {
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
	f.manager = NewManager(f.store, f.cli, nil, f.cfg, routes, logger.New())
}

// failStart starts the module with the write that records it as running failing.
func (f *startSetupFixture) failStart(t *testing.T) {
	t.Helper()
	f.failRunningWrite.Store(true)
	if err := f.manager.StartModule(context.Background(), f.module.ID); err == nil {
		t.Fatal("a start whose final write failed reported success")
	}
	f.failRunningWrite.Store(false)
	f.requireStarts(t, 1)
	if f.pendingAtStart != startSetupContainer {
		t.Fatalf("pending ID when the container started = %q, want it recorded first", f.pendingAtStart)
	}
	if routes := f.proxy.GetRoutes(); len(routes) != 1 {
		t.Fatalf("routes = %+v, want the route added before the write that can finish the start", routes)
	}
	f.requireUnfinished(t)
}

// startWithInitDue starts the module and returns once the start has succeeded,
// with its init command due only long after the test.
func (f *startSetupFixture) startWithInitDue(t *testing.T) {
	t.Helper()
	f.set(t, "init_command_delay", 3600)
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.set(t, "init_command_delay", 0)
	if row := f.row(t); row.Status != storage.ModuleStatusRunning {
		t.Fatalf("status = %s, want the start recorded", row.Status)
	}
}

func (f *startSetupFixture) set(t *testing.T, column string, value any) {
	t.Helper()
	if err := f.store.DB().Model(&storage.Module{}).Where("id = ?", f.module.ID).Update(column, value).Error; err != nil {
		t.Fatal(err)
	}
}

// setState replaces part of what the daemon reports about the container.
func (f *startSetupFixture) setState(from, to string) {
	f.daemon.mu.Lock()
	defer f.daemon.mu.Unlock()
	f.daemon.inspect[startSetupContainer] = strings.Replace(f.daemon.inspect[startSetupContainer], from, to, 1)
}

func (f *startSetupFixture) row(t *testing.T) *storage.Module {
	t.Helper()
	row, err := f.store.GetModule(context.Background(), f.module.ID)
	if err != nil {
		t.Error(err)
		return &storage.Module{}
	}
	return row
}

// hook runs the module's START hook with the row it loads when an event arrives.
func (f *startSetupFixture) hook(t *testing.T) {
	t.Helper()
	if err := f.manager.ensureModuleStarted(context.Background(), f.row(t)); err != nil {
		t.Fatalf("start hook: %v", err)
	}
}

// hookDuring runs the START hook while another action holds the lifecycle gate,
// and calls action once the hook can only be waiting for it.
func (f *startSetupFixture) hookDuring(t *testing.T, action func()) {
	t.Helper()
	ctx := context.Background()
	stale := f.row(t)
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
	go func() { done <- f.manager.ensureModuleStarted(ctx, stale) }()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Fatal("the hook did not read the module")
	}
	action()
	transition.Release()
	if err := <-done; err != nil {
		t.Fatalf("start hook: %v", err)
	}
}

func (f *startSetupFixture) requireStarts(t *testing.T, want int) {
	t.Helper()
	if starts := f.daemon.startCount(); starts != want {
		t.Fatalf("container starts = %d, want %d", starts, want)
	}
}

// requireUnfinished checks that nothing recorded the module as running, which
// is the write that also schedules the init command.
func (f *startSetupFixture) requireUnfinished(t *testing.T) {
	t.Helper()
	if row := f.row(t); row.LastStarted != nil {
		t.Fatalf("last started = %v, want the start unfinished", row.LastStarted)
	}
}

func (f *startSetupFixture) requireFinished(t *testing.T) {
	t.Helper()
	select {
	case exec := <-f.execs:
		if !strings.Contains(exec.command, `"setup"`) || exec.pending != startSetupContainer || exec.routes != 1 {
			t.Fatalf("exec = %+v, want the init command, with the route added and the start pending", exec)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the init command did not run")
	}
	f.waitForInitRun(t)
	row := f.row(t)
	if row.Status != storage.ModuleStatusRunning || row.LastStarted == nil || row.PendingStartContainerID != "" {
		t.Fatalf("module = status %s, last started %v, pending %q", row.Status, row.LastStarted, row.PendingStartContainerID)
	}
}

// waitForInitRun returns once the panel has run its init command or given it up.
func (f *startSetupFixture) waitForInitRun(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, due := f.manager.initRuns.Load(f.module.ID); !due {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the init command is still due")
		}
	}
}

func TestStartHookFinishesInterruptedStart(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		interrupt func(t *testing.T, f *startSetupFixture)
	}{
		{"running write failed", func(t *testing.T, f *startSetupFixture) { f.failStart(t) }},
		{"running write failed, then reconciled", func(t *testing.T, f *startSetupFixture) {
			f.failStart(t)
			if outcome, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || outcome != ReconcileAdopted {
				t.Fatalf("ReconcileModule = %s, %v", outcome, err)
			}
		}},
		{"running write failed, then the panel restarted", func(t *testing.T, f *startSetupFixture) {
			f.failStart(t)
			f.startPanel(t)
			if err := f.manager.Start(); err != nil {
				t.Fatal(err)
			}
		}},
		{"panel exited after the running write", func(t *testing.T, f *startSetupFixture) {
			f.startWithInitDue(t)
			// Its routes are not restored, so the hook has to add the route.
			f.startPanel(t)
		}},
		{"container started but Docker reported an error", func(t *testing.T, f *startSetupFixture) {
			f.failStartReply.Store(true)
			if err := f.manager.StartModule(ctx, f.module.ID); err == nil {
				t.Fatal("a start that Docker refused reported success")
			}
		}},
		{"stop refused", func(t *testing.T, f *startSetupFixture) {
			f.failStart(t)
			f.failStop.Store(true)
			if err := f.manager.StopModule(ctx, f.module.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			tc.interrupt(t, f)
			f.hook(t)
			f.requireFinished(t)
			finished := *f.row(t).LastStarted

			f.hook(t)
			if again := *f.row(t).LastStarted; !again.Equal(finished) {
				t.Fatalf("a hook on a finished start repeated the setup at %v", again)
			}
			f.requireStarts(t, 1)
		})
	}
}

// An init command that is due but cannot run yet must stay pending.
func TestInitCommandWaitsForARunningContainer(t *testing.T) {
	const running = `"Status":"running"`
	for _, state := range []string{`"Health":{"Status":"starting"},` + running, `"Health":{"Status":"unhealthy"},` + running, `"Status":"paused"`} {
		t.Run(state, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.failStart(t)
			f.setState(running, state)
			f.hook(t)
			f.waitForInitRun(t)
			if len(f.execs) != 0 {
				t.Fatal("the init command ran in a container that was not running")
			}
			f.setState(state, running)
			f.hook(t)
			f.requireFinished(t)
		})
	}
}

// While this panel is still due to run the init command, a hook leaves it to
// that run, a later start takes it over, and a stop cancels it.
func TestInitCommandRunsOncePerStart(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	started := *f.row(t).LastStarted
	f.hook(t)
	if again := *f.row(t).LastStarted; !again.Equal(started) {
		t.Fatalf("a hook repeated a start whose init command was still due, at %v", again)
	}

	// Each start's run is brought forward here instead of waiting for its delay.
	runNow := func(run any) {
		t.Helper()
		start := *run.(*storage.Module)
		start.InitCommandDelay = 0
		f.manager.initRuns.CompareAndSwap(f.module.ID, run, &start)
		f.manager.runInitCommand(&start)
		if len(f.execs) != 0 {
			t.Fatalf("the start at %v ran its init command, want it skipped", start.LastStarted)
		}
	}
	first, _ := f.manager.initRuns.Load(f.module.ID)
	f.startWithInitDue(t)
	second, _ := f.manager.initRuns.Load(f.module.ID)
	runNow(first)
	if row := f.row(t); row.PendingStartContainerID != startSetupContainer {
		t.Fatalf("pending %q, want the command left to the later start", row.PendingStartContainerID)
	}

	if err := f.manager.StopModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.daemon.setRunning(startSetupContainer, "/carbon-panel-module-setup", 19132)
	runNow(second)
}

func TestStartHookReportsSetupItCannotFinish(t *testing.T) {
	f := newStartSetupFixture(t)
	f.failStart(t)
	for name, fail := range map[string]*atomic.Bool{"running write": &f.failRunningWrite, "route server read": &f.failServerRead} {
		fail.Store(true)
		if err := f.manager.ensureModuleStarted(context.Background(), f.row(t)); err == nil {
			t.Fatalf("the hook reported success after a failed %s", name)
		}
		f.requireUnfinished(t)
		fail.Store(false)
	}
	f.hook(t)
	f.requireFinished(t)
}

// Only a start that needs a route depends on reading the server for it.
func TestStartReadsTheServerOnlyForARoute(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.failServerRead.Store(true)
	if err := f.manager.StartModule(ctx, f.module.ID); err == nil {
		t.Fatal("a start that could not read the route's server reported success")
	}
	f.requireStarts(t, 0)

	f.module.Ports[0].ProxyEnabled = false
	if err := f.store.UpdateModule(ctx, f.module); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatalf("a start that needs no route: %v", err)
	}
	f.waitForInitRun(t)
}

// Status polls and settings updates save whole rows they read earlier. Such a
// save must neither drop an outstanding start nor bring back a finished one.
func TestStaleModuleSaveKeepsStartState(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	beforeStart := f.row(t)
	f.failStart(t)
	duringStart := f.row(t)
	if err := f.store.UpdateModule(ctx, beforeStart); err != nil {
		t.Fatal(err)
	}
	f.hook(t)
	f.requireFinished(t)

	if err := f.store.UpdateModule(ctx, duringStart); err != nil {
		t.Fatal(err)
	}
	f.hook(t)
	// The stale save also cleared the start time; finishing again would set it.
	f.requireUnfinished(t)
}

func TestStartHookLeavesSettledStartAlone(t *testing.T) {
	t.Run("start finished while the hook waited", func(t *testing.T) {
		f := newStartSetupFixture(t)
		f.failStart(t)
		f.hookDuring(t, func() { f.set(t, "pending_start_container_id", "") })
		f.requireUnfinished(t)
	})

	t.Run("nothing pending while another action holds the gate", func(t *testing.T) {
		f := newStartSetupFixture(t)
		f.failStart(t)
		f.set(t, "pending_start_container_id", "")
		transition, err := beginServerModuleMutation(context.Background(), f.module.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		defer transition.Release()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.manager.ensureModuleStarted(ctx, f.row(t)); err != nil {
			t.Fatalf("the hook waited with nothing to finish: %v", err)
		}
	})

	t.Run("module stopped, then its container started outside the panel", func(t *testing.T) {
		f := newStartSetupFixture(t)
		f.failStart(t)
		if err := f.manager.StopModule(context.Background(), f.module.ID); err != nil {
			t.Fatal(err)
		}
		f.daemon.setRunning(startSetupContainer, "/carbon-panel-module-setup", 19132)
		f.hook(t)
		f.requireUnfinished(t)
	})

	t.Run("container replaced outside the panel", func(t *testing.T) {
		f := newStartSetupFixture(t)
		f.failStart(t)
		f.daemon.setRunning("replacement", "/carbon-panel-module-setup", 19132)
		f.hook(t)
		if row := f.row(t); row.ContainerID != "replacement" {
			t.Fatalf("container id = %q, want the replacement", row.ContainerID)
		}
		f.requireUnfinished(t)
	})
}

func TestStartHookStartsAContainerThatExitedWhileItWaited(t *testing.T) {
	f := newStartSetupFixture(t)
	f.failStart(t)
	f.hookDuring(t, func() {
		f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
	})
	f.requireStarts(t, 2)
	f.requireFinished(t)
}
