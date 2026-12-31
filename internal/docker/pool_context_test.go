// SPDX-License-Identifier: MPL-2.0
package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/moby/moby/api/types/container"
)

func TestContainerNetworkRepairUsesOperationContext(t *testing.T) {
	for _, action := range []string{"start", "create"} {
		t.Run(action, func(t *testing.T) {
			entered := make(chan struct{})
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
					w.Header().Set("Ostype", "linux")
				case strings.HasSuffix(r.URL.Path, "/networks"):
					close(entered)
					<-r.Context().Done()
				default:
					http.Error(w, `{"message":"network carbon-panel-network not found"}`, http.StatusNotFound)
				}
			}))
			defer api.Close()
			client, err := NewClient(fakeDockerHost(t, api), logger.New())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				if action == "start" {
					err = client.StartContainer(ctx, "fixture")
				} else {
					_, err = client.createContainerWithConflictRetry(ctx, &container.Config{Image: "fixture"}, &container.HostConfig{}, nil, "fixture", nil, nil)
				}
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("network repair did not start")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("network repair lost cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("network repair ignored cancellation")
			}
		})
	}
}

func TestColdNodeResolutionCancelsDuringVersionNegotiation(t *testing.T) {
	for _, path := range []string{"pool", "storage transport", "node ping"} {
		t.Run(path, func(t *testing.T) {
			entered := make(chan struct{})
			var once sync.Once
			var otherCalls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/_ping" {
					otherCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				once.Do(func() { close(entered) })
				<-r.Context().Done()
			}))
			defer api.Close()
			store := newMockNodeStore(&models.Node{ID: "remote", Host: fakeDockerHost(t, api)})
			pool := NewClientPool(store, nil, logger.New())
			defer func() { _ = pool.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			dataRoot := t.TempDir()
			go func() {
				var err error
				switch path {
				case "storage transport":
					_, err = NewStorageTransport(pool, logger.New(), "fixture-worker").Open(ctx, nodestorage.NodeInfo{ID: "remote", Name: "Remote", StorageRoot: "/remote-world"}, dataRoot)
				case "node ping":
					_, err = pool.PingNode(ctx, "remote")
				default:
					_, err = pool.GetClientStrictContext(ctx, "remote")
				}
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("cold client did not enter negotiation")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation lost: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled lookup waited for the three-second negotiation budget")
			}
			pool.mu.RLock()
			cached := pool.clients["remote"]
			pool.mu.RUnlock()
			if cached != nil || otherCalls.Load() != 0 {
				t.Fatalf("canceled construction cached a client or started network setup: cached=%v calls=%d", cached != nil, otherCalls.Load())
			}
		})
	}
}

// slowFirstNodeCheckStore leaves part of the real scheduler budget for cold
// Docker negotiation, using SQLite to persist and read back the observation.
type slowFirstNodeCheckStore struct {
	*models.Store
	once sync.Once
}

func (s *slowFirstNodeCheckStore) GetNode(ctx context.Context, nodeID string) (*models.Node, error) {
	s.once.Do(func() {
		if deadline, ok := ctx.Deadline(); ok {
			timer := time.NewTimer(time.Until(deadline) - 600*time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
		}
	})
	return s.Store.GetNode(ctx, nodeID)
}

func TestScheduledColdNodeCheckUsesItsTimeout(t *testing.T) {
	for _, key := range []string{"DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		t.Setenv(key, "")
	}
	ctx := t.Context()
	store := newNodeDB(t)
	var negotiated atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			t.Errorf("unexpected request after cold Docker negotiation: %s", r.URL.Path)
			http.Error(w, "unexpected Docker request", http.StatusBadRequest)
			return
		}
		negotiated.Store(true)
		<-r.Context().Done()
	}))
	t.Cleanup(api.Close)
	heartbeat := time.Now().UTC().Add(-time.Minute)
	node := &models.Node{ID: "scheduled", Name: "Scheduled", Host: fakeDockerHost(t, api), Enabled: true,
		Status: models.NodeStatusOnline, LastHeartbeat: &heartbeat, DaemonID: "previous-daemon"}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	pool := NewClientPool(&slowFirstNodeCheckStore{Store: store}, nil, logger.New())
	t.Cleanup(func() { _ = pool.Close() })
	started := time.Now()
	pool.checkAllNodes(ctx)
	elapsed := time.Since(started)
	if !negotiated.Load() || elapsed > 6500*time.Millisecond {
		t.Fatalf("scheduler did not bound cold Docker negotiation: negotiated=%v elapsed=%v", negotiated.Load(), elapsed)
	}
	got, err := store.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.NodeStatusOffline || got.DaemonID != node.DaemonID || got.LastHeartbeat == nil || !heartbeat.Equal(*got.LastHeartbeat) {
		t.Fatalf("periodic timeout persisted status=%s daemon=%q heartbeat=%v", got.Status, got.DaemonID, got.LastHeartbeat)
	}
	t.Logf("scheduled cold negotiation ended in %v with Offline and the previous daemon ID and heartbeat", elapsed)
}

