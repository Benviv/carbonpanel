// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// The decision table is the contract every daemon interaction is built on, so
// it is asserted without Docker at all.
func TestDecideModule(t *testing.T) {
	running := &storage.Server{ID: "srv", Status: storage.StatusRunning}
	stopped := &storage.Server{ID: "srv", Status: storage.StatusStopped}

	allReady := reconcileGates{DependenciesReady: true, HostPortsReady: true}

	cases := []struct {
		name   string
		mod    *storage.Module
		parent *storage.Server
		obs    ModuleObservation
		gates  reconcileGates
		want   moduleAction
	}{
		{
			name: "no record",
			mod:  nil,
			want: actionNone,
		},
		{
			name:   "running module whose container vanished under a running parent is recreated",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: running,
			obs:    ModuleObservation{Exists: false},
			want:   actionRecreate,
		},
		{
			name:   "running module whose container vanished under a stopped parent is not resurrected",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: stopped,
			obs:    ModuleObservation{Exists: false},
			want:   actionMarkGone,
		},
		{
			name:   "running module whose parent row is gone is not resurrected",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: nil,
			obs:    ModuleObservation{Exists: false},
			want:   actionMarkGone,
		},
		{
			name:   "a running orphan sidecar whose parent row is gone is stopped",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "same"},
			parent: nil,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: true},
			want:   actionStopOrphan,
		},
		{
			name:   "a stopped orphan sidecar whose parent row is gone is still retired",
			mod:    &storage.Module{Status: storage.ModuleStatusStopped, ContainerID: "same"},
			parent: nil,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: false},
			want:   actionStopOrphan,
		},
		{
			name:   "a drifted orphan sidecar whose parent row is gone is stopped",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: nil,
			obs:    ModuleObservation{Exists: true, ContainerID: "new", Running: true},
			want:   actionStopOrphan,
		},
		{
			name:   "running module whose container vanished under a starting parent waits",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: &storage.Server{ID: "srv", Status: storage.StatusStarting},
			obs:    ModuleObservation{Exists: false},
			want:   actionWaitForParent,
		},
		{
			name:   "running module whose container vanished under a creating parent waits",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: &storage.Server{ID: "srv", Status: storage.StatusCreating},
			obs:    ModuleObservation{Exists: false},
			want:   actionWaitForParent,
		},
		{
			name:   "running module whose container vanished under a deeply sleeping parent is not resurrected",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: &storage.Server{ID: "srv", Status: storage.StatusDeepSleep},
			obs:    ModuleObservation{Exists: false},
			want:   actionMarkGone,
		},
		{
			name: "stopped module whose container vanished is recorded as gone",
			mod:  &storage.Module{Status: storage.ModuleStatusStopped, ContainerID: "old"},
			obs:  ModuleObservation{Exists: false},
			want: actionMarkGone,
		},
		{
			name: "stopped module with no container id has nothing to do",
			mod:  &storage.Module{Status: storage.ModuleStatusStopped},
			obs:  ModuleObservation{Exists: false},
			want: actionNone,
		},
		{
			name:   "a drifted container id is adopted",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "new", Running: true},
			want:   actionAdopt,
		},
		{
			name:   "a container that exited while the row says running is adopted",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "same"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: false},
			want:   actionAdopt,
		},
		{
			name:   "a container that started while the row says stopped is adopted",
			mod:    &storage.Module{Status: storage.ModuleStatusStopped, ContainerID: "same"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: true},
			want:   actionAdopt,
		},
		{
			name:   "a restarting container is not mistaken for a clean stop",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "same"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: false, Alive: true},
			want:   actionNone,
		},
		{
			name:   "a starting container while the row says stopped is adopted as running",
			mod:    &storage.Module{Status: storage.ModuleStatusStopped, ContainerID: "same"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: false, Alive: true},
			want:   actionAdopt,
		},
		{
			name:   "a container that exited after a stop that was not confirmed is adopted",
			mod:    &storage.Module{Status: storage.ModuleStatusStopping, ContainerID: "same"},
			parent: running, obs: ModuleObservation{Exists: true, ContainerID: "same"}, want: actionAdopt,
		},
		{
			name:   "a failed start keeps its error",
			mod:    &storage.Module{Status: storage.ModuleStatusError, ContainerID: "same"},
			parent: running, obs: ModuleObservation{Exists: true, ContainerID: "same"}, want: actionNone,
		},
		{
			name:   "an agreeing observation needs no work",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "same"},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: true},
			gates:  allReady,
			want:   actionNone,
		},
		{
			name: "a missing container is not recreated while a dependency is stopped",
			mod: &storage.Module{
				Status: storage.ModuleStatusRunning, ContainerID: "old",
				Dependencies: []*v1.ModuleDependency{{ModuleId: "dep-a"}},
			},
			parent: running,
			obs:    ModuleObservation{Exists: false},
			gates:  reconcileGates{DependenciesReady: false, HostPortsReady: true},
			want:   actionWaitForDependency,
		},
		{
			name: "a missing container is recreated when dependencies are running",
			mod: &storage.Module{
				Status: storage.ModuleStatusRunning, ContainerID: "old",
				Dependencies: []*v1.ModuleDependency{{ModuleId: "dep-a"}},
			},
			parent: running,
			obs:    ModuleObservation{Exists: false},
			gates:  allReady,
			want:   actionRecreate,
		},
		{
			name: "an agreeing observation is not in sync while a dependency is stopped",
			mod: &storage.Module{
				Status: storage.ModuleStatusRunning, ContainerID: "same",
				Dependencies: []*v1.ModuleDependency{{ModuleId: "dep-a"}},
			},
			parent: running,
			obs:    ModuleObservation{Exists: true, ContainerID: "same", Running: true},
			gates:  reconcileGates{DependenciesReady: false, HostPortsReady: true},
			want:   actionWaitForDependency,
		},
		{
			name: "recreate waits on host port reservations",
			mod: &storage.Module{
				Status: storage.ModuleStatusRunning, ContainerID: "old",
				Ports: []*v1.ModulePort{{Name: "web", HostPort: 8100, ContainerPort: 8100}},
			},
			parent: running,
			obs:    ModuleObservation{Exists: false},
			gates:  reconcileGates{DependenciesReady: true, HostPortsReady: false},
			want:   actionWaitForPorts,
		},
		{
			name:   "a stopped parent still prevents resurrection when dependencies are ready",
			mod:    &storage.Module{Status: storage.ModuleStatusRunning, ContainerID: "old"},
			parent: stopped,
			obs:    ModuleObservation{Exists: false},
			gates:  allReady,
			want:   actionMarkGone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gates := tc.gates
			if gates == (reconcileGates{}) {
				gates = allReady
			}
			if got := decideModule(tc.mod, tc.parent, tc.obs, gates); got != tc.want {
				t.Fatalf("action = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestApplyReconcileGates(t *testing.T) {
	running := &storage.Module{Status: storage.ModuleStatusRunning}
	stopped := &storage.Module{Status: storage.ModuleStatusStopped}

	if got := applyReconcileGates(running, actionRecreate, reconcileGates{DependenciesReady: false, HostPortsReady: true}); got != actionWaitForDependency {
		t.Fatalf("recreate with blocked dependency = %s, want %s", got, actionWaitForDependency)
	}
	if got := applyReconcileGates(running, actionRecreate, reconcileGates{DependenciesReady: true, HostPortsReady: false}); got != actionWaitForPorts {
		t.Fatalf("recreate with blocked port = %s, want %s", got, actionWaitForPorts)
	}
	if got := applyReconcileGates(running, actionNone, reconcileGates{DependenciesReady: false, HostPortsReady: true}); got != actionWaitForDependency {
		t.Fatalf("in sync with blocked dependency = %s, want %s", got, actionWaitForDependency)
	}
	if got := applyReconcileGates(stopped, actionRecreate, reconcileGates{DependenciesReady: false, HostPortsReady: false}); got != actionRecreate {
		t.Fatalf("stopped module should ignore gates, got %s", got)
	}
}

func TestModulePublishesHostPort(t *testing.T) {
	if !modulePublishesHostPort(&v1.ModulePort{HostPort: 8080, ProxyEnabled: false}) {
		t.Fatal("direct host bind should publish")
	}
	if modulePublishesHostPort(&v1.ModulePort{HostPort: 8080, ProxyEnabled: true}) {
		t.Fatal("proxy-only port should not publish on the host")
	}
	if !modulePublishesHostPort(&v1.ModulePort{HostPort: 19132, ProxyEnabled: true, ExposePublic: true}) {
		t.Fatal("public proxied port should publish on the host")
	}
	if modulePublishesHostPort(&v1.ModulePort{HostPort: -1, ProxyEnabled: true, ExposePublic: true}) {
		t.Fatal("managed renderer private-port sentinel -1 must not publish or be checked as a host port")
	}
}

// newModuleReconcileFixture wires a manager against a fake daemon that answers
// the module label lookup and container inspect.
func newModuleReconcileFixture(t *testing.T, handler http.HandlerFunc) (*Manager, *storage.Store) {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)

	store := setupTestStore(t)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Errorf("close docker client: %v", err)
		}
	})
	return NewManager(store, cli, nil, nil, nil, logger.New()), store
}

