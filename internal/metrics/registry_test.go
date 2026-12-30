// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package metrics

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestDefaultConfig_SaneIntervals(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.StatsInterval <= 0 || cfg.RCONInterval <= 0 || cfg.DiskInterval <= 0 {
		t.Errorf("non-positive interval in %+v", cfg)
	}
	if cfg.SLPInterval <= 0 || cfg.SLPTimeout <= 0 {
		t.Errorf("non-positive SLP timing in %+v", cfg)
	}
	if !cfg.SLPEnabled {
		t.Error("expected SLP enabled by default")
	}
}

func TestNewCollectorWithPool_Wiring(t *testing.T) {
	custom := CollectorConfig{
		StatsInterval: time.Second,
		RCONInterval:  2 * time.Second,
		DiskInterval:  3 * time.Second,
		SLPInterval:   4 * time.Second,
		SLPTimeout:    time.Second,
		SLPEnabled:    false,
	}

	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil, custom)
	if c.metrics == nil || c.lifecycle == nil {
		t.Fatal("expected initialized maps")
	}
	if c.collectorConfig.StatsInterval != time.Second || c.collectorConfig.SLPEnabled {
		t.Errorf("custom config not applied: %+v", c.collectorConfig)
	}
	if c.pool != nil || c.docker != nil {
		t.Error("expected nil pool and docker client")
	}

	def := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)
	if def.collectorConfig != DefaultConfig() {
		t.Errorf("default config not applied: %+v", def.collectorConfig)
	}
}

func TestRegistry_UpdateGetRemove(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)

	if got := c.GetMetrics("srv-1"); got != nil {
		t.Fatalf("unknown server metrics = %+v, want nil", got)
	}

	c.updateMetrics("srv-1", func(m *ServerMetrics) {
		m.CPUPercent = 12.5
		m.PlayersOnline = 3
		m.LastUpdated = time.Now()
	})
	got := c.GetMetrics("srv-1")
	if got == nil || got.CPUPercent != 12.5 || got.PlayersOnline != 3 {
		t.Fatalf("metrics after update = %+v", got)
	}
	if got.ServerID != "srv-1" {
		t.Errorf("ServerID = %q, want srv-1", got.ServerID)
	}

	c.updateMetrics("srv-1", func(m *ServerMetrics) { m.CPUPercent = 99 })
	if got := c.GetMetrics("srv-1"); got.CPUPercent != 99 || got.PlayersOnline != 3 {
		t.Errorf("second update clobbered fields: %+v", got)
	}

	all := c.GetAllMetrics()
	if len(all) != 1 || all["srv-1"] == nil {
		t.Fatalf("GetAllMetrics = %v", all)
	}
	// Copy semantics: mutating the returned map must not affect the registry.
	delete(all, "srv-1")
	if got := c.GetMetrics("srv-1"); got == nil {
		t.Fatal("registry affected by caller mutating GetAllMetrics result")
	}

	c.RemoveMetrics("srv-1")
	if got := c.GetMetrics("srv-1"); got != nil {
		t.Errorf("metrics after remove = %+v, want nil", got)
	}
	// Removing an unknown server must not panic.
	c.RemoveMetrics("nope")
}

func TestResolveDocker_NilPoolFallsBackToDefault(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)
	if got, err := c.resolveDocker("node-1"); got != nil || err == nil {
		t.Errorf("resolveDocker with no pool/client = %v, %v; want nil error", got, err)
	}
}

func TestResolveDocker_DoesNotUseLocalForUnavailableRemote(t *testing.T) {
	local := &docker.Client{}
	pool := docker.NewClientPool(nil, local, logger.New())
	c := NewCollectorWithPool(nil, local, pool, nil, nil, nil, nil)

	if got, err := c.resolveDocker("remote-1"); got != nil || err == nil {
		t.Fatalf("resolveDocker unavailable remote = %p, %v; want an error", got, err)
	}
	if got, err := c.resolveDocker("default"); err != nil || got != local {
		t.Fatalf("resolveDocker default = %p, %v; want local client %p", got, err, local)
	}
}

