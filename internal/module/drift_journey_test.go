// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

// moduleDaemon is a stateful fake Engine for the drift/reconnect journey.
// It records creates, stops, and volume-deleting removes so a pass cannot hide a
// duplicate sidecar or a casual purge.
type moduleDaemon struct {
	mu            sync.Mutex
	containers    []map[string]any
	inspect       map[string]string
	creates       int
	starts        int
	stops         int
	volumeDeletes int
	deletes       int
	nextCreateID  string
	imagePresent  bool
}

func newModuleDaemon() *moduleDaemon {
	return &moduleDaemon{
		inspect:      map[string]string{},
		nextCreateID: "recreated-sidecar",
		imagePresent: true,
	}
}

func (d *moduleDaemon) setRunning(id, name string, hostPort int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers = []map[string]any{{
		"Id":    id,
		"Names": []string{name},
		"State": "running",
		"Ports": []map[string]any{{"PublicPort": hostPort, "PrivatePort": hostPort, "Type": "udp"}},
	}}
	d.inspect[id] = fmt.Sprintf(`{"Id":%q,"Name":%q,"State":{"Status":"running","Running":true,"ExitCode":0},"Config":{"Labels":{}},"NetworkSettings":{"Ports":{"19132/udp":[{"HostIp":"0.0.0.0","HostPort":"%d"}]}}}`, id, name, hostPort)
}

func (d *moduleDaemon) setEmpty() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers = nil
}

func (d *moduleDaemon) snapshot() (creates, deletes, volumeDeletes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.creates, d.deletes, d.volumeDeletes
}

func (d *moduleDaemon) stopCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stops
}

func (d *moduleDaemon) startCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.starts
}