func TestReconcileModuleRecordsAMissingContainerAsStopped(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.NotFound(w, r)
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-missing", Name: "srv", Status: storage.StatusRunning, NodeID: "local"}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	mod := &storage.Module{
		ID: "mod-missing", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "gone", Status: storage.ModuleStatusStopped,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileStopped {
		t.Fatalf("outcome = %s, want stopped", outcome)
	}
	got, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "" {
		t.Errorf("container id = %q, want it cleared", got.ContainerID)
	}
	if got.Status != storage.ModuleStatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
}

func TestReconcileModuleAdoptsTheDaemonStatus(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"live-container","Names":["/carbon-panel-module-mod-live"],"State":"running","Status":"Up 2 minutes"}]`))
		case strings.Contains(r.URL.Path, "/containers/live-container/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"live-container","Name":"/carbon-panel-module-mod-live","State":{"Status":"running","Running":true,"ExitCode":0},"Config":{"Labels":{}}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-live", Name: "srv", Status: storage.StatusRunning, NodeID: "local"}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	mod := &storage.Module{
		ID: "mod-live", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "recorded-container", Status: storage.ModuleStatusStopped,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileAdopted {
		t.Fatalf("outcome = %s, want adopted", outcome)
	}
	got, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "live-container" {
		t.Errorf("container id = %q, want the daemon's live-container", got.ContainerID)
	}
	if got.Status != storage.ModuleStatusRunning {
		t.Errorf("status = %s, want running", got.Status)
	}
}

func TestSeededBlueMapBackgroundAdoptsStatusFromVerifiedInspect(t *testing.T) {
	const id, moduleID, serverID = "same-container-id", "seeded-module", "seeded-server"
	for _, tc := range []struct {
		name, first, verified string
		want                  storage.ModuleStatus
		adopt                 func(context.Context, *Manager, *storage.Module) error
	}{
		{"reconcile stopped to running", "created", "running", storage.ModuleStatusRunning, func(ctx context.Context, manager *Manager, row *storage.Module) error {
			_, err := manager.ReconcileModule(ctx, row.ID)
			return err
		}},
		{"reconcile running to stopped", "running", "exited", storage.ModuleStatusStopped, func(ctx context.Context, manager *Manager, row *storage.Module) error {
			_, err := manager.ReconcileModule(ctx, row.ID)
			return err
		}},
		{"missing-container recovery", "created", "running", storage.ModuleStatusRunning, func(ctx context.Context, manager *Manager, row *storage.Module) error {
			return manager.restoreMissingModuleContainer(ctx, row.ID)
		}},
		{"start hook sees an already active container", "created", "running", storage.ModuleStatusRunning, func(ctx context.Context, manager *Manager, row *storage.Module) error {
			return manager.ensureModuleStarted(ctx, row)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var inspects, mutations atomic.Int32
			manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					mutations.Add(1)
					w.WriteHeader(http.StatusTeapot)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"` + id + `","State":"created"}]`))
				case strings.HasSuffix(r.URL.Path, "/containers/"+id+"/json"):
					state := tc.verified
					if inspects.Add(1) == 1 {
						state = tc.first
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": id, "State": map[string]string{"Status": state},
						"Config": map[string]any{"Image": bluemapsetup.ManagedWebappImage, "Labels": map[string]string{"carbon-panel.module.id": moduleID}},
						"Mounts": []map[string]any{{"Type": "bind", "Source": docker.ManagedBlueMapWebSource(root), "Destination": "/app/web", "RW": true}},
					})
				default:
					http.NotFound(w, r)
				}
			})
			ctx := context.Background()
			parent := &storage.Server{ID: serverID, Name: "seeded server", NodeID: "default", Status: storage.StatusRunning, DataPath: root}
			if err := store.CreateServer(ctx, parent); err != nil {
				t.Fatal(err)
			}
			row := &storage.Module{ID: moduleID, ServerID: serverID, TemplateID: "builtin-bluemap", Name: "BlueMap", NodeID: "default",
				Status: storage.ModuleStatusCreating, ManagedBlueMapWebapp: storage.BlueMapWebappAwaitingContainer}
			if err := store.CreateModule(ctx, row); err != nil {
				t.Fatal(err)
			}
			if err := tc.adopt(ctx, manager, row); err != nil {
				t.Fatalf("verified adoption failed or tried to start from stale status: %v", err)
			}
			got, err := store.GetModule(ctx, row.ID)
			if err != nil || got.ContainerID != id || got.Status != tc.want || got.ManagedBlueMapWebapp != storage.BlueMapWebappReady {
				t.Fatalf("stale state persisted over the verified state: %v, %v", got, err)
			}
			if inspects.Load() != 2 || mutations.Load() != 0 {
				t.Fatalf("adoption used unexpected runtime operations: %d inspects, %d mutations", inspects.Load(), mutations.Load())
			}
		})
	}
}