func TestCollectDiskUsage_MeasuresServerDir(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("world-data-payload")
	if err := os.WriteFile(filepath.Join(dataDir, "world", "level.dat"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := db.NewSQLiteStore(&config.Config{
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
	if err := store.DB().Create(&db.Server{
		ID:       "srv-disk",
		Name:     "disk-test",
		DataPath: dataDir,
	}).Error; err != nil {
		t.Fatalf("failed to insert server: %v", err)
	}

	cfg := &config.Config{}
	cfg.Storage.DataDir = dir
	cfg.Storage.TempDir = filepath.Join(dir, "staging")
	if err := os.MkdirAll(cfg.Storage.TempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := NewCollectorWithPool(store, nil, nil, nil, cfg, nil, logger.New())
	c.collectDiskUsage()

	got := c.GetMetrics("srv-disk")
	if got == nil {
		t.Fatal("no metrics recorded for server")
	}
	if got.DiskUsage < int64(len(payload)) {
		t.Errorf("DiskUsage = %d, want at least %d", got.DiskUsage, len(payload))
	}
	if got.DiskTotal <= 0 {
		t.Errorf("DiskTotal = %d, want positive", got.DiskTotal)
	}
	if !got.BackupStagingBytes.Known {
		t.Errorf("BackupStagingBytes = %+v, want measured", got.BackupStagingBytes)
	}
	if got.ImageCacheBytes.Known {
		t.Errorf("ImageCacheBytes = %+v, want unknown without docker", got.ImageCacheBytes)
	}
	if !got.WorldFreeInodes.Known && got.WorldFreeInodes.Reason == "" {
		t.Errorf("WorldFreeInodes = %+v, want known or explicit reason", got.WorldFreeInodes)
	}
	if got.WorldLimitBytes != 0 || got.WorldQuotaExceeded {
		t.Errorf("world quota = limit %d exceeded %t, want unset default", got.WorldLimitBytes, got.WorldQuotaExceeded)
	}
}

func TestCollectDiskUsage_ComparesWorldSizeWithConfiguredLimits(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	for _, world := range []string{"world", "world_nether"} {
		if err := os.MkdirAll(filepath.Join(dataDir, world), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, world, "region.mca"), make([]byte, 700<<10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// WorldBytes only recognizes a world directory that contains level.dat.
	if err := os.WriteFile(filepath.Join(dataDir, "world", "level.dat"), []byte{1}, 0o644); err != nil {
		t.Fatal(err)
	}

	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := db.NewSQLiteStore(&config.Config{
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
	if err := store.DB().Create(&db.Server{
		ID:       "srv-world-quota",
		Name:     "world-quota-test",
		DataPath: dataDir,
	}).Error; err != nil {
		t.Fatalf("failed to insert server: %v", err)
	}

	cfg := &config.Config{}
	cfg.Storage.DataDir = dir
	cfg.Storage.TempDir = filepath.Join(dir, "staging")
	cfg.Storage.WorldQuotaMB = 1
	if err := os.MkdirAll(cfg.Storage.TempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := NewCollectorWithPool(store, nil, nil, nil, cfg, nil, logger.New())
	c.collectDiskUsage()

	got := c.GetMetrics("srv-world-quota")
	if got == nil {
		t.Fatal("no metrics recorded for server")
	}
	if got.WorldLimitBytes != 1<<20 {
		t.Errorf("WorldLimitBytes = %d, want %d", got.WorldLimitBytes, 1<<20)
	}
	if got.WorldSize <= got.WorldLimitBytes {
		t.Errorf("WorldSize = %d, want measured bytes above the 1 MiB limit", got.WorldSize)
	}
	if !got.WorldQuotaExceeded {
		t.Errorf("WorldQuotaExceeded = false for world %d over limit %d", got.WorldSize, got.WorldLimitBytes)
	}
}

func TestClearLifecycle_ForgetsBaseline(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)
	c.lifecycle["srv-1"] = lifecycleState{healthy: true, players: map[string]bool{"alice": true}}
	c.clearLifecycle("srv-1")
	if _, ok := c.lifecycle["srv-1"]; ok {
		t.Error("lifecycle baseline not cleared")
	}
	// Clearing an unknown server must not panic.
	c.clearLifecycle("nope")
}

func TestLifecycle_GetSetRoundTrip(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)

	if _, ok := c.getLifecycle("srv-1"); ok {
		t.Fatal("unexpected lifecycle baseline")
	}
	c.setLifecycle("srv-1", lifecycleState{healthy: true, players: map[string]bool{"alice": true}})
	st, ok := c.getLifecycle("srv-1")
	if !ok || !st.healthy || !st.players["alice"] {
		t.Errorf("lifecycle round-trip = %+v, %v", st, ok)
	}
	c.clearLifecycle("srv-1")
	if _, ok := c.getLifecycle("srv-1"); ok {
		t.Error("lifecycle baseline not cleared")
	}
}

func TestCurrentRoster_FromCachedSample(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)

	if roster := c.currentRoster("unknown"); roster != nil {
		t.Errorf("unknown server roster = %v, want nil", roster)
	}
	c.updateMetrics("srv-1", func(m *ServerMetrics) {
		m.PlayersOnline = 2
		m.PlayerSample = []string{"alice", "bob"}
	})
	roster := c.currentRoster("srv-1")
	if len(roster) != 2 || !roster["alice"] || !roster["bob"] {
		t.Errorf("roster = %v", roster)
	}

	// Stale sample (fewer names than the online count) is untrustworthy.
	c.updateMetrics("srv-2", func(m *ServerMetrics) {
		m.PlayersOnline = 3
		m.PlayerSample = []string{"alice"}
	})
	if roster := c.currentRoster("srv-2"); roster != nil {
		t.Errorf("stale roster = %v, want nil", roster)
	}
}

func TestDetectLifecycleEvents_NilBusIsNoOp(t *testing.T) {
	c := NewCollectorWithPool(nil, nil, nil, nil, nil, nil, nil)
	c.detectLifecycleEvents() // must return immediately without store/docker
	c.emit(t.Context(), 0, "srv-1", nil)
}

func TestStartStop_IdleCollector(t *testing.T) {
	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := db.NewSQLiteStore(&config.Config{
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

	cfg := &config.Config{}
	cfg.Storage.DataDir = t.TempDir()
	c := NewCollectorWithPool(store, nil, nil, nil, cfg, nil, logger.New())

	if err := c.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	// Second Start is a no-op.
	if err := c.Start(); err != nil {
		t.Fatalf("second Start failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	c.Stop()
	// Second Stop is a no-op.
	c.Stop()

	if n := len(c.GetAllMetrics()); n != 0 {
		t.Errorf("idle collector recorded %d metric entries", n)
	}
}

func newDiskStore(t *testing.T) *db.Store {
	t.Helper()
	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := db.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:           fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName),
			AutoMigrate:    true,
			MaxConnections: 5,
		},
	})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return store
}

func TestCollectDiskUsageSkipsAnUnreachableRemoteWorld(t *testing.T) {
	dir := t.TempDir()
	lookalike := filepath.Join(dir, "lookalike")
	if err := os.MkdirAll(lookalike, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lookalike, "level.dat"), bytes.Repeat([]byte("x"), 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newDiskStore(t)
	if err := store.DB().Create(&db.Node{
		ID: "remote-disk", Name: "remote-disk", Host: "tcp://10.0.0.8:2376", Enabled: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Create(&db.Server{
		ID: "srv-remote", Name: "remote", NodeID: "remote-disk", DataPath: lookalike,
	}).Error; err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Storage.DataDir = dir
	c := NewCollectorWithPool(store, nil, nil, nil, cfg, nil, logger.New())
	c.collectDiskUsage()
	if got := c.GetMetrics("srv-remote"); got != nil {
		t.Fatalf("recorded disk usage %d for an unreachable remote world", got.DiskUsage)
	}
}

func TestCollectDiskUsageMeasuresTheSharedStorageMount(t *testing.T) {
	dir := t.TempDir()
	lookalike := filepath.Join(dir, "controller-copy")
	if err := os.MkdirAll(lookalike, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lookalike, "level.dat"), bytes.Repeat([]byte("x"), 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(dir, "mount")
	mappedWorld := filepath.Join(mount, "srv-data", "world")
	if err := os.MkdirAll(mappedWorld, 0o755); err != nil {
		t.Fatal(err)
	}
	testmount.Mark(t, mount, "remote-shared")
	if err := os.WriteFile(filepath.Join(mappedWorld, "level.dat"), []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newDiskStore(t)
	if err := store.DB().Create(&db.Node{
		ID: "remote-shared", Name: "remote-shared", Host: "tcp://10.0.0.9:2376", Enabled: true,
		StorageRoot: "/node/storage", ControllerStorageRoot: mount,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Create(&db.Server{
		ID: "srv-shared", Name: "shared", NodeID: "remote-shared",
		DataPath: filepath.Join(dir, "node-side", "srv-data"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Storage.DataDir = dir
	c := NewCollectorWithPool(store, nil, nil, nil, cfg, nil, logger.New())
	c.collectDiskUsage()
	got := c.GetMetrics("srv-shared")
	if got == nil {
		t.Fatal("shared-storage world was not measured")
	}
	if got.DiskUsage >= 2048 {
		t.Fatalf("DiskUsage = %d, measured the controller copy", got.DiskUsage)
	}
	if got.DiskUsage < 4 {
		t.Fatalf("DiskUsage = %d, want the mapped world", got.DiskUsage)
	}
}

func TestDockerStatsAgeIgnoresFailedPollAndDiskRefresh(t *testing.T) {
	const serverID, containerID = "ram-fixture", "running-container"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "level.dat"), []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newDiskStore(t)
	if err := store.CreateServer(context.Background(), &db.Server{
		ID: serverID, Name: "Fixture", DataPath: root, ContainerID: containerID, Status: db.StatusRunning,
	}); err != nil {
		t.Fatal(err)
	}

	var statsCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/json"):
			_, _ = w.Write([]byte(`{"State":{"Status":"running"}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/stats"):
			if statsCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"memory_stats":{"usage":1073741824}}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"fixture stats unavailable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	log := logger.New()
	client, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	cfg := &config.Config{}
	cfg.Storage.DataDir = root
	schedule := DefaultConfig()
	schedule.StatsInterval = 3 * time.Second
	c := NewCollector(store, client, nil, cfg, nil, log, schedule)

	c.collectDockerStats()
	first := c.GetMetrics(serverID)
	if first == nil || first.MemoryUsage != 1024 || first.DockerStats.ObservedAt.IsZero() {
		t.Fatalf("successful Docker poll did not record RAM and provenance: %+v", first)
	}
	sample := first.DockerStats
	if sample.ExpiresAt.Sub(sample.ObservedAt) != 2*schedule.StatsInterval ||
		!sample.CurrentFor(containerID, nil, sample.ExpiresAt.Add(-time.Nanosecond)) {
		t.Fatalf("poll interval was not reflected in the freshness window: %+v", sample)
	}

	c.collectDockerStats()
	c.collectDiskUsage()
	latest := c.GetMetrics(serverID)
	if statsCalls.Load() != 2 || latest.DiskUsage <= 0 || !latest.LastUpdated.After(first.LastUpdated) {
		t.Fatalf("fixture did not run a failed poll and a separate disk refresh: %+v", latest)
	}
	if latest.MemoryUsage != 1024 || latest.DockerStats != sample {
		t.Fatalf("failed Docker poll or disk refresh altered the cached sample: %+v", latest)
	}
	if latest.DockerStats.CurrentFor(containerID, nil, sample.ExpiresAt) {
		t.Fatal("generic cache activity renewed a timed-out Docker sample")
	}
}