func TestColdNodeResolutionRefusesUnexpectedDaemonBeforeNetworkSetup(t *testing.T) {
	var identityReads atomic.Int32
	networkCreated := make(chan int32, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			identityReads.Add(1)
			_, _ = w.Write([]byte(`{"ID":"unexpected-engine"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networks"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/networks/create"):
			networkCreated <- identityReads.Load()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"test-network"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	ctx := t.Context()
	store := newNodeDB(t)
	node := &models.Node{ID: "remote", Name: "Remote", Host: fakeDockerHost(t, api), DaemonID: "expected-engine"}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	pool := NewClientPool(store, nil, logger.New())
	defer func() { _ = pool.Close() }()
	cli, err := pool.GetClientStrictContext(ctx, node.ID)
	if cli != nil || !errors.Is(err, ErrDaemonIdentity) {
		select {
		case <-networkCreated:
			t.Fatalf("cold resolution returned %v and requested network creation on the unverified endpoint", err)
		case <-time.After(time.Second):
			t.Fatalf("cold resolution should refuse the unexpected daemon: client=%t err=%v", cli != nil, err)
		}
	}
	if identityReads.Load() != 1 || len(networkCreated) != 0 {
		t.Fatalf("expected one identity read and no network creation: reads=%d creates=%d", identityReads.Load(), len(networkCreated))
	}
	stored, err := store.GetNode(ctx, node.ID)
	if err != nil || stored.DaemonID != node.DaemonID {
		t.Fatalf("identity refusal changed the accepted pin: node=%+v err=%v", stored, err)
	}
	stored.DaemonID = "unexpected-engine"
	if err := store.UpdateNode(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if cli, err := pool.GetClientStrictContext(ctx, node.ID); err != nil || cli == nil {
		t.Fatalf("client did not accept the newly recorded daemon: %v", err)
	}
	select {
	case reads := <-networkCreated:
		if reads != 2 {
			t.Fatal("reconfigured daemon started network setup without a new identity read")
		}
	case <-time.After(time.Second):
		t.Fatal("network setup did not run after the daemon matched the new pin")
	}
}

func TestColdNodeResolutionHonorsCancellationWhileReadingDaemonIdentity(t *testing.T) {
	for _, path := range []string{"strict resolution", "node ping", "scheduled check"} {
		t.Run(path, func(t *testing.T) {
			readingIdentity := make(chan struct{})
			var startIdentity sync.Once
			var networkCalls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
					w.Header().Set("Ostype", "linux")
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
					startIdentity.Do(func() { close(readingIdentity) })
					<-r.Context().Done()
				default:
					networkCalls.Add(1)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer api.Close()
			store := newNodeDB(t)
			heartbeat := time.Now().UTC().Add(-time.Minute)
			node := &models.Node{
				ID: "remote", Name: "Remote", Host: fakeDockerHost(t, api), Enabled: true,
				DaemonID: "expected-engine", Status: models.NodeStatusOnline, LastHeartbeat: &heartbeat,
			}
			if err := store.CreateNode(t.Context(), node); err != nil {
				t.Fatal(err)
			}
			var nodeStore NodeStore = store
			if path == "scheduled check" {
				nodeStore = &slowFirstNodeCheckStore{Store: store}
			}
			pool := NewClientPool(nodeStore, nil, logger.New())
			defer func() { _ = pool.Close() }()
			wantStatus := models.NodeStatusOnline
			if path == "scheduled check" {
				started := time.Now()
				pool.checkAllNodes(t.Context())
				elapsed := time.Since(started)
				select {
				case <-readingIdentity:
				default:
					t.Fatal("scheduled check never reached the pinned identity request")
				}
				if elapsed > 6500*time.Millisecond {
					t.Fatalf("identity request outlasted the scheduled deadline: %v", elapsed)
				}
				wantStatus = models.NodeStatusOffline
				t.Logf("scheduled identity lookup finished in %v", elapsed)
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					if path == "node ping" {
						_, err := pool.PingNode(ctx, node.ID)
						done <- err
						return
					}
					_, err := pool.GetClientStrictContext(ctx, node.ID)
					done <- err
				}()
				select {
				case <-readingIdentity:
				case <-time.After(time.Second):
					t.Fatal("cold lookup did not start checking the daemon ID")
				}
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled identity read returned %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("daemon identity lookup ignored cancellation")
				}
			}
			if networkCalls.Load() != 0 {
				t.Fatalf("unconfirmed identity triggered %d network calls", networkCalls.Load())
			}
			stored, err := store.GetNode(t.Context(), node.ID)
			if err != nil || stored.Status != wantStatus || stored.DaemonID != node.DaemonID ||
				stored.LastHeartbeat == nil || !heartbeat.Equal(*stored.LastHeartbeat) {
				t.Fatalf("identity deadline persisted unexpected state: node=%+v err=%v", stored, err)
			}
		})
	}
}

func TestStorageAllocationChecksTheResolvedDockerEndpoint(t *testing.T) {
	var workerCreates atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networks"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"fixture","Name":"carbon-panel-network"}]`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			workerCreates.Add(1)
			w.Header().Set("Content-Type", "application/json")
			http.Error(w, `{"message":"allocation fixture stops at create"}`, http.StatusNotFound)
		default:
			t.Errorf("unexpected Docker fixture request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	current := &models.Node{ID: "archive-node", Host: fakeDockerHost(t, api), StorageRoot: "/node-storage"}
	pool := NewClientPool(newMockNodeStore(current), nil, logger.New())
	defer func() { _ = pool.Close() }()
	transport := NewStorageTransport(pool, logger.New(), "fixture-worker")

	stale := current.StorageInfo()
	stale.Endpoint = "tcp://operator:fixture-credential@stale.invalid:2375"
	assertStaleRejected := func(wantCreates int32) {
		t.Helper()
		_, err := transport.OpenStorageRoot(context.Background(), stale)
		if !errors.Is(err, nodestorage.ErrUnavailable) ||
			!strings.Contains(err.Error(), "endpoint changed") || strings.Contains(err.Error(), "credential") {
			t.Fatalf("expected a redacted endpoint mismatch, got %v", err)
		}
		if got := workerCreates.Load(); got != wantCreates {
			t.Fatalf("stale snapshot changed the count of created workers to %d, want %d", got, wantCreates)
		}
	}
	assertStaleRejected(0)

	info := current.StorageInfo()
	info.Endpoint = strings.TrimPrefix(info.Endpoint, "tcp://")
	_, err := transport.OpenStorageRoot(context.Background(), info)
	if err == nil || workerCreates.Load() != 1 {
		t.Fatalf("matching endpoint did not reach the fixture worker create: %v", err)
	}
	assertStaleRejected(1)
}

type contextBlockedNodeStore struct {
	*mockNodeStore
	entered chan struct{}
}

func (s *contextBlockedNodeStore) GetNode(ctx context.Context, _ string) (*models.Node, error) {
	close(s.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestNodeEndpointLookupUsesOperationContext(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold", true: "cached endpoint validation"}[cached], func(t *testing.T) {
			store := &contextBlockedNodeStore{mockNodeStore: newMockNodeStore(), entered: make(chan struct{})}
			pool := NewClientPool(store, nil, logger.New())
			if cached {
				pool.clients["remote"] = &Client{}
				pool.nodeConfigs["remote"] = &models.Node{ID: "remote", Host: "tcp://fixture.invalid:2375"}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := pool.GetClientStrictContext(ctx, "remote"); done <- err }()
			select {
			case <-store.entered:
			case <-time.After(time.Second):
				t.Fatal("lookup did not enter store")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost store cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("store lookup ignored cancellation")
			}
		})
	}
}

func TestLocatorCancellationDoesNotRetryOnLocalClient(t *testing.T) {
	for _, executor := range []bool{false, true} {
		t.Run(map[bool]string{false: "client", true: "executor"}[executor], func(t *testing.T) {
			store := &contextBlockedNodeStore{mockNodeStore: newMockNodeStore(), entered: make(chan struct{})}
			pool := NewClientPool(store, &Client{}, logger.New())
			locator := NewLocator(pool, &Client{}, store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if executor {
					value, err := locator.ExecutorFor(ctx, "remote")
					if value != nil {
						t.Error("canceled lookup returned executor")
					}
					done <- err
				} else {
					value, err := locator.For(ctx, "remote")
					if value != nil {
						t.Error("canceled lookup returned client")
					}
					done <- err
				}
			}()
			select {
			case <-store.entered:
			case <-time.After(time.Second):
				t.Fatal("locator did not enter node lookup")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("locator lost cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("locator ignored cancellation")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	locator := NewLocator(nil, &Client{}, nil)
	if value, err := locator.For(ctx, "local"); value != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled local client=%v error=%v", value, err)
	}
	if value, err := locator.ExecutorFor(ctx, "local"); value != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled local executor=%v error=%v", value, err)
	}
}
