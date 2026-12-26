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
	"sync"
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
	// failExec makes the daemon refuse to run a command.
	failExec atomic.Bool
	// failNextInspect makes the daemon fail once to report the container's state.
	failNextInspect atomic.Bool
	// onRequest, if set, is called with the path of each request to the daemon.
	onRequest func(path string)
	// onStopped, if set, is called once the daemon has stopped the container. The
	// daemon then answers only after the caller has left.
	onStopped func()
	// onRoute, if set, is called while the module's route is being added.
	onRoute func()
	// routesAtClear is the number of routes when the pending ID was cleared.
	routesAtClear int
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
		if f.onRequest != nil {
			f.onRequest(r.URL.Path)
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+startSetupContainer+"/exec") {
			body, _ := io.ReadAll(r.Body)
			// A stop first asks the sidecar to stop itself; that is not setup.
			stop := strings.Contains(string(body), `"rcon-cli"`)
			if !stop {
				f.execs <- startSetupExec{string(body), f.row(t).PendingStartContainerID, len(f.proxy.GetRoutes())}
				f.set(t, "memory", 888)
			}
			if stop || f.failExec.Load() {
				http.Error(w, `{"message":"cannot run the command"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Id":"setup-exec"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/exec/setup-exec/start") {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/exec/setup-exec/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ID":"setup-exec","Running":false,"ExitCode":0}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/containers/"+startSetupContainer+"/json") && f.failNextInspect.CompareAndSwap(true, false) {
			http.Error(w, `{"message":"cannot inspect container"}`, http.StatusInternalServerError)
			return
		}
		if f.failStop.Load() && (strings.HasSuffix(r.URL.Path, "/stop") || strings.HasSuffix(r.URL.Path, "/kill")) {
			http.Error(w, `{"message":"cannot stop container"}`, http.StatusInternalServerError)
			return
		}
		if f.onStopped != nil && strings.HasSuffix(r.URL.Path, "/stop") {
			engine(httptest.NewRecorder(), r)
			f.onStopped()
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("the caller did not leave during the stop")
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/kill") {
			http.Error(w, `{"message":"container is not running"}`, http.StatusConflict)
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
			columns, _ := tx.Statement.Dest.(map[string]any)
			if _, start := columns["last_started"]; start && columns["status"] == storage.ModuleStatusRunning && f.failRunningWrite.Load() {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
			if columns["pending_start_container_id"] == "" {
				f.routesAtClear = len(f.proxy.GetRoutes())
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
		if f.onRoute != nil {
			f.onRoute()
		}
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

// exitUnseen makes the container exit during a refused stop, with the inspect
// that follows failing.
func (f *startSetupFixture) exitUnseen() {
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/kill") {
			f.failNextInspect.Store(true)
			f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
		}
	}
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
// calls action once the hook can only be waiting for it, and returns the hook's
// result.
func (f *startSetupFixture) hookDuring(t *testing.T, action func()) error {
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
	return <-done
}

// lastRun returns the init command this panel scheduled last.
func (f *startSetupFixture) lastRun(t *testing.T) *initRun {
	t.Helper()
	run, ok := f.manager.initRuns.Load(f.module.ID)
	if !ok {
		t.Fatal("no init command is due")
	}
	return run.(*initRun)
}

// runNow runs a due init command at once instead of after its delay, and
// returns how many commands the daemon was asked to run.
func (f *startSetupFixture) runNow(t *testing.T, run *initRun) int {
	t.Helper()
	module := *run.module
	module.InitCommandDelay = 0
	now := &initRun{module: &module}
	now.overtaken.Store(run.overtaken.Load())
	f.manager.initRuns.CompareAndSwap(f.module.ID, run, now)
	f.manager.runInitCommand(now)
	ran := len(f.execs)
	for range ran {
		<-f.execs
	}
	return ran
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
	if row.Memory != 888 {
		t.Fatalf("memory = %d, want the setting saved while the command ran", row.Memory)
	}
}

// waitForInitRun returns once the panel has run its init command or given it up.
func (f *startSetupFixture) waitForInitRun(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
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
		{"running write failed, and the command fails", func(t *testing.T, f *startSetupFixture) {
			f.failStart(t)
			f.failExec.Store(true)
		}},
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
			if err := f.manager.StopModule(ctx, f.module.ID); err == nil {
				t.Fatal("a stop that Docker refused reported success")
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

func TestStartWithoutInitCommandIsSettledAfterItsRoute(t *testing.T) {
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	if row := f.row(t); row.PendingStartContainerID != "" || f.routesAtClear != 1 {
		t.Fatalf("pending %q, cleared with %d routes; want it cleared after the route was added", row.PendingStartContainerID, f.routesAtClear)
	}
}

// A caller that leaves after the module is recorded as running must not leave a
// finished start pending.
func TestStartIsSettledAfterItsCallerLeft(t *testing.T) {
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.onRoute = cancel
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	if row := f.row(t); ctx.Err() == nil || row.PendingStartContainerID != "" {
		t.Fatalf("caller gone: %v, pending %q; want the finished start settled", ctx.Err(), row.PendingStartContainerID)
	}
}

// The restart that follows an init command is part of the start, so the start
// stays pending until the container is started again.
func TestStartStaysPendingUntilTheRestartAfterInit(t *testing.T) {
	f := newStartSetupFixture(t)
	f.set(t, "restart_after_init", true)
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)
	f.requireStarts(t, 2)
	if f.pendingAtStart != startSetupContainer {
		t.Fatalf("pending ID at the restart = %q, want the start still pending", f.pendingAtStart)
	}
}

// While this panel is still due to run the init command, a hook leaves it to
// that run, and a later start takes it over.
func TestInitCommandRunsOncePerStart(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	started := *f.row(t).LastStarted
	f.hook(t)
	if again := *f.row(t).LastStarted; !again.Equal(started) {
		t.Fatalf("a hook repeated a start whose init command was still due, at %v", again)
	}

	first := f.lastRun(t)
	f.startWithInitDue(t)
	second := f.lastRun(t)
	if ran := f.runNow(t, first); ran != 0 || f.lastRun(t) != second || f.row(t).PendingStartContainerID != startSetupContainer {
		t.Fatalf("the earlier start ran %d commands, want its command left to the later start", ran)
	}

	f.set(t, "init_command", "")
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	// The next start of the container fails, which sets the pending ID again.
	f.failStartReply.Store(true)
	if err := f.manager.StartModule(context.Background(), f.module.ID); err == nil {
		t.Fatal("a start that Docker refused reported success")
	}
	if ran := f.runNow(t, second); ran != 0 {
		t.Fatal("the earlier start's command ran after a later start without one")
	}
}

// A stop cancels a command that is due, also when the same container is started
// again and that start fails.
func TestStopCancelsADueInitCommand(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	stopped := f.lastRun(t)
	if err := f.manager.StopModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.failRunningWrite.Store(true)
	if err := f.manager.StartModule(context.Background(), f.module.ID); err == nil {
		t.Fatal("a start whose final write failed reported success")
	}
	f.failRunningWrite.Store(false)
	if ran := f.runNow(t, stopped); ran != 0 {
		t.Fatal("the stopped start's init command ran after a later start")
	}
	f.hook(t)
	f.requireFinished(t)
}

// A stop that Docker refused leaves the container running, and one whose result
// the daemon cannot report may have. Neither may be reported or recorded as a
// stop, nor drop the command that is due.
func TestRefusedStopIsReportedAndKeepsADueInitCommand(t *testing.T) {
	for _, state := range []string{"running", "paused", "restarting", "unreported", "undefined"} {
		f := newStartSetupFixture(t)
		f.startWithInitDue(t)
		f.failStop.Store(true)
		f.onRequest = func(path string) {
			if strings.HasSuffix(path, "/kill") { // the last attempt to stop it
				f.failNextInspect.Store(state == "unreported")
				f.setState(`"Status":"running"`, `"Status":"`+state+`"`)
			}
		}
		if err := f.manager.StopModule(context.Background(), f.module.ID); err == nil || !strings.Contains(err.Error(), "cannot stop container") {
			t.Fatalf("%s: StopModule = %v, want Docker's refusal", state, err)
		}
		want := storage.ModuleStatusRunning
		if state == "unreported" || state == "undefined" {
			want = storage.ModuleStatusStopping
		}
		if row := f.row(t); row.Status != want || row.PendingStartContainerID != startSetupContainer || f.failNextInspect.Load() {
			t.Fatalf("%s: module after a refused stop = status %s, pending %q; want %s with the start still pending", state, row.Status, row.PendingStartContainerID, want)
		}
		f.setState(`"Status":"`+state+`"`, `"Status":"running"`)
		if _, err := f.manager.ReconcileModule(context.Background(), f.module.ID); err != nil || f.row(t).Status != storage.ModuleStatusRunning {
			t.Fatalf("%s: ReconcileModule = %v, status %s; want the live container recorded", state, err, f.row(t).Status)
		}
		if ran := f.runNow(t, f.lastRun(t)); ran != 1 {
			t.Fatalf("commands after a refused stop = %d, want the one that was due", ran)
		}
		if pending := f.row(t).PendingStartContainerID; pending != "" {
			t.Fatalf("pending = %q, want the start settled", pending)
		}
	}
}

// A shutdown stops one module after another, so a daemon that let the kill time
// out must not be asked about the container as well.
func TestStopDoesNotAskADaemonThatTimedOut(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	f.failStop.Store(true)
	var killed atomic.Bool
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/kill") {
			killed.Store(true)
			time.Sleep(11 * time.Second) // the client gives up after 10
		} else if killed.Load() {
			t.Errorf("request after the kill timed out: %s", path)
		}
	}
	if err := f.manager.StopModule(context.Background(), f.module.ID); err == nil || !killed.Load() {
		t.Fatalf("StopModule = %v, killed %v; want the timeout reported", err, killed.Load())
	}
	if row := f.row(t); row.Status != storage.ModuleStatusStopping || row.PendingStartContainerID != startSetupContainer {
		t.Fatalf("module = status %s, pending %q; want it stopping with the start still pending", row.Status, row.PendingStartContainerID)
	}
}

// A stop that was not confirmed may have worked. Reconciliation has to find that
// out by itself, also if a module it depends on was deleted: an export and some
// hooks need the status "stopped".
func TestUnconfirmedStopIsSettledByReconciliation(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	f.failStop.Store(true)
	f.exitUnseen()
	row := f.row(t)
	row.Dependencies = []*v1.ModuleDependency{{ModuleId: "deleted"}}
	if err := f.store.UpdateModule(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.StopModule(ctx, f.module.ID); err == nil || f.row(t).Status != storage.ModuleStatusStopping {
		t.Fatalf("StopModule = %v, status %s; want the stop unconfirmed", err, f.row(t).Status)
	}
	if _, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || f.row(t).Status != storage.ModuleStatusStopped {
		t.Fatalf("ReconcileModule = %v, status %s; want the exit recorded", err, f.row(t).Status)
	}

	// Nor may the deleted module matter if the container ran on and exited later.
	// While it runs, the module still waits for a dependency that is stopped.
	other := *row
	other.ID, other.Name, other.ContainerID, other.Ports, other.Dependencies = "other", "other", "", nil, nil
	other.Status = storage.ModuleStatusStopped
	if err := f.store.DB().Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	row = f.row(t)
	row.Status = storage.ModuleStatusRunning
	row.Dependencies = []*v1.ModuleDependency{{ModuleId: other.ID}}
	if err := f.store.UpdateModule(ctx, row); err != nil {
		t.Fatal(err)
	}
	f.setState(`"Status":"exited","Running":false`, `"Status":"running","Running":true`)
	if outcome, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || outcome != ReconcileWaiting {
		t.Fatalf("ReconcileModule = %s, %v; want %s", outcome, err, ReconcileWaiting)
	}
	f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
	if err := f.store.DeleteModule(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || f.row(t).Status != storage.ModuleStatusStopped {
		t.Fatalf("ReconcileModule = %v, status %s; want the later exit recorded", err, f.row(t).Status)
	}

	// An action that changes the status meanwhile knows better.
	f.set(t, "status", storage.ModuleStatusStopping)
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/json") {
			f.set(t, "status", storage.ModuleStatusStarting)
		}
	}
	if _, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || f.row(t).Status != storage.ModuleStatusStarting {
		t.Fatalf("ReconcileModule = %v, status %s; want the start's status kept", err, f.row(t).Status)
	}
}

// A module without a container cannot be stopping: nothing would settle that. One
// that is to run stays so, and reconciliation brings it back.
func TestFailedCreationLeavesNoModuleStopping(t *testing.T) {
	ctx := context.Background()
	for name, act := range map[string]func(*Manager, context.Context, string) error{
		"start": (*Manager).StartModule, "recreate": (*Manager).RecreateModule,
	} {
		for recorded, want := range map[storage.ModuleStatus]storage.ModuleStatus{
			storage.ModuleStatusStopping: storage.ModuleStatusStopped,
			storage.ModuleStatusRunning:  storage.ModuleStatusRunning,
		} {
			f := newStartSetupFixture(t)
			f.set(t, "status", recorded)
			f.daemon.containers = nil
			delete(f.daemon.inspect, startSetupContainer)
			f.failServerRead.Store(true)
			if err := act(f.manager, ctx, f.module.ID); err == nil {
				t.Fatalf("%s of a %s module succeeded without its server row", name, recorded)
			}
			if row := f.row(t); row.ContainerID != "" || row.Status != want {
				t.Fatalf("%s of a %s module = container %q, status %s; want none, %s", name, recorded, row.ContainerID, row.Status, want)
			}
		}
	}
}

// Docker can report an error for a removal that it finishes. A module that the
// user deleted must not come back in a new container then.
func TestReconcileDoesNotBringBackADeletedModule(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.failStop.Store(true)
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/containers/"+startSetupContainer) { // the removal
			f.daemon.mu.Lock()
			f.daemon.containers = nil
			delete(f.daemon.inspect, startSetupContainer)
			f.daemon.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
	}
	if err := f.manager.DeleteModule(ctx, f.module.ID); err == nil {
		t.Fatal("DeleteModule succeeded although the daemon dropped the connection")
	}
	f.daemon.nextCreateID = "setup-sidecar-new"
	outcome, err := f.manager.ReconcileModule(ctx, f.module.ID)
	creates, _, _ := f.daemon.snapshot()
	if row := f.row(t); err != nil || outcome != ReconcileStopped || creates != 0 || row.Status != storage.ModuleStatusStopped {
		t.Fatalf("ReconcileModule = %s, %v, status %s after %d creates; want it stopped", outcome, err, row.Status, creates)
	}
}

// A container that is gone cannot be running, whatever the stop reported.
func TestRefusedStopOfAMissingContainerIsAStop(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	f.failStop.Store(true)
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/kill") {
			f.daemon.mu.Lock()
			defer f.daemon.mu.Unlock()
			delete(f.daemon.inspect, startSetupContainer)
		}
	}
	if err := f.manager.StopModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	if row := f.row(t); row.Status != storage.ModuleStatusStopped || row.PendingStartContainerID != "" {
		t.Fatalf("module = status %s, pending %q; want it stopped", row.Status, row.PendingStartContainerID)
	}
}

// Only a request to stop or restart the module reports a refused stop. The
// actions that go on without one still have to finish.
func TestActionsGoOnAfterARefusedStop(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T) *startSetupFixture {
		f := newStartSetupFixture(t)
		f.set(t, "init_command", "")
		if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
			t.Fatal(err)
		}
		f.failStop.Store(true)
		return f
	}

	t.Run("restart", func(t *testing.T) {
		f := start(t)
		if err := f.manager.RestartModule(ctx, f.module.ID); err == nil || !strings.Contains(err.Error(), "cannot stop container") {
			t.Fatalf("RestartModule = %v, want Docker's refusal", err)
		}
		f.requireStarts(t, 2)
		if row := f.row(t); row.Status != storage.ModuleStatusRunning || row.PendingStartContainerID != "" || len(f.proxy.GetRoutes()) != 1 {
			t.Fatalf("module = status %s, pending %q, %d routes; want it running with its route", row.Status, row.PendingStartContainerID, len(f.proxy.GetRoutes()))
		}
	})

	t.Run("restart of a container that exits after all", func(t *testing.T) {
		f := start(t)
		f.exitUnseen()
		if err := f.manager.RestartModule(ctx, f.module.ID); err != nil {
			t.Fatalf("RestartModule = %v, want the restart that happened reported", err)
		}
		status, err := f.cli.GetContainerStatus(ctx, startSetupContainer)
		if err != nil || status != storage.StatusRunning || f.row(t).Status != storage.ModuleStatusRunning {
			t.Fatalf("container = %s, %v, module %s; want both running again", status, err, f.row(t).Status)
		}
	})

	t.Run("restart of a container that exits a little later", func(t *testing.T) {
		f := start(t)
		f.onRequest = func(path string) {
			if strings.HasSuffix(path, "/kill") {
				time.AfterFunc(300*time.Millisecond, func() {
					f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
				})
			}
		}
		if err := f.manager.RestartModule(ctx, f.module.ID); err != nil {
			t.Fatalf("RestartModule = %v, want the restart that happened reported", err)
		}
	})

	t.Run("restart that waited while the container was replaced", func(t *testing.T) {
		f := start(t)
		f.set(t, "container_id", "setup-sidecar-old")
		replaced := false
		if err := f.store.DB().Callback().Query().After("gorm:query").Register("fixture:replace", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*storage.Module); ok && !replaced {
				replaced = true
				f.set(t, "container_id", startSetupContainer)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.manager.RestartModule(ctx, f.module.ID); err == nil || !strings.Contains(err.Error(), "cannot stop container") {
			t.Fatalf("RestartModule = %v, want Docker's refusal for the new container", err)
		}
	})

	t.Run("restart that cannot start either", func(t *testing.T) {
		f := start(t)
		f.failStartReply.Store(true)
		err := f.manager.RestartModule(ctx, f.module.ID)
		if err == nil || !strings.Contains(err.Error(), "cannot stop container") || !strings.Contains(err.Error(), "the reply was lost") {
			t.Fatalf("RestartModule = %v, want both of Docker's errors", err)
		}
	})

	t.Run("restart whose caller leaves", func(t *testing.T) {
		f := start(t)
		left, leave := context.WithCancel(ctx)
		defer leave()
		f.onRequest = func(path string) {
			if strings.HasSuffix(path, "/kill") {
				leave()
			}
		}
		if err := f.manager.RestartModule(left, f.module.ID); err == nil || strings.Contains(err.Error(), "failed to get module") {
			t.Fatalf("RestartModule = %v, want it to end with the stop", err)
		}
		f.requireStarts(t, 1)
	})

	t.Run("recreate", func(t *testing.T) {
		f := start(t)
		f.daemon.nextCreateID = "setup-sidecar-new"
		f.onRequest = func(path string) {
			if strings.HasSuffix(path, "/containers/"+startSetupContainer) { // its removal
				f.daemon.mu.Lock()
				defer f.daemon.mu.Unlock()
				f.daemon.containers = nil
			}
		}
		if err := f.manager.RecreateModule(ctx, f.module.ID); err != nil {
			t.Fatal(err)
		}
		_, deletes, _ := f.daemon.snapshot()
		if row := f.row(t); deletes != 1 || row.ContainerID != "setup-sidecar-new" || row.Status != storage.ModuleStatusRunning {
			t.Fatalf("module = container %q, status %s after %d deletes; want the new container running", row.ContainerID, row.Status, deletes)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := start(t)
		if err := f.manager.DeleteModule(ctx, f.module.ID); err != nil {
			t.Fatal(err)
		}
		_, deletes, _ := f.daemon.snapshot()
		if _, err := f.store.GetModule(ctx, f.module.ID); err == nil || deletes == 0 {
			t.Fatalf("GetModule = %v after %d deletes, want the module and its container gone", err, deletes)
		}
	})

	for name, stopAll := range map[string]func(*startSetupFixture) error{
		"shutdown": func(f *startSetupFixture) error {
			f.manager.running = true
			return f.manager.Stop()
		},
		"server stop": func(f *startSetupFixture) error {
			f.manager.stopLifecycleModules(ctx, f.module.ServerID)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t)
			f.set(t, "follow_server_lifecycle", true)
			second := *f.row(t)
			second.ID, second.Name, second.ContainerID, second.Ports = "mod-second", "second", "second-sidecar", nil
			if err := f.store.DB().Create(&second).Error; err != nil {
				t.Fatal(err)
			}
			asked := map[string]bool{}
			f.onRequest = func(path string) {
				if strings.HasSuffix(path, "/stop") {
					asked[containerIDFromPath(path)] = true
				}
			}
			if err := stopAll(f); err != nil {
				t.Fatal(err)
			}
			if !asked[startSetupContainer] || !asked["second-sidecar"] {
				t.Fatalf("stopped %v, want both modules asked to stop", asked)
			}
		})
	}
}

// A command that comes due during an archive export is left to the next hook.
func TestInitCommandDueDuringAnExportStaysPending(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	earlier := f.lastRun(t)
	f.startWithInitDue(t)
	export, err := TryBeginServerModuleArchive(f.module.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	defer export.Release()
	f.runNow(t, earlier)
	if ran := f.runNow(t, f.lastRun(t)); ran != 0 {
		t.Fatal("the init command ran during an archive export")
	}
	export.Release()
	f.hook(t)
	f.requireFinished(t)
}

func TestInitCommandSkipsAReplacedContainer(t *testing.T) {
	f := newStartSetupFixture(t)
	f.startWithInitDue(t)
	f.daemon.setRunning("replacement", "/carbon-panel-module-setup", 19132)
	f.set(t, "container_id", "replacement")
	f.set(t, "pending_start_container_id", "replacement")
	if ran := f.runNow(t, f.lastRun(t)); ran != 0 {
		t.Fatal("the init command ran in the container that was replaced")
	}
	if pending := f.row(t).PendingStartContainerID; pending != "replacement" {
		t.Fatalf("pending = %q, want the replacement's start still pending", pending)
	}
}

// An init run that is over, whether its command ran or was skipped, is dropped
// before its lifecycle gate is released. The next to take the gate may be a
// START hook. If the run were still recorded as due then, the hook would leave
// a start that is still pending to a later hook.
//
// Each case locks the gate's own mutex while the run talks to the daemon. From
// then on the run cannot release the gate, so a run that is dropped while the
// test holds that mutex was dropped first.
func TestInitRunIsDroppedBeforeItsGateIsReleased(t *testing.T) {
	for _, tc := range []struct {
		name string
		// request is the run's daemon request during which the mutex is locked.
		request string
		paused  bool
		// commands and pending are what the run leaves behind.
		commands int
		pending  string
	}{
		{"command ran", "/exec/setup-exec/json", false, 1, ""},
		{"skipped, container not running", "/containers/" + startSetupContainer + "/json", true, 0, startSetupContainer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.startWithInitDue(t)
			if tc.paused {
				f.setState(`"Status":"running"`, `"Status":"paused"`)
			}
			gate := moduleGateFor(f.module.ServerID)
			locked := make(chan struct{})
			var lock sync.Once
			f.onRequest = func(path string) {
				if strings.HasSuffix(path, tc.request) {
					lock.Do(func() {
						gate.mu.Lock()
						close(locked)
					})
				}
			}
			unlock := sync.OnceFunc(func() {
				lock.Do(func() {}) // a run that has not got that far must not lock later
				select {
				case <-locked:
					gate.mu.Unlock()
				default:
				}
			})
			run := f.lastRun(t)
			commands, done := 0, make(chan struct{})
			go func() {
				defer close(done)
				commands = f.runNow(t, run)
			}()
			defer func() {
				unlock()
				<-done
			}()

			select {
			case <-locked:
			case <-time.After(30 * time.Second):
				t.Fatal("the init run did not make the daemon request")
			}
			if !gate.mutation {
				t.Fatal("the init run did not hold the lifecycle gate during its daemon request")
			}
			// This returns only if the run is dropped while it cannot release the gate.
			f.waitForInitRun(t)

			unlock()
			<-done
			if row := f.row(t); commands != tc.commands || row.PendingStartContainerID != tc.pending {
				t.Fatalf("the run ran %d commands and left pending %q; want %d and %q", commands, row.PendingStartContainerID, tc.commands, tc.pending)
			}
		})
	}
}

// A later start that fails must not cancel the command an earlier start still
// owes, because the module may have no hook to run it. That command does not
// finish the later start, and a hook does not wait for it.
func TestFailedStartKeepsAnEarlierInitCommand(t *testing.T) {
	for _, hookFirst := range []bool{false, true} {
		f := newStartSetupFixture(t)
		f.startWithInitDue(t)
		earlier := f.lastRun(t)
		f.failStartReply.Store(true)
		if err := f.manager.StartModule(context.Background(), f.module.ID); err == nil {
			t.Fatal("a start that Docker refused reported success")
		}
		if !hookFirst {
			if ran := f.runNow(t, earlier); ran != 1 {
				t.Fatalf("the earlier start ran %d commands, want its one", ran)
			}
		}
		f.hook(t)
		f.requireFinished(t)
	}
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

	f.cfg.Proxy.Enabled = false
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatalf("a start with the proxy disabled: %v", err)
	}
	f.waitForInitRun(t)
	f.cfg.Proxy.Enabled = true
	f.module.Ports[0].ProxyEnabled = false
	if err := f.store.UpdateModule(ctx, f.module); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatalf("a start with no proxied port: %v", err)
	}
	f.waitForInitRun(t)
}

// A settings update does not wait for the lifecycle gate, so an action that
// began earlier must not undo it.
func TestLifecycleWritesKeepSettingsSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	remove := func(f *startSetupFixture) {
		f.daemon.mu.Lock()
		defer f.daemon.mu.Unlock()
		f.daemon.containers = nil
		delete(f.daemon.inspect, startSetupContainer)
		f.daemon.nextCreateID = "setup-sidecar-new"
	}
	refuse := func(f *startSetupFixture, what string) error {
		if err := f.manager.StartModule(ctx, f.module.ID); err == nil {
			return errors.New("a start reported success " + what)
		}
		return nil
	}
	refuseAndRecord := func(f *startSetupFixture, what string) error {
		if err := refuse(f, what); err != nil {
			return err
		}
		if row, err := f.store.GetModule(ctx, f.module.ID); err != nil || row.Status != storage.ModuleStatusError {
			return errors.New("the failed start was not recorded")
		}
		return nil
	}
	for name, act := range map[string]func(f *startSetupFixture) error{
		"start": func(f *startSetupFixture) error { return f.manager.StartModule(ctx, f.module.ID) },
		"start that fails": func(f *startSetupFixture) error {
			f.failStartReply.Store(true)
			return refuseAndRecord(f, "although Docker refused it")
		},
		"start that replaces a missing container": func(f *startSetupFixture) error {
			remove(f)
			return f.manager.StartModule(ctx, f.module.ID)
		},
		"start that cannot create its container": func(f *startSetupFixture) error {
			remove(f)
			f.daemon.imagePresent = false
			return refuseAndRecord(f, "without an image")
		},
		"start on a node that is gone": func(f *startSetupFixture) error {
			if err := f.store.MoveServerModulesToNode(ctx, f.module.ServerID, "gone"); err != nil {
				return err
			}
			return refuseAndRecord(f, "on a node that is gone")
		},
		"replay": func(f *startSetupFixture) error {
			f.failRunningWrite.Store(true)
			if err := refuse(f, "although its final write failed"); err != nil {
				return err
			}
			f.failRunningWrite.Store(false)
			return f.manager.resumeModuleStart(ctx, f.cli, f.module.ID)
		},
		"stop": func(f *startSetupFixture) error { return f.manager.StopModule(ctx, f.module.ID) },
		"recreate": func(f *startSetupFixture) error {
			if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
				return err
			}
			return f.manager.RecreateModule(ctx, f.module.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			// Without a command, nothing runs on after the call returns.
			f.set(t, "init_command", "")
			// Each read of the module has to find the value saved after the one
			// before it, whatever the action wrote in between.
			saved := 1000
			f.set(t, "memory", saved)
			if err := f.store.DB().Callback().Query().After("gorm:query").Register("fixture:save_after_read", func(tx *gorm.DB) {
				if row, ok := tx.Statement.Dest.(*storage.Module); ok {
					if row.Memory != saved {
						t.Errorf("memory = %d, want %d, the last value saved", row.Memory, saved)
					}
					saved++
					f.set(t, "memory", saved)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := act(f); err != nil {
				t.Fatal(err)
			}
			f.row(t)
		})
	}
}

// A settings update that read the row before the container existed saves it
// without a container ID. The start that runs meanwhile has to record it again.
func TestStartRestoresTheContainerIDAStaleSaveDropped(t *testing.T) {
	f := newStartSetupFixture(t)
	stale := f.row(t)
	stale.ContainerID = ""
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/start") && !strings.Contains(path, "/exec/") {
			if err := f.store.UpdateModule(context.Background(), stale); err != nil {
				t.Error(err)
			}
		}
	}
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.requireFinished(t)
	if got := f.row(t).ContainerID; got != startSetupContainer {
		t.Fatalf("container ID = %q, want the running container recorded", got)
	}
}

// A migration moves a server's module rows to its new node without waiting for
// the lifecycle gate, and leaves the containers where they are. If it does so
// during an action, the row must still name the node of the container that the
// action leaves behind, or nothing can stop that container any more.
func TestServerMoveDuringAnActionLeavesTheContainerInReach(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// request is the daemon request during which the server moves.
		request string
		act     func(f *startSetupFixture) error
		fails   bool
	}{
		{"start", "/start", func(f *startSetupFixture) error { return f.manager.StartModule(ctx, f.module.ID) }, false},
		{"start that fails", "/start", func(f *startSetupFixture) error {
			f.failStartReply.Store(true)
			return f.manager.StartModule(ctx, f.module.ID)
		}, true},
		{"create", "/containers/create", func(f *startSetupFixture) error {
			f.daemon.nextCreateID = "setup-sidecar-new"
			return f.manager.CreateAndStartModule(ctx, f.module.ID, true)
		}, false},
		{"stop", "/stop", func(f *startSetupFixture) error { return f.manager.StopModule(ctx, f.module.ID) }, false},
		{"refused stop", "/stop", func(f *startSetupFixture) error {
			f.setState(`"Status":"exited","Running":false`, `"Status":"running","Running":true`)
			f.failStop.Store(true)
			defer f.failStop.Store(false)
			return f.manager.StopModule(ctx, f.module.ID)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.set(t, "init_command", "")
			moved := false
			f.onRequest = func(path string) {
				if moved || !strings.HasSuffix(path, tc.request) {
					return
				}
				moved = true
				if err := f.store.MoveServerModulesToNode(ctx, f.module.ServerID, "elsewhere"); err != nil {
					t.Error(err)
				}
			}
			if err := tc.act(f); (err != nil) != tc.fails || !moved {
				t.Fatalf("result = %v, moved %v", err, moved)
			}
			want := startSetupContainer
			if tc.name == "create" {
				want = f.daemon.nextCreateID
			}
			if row := f.row(t); row.NodeID != f.module.NodeID || row.ContainerID != want {
				t.Fatalf("container %q on node %q, want %q on %q", row.ContainerID, row.NodeID, want, f.module.NodeID)
			}
			before := f.daemon.stopCount()
			if err := f.manager.StopModule(ctx, f.module.ID); err != nil || f.daemon.stopCount() != before+1 {
				t.Fatalf("StopModule = %v after %d stops, want the container stopped", err, f.daemon.stopCount()-before)
			}
		})
	}
}

// If the caller of a stop has left, only the stop of that container is recorded.
// A move of the server or another container saved meanwhile must stay.
func TestStopWhoseCallerLeftKeepsANewerContainer(t *testing.T) {
	for name, want := range map[string]storage.Module{
		"server moved":      {NodeID: "elsewhere", Status: storage.ModuleStatusStopped},
		"another container": {NodeID: "local", ContainerID: "newer", Status: storage.ModuleStatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.failStart(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.onStopped = func() {
				if want.ContainerID == "" {
					if err := f.store.MoveServerModulesToNode(context.Background(), f.module.ServerID, want.NodeID); err != nil {
						t.Error(err)
					}
				} else {
					f.set(t, "container_id", want.ContainerID)
					f.set(t, "status", want.Status)
				}
				cancel()
			}
			if err := f.manager.StopModule(ctx, f.module.ID); err != nil {
				t.Error(err)
			}
			if row := f.row(t); row.NodeID != want.NodeID || row.ContainerID != want.ContainerID || row.Status != want.Status {
				t.Fatalf("container %q on node %q, status %s; want it as it was saved during the stop", row.ContainerID, row.NodeID, row.Status)
			}
		})
	}
}

// Reconciliation reads the module without the lifecycle gate before it clears a
// container that is gone. That must undo neither a settings update nor a move of
// the server's modules saved after the read.
func TestReconcileKeepsWhatWasSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, moved := range []bool{false, true} {
		f := newStartSetupFixture(t)
		f.set(t, "init_command", "")
		f.set(t, "status", storage.ModuleStatusRunning)
		f.daemon.containers = nil
		delete(f.daemon.inspect, startSetupContainer)
		f.daemon.nextCreateID = "setup-sidecar-new"
		saved, reads := 0, 0
		if err := f.store.DB().Callback().Query().After("gorm:query").Register("fixture:save_after_read", func(tx *gorm.DB) {
			row, ok := tx.Statement.Dest.(*storage.Module)
			if !ok || row.ContainerID != startSetupContainer {
				return
			}
			reads++
			if !moved {
				saved = 1000 + reads
				f.set(t, "memory", saved)
			} else if reads == 2 {
				if err := f.store.MoveServerModulesToNode(ctx, f.module.ServerID, "elsewhere"); err != nil {
					t.Error(err)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		_, err := f.manager.ReconcileModule(ctx, f.module.ID)
		row := f.row(t)
		if moved {
			// The other node does not exist here, so nothing can be created on it.
			if creates, _, _ := f.daemon.snapshot(); err == nil || row.NodeID != "elsewhere" || creates != 0 {
				t.Fatalf("ReconcileModule = %v, node %q after %d creates; want the module left on its new node", err, row.NodeID, creates)
			}
		} else if err != nil || reads != 2 { // the second read is the one before the write
			t.Fatalf("ReconcileModule = %v after %d reads of the old container ID, want 2", err, reads)
		} else if row.Memory != saved || row.ContainerID != "setup-sidecar-new" {
			t.Fatalf("memory %d, container %q; want memory %d and a new container", row.Memory, row.ContainerID, saved)
		}
	}
}

// A container that another action creates while reconciliation looks for the old
// one is kept. If the module's new ID is of a missing container too, which a stale
// save can do, the same pass still settles the module. If the server moved, the
// module runs on the new node.
func TestReconcileLooksAgainIfTheContainerWasReplaced(t *testing.T) {
	ctx := context.Background()
	const newer = "setup-sidecar-new"
	for name, tc := range map[string]struct {
		recorded storage.ModuleStatus
		alive    bool
		outcome  ReconcileOutcome
		id       string
		creates  int
	}{
		"running, new one runs":  {storage.ModuleStatusRunning, true, ReconcileInSync, newer, 0},
		"stopped, new one runs":  {storage.ModuleStatusStopped, true, ReconcileInSync, newer, 0},
		"running, new one gone":  {storage.ModuleStatusRunning, false, ReconcileRecreated, "another-sidecar", 1},
		"stopping, new one gone": {storage.ModuleStatusStopping, false, ReconcileStopped, "", 0},
		"running, server moved":  {storage.ModuleStatusRunning, false, ReconcileRecreated, "another-sidecar", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.set(t, "init_command", "")
			f.set(t, "status", tc.recorded)
			f.daemon.containers = nil
			delete(f.daemon.inspect, startSetupContainer)
			f.daemon.nextCreateID = "another-sidecar"
			// Just before the pass writes what it decided.
			replaced := false
			if err := f.store.DB().Callback().Update().Before("gorm:begin_transaction").Register("fixture:replace", func(tx *gorm.DB) {
				if tx.Statement.Table == "modules" && !replaced {
					replaced = true
					if strings.HasSuffix(name, "server moved") {
						if err := f.store.MoveServerModulesToNode(ctx, f.module.ServerID, "default"); err != nil {
							t.Error(err)
						}
						return
					}
					f.set(t, "container_id", newer)
					if tc.alive {
						f.set(t, "status", storage.ModuleStatusRunning)
						f.daemon.setRunning(newer, "/carbon-panel-module-setup", 19132)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			outcome, err := f.manager.ReconcileModule(ctx, f.module.ID)
			if err != nil || outcome != tc.outcome || !replaced {
				t.Fatalf("ReconcileModule = %s, %v, replaced %v; want %s", outcome, err, replaced, tc.outcome)
			}
			want := storage.ModuleStatusRunning
			if tc.id == "" {
				want = storage.ModuleStatusStopped
			}
			creates, _, _ := f.daemon.snapshot()
			if row := f.row(t); row.ContainerID != tc.id || row.Status != want || creates != tc.creates {
				t.Fatalf("module = container %q, status %s after %d creates; want %q, %s after %d", row.ContainerID, row.Status, creates, tc.id, want, tc.creates)
			}
		})
	}
}

// If the container ID is cleared during a pass, nothing else settles a module that
// is starting or stopping. The other statuses say more than "stopped", or are
// settled elsewhere.
func TestReconcileSettlesAModuleThatLostItsContainer(t *testing.T) {
	for _, tc := range []struct {
		status, want storage.ModuleStatus
		null         bool
		outcome      ReconcileOutcome
	}{
		{storage.ModuleStatusStarting, storage.ModuleStatusStopped, false, ReconcileStopped},
		{storage.ModuleStatusStopping, storage.ModuleStatusStopped, false, ReconcileStopped},
		{storage.ModuleStatusStopping, storage.ModuleStatusStopped, true, ReconcileStopped},
		{storage.ModuleStatusRunning, storage.ModuleStatusRunning, false, ReconcileSkipped},
		{storage.ModuleStatusCreating, storage.ModuleStatusCreating, false, ReconcileSkipped},
		{storage.ModuleStatusError, storage.ModuleStatusError, false, ReconcileSkipped},
	} {
		name, id := string(tc.status), any("")
		if tc.null {
			name, id = name+", ID is NULL", nil
		}
		t.Run(name, func(t *testing.T) {
			f := newStartSetupFixture(t)
			f.daemon.containers = nil
			delete(f.daemon.inspect, startSetupContainer)
			f.set(t, "status", storage.ModuleStatusStopped)
			// Just before the pass writes what it decided.
			cleared := false
			if err := f.store.DB().Callback().Update().Before("gorm:begin_transaction").Register("fixture:clear", func(tx *gorm.DB) {
				if tx.Statement.Table == "modules" && !cleared {
					cleared = true
					f.set(t, "container_id", id)
					f.set(t, "status", tc.status)
				}
			}); err != nil {
				t.Fatal(err)
			}
			outcome, err := f.manager.ReconcileModule(context.Background(), f.module.ID)
			creates, _, _ := f.daemon.snapshot()
			if row := f.row(t); err != nil || !cleared || outcome != tc.outcome || row.Status != tc.want || row.ContainerID != "" || creates != 0 {
				t.Fatalf("ReconcileModule = %s, %v, module %s with container %q after %d creates; want %s, %s", outcome, err, row.Status, row.ContainerID, creates, tc.outcome, tc.want)
			}
		})
	}
}

// A row whose container ID is NULL has no container either.
func TestReconcileStopsAModuleWithANullContainerID(t *testing.T) {
	f := newStartSetupFixture(t)
	f.daemon.containers = nil
	delete(f.daemon.inspect, startSetupContainer)
	f.set(t, "container_id", nil)
	f.set(t, "status", storage.ModuleStatusRunning)
	if err := f.store.DB().Model(&storage.Server{}).Where("id = ?", f.module.ServerID).Update("status", storage.StatusStopped).Error; err != nil {
		t.Fatal(err)
	}
	outcome, err := f.manager.ReconcileModule(context.Background(), f.module.ID)
	if row := f.row(t); err != nil || outcome != ReconcileStopped || row.Status != storage.ModuleStatusStopped {
		t.Fatalf("ReconcileModule = %s, %v, status %s; want it stopped", outcome, err, row.Status)
	}
	f.set(t, "container_id", nil)
	f.set(t, "status", storage.ModuleStatusCreating)
	err = f.store.RecordStalledModuleCreation(context.Background(), f.module.ID)
	if row := f.row(t); err != nil || row.Status != storage.ModuleStatusError {
		t.Fatalf("RecordStalledModuleCreation = %v, status %s; want it failed", err, row.Status)
	}
}

// A recreation has no container for a moment. A reconciliation that read the module
// before its ID was cleared must not wait for the recreation to end and then start
// the module again.
func TestReconcileLeavesARecreationAlone(t *testing.T) {
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(context.Background(), f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.daemon.nextCreateID = "setup-sidecar-new"
	var removed atomic.Bool
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/containers/"+startSetupContainer) {
			f.daemon.mu.Lock() // the fake daemon does not drop a container it removes
			f.daemon.containers = nil
			delete(f.daemon.inspect, startSetupContainer)
			f.daemon.mu.Unlock()
			removed.Store(true)
		}
	}

	type actor struct{}
	var passes []chan struct{}
	reconcile := func(name string) chan struct{} {
		done := make(chan struct{})
		passes = append(passes, done)
		go func() {
			defer close(done)
			if _, err := f.manager.ReconcileModule(context.WithValue(context.Background(), actor{}, name), f.module.ID); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}()
		return done
	}
	// A pass that is wrong waits for the recreation, which waits here.
	settle := func(pass chan struct{}) {
		select {
		case <-pass:
		case <-time.After(5 * time.Second):
			t.Error("a reconciliation waits for the recreation to end")
		}
	}
	decided, write := make(chan struct{}), make(chan struct{})
	var early chan struct{}
	released := false
	if err := f.store.DB().Callback().Update().Before("gorm:begin_transaction").Register("fixture:reconcile", func(tx *gorm.DB) {
		switch tx.Statement.Context.Value(actor{}) {
		case "early": // its first write
			select {
			case <-decided:
			default:
				close(decided)
				<-write
			}
		case "recreation":
			if !removed.Load() || released {
				return
			}
			if early == nil {
				// This one decides now, but writes after the ID is cleared.
				early = reconcile("early")
				select {
				case <-decided:
				case <-early:
					t.Error("the early reconciliation recorded nothing")
				}
			}
			if f.row(t).ContainerID == "" {
				released = true
				close(write)
				settle(early)
			} else if columns, _ := tx.Statement.Dest.(map[string]any); columns["container_id"] == "" {
				settle(reconcile("before the ID is cleared"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.RecreateModule(context.WithValue(context.Background(), actor{}, "recreation"), f.module.ID); err != nil {
		t.Fatal(err)
	}
	for _, pass := range passes {
		<-pass
	}
	creates, _, _ := f.daemon.snapshot()
	if starts := f.daemon.startCount() - 1; creates != 1 || starts != 1 || f.row(t).Status != storage.ModuleStatusRunning {
		t.Fatalf("%d creates, %d starts, status %s; want one container, started once", creates, starts, f.row(t).Status)
	}
}

// Only a daemon that says the container does not exist allows a new one.
func TestStartReplacesOnlyAMissingContainer(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.failNextInspect.Store(true)
	if err := f.manager.StartModule(ctx, f.module.ID); err == nil {
		t.Error("a start that could not read the container's state reported success")
	}
	creates, deletes, _ := f.daemon.snapshot()
	if id := f.row(t).ContainerID; id != startSetupContainer || creates != 0 || deletes != 0 || f.daemon.startCount() != 0 {
		t.Fatalf("container %q after %d creates, %d deletes and %d starts; want it left alone", id, creates, deletes, f.daemon.startCount())
	}

	f.daemon.mu.Lock()
	f.daemon.containers = nil
	delete(f.daemon.inspect, startSetupContainer)
	f.daemon.imagePresent = true
	f.daemon.nextCreateID = "setup-sidecar-new"
	f.daemon.mu.Unlock()
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	if creates, _, _ := f.daemon.snapshot(); creates != 1 || f.row(t).ContainerID != "setup-sidecar-new" {
		t.Fatalf("container %q after %d creates, want the missing container replaced", f.row(t).ContainerID, creates)
	}
}

// A failed inspect during a restart says nothing about the container, so the
// restart keeps it and fails. The module stays stopped until the next start,
// which needs no repair.
func TestRestartWithAFailedInspectLeavesTheModuleStopped(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/stop") {
			f.failNextInspect.Store(true)
		}
	}
	if err := f.manager.RestartModule(ctx, f.module.ID); err == nil {
		t.Fatal("a restart that could not read the container's state reported success")
	}
	f.onRequest = nil
	f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
	if outcome, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil || outcome != ReconcileInSync {
		t.Fatalf("ReconcileModule = %s, %v; want %s", outcome, err, ReconcileInSync)
	}
	creates, deletes, _ := f.daemon.snapshot()
	if row := f.row(t); row.Status != storage.ModuleStatusStopped || row.ContainerID != startSetupContainer || creates != 0 || deletes != 0 {
		t.Fatalf("module = status %s, container %q after %d creates and %d deletes; want it stopped with its container", row.Status, row.ContainerID, creates, deletes)
	}
	f.requireStarts(t, 1)
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	f.requireStarts(t, 2)
}

// A caller can leave after Docker stopped the container and before it answers.
// The row must still record the stop, but not one that Docker refused.
func TestStopIsRecordedAfterItsCallerLeft(t *testing.T) {
	for _, refused := range []bool{false, true} {
		f := newStartSetupFixture(t)
		f.failStart(t)
		f.failStop.Store(refused)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if refused {
			f.onRequest = func(path string) {
				if strings.HasSuffix(path, "/stop") {
					cancel()
				}
			}
		} else {
			f.onStopped = cancel
		}
		if err := f.store.DB().Callback().Update().Before("gorm:update").Register("fixture:write_deadline", func(tx *gorm.DB) {
			if _, limited := tx.Statement.Context.Deadline(); !limited && ctx.Err() != nil && tx.Statement.Context.Err() == nil {
				t.Error("a write for a caller that left has no time limit")
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.manager.StopModule(ctx, f.module.ID); (err != nil) != refused {
			t.Errorf("refused %v: StopModule = %v", refused, err)
		}
		wantStatus, wantPending := storage.ModuleStatusStopped, ""
		if refused {
			wantStatus, wantPending = storage.ModuleStatusStopping, startSetupContainer
		}
		if row := f.row(t); ctx.Err() == nil || row.Status != wantStatus || row.PendingStartContainerID != wantPending {
			t.Errorf("refused %v: module = status %s, pending %q; want %s, %q", refused, row.Status, row.PendingStartContainerID, wantStatus, wantPending)
		}
	}
}

// While the caller waits, a busy database must not cut the record of a stop
// short, and a write that failed is the caller's to retry.
func TestStopWaitsForItsRecordWhileTheCallerDoes(t *testing.T) {
	for _, fails := range []bool{false, true} {
		f := newStartSetupFixture(t)
		writes := 0
		if err := f.store.DB().Callback().Update().Before("gorm:update").Register("fixture:write_deadline", func(tx *gorm.DB) {
			writes++
			if _, limited := tx.Statement.Context.Deadline(); limited {
				t.Error("a write has a time limit the caller did not set")
			}
			if fails && writes == 2 {
				_ = tx.AddError(errors.New("database is unavailable"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.manager.StopModule(context.Background(), f.module.ID); (err != nil) != fails || writes != 2 {
			t.Fatalf("StopModule = %v after %d writes, want 2", err, writes)
		}
	}
}

// A recreation that fails after the old container is gone must leave a module
// that ran marked as running, or reconciliation does not bring it back.
func TestInterruptedRecreationIsReconciled(t *testing.T) {
	ctx := context.Background()
	f := newStartSetupFixture(t)
	f.set(t, "init_command", "")
	if err := f.manager.StartModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	var failServerRead atomic.Bool
	if err := f.store.DB().Callback().Query().Before("gorm:query").Register("fixture:fail_server_read", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*storage.Server); ok && failServerRead.Load() {
			_ = tx.AddError(errors.New("database is unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	f.onRequest = func(path string) {
		if strings.HasSuffix(path, "/containers/"+startSetupContainer) { // the removal
			failServerRead.Store(true)
		}
	}
	f.daemon.nextCreateID = "setup-sidecar-new"
	if err := f.manager.RecreateModule(ctx, f.module.ID); err == nil {
		t.Fatal("RecreateModule succeeded without its server row")
	}
	if row := f.row(t); row.Status != storage.ModuleStatusRunning || row.ContainerID != "" {
		t.Fatalf("module = status %s, container %q; want running without a container", row.Status, row.ContainerID)
	}
	f.daemon.mu.Lock() // the fake daemon goes on listing a container it removed
	f.daemon.containers = nil
	delete(f.daemon.inspect, startSetupContainer)
	f.daemon.mu.Unlock()
	f.onRequest = nil
	failServerRead.Store(false)
	if _, err := f.manager.ReconcileModule(ctx, f.module.ID); err != nil {
		t.Fatal(err)
	}
	if row := f.row(t); row.Status != storage.ModuleStatusRunning || row.ContainerID != "setup-sidecar-new" {
		t.Fatalf("after reconciliation: status %s, container %q", row.Status, row.ContainerID)
	}
}

// Settings updates save whole rows they read earlier. Such a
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
		if err := f.hookDuring(t, func() { f.set(t, "pending_start_container_id", "") }); err != nil {
			t.Fatal(err)
		}
		f.requireUnfinished(t)
	})

	t.Run("another start scheduled the init command while the hook waited", func(t *testing.T) {
		f := newStartSetupFixture(t)
		f.failStart(t)
		f.set(t, "init_command_delay", 3600)
		var started time.Time
		if err := f.hookDuring(t, func() {
			if err := f.manager.startModule(context.Background(), f.module.ID); err != nil {
				t.Fatal(err)
			}
			started = *f.row(t).LastStarted
		}); err != nil {
			t.Fatal(err)
		}
		if again := *f.row(t).LastStarted; !again.Equal(started) {
			t.Fatalf("the hook repeated the start at %v", again)
		}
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
	if err := f.hookDuring(t, func() {
		f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
	}); err != nil {
		t.Fatal(err)
	}
	f.requireStarts(t, 2)
	f.requireFinished(t)
}

// A daemon that cannot report the container's state does not mean the container
// is gone, so the hook must not start it again.
func TestStartHookLeavesAContainerItCannotInspect(t *testing.T) {
	f := newStartSetupFixture(t)
	f.failStart(t)
	if err := f.hookDuring(t, func() { f.failNextInspect.Store(true) }); err == nil {
		t.Fatal("the hook reported success without knowing the container's state")
	}
	f.requireStarts(t, 1)
	f.hook(t)
	f.requireFinished(t)
}

// The hook reads the state of a container that exited, and the start then reads
// it again. A failure of that second read must not replace the container.
func TestStartHookLeavesAnExitedContainerItCannotInspectAgain(t *testing.T) {
	f := newStartSetupFixture(t)
	f.failStart(t)
	if err := f.hookDuring(t, func() {
		f.setState(`"Status":"running","Running":true`, `"Status":"exited","Running":false`)
		var inspects atomic.Int32
		f.onRequest = func(path string) {
			if strings.HasSuffix(path, "/containers/"+startSetupContainer+"/json") && inspects.Add(1) == 2 {
				f.failNextInspect.Store(true)
			}
		}
	}); err == nil {
		t.Error("the hook reported success without knowing the container's state")
	}
	creates, deletes, _ := f.daemon.snapshot()
	if id := f.row(t).ContainerID; id != startSetupContainer || creates != 0 || deletes != 0 {
		t.Fatalf("container %q after %d creates and %d deletes, want it left alone", id, creates, deletes)
	}
	f.requireStarts(t, 1)
	f.hook(t)
	f.requireStarts(t, 2)
	f.requireFinished(t)
}
