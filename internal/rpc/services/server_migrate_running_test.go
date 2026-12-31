// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// fakeNodeDaemon is a minimal Docker daemon for two-host migration tests.
type fakeNodeDaemon struct {
	daemonID           string
	mu                 sync.Mutex
	calls              []string
	createFails        bool
	startFails         bool
	stopFails          bool
	inspectCode        int
	listCode           int
	labeledSource      bool
	retainedSource     bool
	legacyRetained     bool
	retainedStopped    bool
	recordedStopped    bool
	namedSource        bool
	noState            bool
	paused             bool
	unhealthy          bool
	targetStopFails    bool
	targetRemoveFails  bool
	sourceRestartFails bool
	onTargetStart      func()
	onTargetStop       func()
}

// record stores "METHOD /path" with the negotiated API version prefix
// stripped so assertions can match stable paths.
func (f *fakeNodeDaemon) record(method, path string) {
	if i := strings.Index(path[1:], "/"); strings.HasPrefix(path, "/v1.") && i >= 0 {
		path = path[i+1:]
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method+" "+path)
}

func (f *fakeNodeDaemon) has(call string) bool {
	return f.count(call) > 0
}

func (f *fakeNodeDaemon) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	matches := 0
	for _, c := range f.calls {
		if strings.Contains(c, call) {
			matches++
		}
	}
	return matches
}