func TestReconcileModuleKeepsARunningModuleWhileDockerRestartsIt(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"restarting-container","Names":["/carbon-panel-module-mod-restarting"],"State":"restarting","Status":"Restarting"}]`))
		case strings.Contains(r.URL.Path, "/containers/restarting-container/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"restarting-container","Name":"/carbon-panel-module-mod-restarting","State":{"Status":"restarting","Running":true,"ExitCode":1},"Config":{"Labels":{}}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-restarting", Name: "srv", Status: storage.StatusRunning, NodeID: "local"}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	mod := &storage.Module{
		ID: "mod-restarting", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "restarting-container", Status: storage.ModuleStatusRunning,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileInSync {
		t.Fatalf("outcome = %s, want in_sync while Docker restarts the container", outcome)
	}
	got, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "restarting-container" || got.Status != storage.ModuleStatusRunning {
		t.Fatalf("restarting sidecar was marked stopped: %+v", got)
	}
}

func TestReconcileModuleLeavesTheRecordAloneWhenTheNodeIsUnreachable(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"daemon down"}`, http.StatusInternalServerError)
	})
	ctx := context.Background()
	mod := &storage.Module{
		ID: "mod-down", Name: "sidecar", ServerID: "srv-down", NodeID: "local",
		ContainerID: "kept", Status: storage.ModuleStatusRunning,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err == nil {
		t.Fatal("error = nil for an unreachable daemon; the record must not be reported as converged")
	}
	if outcome != ReconcileSkipped {
		t.Fatalf("outcome = %s, want skipped", outcome)
	}
	got, getErr := store.GetModule(ctx, mod.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if got.ContainerID != "kept" || got.Status != storage.ModuleStatusRunning {
		t.Errorf("record changed while the daemon was unreachable: %+v", got)
	}
}

func TestReconcileModuleWaitsWhenADependencyIsStopped(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.NotFound(w, r)
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-deps", Name: "srv", Status: storage.StatusRunning, NodeID: "local"}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	dep := &storage.Module{
		ID: "mod-dep", Name: "dependency", ServerID: server.ID, NodeID: "local",
		Status: storage.ModuleStatusStopped,
	}
	child := &storage.Module{
		ID: "mod-child", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "gone", Status: storage.ModuleStatusRunning,
		Dependencies: []*v1.ModuleDependency{{ModuleId: dep.ID}},
	}
	for _, row := range []*storage.Module{dep, child} {
		if err := store.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	outcome, err := manager.ReconcileModule(ctx, child.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileWaiting {
		t.Fatalf("outcome = %s, want waiting", outcome)
	}
	got, err := store.GetModule(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "gone" || got.Status != storage.ModuleStatusRunning {
		t.Fatalf("record changed while waiting: %+v", got)
	}
}

func TestReconcileModuleWaitsWhenAHostPortIsTaken(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(r.URL.Path, "/network/ports"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-port", Name: "srv", Status: storage.StatusRunning, NodeID: "local", Port: 25565}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	holder := &storage.Module{
		ID: "mod-holder", Name: "holder", ServerID: server.ID, NodeID: "local",
		Status: storage.ModuleStatusRunning,
		Ports:  []*v1.ModulePort{{Name: "web", HostPort: 8100, ContainerPort: 8100, Protocol: "tcp"}},
	}
	waiting := &storage.Module{
		ID: "mod-wait-port", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "gone", Status: storage.ModuleStatusRunning,
		Ports: []*v1.ModulePort{{Name: "web", HostPort: 8100, ContainerPort: 8100, Protocol: "tcp"}},
	}
	for _, row := range []*storage.Module{holder, waiting} {
		if err := store.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	outcome, err := manager.ReconcileModule(ctx, waiting.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileWaiting {
		t.Fatalf("outcome = %s, want waiting", outcome)
	}
	got, err := store.GetModule(ctx, waiting.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "gone" || got.Status != storage.ModuleStatusRunning {
		t.Fatalf("record changed while waiting on port: %+v", got)
	}
}

func TestReconcileModuleWaitsWhenTheParentIsStarting(t *testing.T) {
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.NotFound(w, r)
	})
	ctx := context.Background()
	server := &storage.Server{ID: "srv-starting", Name: "srv", Status: storage.StatusStarting, NodeID: "local"}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	mod := &storage.Module{
		ID: "mod-wait-parent", Name: "sidecar", ServerID: server.ID, NodeID: "local",
		ContainerID: "gone", Status: storage.ModuleStatusRunning,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule while parent is starting: %v", err)
	}
	if outcome != ReconcileWaiting {
		t.Fatalf("outcome = %s, want waiting so the sidecar is not marked gone", outcome)
	}
	got, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "gone" || got.Status != storage.ModuleStatusRunning {
		t.Fatalf("child was marked gone while the parent is starting: %+v", got)
	}

	if err := store.UpdateServerStatus(ctx, server.ID, storage.StatusRunning); err != nil {
		t.Fatal(err)
	}
	parent, err := store.GetServer(ctx, server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if action := decideModule(got, parent, ModuleObservation{Exists: false}, reconcileGates{DependenciesReady: true, HostPortsReady: true}); action != actionRecreate {
		t.Fatalf("action after parent is running = %s, want recreate", action)
	}
}

func TestReconcileModuleStopsAnOrphanContainerWhenTheParentIsGone(t *testing.T) {
	var stopped []string
	manager, store := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"orphan-container","Names":["/carbon-panel-module-mod-orphan-live"],"State":"running","Status":"Up 2 minutes"}]`))
		case strings.Contains(r.URL.Path, "/containers/orphan-container/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"orphan-container","Name":"/carbon-panel-module-mod-orphan-live","State":{"Status":"running","Running":true,"ExitCode":0},"Config":{"Labels":{}}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/orphan-container/stop"):
			stopped = append(stopped, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/orphan-container"):
			t.Fatalf("orphan reconciliation must not remove the container (DELETE %s)", r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	mod := &storage.Module{
		ID: "mod-orphan-live", Name: "orphan-sidecar", ServerID: "srv-missing", NodeID: "local",
		ContainerID: "orphan-container", Status: storage.ModuleStatusRunning,
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileStopped {
		t.Fatalf("outcome = %s, want stopped", outcome)
	}
	if len(stopped) != 1 {
		t.Fatalf("stop calls = %d, want 1", len(stopped))
	}
	got, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != storage.ModuleStatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
	if got.ContainerID != "" {
		t.Errorf("container id = %q, want cleared", got.ContainerID)
	}
}

func TestReconcileModuleIgnoresADeletedModule(t *testing.T) {
	manager, _ := newModuleReconcileFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	outcome, err := manager.ReconcileModule(context.Background(), "never-existed")
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileSkipped {
		t.Fatalf("outcome = %s, want skipped", outcome)
	}
}

func TestReconcileModuleSkipsWhenModuleLookupIsUncertain(t *testing.T) {
	store := setupTestStore(t)
	ctx := context.Background()
	mod := &storage.Module{ID: "mod-db-uncertain", Name: "sidecar", ServerID: "srv", NodeID: "local", Status: storage.ModuleStatusStopped}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	manager := NewManager(store, nil, nil, nil, nil, logger.New())
	outcome, err := manager.ReconcileModule(ctx, mod.ID)
	if err == nil {
		t.Fatalf("error = nil for an uncertain module lookup; convergence must not be assumed (outcome=%s)", outcome)
	}
	if outcome != ReconcileSkipped {
		t.Fatalf("outcome = %s, want skipped (err=%v)", outcome, err)
	}
	if !strings.Contains(err.Error(), "load module") {
		t.Fatalf("error = %v, want load module context", err)
	}
}