// containerIDFromPath extracts the id from /containers/<id>/<action>.
func containerIDFromPath(path string) string {
	const marker = "/containers/"
	i := strings.Index(path, marker)
	if i < 0 {
		return ""
	}
	rest := path[i+len(marker):]
	if j := strings.Index(rest, "/"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// setContainerStateLocked mirrors the daemon state transition a start or stop
// performs, so a second reconcile pass observes the sidecar the first pass
// actually left behind instead of the state it was created in. The caller holds
// d.mu.
func (d *moduleDaemon) setContainerStateLocked(id, state string, running bool) {
	if id == "" {
		return
	}
	for _, c := range d.containers {
		if c["Id"] == id {
			c["State"] = state
		}
	}
	body, ok := d.inspect[id]
	if !ok {
		return
	}
	if running {
		body = strings.Replace(body, `"Status":"created"`, `"Status":"running"`, 1)
		body = strings.Replace(body, `"Status":"exited"`, `"Status":"running"`, 1)
		body = strings.Replace(body, `"Running":false`, `"Running":true`, 1)
	} else {
		body = strings.Replace(body, `"Status":"running"`, `"Status":"exited"`, 1)
		body = strings.Replace(body, `"Running":true`, `"Running":false`, 1)
	}
	d.inspect[id] = body
}

func (d *moduleDaemon) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			if d.containers == nil {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode(d.containers)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			if d.imagePresent {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Id":"sha256:module-fixture"}`))
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/create"):
			d.creates++
			id := d.nextCreateID
			d.containers = []map[string]any{{
				"Id":    id,
				"Names": []string{"/carbon-panel-module-created"},
				"State": "created",
			}}
			d.inspect[id] = fmt.Sprintf(`{"Id":%q,"Name":"/carbon-panel-module-created","State":{"Status":"created","Running":false},"Config":{"Labels":{}}}`, id)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/start"):
			d.starts++
			d.setContainerStateLocked(containerIDFromPath(r.URL.Path), "running", true)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/stop"):
			d.stops++
			d.setContainerStateLocked(containerIDFromPath(r.URL.Path), "exited", false)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			d.deletes++
			if r.URL.Query().Get("v") == "1" || r.URL.Query().Get("v") == "true" {
				d.volumeDeletes++
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			for id, body := range d.inspect {
				if strings.Contains(r.URL.Path, "/containers/"+id+"/json") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(body))
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}
}

func newDriftFixture(t *testing.T, daemon *moduleDaemon) (*Manager, *storage.Store) {
	t.Helper()
	api := httptest.NewServer(daemon.handler())
	t.Cleanup(api.Close)
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return NewManager(store, cli, nil, nil, nil, logger.New()), store
}

func seedRunningSidecar(t *testing.T, store *storage.Store, moduleID, containerID string) (*storage.Server, *storage.Module) {
	t.Helper()
	server := &storage.Server{
		ID: "srv-drift", Name: "Survival", Status: storage.StatusRunning, NodeID: "local",
		ModLoader: storage.ModLoaderVanilla, MCVersion: "1.21", DataPath: t.TempDir(),
	}
	if err := store.DB().Create(server).Error; err != nil {
		t.Fatal(err)
	}
	tmpl := &storage.ModuleTemplate{
		ID: "tmpl-drift", Name: "sidecar", DockerImage: "example/sidecar:test", Type: storage.ModuleTemplateTypeBuiltin,
	}
	if err := store.DB().Create(tmpl).Error; err != nil {
		t.Fatal(err)
	}
	mod := &storage.Module{
		ID: moduleID, Name: "geyser", ServerID: server.ID, NodeID: "local",
		TemplateID: tmpl.ID, ContainerID: containerID, Status: storage.ModuleStatusRunning,
		Ports: []*v1.ModulePort{{Name: "Bedrock", HostPort: 19132, ContainerPort: 19132, Protocol: "udp", ExposePublic: true}},
	}
	if err := store.DB().Create(mod).Error; err != nil {
		t.Fatal(err)
	}
	return server, mod
}

func TestDriftJourneyExternalReplaceAdoptsIdentityAndPorts(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setRunning("replaced-live", "/carbon-panel-module-mod-drift", 19132)
	manager, store := newDriftFixture(t, daemon)
	_, mod := seedRunningSidecar(t, store, "mod-drift", "recorded-stale")

	outcome, err := manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileAdopted {
		t.Fatalf("outcome = %s, want adopted after an external replace", outcome)
	}
	got, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "replaced-live" {
		t.Fatalf("container id = %q, want the daemon's replacement", got.ContainerID)
	}
	if got.Status != storage.ModuleStatusRunning {
		t.Fatalf("status = %s, want running", got.Status)
	}
	if len(got.Ports) != 1 || got.Ports[0].HostPort != 19132 {
		t.Fatalf("ports = %+v, want the recorded 19132 (no duplicate bind)", got.Ports)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates != 0 {
		t.Fatalf("creates = %d, want 0 so the replacement is not duplicated", creates)
	}
	if deletes != 0 || volumeDeletes != 0 {
		t.Fatalf("deletes=%d volumeDeletes=%d, replace must not purge sidecar data", deletes, volumeDeletes)
	}
}

func TestDriftJourneyLostContainerDoesNotPurgeVolumes(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setEmpty()
	manager, store := newDriftFixture(t, daemon)
	_, mod := seedRunningSidecar(t, store, "mod-lost", "vanished")

	outcome, err := manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileRecreated {
		t.Fatalf("outcome = %s, want recreated after the container vanished", outcome)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates < 1 {
		t.Fatal("expected a restore create after the container was lost")
	}
	if volumeDeletes != 0 {
		t.Fatalf("volumeDeletes = %d, a missing sidecar must not RemoveVolumes", volumeDeletes)
	}
	if deletes != 0 {
		t.Fatalf("deletes = %d, a gone container has nothing to DELETE", deletes)
	}
	got, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Ports[0].HostPort != 19132 {
		t.Fatalf("host port drifted to %d during restore", got.Ports[0].HostPort)
	}
}

func TestDriftJourneyReconcileIsIdempotent(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setEmpty()
	manager, store := newDriftFixture(t, daemon)
	_, mod := seedRunningSidecar(t, store, "mod-idempotent", "vanished")

	// Hooks configured on the module would be an extra start or stop if a
	// reconcile pass emitted an event hook. A pass must not.
	stored, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.EventHooks = []*v1.ModuleEventHook{
		{Event: v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START, Action: v1.ModuleEventAction_MODULE_EVENT_ACTION_START},
		{Event: v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START, Action: v1.ModuleEventAction_MODULE_EVENT_ACTION_STOP},
	}
	if err := store.DB().Save(stored).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("first ReconcileModule: %v", err)
	}
	if outcome != ReconcileRecreated {
		t.Fatalf("first outcome = %s, want recreated after the container vanished", outcome)
	}
	createsAfterFirst, deletesAfterFirst, volumeDeletesAfterFirst := daemon.snapshot()
	startsAfterFirst := daemon.startCount()
	if createsAfterFirst != 1 || startsAfterFirst != 1 {
		t.Fatalf("first pass creates=%d starts=%d, want one create and one start", createsAfterFirst, startsAfterFirst)
	}
	if deletesAfterFirst != 0 || volumeDeletesAfterFirst != 0 {
		t.Fatalf("first pass deletes=%d volumeDeletes=%d, want 0", deletesAfterFirst, volumeDeletesAfterFirst)
	}
	recreated, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recreated.ContainerID != daemon.nextCreateID || recreated.Status != storage.ModuleStatusRunning {
		t.Fatalf("recreated module = container %q status %s, want %q running",
			recreated.ContainerID, recreated.Status, daemon.nextCreateID)
	}

	outcome, err = manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("second ReconcileModule: %v", err)
	}
	if outcome != ReconcileInSync {
		t.Fatalf("second outcome = %s, want in_sync", outcome)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates != createsAfterFirst {
		t.Fatalf("second pass creates = %d, want no additional create (first pass %d)", creates, createsAfterFirst)
	}
	if starts := daemon.startCount(); starts != startsAfterFirst {
		t.Fatalf("second pass starts = %d, want no additional start (first pass %d)", starts, startsAfterFirst)
	}
	if deletes != deletesAfterFirst || volumeDeletes != volumeDeletesAfterFirst {
		t.Fatalf("second pass deletes=%d volumeDeletes=%d, want no removals", deletes, volumeDeletes)
	}
	if stops := daemon.stopCount(); stops != 0 {
		t.Fatalf("second pass stops = %d, want zero hook or lifecycle emissions", stops)
	}
}

func TestDriftJourneyFailedHookRetryDoesNotDuplicate(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setRunning("hook-live", "/carbon-panel-module-mod-hook", 19132)
	manager, store := newDriftFixture(t, daemon)
	_, mod := seedRunningSidecar(t, store, "mod-hook", "hook-live")

	if err := manager.ensureModuleStarted(context.Background(), mod); err != nil {
		t.Fatalf("first hook start: %v", err)
	}
	createsAfterFirst, _, _ := daemon.snapshot()
	if err := manager.ensureModuleStarted(context.Background(), mod); err != nil {
		t.Fatalf("retry hook start: %v", err)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates != createsAfterFirst || creates != 0 {
		t.Fatalf("creates = %d (first pass %d), hook retry must not create a second sidecar", creates, createsAfterFirst)
	}
	if deletes != 0 || volumeDeletes != 0 {
		t.Fatalf("hook retry deleted sidecar data: deletes=%d volumeDeletes=%d", deletes, volumeDeletes)
	}
	if starts := daemon.startCount(); starts != 0 {
		t.Fatalf("starts = %d, an ensure-start hook retry must not restart a live sidecar or rerun its init command", starts)
	}
	got, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "hook-live" {
		t.Fatalf("container id = %q, want hook-live", got.ContainerID)
	}
}

func TestDriftJourneyParentDeleteDoesNotRecreateOrPurge(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setEmpty()
	manager, store := newDriftFixture(t, daemon)
	server, mod := seedRunningSidecar(t, store, "mod-orphan", "child-gone")
	if err := store.DB().Delete(server).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileStopped {
		t.Fatalf("outcome = %s, want stopped when the parent row is gone", outcome)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates != 0 {
		t.Fatalf("creates = %d, parent delete must not resurrect the sidecar", creates)
	}
	if volumeDeletes != 0 || deletes != 0 {
		t.Fatalf("parent-delete race purged volumes: deletes=%d volumeDeletes=%d", deletes, volumeDeletes)
	}
	if daemon.stopCount() != 0 {
		t.Fatalf("stops = %d, want 0 when the container is already gone", daemon.stopCount())
	}
	got, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != storage.ModuleStatusStopped {
		t.Fatalf("status = %s, want stopped", got.Status)
	}
	if got.ContainerID != "" {
		t.Fatalf("container id = %q, want cleared without a Docker remove", got.ContainerID)
	}
}

func TestDriftJourneyParentDeleteStopsOrphanContainerWithoutPurge(t *testing.T) {
	daemon := newModuleDaemon()
	daemon.setRunning("orphan-live", "/carbon-panel-module-mod-orphan-live", 19132)
	manager, store := newDriftFixture(t, daemon)
	server, mod := seedRunningSidecar(t, store, "mod-orphan-live", "orphan-live")
	if err := store.DB().Delete(server).Error; err != nil {
		t.Fatal(err)
	}

	outcome, err := manager.ReconcileModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatalf("ReconcileModule: %v", err)
	}
	if outcome != ReconcileStopped {
		t.Fatalf("outcome = %s, want stopped when the parent row is gone", outcome)
	}
	creates, deletes, volumeDeletes := daemon.snapshot()
	if creates != 0 {
		t.Fatalf("creates = %d, orphan convergence must not recreate the sidecar", creates)
	}
	if volumeDeletes != 0 || deletes != 0 {
		t.Fatalf("orphan convergence purged data: deletes=%d volumeDeletes=%d", deletes, volumeDeletes)
	}
	if daemon.stopCount() != 1 {
		t.Fatalf("stops = %d, want 1 to stop the orphan container", daemon.stopCount())
	}
	got, err := store.GetModule(context.Background(), mod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != storage.ModuleStatusStopped {
		t.Fatalf("status = %s, want stopped", got.Status)
	}
	if got.ContainerID != "" {
		t.Fatalf("container id = %q, want cleared without a Docker remove", got.ContainerID)
	}
}

func TestCreateModuleCancellationRecordsStoppedContainer(t *testing.T) {
	daemon := newModuleDaemon()
	api := httptest.NewServer(daemon.handler())
	t.Cleanup(api.Close)
	// Cancellation can discard the SQL connection, so use a disk-backed DB.
	cfg := &config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "sidecar.db"), AutoMigrate: true,
	}}
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	log := logger.New()
	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	manager := NewManager(store, cli, nil, cfg, nil, log)
	_, mod := seedRunningSidecar(t, store, "canceled-create", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel at the store write, after the daemon has returned a container ID.
	// Cancellation at the HTTP handler would race the client decoding it.
	if err := store.DB().Callback().Update().Before("gorm:update").
		Register("fixture:cancel_created_module", func(tx *gorm.DB) {
			columns, _ := tx.Statement.Dest.(map[string]any)
			if columns["container_id"] == daemon.nextCreateID && columns["status"] == storage.ModuleStatusStopped {
				cancel()
			}
		}); err != nil {
		t.Fatal(err)
	}

	if err := manager.CreateAndStartModule(ctx, mod.ID, false); err == nil || ctx.Err() != context.Canceled {
		t.Fatalf("post-create write did not see cancellation: %v", err)
	}
	row, err := store.GetModule(context.Background(), mod.ID)
	if err != nil || row.ContainerID != daemon.nextCreateID || row.Status != storage.ModuleStatusStopped {
		t.Fatalf("created module container and stopped state were not recovered together: %v, %v", row, err)
	}
	if err := manager.StartModule(context.Background(), mod.ID); err != nil {
		t.Fatalf("retry could not reuse created container: %v", err)
	}
	if err := store.RecordCreatedModuleContainer(context.Background(), mod.ID, "obsolete-container"); err != nil {
		t.Fatal(err)
	}
	row, err = store.GetModule(context.Background(), mod.ID)
	if err != nil || row.ContainerID != daemon.nextCreateID || row.Status != storage.ModuleStatusRunning {
		t.Fatalf("a recovery write overwrote a later start: %v, %v", row, err)
	}
	if creates, _, _ := daemon.snapshot(); creates != 1 {
		t.Fatalf("retry created %d containers, want one", creates)
	}
}
