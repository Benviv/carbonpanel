// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/health"
	"github.com/athNdev/carbon-panel/internal/metrics"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestHealthSnapshotDoesNotTreatStoredRunningAsPlayable(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateServer(ctx, &storage.Server{
		ID: "s1", Name: "alpha", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}

	s := &Server{store: store, startedAt: time.Now().Add(-time.Minute)}
	snap := s.healthSnapshot(ctx)

	if snap.HTTPStatus() != http.StatusOK && snap.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("unexpected HTTP status %d", snap.HTTPStatus())
	}
	if snap.Servers.Playable != 0 {
		t.Errorf("playable = %d, want 0 without SLP/RCON", snap.Servers.Playable)
	}
	if snap.Servers.Unobserved != 1 {
		t.Errorf("unobserved = %d, want 1", snap.Servers.Unobserved)
	}
	if snap.Servers.Stopped != 0 {
		t.Errorf("stopped = %d, want 0: unknown must not become stopped", snap.Servers.Stopped)
	}
	if c, _ := snap.Component(health.LayerGame); c.State != health.StateUnknown {
		t.Errorf("game = %s, want unknown", c.State)
	}
}

func TestHealthSnapshotUsesCollectedSLPForPlayable(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateServer(ctx, &storage.Server{
		ID: "s1", Name: "alpha", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}

	collector := metrics.NewCollector(store, nil, nil, nil, nil, nil)
	collector.SeedMetrics(metrics.ServerMetrics{
		ServerID:       "s1",
		SLPAvailable:   true,
		SLPLastUpdated: time.Now(),
	})

	s := &Server{store: store, startedAt: time.Now().Add(-time.Minute), metricsCollector: collector}
	snap := s.healthSnapshot(ctx)
	if snap.Servers.Playable != 1 {
		t.Fatalf("playable = %d, want 1 with fresh SLP", snap.Servers.Playable)
	}
}

func TestReadinessSnapshotKeepsRuntimeAndGameSeparate(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateServer(ctx, &storage.Server{
		ID: "s1", Name: "alpha", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}

	s := &Server{store: store, startedAt: time.Now().Add(-time.Minute)}
	ready := s.healthReadiness(ctx)

	if !ready.Ready {
		t.Fatalf("API ready = false with a healthy database: %+v", ready.Checks)
	}
	if ready.RuntimeReady {
		t.Error("runtimeReady = true without a Docker observation")
	}
	if ready.Servers.Playable != 0 {
		t.Errorf("playable = %d, want 0 without SLP/RCON", ready.Servers.Playable)
	}

	collector := metrics.NewCollector(store, nil, nil, nil, nil, nil)
	collector.SeedMetrics(metrics.ServerMetrics{
		ServerID:       "s1",
		SLPAvailable:   true,
		SLPLastUpdated: time.Now(),
	})
	s.metricsCollector = collector
	ready = s.healthReadiness(ctx)
	if ready.Servers.Playable != 1 {
		t.Fatalf("playable = %d, want 1 with fresh SLP: %+v", ready.Servers.Playable, ready.Checks)
	}
	if ready.RuntimeReady {
		t.Error("runtimeReady = true without a Docker observation")
	}
}

func TestRuntimeHealthUsesManagedNodeReports(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	const id, enrollment, daemon = "fresh-managed", "first-enrollment", "private-daemon"
	require.NoError(t, store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		if err := store.ReserveManagedEnrollmentNode(txCtx, id, "Managed node"); err != nil {
			return err
		}
		return store.RecordNodeEnrollmentPending(txCtx, id, enrollment, 1, nil)
	}))
	var defaultCalls, configuredPings atomic.Int32
	controllerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defaultCalls.Add(1)
		w.Header().Set("Api-Version", "1.45")
	}))
	t.Cleanup(controllerAPI.Close)
	log := logger.New()
	controller, err := docker.NewClient("tcp://"+strings.TrimPrefix(controllerAPI.URL, "http://"), log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = controller.Close() })
	defaultCalls.Store(0) // Construction negotiates the version before probing health.
	pool := docker.NewClientPool(store, controller, log)
	t.Cleanup(func() { _ = pool.Close() })
	server := &Server{store: store, clientPool: pool, docker: controller}
	checkedAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	assertRuntime := func(state health.State, observedAt time.Time, fresh bool) {
		t.Helper()
		input := health.Input{CheckedAt: checkedAt,
			Database: health.Observation{State: health.StateOK, ObservedAt: checkedAt}}
		server.observeRuntime(ctx, &input)
		snapshot := health.Compute(input)
		component, ok := snapshot.Component(health.LayerRuntime)
		require.True(t, ok)
		require.Equal(t, state, component.State)
		require.Equal(t, health.SourceManagedNodeReport, component.Source)
		require.True(t, observedAt.Equal(component.ObservedAt), "observed at %s, want %s", component.ObservedAt, observedAt)
		readiness := health.ComputeReadiness(input)
		require.True(t, readiness.Ready)
		require.Equal(t, http.StatusOK, readiness.HTTPStatus())
		require.Equal(t, state == health.StateOK, readiness.RuntimeReady)
		for _, check := range readiness.Checks {
			if check.Name == "docker" {
				require.Equal(t, state, check.Status)
				require.Equal(t, component.Source, check.Source)
				require.Equal(t, fresh, check.Fresh)
				require.True(t, observedAt.Equal(check.ObservedAt))
				if !observedAt.IsZero() {
					require.Equal(t, int64(checkedAt.Sub(observedAt)/time.Second), check.AgeSeconds)
				}
				return
			}
		}
		t.Fatal("readiness is missing its runtime check")
	}
	assertRuntime(health.StateUnknown, time.Time{}, false)
	_, err = store.ActivateNodeEnrollment(ctx, id, enrollment, 1, 1, "fixture-key")
	require.NoError(t, err)
	require.NoError(t, store.PinNodeDaemon(ctx, id, daemon))
	assertRuntime(health.StateUnknown, time.Time{}, false)

	stale := checkedAt.Add(-health.DefaultStaleAfter - time.Second)
	require.NoError(t, store.RecordNodeHealth(ctx, id, enrollment, daemon, 1, false, stale, 0, "", ""))
	assertRuntime(health.StateUnknown, stale, false)
	fresh := checkedAt.Add(-time.Minute)
	require.NoError(t, store.RecordNodeHealth(ctx, id, enrollment, daemon, 1, false, fresh, 0, "", ""))
	assertRuntime(health.StateUnavailable, fresh, true)
	require.NoError(t, store.RecordNodeHealth(ctx, id, enrollment, daemon, 1, true, fresh, 0, "", ""))
	assertRuntime(health.StateOK, fresh, true)
	staleEnrollment := store.RecordNodeEnrollmentPending(ctx, id, enrollment, 1, nil)
	require.ErrorIs(t, staleEnrollment, storage.ErrNodeEnrollmentConflict)
	assertRuntime(health.StateOK, fresh, true)

	require.NoError(t, store.RevokeNodeEnrollment(ctx, id))
	assertRuntime(health.StateUnknown, time.Time{}, false)
	const renewed = "renewed-enrollment"
	require.NoError(t, store.RecordNodeEnrollmentPending(ctx, id, renewed, 1, nil))
	_, err = store.ActivateNodeEnrollment(ctx, id, renewed, 1, 2, "renewed-fixture-key")
	require.NoError(t, err)
	require.ErrorIs(t, store.RecordNodeHealth(ctx, id, enrollment, daemon, 1, true, fresh, 0, "", ""), storage.ErrNodeDaemonMismatch)
	assertRuntime(health.StateUnknown, time.Time{}, false)
	require.Zero(t, defaultCalls.Load())

	configuredAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			configuredPings.Add(1)
			w.Header().Set("Api-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"ID":"configured-daemon","MemTotal":2147483648}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(configuredAPI.Close)
	require.NoError(t, store.CreateNode(ctx, &storage.Node{ID: "configured-node", Name: "Configured node", Enabled: true,
		Host: "tcp://" + strings.TrimPrefix(configuredAPI.URL, "http://")}))
	input := health.Input{CheckedAt: checkedAt}
	server.observeRuntime(ctx, &input)
	mixed, _ := health.Compute(input).Component(health.LayerRuntime)
	require.Equal(t, health.StateUnknown, mixed.State)
	require.Equal(t, health.SourceDockerNodes, mixed.Source)
	require.Positive(t, configuredPings.Load())
	require.Zero(t, defaultCalls.Load())
	configured, err := store.GetNode(ctx, "configured-node")
	require.NoError(t, err)
	require.Equal(t, storage.NodeStatusOnline, configured.Status)
	require.Equal(t, "configured-daemon", configured.DaemonID)

	require.NoError(t, store.RecordNodeHealth(ctx, id, renewed, daemon, 2, true, fresh, 0, "", ""))
	input = health.Input{CheckedAt: checkedAt}
	server.observeRuntime(ctx, &input)
	mixed, _ = health.Compute(input).Component(health.LayerRuntime)
	require.Equal(t, health.StateOK, mixed.State)
	require.Equal(t, health.SourceDockerNodes, mixed.Source)

	_, err = store.EditNode(ctx, id, func(node *storage.Node) ([]string, error) {
		node.Enabled = false
		return []string{"enabled"}, nil
	})
	require.NoError(t, err)
	input = health.Input{CheckedAt: checkedAt}
	server.observeRuntime(ctx, &input)
	legacy, _ := health.Compute(input).Component(health.LayerRuntime)
	require.Equal(t, health.StateOK, legacy.State)
	require.Equal(t, health.SourceDockerPing, legacy.Source)
	require.Zero(t, defaultCalls.Load())
}