func (f *fakeNodeDaemon) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.record(r.Method, r.URL.Path)
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ID":` + strconv.Quote(f.daemonID) + `}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			if f.listCode != 0 {
				w.WriteHeader(f.listCode)
				_, _ = w.Write([]byte(`{"message":"source inventory unavailable"}`))
				return
			}
			if f.labeledSource {
				_, _ = w.Write([]byte(`[{"Id":"replacement","Names":["/carbon-panel-server-server-1"],"State":"running","Labels":{"carbon-panel.server.id":"server-1"}}]`))
				return
			}
			if f.retainedSource || (f.legacyRetained && strings.Contains(r.URL.Query().Get("filters"), "carbon-panel-replaced-")) {
				state := "running"
				if f.retainedStopped {
					state = "exited"
				}
				_, _ = w.Write([]byte(`[{"Id":"retained","Names":["/carbon-panel-replaced-server-1-1"],"State":` + strconv.Quote(state) + `}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/carbon-panel-server-server-1/json") && f.namedSource:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"legacy-replacement","Name":"/carbon-panel-server-server-1","State":{"Status":"running","Running":true}}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/old-1/json"):
			w.Header().Set("Content-Type", "application/json")
			if f.inspectCode != 0 {
				w.WriteHeader(f.inspectCode)
				_, _ = w.Write([]byte(`{"message":"source container could not be inspected"}`))
				return
			}
			if f.recordedStopped {
				_, _ = w.Write([]byte(`{"Id":"old-1","State":{"Status":"exited","Running":false}}`))
				return
			}
			if f.noState {
				_, _ = w.Write([]byte(`{"Id":"old-1"}`))
				return
			}
			if f.paused {
				_, _ = w.Write([]byte(`{"Id":"old-1","State":{"Status":"paused","Paused":true,"Running":true}}`))
				return
			}
			if f.unhealthy {
				_, _ = w.Write([]byte(`{"Id":"old-1","State":{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"old-1","Name":"/carbon-panel-server-server-1","State":{"Status":"running","Running":true}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/old-1/stop"):
			if f.stopFails {
				http.Error(w, `{"message":"stop failed"}`, http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/old-1/kill"):
			http.Error(w, `{"message":"kill failed"}`, http.StatusInternalServerError)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			if f.createFails {
				http.Error(w, `{"message":"create failed"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"new-2","Warnings":[]}`))
		case r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/containers/new-2/stop") ||
			strings.HasSuffix(r.URL.Path, "/containers/new-2/kill")):
			if f.onTargetStop != nil {
				f.onTargetStop()
			}
			if f.targetStopFails {
				http.Error(w, `{"message":"target daemon unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/new-2/start"):
			if f.onTargetStart != nil {
				f.onTargetStart()
			}
			if f.startFails {
				http.Error(w, `{"message":"start failed"}`, http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/old-1/start"):
			if f.sourceRestartFails {
				http.Error(w, `{"message":"source daemon unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			if f.targetRemoveFails && strings.HasSuffix(r.URL.Path, "/containers/new-2") {
				http.Error(w, `{"message":"target daemon unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}
}

// runningMigrationFixture builds the two-host shape for running-path
// migrations: two fake daemons, two storage mounts with a known source world,
// and a player-facing listener for the playability probe.
type runningMigrationFixture struct {
	svc      *ServerService
	store    *db.Store
	source   *fakeNodeDaemon
	target   *fakeNodeDaemon
	worldA   string
	worldB   string
	listener net.Listener
}

func newRunningMigrationFixture(t *testing.T) *runningMigrationFixture {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	base := t.TempDir()
	mountA := filepath.Join(base, "mount-a")
	mountB := filepath.Join(base, "mount-b")
	for _, m := range []string{mountA, mountB} {
		if err := os.MkdirAll(m, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// A local listener stands in for the target server's player endpoint.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, aerr := listener.Accept()
			if aerr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, portStr, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	source := &fakeNodeDaemon{daemonID: "daemon-a"}
	target := &fakeNodeDaemon{daemonID: "daemon-b"}
	srcSrv := httptest.NewServer(source.handler())
	t.Cleanup(srcSrv.Close)
	dstSrv := httptest.NewServer(target.handler())
	t.Cleanup(dstSrv.Close)

	log := logger.New()
	dockerCli, err := docker.NewClient("tcp://127.0.0.1:1", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dockerCli.Close() })

	svc := NewServerService(store, dockerCli, nil, &config.Config{
		Storage: config.StorageConfig{DataDir: filepath.Join(base, "panel-data")},
	}, nil, nil, nil, nil, nil, log, nil, nil, nil)

	// Both nodes are remote with reachable shared storage: the mapping model
	// from ADR 0005, with each host seeing its own mount at the same logical
	// data path.
	node1 := &db.Node{
		ID: "node-1", Name: "Node 1", Host: "tcp://" + strings.TrimPrefix(srcSrv.URL, "http://"), AdvertisedIP: "127.0.0.1",
		Enabled: true, Status: db.NodeStatusOnline, StorageRoot: mountA,
	}
	if err := store.CreateNode(ctx, node1); err != nil {
		t.Fatal(err)
	}
	node2 := &db.Node{
		ID: "node-2", Name: "Node 2", Host: "tcp://" + strings.TrimPrefix(dstSrv.URL, "http://"), AdvertisedIP: "127.0.0.1",
		Enabled: true, Status: db.NodeStatusOnline, StorageRoot: mountB,
	}
	if err := store.CreateNode(ctx, node2); err != nil {
		t.Fatal(err)
	}
	markMigrationTestMounts(t, node1, node2)

	dataPath := filepath.Join(base, "logical", "servers", "srv-data")
	server := &db.Server{
		ID: "server-1", Name: "Survival World", ModLoader: db.ModLoaderPaper, MCVersion: "1.21.1",
		NodeID: "node-1", ContainerID: "old-1", Status: db.StatusRunning,
		Port: port, Memory: 4096, DataPath: dataPath,
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveServerConfig(ctx, &db.ServerConfig{ID: "cfg-1", ServerID: "server-1"}); err != nil {
		t.Fatal(err)
	}

	worldA := filepath.Join(mountA, filepath.Base(dataPath))
	if err := os.MkdirAll(filepath.Join(worldA, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldA, "world", "level.dat"), []byte("level-1"), 0o644); err != nil {
		t.Fatal(err)
	}

	return &runningMigrationFixture{svc: svc, store: store, source: source, target: target, worldA: worldA, worldB: filepath.Join(mountB, filepath.Base(dataPath)), listener: listener}
}

func (f *runningMigrationFixture) migrate(t *testing.T) error {
	t.Helper()
	return f.migrateContext(context.Background())
}

func (f *runningMigrationFixture) migrateContext(ctx context.Context) error {
	_, err := f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{
		Id:           "server-1",
		TargetNodeId: "node-2",
		Force:        boolPtr(true),
	}))
	return err
}

func TestMigrateServerRunningCutsOverAfterPlayability(t *testing.T) {
	f := newRunningMigrationFixture(t)

	if err := f.migrate(t); err != nil {
		t.Fatalf("running migration failed: %v", err)
	}
	if !f.source.has("POST /containers/old-1/stop") {
		t.Fatal("source container must be stopped before transfer")
	}
	if !f.target.has("POST /containers/create") || !f.target.has("POST /containers/new-2/start") {
		t.Fatal("target container must be created and started")
	}
	if !f.source.has("DELETE /containers/old-1") {
		t.Fatal("source container must be cleaned up after committed cutover")
	}
	updated, err := f.store.GetServer(context.Background(), "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.NodeID != "node-2" || updated.ContainerID != "new-2" || updated.Status != db.StatusRunning {
		t.Fatalf("ownership not committed: node=%s container=%s status=%s", updated.NodeID, updated.ContainerID, updated.Status)
	}
	if err := f.store.AssertNoServerOperation(context.Background(), "server-1"); err != nil {
		t.Errorf("migration must release the operation lock: %v", err)
	}
}

func TestMigrateServerRefusesUnsafeSourceBeforeCopy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		inspectCode int
		noState     bool
		paused      bool
		want        connect.Code
	}{
		{name: "daemon unavailable", inspectCode: http.StatusServiceUnavailable, want: connect.CodeUnavailable},
		{name: "inspect has no state", noState: true, want: connect.CodeUnavailable},
		{name: "paused source", paused: true, want: connect.CodeFailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunningMigrationFixture(t)
			f.source.inspectCode = tc.inspectCode
			f.source.noState = tc.noState
			f.source.paused = tc.paused

			err := f.migrate(t)
			if connect.CodeOf(err) != tc.want {
				t.Errorf("source must be refused with %s, got %v", tc.want, err)
			}
			if !f.source.has("GET /containers/old-1/json") {
				t.Error("migration never tried to inspect the source container")
			}
			if f.source.has("POST /containers/old-1/") || f.source.has("DELETE /containers/old-1") {
				t.Error("a source refused in preflight must not be stopped or removed")
			}
			if f.target.has("POST /containers/") {
				t.Error("a source refused in preflight must not create or start a target container")
			}
			if _, err := os.Stat(f.worldB); !os.IsNotExist(err) {
				t.Errorf("migration must leave the target world absent, stat returned %v", err)
			}
			contents, err := os.ReadFile(filepath.Join(f.worldA, "world", "level.dat"))
			if err != nil || string(contents) != "level-1" {
				t.Errorf("source world changed: %q, %v", contents, err)
			}
			ctx := context.Background()
			server, err := f.store.GetServer(ctx, "server-1")
			if err != nil {
				t.Fatal(err)
			}
			if server.NodeID != "node-1" || server.ContainerID != "old-1" || server.Status != db.StatusRunning {
				t.Errorf("migration changed source ownership or status: node=%s container=%s status=%s", server.NodeID, server.ContainerID, server.Status)
			}
			if err := f.store.AssertNoServerOperation(ctx, "server-1"); err != nil {
				t.Errorf("preflight refusal must not leave an operation lock: %v", err)
			}
		})
	}
}

func TestMigrateServerRefusesUnconfirmedAbsenceOfSource(t *testing.T) {
	for _, tc := range []struct {
		name            string
		emptyID         bool
		labeledSource   bool
		namedSource     bool
		retainedSource  bool
		legacyRetained  bool
		recordedStopped bool
		listCode        int
		want            connect.Code
	}{
		{name: "empty ID with a labeled writer", emptyID: true, labeledSource: true, want: connect.CodeAborted},
		{name: "stale ID with a labeled writer", labeledSource: true, want: connect.CodeAborted},
		{name: "stale ID with a legacy named writer", namedSource: true, want: connect.CodeAborted},
		{name: "stopped recorded ID with a labeled writer", recordedStopped: true, labeledSource: true, want: connect.CodeAborted},
		{name: "empty ID with a running retained container", emptyID: true, retainedSource: true, want: connect.CodeAborted},
		{name: "stopped recorded ID with an unlabeled retained writer", recordedStopped: true, legacyRetained: true, want: connect.CodeAborted},
		{name: "stale ID with unavailable inventory", listCode: http.StatusServiceUnavailable, want: connect.CodeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunningMigrationFixture(t)
			f.source.inspectCode = http.StatusNotFound
			f.source.labeledSource = tc.labeledSource
			f.source.namedSource = tc.namedSource
			f.source.retainedSource = tc.retainedSource
			f.source.legacyRetained = tc.legacyRetained
			f.source.recordedStopped = tc.recordedStopped
			f.source.listCode = tc.listCode
			if tc.recordedStopped {
				f.source.inspectCode = 0
			}

			ctx := context.Background()
			server, err := f.store.GetServer(ctx, "server-1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.emptyID {
				server.ContainerID = ""
				if err := f.store.UpdateServer(ctx, server); err != nil {
					t.Fatal(err)
				}
			}

			err = f.migrate(t)
			if code := connect.CodeOf(err); code != tc.want {
				t.Errorf("migration code = %s, want %s: %v", code, tc.want, err)
			}
			if !f.source.has("GET /containers/json") {
				t.Error("migration did not check source inventory")
			}
			if tc.namedSource && !f.source.has("GET /containers/carbon-panel-server-server-1/json") {
				t.Error("migration did not check the deterministic source container name")
			}
			if f.source.has("POST /containers/") || f.source.has("DELETE /containers/") || f.target.has("POST /containers/") {
				t.Error("preflight refusal must not mutate either Docker daemon")
			}
			if _, err := os.Stat(f.worldB); !os.IsNotExist(err) {
				t.Errorf("preflight refusal must leave the target world absent: %v", err)
			}
			contents, err := os.ReadFile(filepath.Join(f.worldA, "world", "level.dat"))
			if err != nil || string(contents) != "level-1" {
				t.Errorf("source world changed: %q, %v", contents, err)
			}
			updated, err := f.store.GetServer(ctx, "server-1")
			if err != nil {
				t.Fatal(err)
			}
			if updated.NodeID != server.NodeID || updated.ContainerID != server.ContainerID || updated.Status != server.Status {
				t.Errorf("migration changed the source binding: node=%s container=%s status=%s", updated.NodeID, updated.ContainerID, updated.Status)
			}
			if err := f.store.AssertNoServerOperation(ctx, "server-1"); err != nil {
				t.Errorf("preflight refusal must not retain a journal lock: %v", err)
			}
		})
	}
}

func TestMigrateServerMissingSourceCanMigrateOffline(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.source.inspectCode = http.StatusNotFound
	f.source.retainedSource = true
	f.source.retainedStopped = true

	ctx := context.Background()
	server, err := f.store.GetServer(ctx, "server-1")
	if err != nil {
		t.Fatal(err)
	}
	server.Status = db.StatusStopped
	if err := f.store.UpdateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	if err := f.migrate(t); err != nil {
		t.Fatal(err)
	}
	if f.source.has("DELETE /containers/old-1") || f.target.has("POST /containers/") {
		t.Fatal("offline migration must not remove a missing source or start a target")
	}
	contents, err := os.ReadFile(filepath.Join(f.worldB, "world", "level.dat"))
	if err != nil || string(contents) != "level-1" {
		t.Fatalf("target world was not copied: %q, %v", contents, err)
	}
}

func TestMigrateServerQuiescesAnUnhealthyRunningSource(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.source.unhealthy = true

	if err := f.migrate(t); err != nil {
		t.Fatal(err)
	}
	if !f.source.has("POST /containers/old-1/stop") || !f.target.has("POST /containers/new-2/start") {
		t.Fatal("an unhealthy running source must still be stopped before starting the target")
	}
}

func TestMigrateServerStopFailureAbortsBeforeTransfer(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.source.stopFails = true

	assertMigrationNeedsReconciliation(t, f, f.migrate(t))
	if f.target.has("POST /containers/create") {
		t.Fatal("no target container may be created while the source is not quiesced")
	}
	if _, err := os.Stat(filepath.Join(f.worldB, "world", "level.dat")); !os.IsNotExist(err) {
		t.Fatalf("no world may be copied while the source stop is unconfirmed, stat returned %v", err)
	}
	updated, err := f.store.GetServer(context.Background(), "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.NodeID != "node-1" {
		t.Fatalf("aborted migration must leave ownership on the source, got %s", updated.NodeID)
	}
}

func TestMigrateServerCreateFailureRestoresSource(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.target.createFails = true

	if err := f.migrate(t); err == nil {
		t.Fatal("target create failure must fail the migration")
	}
	if !f.source.has("POST /containers/old-1/start") {
		t.Fatal("source container must be restarted on rollback")
	}
	if f.source.has("DELETE /containers/old-1") {
		t.Fatal("source container must survive a failed migration")
	}
	updated, err := f.store.GetServer(context.Background(), "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.NodeID != "node-1" || updated.ContainerID != "old-1" {
		t.Fatalf("rollback must keep source ownership, got node=%s container=%s", updated.NodeID, updated.ContainerID)
	}
}

func TestMigrateServerStartFailureRemovesTargetAndRestoresSource(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.target.startFails = true

	if err := f.migrate(t); err == nil {
		t.Fatal("target start failure must fail the migration")
	}
	if !f.target.has("DELETE /containers/new-2") {
		t.Fatal("unusable target container must be removed on rollback")
	}
	if !f.source.has("POST /containers/old-1/start") {
		t.Fatal("source container must be restarted on rollback")
	}
	if f.source.has("DELETE /containers/old-1") {
		t.Fatal("source container must survive a failed migration")
	}
	updated, err := f.store.GetServer(context.Background(), "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.NodeID != "node-1" || updated.ContainerID != "old-1" {
		t.Fatalf("rollback must keep source ownership, got node=%s container=%s", updated.NodeID, updated.ContainerID)
	}
}

func TestMigrateServerPlayabilityTimeoutRollsBack(t *testing.T) {
	f := newRunningMigrationFixture(t)

	// Point the playability probe at a dead endpoint and bound the wait.
	_ = f.listener.Close()
	oldTimeout := migrationPlayabilityTimeout
	migrationPlayabilityTimeout = 300 * time.Millisecond
	t.Cleanup(func() { migrationPlayabilityTimeout = oldTimeout })

	if err := f.migrate(t); err == nil {
		t.Fatal("a target that never accepts players must not report success")
	}
	if !f.target.has("DELETE /containers/new-2") {
		t.Fatal("unplayable target container must be removed on rollback")
	}
	if !f.source.has("POST /containers/old-1/start") {
		t.Fatal("source container must be restarted on rollback")
	}
	updated, err := f.store.GetServer(context.Background(), "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.NodeID != "node-1" {
		t.Fatalf("rollback must keep source ownership, got %s", updated.NodeID)
	}
}

func TestMigrateServerUnknownTargetRollbackKeepsSourceStopped(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stopFails   bool
		removeFails bool
	}{
		{name: "target stop unconfirmed", stopFails: true},
		{name: "target removal unconfirmed", removeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunningMigrationFixture(t)
			f.target.targetStopFails = tc.stopFails
			f.target.targetRemoveFails = tc.removeFails
			_ = f.listener.Close()
			oldTimeout := migrationPlayabilityTimeout
			migrationPlayabilityTimeout = 300 * time.Millisecond
			t.Cleanup(func() { migrationPlayabilityTimeout = oldTimeout })

			assertMigrationNeedsReconciliation(t, f, f.migrate(t))
			if !f.target.has("POST /containers/new-2/start") || !f.target.has("POST /containers/new-2/stop") {
				t.Fatal("fixture never reached rollback after starting the target")
			}
			if got := f.target.has("DELETE /containers/new-2"); got != tc.removeFails {
				t.Errorf("target removal called = %t; want %t after target stop", got, tc.removeFails)
			}
			if f.source.has("POST /containers/old-1/start") {
				t.Error("uncertain rollback must keep the source stopped")
			}
			if f.source.has("DELETE /containers/old-1") {
				t.Error("rollback must preserve the source container")
			}
		})
	}
}

func TestMigrateServerSourceRestartFailureKeepsJournalLock(t *testing.T) {
	f := newRunningMigrationFixture(t)
	f.target.createFails = true
	f.source.sourceRestartFails = true

	assertMigrationNeedsReconciliation(t, f, f.migrate(t))
	if !f.source.has("POST /containers/old-1/start") {
		t.Fatal("fixture never reached the source restart")
	}
}

func TestMigrateServerRollbackSurvivesCallerCancellation(t *testing.T) {
	f := newRunningMigrationFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.target.onTargetStart = cancel

	if err := f.migrateContext(ctx); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("migration cancelled by the caller: %v", err)
	}
	if !f.target.has("POST /containers/new-2/stop") || !f.target.has("DELETE /containers/new-2") {
		t.Fatal("cancellation must allow rollback to quiesce and remove the target")
	}
	if !f.source.has("POST /containers/old-1/start") {
		t.Fatal("confirmed target removal must allow restarting the source")
	}
	if err := f.store.AssertNoServerOperation(context.Background(), "server-1"); err != nil {
		t.Fatalf("confirmed rollback must release the lifecycle lock: %v", err)
	}
}

func assertMigrationNeedsReconciliation(t *testing.T, f *runningMigrationFixture, err error) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("expected a migration reconciliation precondition, got %v", err)
	}
	var rpcErr *connect.Error
	if !errors.As(err, &rpcErr) || rpcErr.Message() != errMigrationNeedsReconciliation.Error() {
		t.Errorf("RPC must give only the operator-facing reconciliation message, got %v", err)
	}
	active, err := f.store.ListActiveServerOperations(context.Background())
	if err != nil || len(active) != 1 {
		t.Fatalf("expected one held migration lock, got %+v, %v", active, err)
	}
	if !strings.Contains(active[0].LastError, "could not ") {
		t.Errorf("journal must keep the underlying recovery detail, got %q", active[0].LastError)
	}
	view := operation.DescribeAt(&active[0], time.Now())
	if active[0].Kind != "migrate" || view.Outcome != operation.OutcomeUnknown || view.NextAction != operation.ActionResolve || !view.HoldsLock {
		t.Errorf("expected an unknown migration that needs resolution, got %+v", view)
	}
}

type migrationFailureRouter struct {
	recordingRouter
	fail func(*db.Server) error
}

func (r *migrationFailureRouter) UpdateServerRoute(server *db.Server) error {
	return r.fail(server)
}

func TestMigrateServerRouteFailureRestoresOwnershipBeforeRestart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rejectWrite bool
	}{
		{name: "caller cancelled after cutover"},
		{name: "source ownership restoration unconfirmed", rejectWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunningMigrationFixture(t)
			readCtx := context.Background()
			migrationCtx, cancel := context.WithCancel(readCtx)
			defer cancel()

			original, err := f.store.GetServer(readCtx, "server-1")
			if err != nil {
				t.Fatal(err)
			}
			before := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			original.LastStarted = &before
			original.ProxyHostname = "migration.example.test"
			if err := f.store.UpdateServer(readCtx, original); err != nil {
				t.Fatal(err)
			}
			lease := db.BackendPortLease{
				NodeID: original.NodeID, ServerID: original.ID, Port: original.Port,
				Protocol: "tcp", Address: "0.0.0.0",
			}
			if err := f.store.DB().Create(&lease).Error; err != nil {
				t.Fatal(err)
			}
			readOwnership := func() (*db.Server, string) {
				t.Helper()
				server, err := f.store.GetServer(readCtx, original.ID)
				if err != nil {
					t.Fatal(err)
				}
				leases, err := f.store.ListBackendPortLeases(readCtx)
				if err != nil || len(leases) != 1 {
					t.Fatalf("expected one owned lease, got %+v, %v", leases, err)
				}
				return server, leases[0].NodeID
			}
			f.svc.proxy = &migrationFailureRouter{fail: func(routed *db.Server) error {
				server, leaseNode := readOwnership()
				if routed.NodeID != "node-2" || server.NodeID != "node-2" || server.ContainerID != "new-2" || leaseNode != "node-2" {
					t.Fatalf("route cutover did not see target ownership and lease: row=%s container=%s lease=%s", server.NodeID, server.ContainerID, leaseNode)
				}
				if tc.rejectWrite {
					const trigger = `CREATE TRIGGER reject_migration_ownership_restore
						BEFORE UPDATE OF node_id ON servers
						WHEN OLD.node_id = 'node-2' AND NEW.node_id = 'node-1'
						BEGIN SELECT RAISE(ABORT, 'fixture ownership restoration unavailable'); END`
					if err := f.store.DB().Exec(trigger).Error; err != nil {
						t.Fatal(err)
					}
				}
				cancel()
				return errors.New("fixture route cutover failed")
			}}

			err = f.migrateContext(migrationCtx)
			server, leaseNode := readOwnership()
			if tc.rejectWrite {
				assertMigrationNeedsReconciliation(t, f, err)
				if server.NodeID != "node-2" || leaseNode != "node-2" {
					t.Fatalf("failed restoration must leave row and lease together: row=%s lease=%s", server.NodeID, leaseNode)
				}
				if !f.target.has("POST /containers/new-2/stop") || f.target.has("DELETE /containers/new-2") {
					t.Fatal("retain the quiesced target while recorded ownership is still there")
				}
				if f.source.has("POST /containers/old-1/start") {
					t.Fatal("rollback must not restart the source with target ownership recorded")
				}
				return
			}
			if !f.target.has("DELETE /containers/new-2") {
				t.Fatal("rollback must remove the stopped target after restoring ownership")
			}
			if err == nil || !strings.Contains(err.Error(), "fixture route cutover failed") {
				t.Fatalf("migration should report the route failure: %v", err)
			}
			if server.NodeID != original.NodeID || server.ContainerID != original.ContainerID || leaseNode != original.NodeID ||
				server.LastStarted == nil || !server.LastStarted.Equal(before) {
				t.Errorf("expected original row, lease and LastStarted: row=%s container=%s lease=%s started=%v", server.NodeID, server.ContainerID, leaseNode, server.LastStarted)
			}
			if !f.source.has("POST /containers/old-1/start") {
				t.Error("confirmed ownership restoration must allow the source restart")
			}
			if err := f.store.AssertNoServerOperation(readCtx, original.ID); err != nil {
				t.Errorf("confirmed rollback must release the journal: %v", err)
			}
		})
	}
}

func TestMigrateServerRejectsChangedRequestIDPayload(t *testing.T) {
	f := newRunningMigrationFixture(t)
	ctx := context.Background()
	third := &fakeNodeDaemon{daemonID: "daemon-c"}
	thirdDaemon := httptest.NewServer(third.handler())
	t.Cleanup(thirdDaemon.Close)
	const thirdNodeID = "node-3"
	thirdMount := t.TempDir()
	if err := f.store.CreateNode(ctx, &db.Node{
		ID: thirdNodeID, Name: "Node 3", Host: "tcp://" + strings.TrimPrefix(thirdDaemon.URL, "http://"),
		Enabled: true, AdvertisedIP: "127.0.0.1", Status: db.NodeStatusOnline, StorageRoot: thirdMount,
	}); err != nil {
		t.Fatal(err)
	}
	// The independent shared-storage guard also qualifies this destination.
	if err := os.WriteFile(filepath.Join(thirdMount, ".carbonpanel-shared-storage"), []byte(thirdNodeID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.target.createFails = true
	call := func(nodeID string, force bool) error {
		_, err := f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{
			Id: "server-1", TargetNodeId: nodeID, Force: boolPtr(force), RequestId: "migration-replay",
		}))
		return err
	}

	first := call("node-2", true)
	if connect.CodeOf(first) != connect.CodeInternal || !strings.Contains(first.Error(), "failed to create container on target node") {
		t.Fatalf("first request must reach target creation and roll back: %v", first)
	}
	if err := f.store.AssertNoServerOperation(ctx, "server-1"); err != nil {
		t.Fatalf("confirmed recovery must release the active lock: %v", err)
	}
	if err := call("node-2", true); !errors.Is(err, operation.ErrAlreadyFailed) {
		t.Errorf("same request must replay its recorded failure: %v", err)
	}
	if err := call("node-2", false); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("changed force must report a request conflict: %v", err)
	}
	if err := call(thirdNodeID, true); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("changed destination must report a request conflict: %v", err)
	}
	thirdWorld := filepath.Join(thirdMount, filepath.Base(f.worldA))
	if _, err := os.Stat(thirdWorld); !os.IsNotExist(err) {
		t.Errorf("conflicting destination must stay absent: %v", err)
	}
	if f.source.count("POST /containers/old-1/stop") != 1 || f.source.count("POST /containers/old-1/start") != 1 ||
		f.target.count("POST /containers/create") != 1 || third.count("POST /containers/create") != 0 {
		t.Error("replays must not dispatch a second Docker mutation")
	}
}

func TestMigrateServerRefusesLegacyRequestWithoutComparableIntent(t *testing.T) {
	f := newRunningMigrationFixture(t)
	ctx := context.Background()
	server, err := f.store.GetServer(ctx, "server-1")
	if err != nil {
		t.Fatal(err)
	}
	const requestID = "migration-legacy-replay"
	op, _, err := f.store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID,
		operation.StorageKey(requestID, "migrate"), "migrate", operation.Digest("migrate", server))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.AdvanceServerOperation(ctx, op.ID, db.ServerOperationPrepared, db.ServerOperationFailed, "original recorded failure"); err != nil {
		t.Fatal(err)
	}

	_, err = f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{
		Id: server.ID, TargetNodeId: "node-2", Force: boolPtr(true), RequestId: requestID,
	}))
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("the legacy key has no comparable migration intent and must conflict: %v", err)
	}
	original, err := f.store.GetServerOperation(ctx, op.ID)
	if err != nil || original.Phase != db.ServerOperationFailed || original.LastError != "original recorded failure" {
		t.Errorf("legacy journal row changed: %+v, %v", original, err)
	}
	if _, err := os.Stat(f.worldB); !os.IsNotExist(err) {
		t.Errorf("legacy request must not create a target directory: %v", err)
	}
	if f.source.has("POST /containers/old-1/") || f.target.has("POST /containers/") {
		t.Error("legacy request must not dispatch any Docker mutation")
	}
}

func TestMigrateServerForceCannotBypassTargetDaemonIdentity(t *testing.T) {
	f := newRunningMigrationFixture(t)
	ctx := context.Background()
	target, err := f.store.GetNode(ctx, "node-2")
	if err != nil {
		t.Fatal(err)
	}
	// The registered endpoint is reachable, but the engine has a different ID.
	target.DaemonID = "previous-daemon-b"
	if err := f.store.UpdateNode(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReplaceAdditionalPortLeases(ctx, "node-1", "server-1",
		[]db.HostPort{{Port: 30101, Protocol: "udp"}}); err != nil {
		t.Fatal(err)
	}

	err = f.migrate(t)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "identity") {
		t.Errorf("forced migration must refuse the unrecognized target daemon: %v", err)
	}
	if !f.target.has("GET /info") {
		t.Error("migration did not check the target daemon identity")
	}
	if _, err := os.Stat(f.worldB); !os.IsNotExist(err) {
		t.Errorf("refused target must stay absent: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(f.worldA, "world", "level.dat")); err != nil || string(content) != "level-1" {
		t.Errorf("source world changed: %q, %v", content, err)
	}
	if f.source.has("POST /containers/old-1/") || f.source.has("DELETE /containers/old-1") ||
		f.target.has("POST /containers/") || f.target.has("DELETE /containers/") {
		t.Error("daemon identity refusal must not change either Docker workload")
	}
	server, err := f.store.GetServer(ctx, "server-1")
	if err != nil || server.NodeID != "node-1" || server.ContainerID != "old-1" || server.Status != db.StatusRunning {
		t.Errorf("source binding changed: %+v, %v", server, err)
	}
	leases, err := f.store.ListBackendPortLeases(ctx)
	if err != nil || len(leases) != 1 || leases[0].NodeID != "node-1" || leases[0].Port != 30101 || leases[0].Protocol != "udp" {
		t.Errorf("source lease changed: %+v, %v", leases, err)
	}
	target, err = f.store.GetNode(ctx, "node-2")
	if err != nil || target.DaemonID != "previous-daemon-b" {
		t.Errorf("accepted target daemon identity changed: %+v, %v", target, err)
	}
}