func TestHealthSnapshotStartingPastDeadlineIsNotStopped(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	started := time.Now().Add(-10 * time.Minute)
	if err := store.CreateServer(ctx, &storage.Server{
		ID: "s1", Name: "alpha", Status: storage.StatusStarting, DataPath: t.TempDir(), LastStarted: &started,
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}

	s := &Server{store: store, startedAt: time.Now().Add(-time.Hour)}
	snap := s.healthSnapshot(ctx)
	if snap.Servers.TimedOut != 1 {
		t.Fatalf("timedOut = %d, want 1: %+v", snap.Servers.TimedOut, snap.Servers)
	}
	if snap.Servers.Stopped != 0 || snap.Servers.Playable != 0 {
		t.Fatalf("servers = %+v, want timed out not stopped/playable", snap.Servers)
	}
	if snap.HTTPStatus() != http.StatusOK {
		t.Errorf("HTTP = %d, want 200", snap.HTTPStatus())
	}
}

func TestJoinProbePrefersSLPThenRCON(t *testing.T) {
	if p := joinProbe(nil, "s1"); !p.ObservedAt.IsZero() {
		t.Fatalf("nil collector = %+v, want empty", p)
	}

	c := metrics.NewCollector(nil, nil, nil, nil, nil, nil)
	c.SeedMetrics(metrics.ServerMetrics{
		ServerID:        "s1",
		RCONLastUpdated: time.Now(),
		SLPLastUpdated:  time.Now(),
		SLPAvailable:    false,
	})
	p := joinProbe(c, "s1")
	if p.Source != health.SourceSLP || p.OK {
		t.Fatalf("probe = %+v, want failed SLP over RCON", p)
	}
}
