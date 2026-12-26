// SPDX-License-Identifier: MPL-2.0
package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// newRuntimeMarkerDockerAPI serves just enough Docker API for a lifecycle
// recreation: no labelled containers, one resolvable tracked container, and
// replacement containers created with unique IDs.
func newRuntimeMarkerDockerAPI(t *testing.T, failCreate, failInspect *atomic.Bool, creates, observedStarts *atomic.Int32) *httptest.Server {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			if failInspect != nil && failInspect.Load() {
				http.Error(w, `{"message":"injected inspect failure"}`, http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"Id":"observed","Name":"/observed","State":{"Running":false,"Status":"exited"}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			if failCreate != nil && failCreate.Load() {
				http.Error(w, `{"message":"injected create failure"}`, http.StatusInternalServerError)
				return
			}
			n := creates.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"Id":"replacement-%d"}`, n)
		case strings.HasSuffix(r.URL.Path, "/containers/observed/start"):
			observedStarts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return api
}

// TestStartServerRecreatesUntrackedContainerForAppliedRuntimeMarker covers the
// crash window where the runtime row was applied but the tracked container
// identity was lost. Start must replace the resolved old container rather than
// start it and consume the marker while the old spec is still running.
func TestStartServerRecreatesUntrackedContainerForAppliedRuntimeMarker(t *testing.T) {
	ctx := context.Background()
	var creates, observedStarts atomic.Int32
	api := newRuntimeMarkerDockerAPI(t, nil, nil, &creates, &observedStarts)

	svc, _ := newDockerPrivilegeTestService(t)
	_ = svc.docker.Close()
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	svc.docker, svc.pool = client, nil
	ensureLocalTestNode(t, svc.store, "test-node")

	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	server := &storage.Server{
		ID: "runtime-marker-untracked", Name: "Runtime Marker", NodeID: "test-node",
		Status: storage.StatusStopped, DataPath: t.TempDir(), Port: 25753, Memory: 1024,
		MCVersion: "1.21.1", ModLoader: storage.ModLoaderFabric, LoaderVersion: "0.16.10", DockerImage: "java21",
		LastStarted: &started,
	}
	require.NoError(t, svc.store.CreateServer(ctx, server))
	require.NoError(t, svc.store.SaveServerConfig(ctx, svc.store.CreateDefaultServerConfig(server.ID)))

	row, err := svc.store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMCVersion: "1.20.6",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = svc.store.ApplyStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	pending, err := svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	require.NoError(t, err)
	require.True(t, pending)

	_, err = svc.StartServer(ctxWithRole("operator"), connect.NewRequest(&v1.StartServerRequest{Id: server.ID}))
	require.NoError(t, err)
	require.EqualValues(t, 1, creates.Load(), "the resolved old container must be replaced")
	require.Zero(t, observedStarts.Load(), "the stale container must not be started")

	startedServer, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement-1", startedServer.ContainerID)
	pending, err = svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	require.NoError(t, err)
	require.False(t, pending, "the replacement consumes the marker")
	consumed, err := svc.store.GetStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusConsumed, consumed.Status)
	open, err := svc.store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

// TestStartServerFailureRetainsAppliedRuntimeMarker proves a failed replacement
// or a failed marker consume leaves the row applied. A typed preflight failure
// releases the dispatch so retry succeeds; an ambiguous post-dispatch failure
// keeps the dispatch sealed and refuses an unrelated container identity.
func TestStartServerFailureRetainsAppliedRuntimeMarker(t *testing.T) {
	for _, failure := range []string{"preflight", "recreate", "consume"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			var failCreate, failInspect atomic.Bool
			failCreate.Store(failure == "recreate")
			failInspect.Store(failure == "preflight")
			var creates, observedStarts atomic.Int32
			api := newRuntimeMarkerDockerAPI(t, &failCreate, &failInspect, &creates, &observedStarts)

			svc, _ := newDockerPrivilegeTestService(t)
			_ = svc.docker.Close()
			client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			svc.docker, svc.pool = client, nil
			ensureLocalTestNode(t, svc.store, "test-node")

			started := time.Now().Add(-time.Hour).Truncate(time.Second)
			server := &storage.Server{
				ID: "runtime-marker-" + failure, Name: "Runtime Marker", NodeID: "test-node",
				ContainerID: "original", Status: storage.StatusStopped, DataPath: t.TempDir(), Port: 25754, Memory: 1024,
				MCVersion: "1.21.1", ModLoader: storage.ModLoaderFabric, LoaderVersion: "0.16.10", DockerImage: "java21",
				LastStarted: &started,
			}
			require.NoError(t, svc.store.CreateServer(ctx, server))
			require.NoError(t, svc.store.SaveServerConfig(ctx, svc.store.CreateDefaultServerConfig(server.ID)))

			row, err := svc.store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
				storage.RuntimeFieldMCVersion: "1.20.6",
			}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
			require.NoError(t, err)
			_, _, err = svc.store.ApplyStagedRuntimeChange(ctx, row.ID)
			require.NoError(t, err)
			if failure == "consume" {
				require.NoError(t, svc.store.DB().Exec(
					`CREATE TRIGGER fail_runtime_consume BEFORE UPDATE OF status ON staged_runtime_changes WHEN NEW.status = 'consumed' BEGIN SELECT RAISE(ABORT, 'consume unavailable'); END`,
				).Error)
			}

			_, err = svc.StartServer(ctxWithRole("operator"), connect.NewRequest(&v1.StartServerRequest{Id: server.ID}))
			require.Error(t, err, "the failed %s must surface as an RPC error", failure)

			pending, err := svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
			require.NoError(t, err)
			require.True(t, pending, "the marker stays applied after a failed %s", failure)
			staged, err := svc.store.GetStagedRuntimeChange(ctx, row.ID)
			require.NoError(t, err)
			require.Equal(t, storage.StagedStatusApplied, staged.Status)
			open, err := svc.store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, open, "the batch stays open and retryable")

			failCreate.Store(false)
			failInspect.Store(false)
			if failure == "consume" {
				require.NoError(t, svc.store.DB().Exec(`DROP TRIGGER fail_runtime_consume`).Error)
			}
			_, err = svc.StartServer(ctxWithRole("operator"), connect.NewRequest(&v1.StartServerRequest{Id: server.ID}))
			if failure == "recreate" {
				require.ErrorContains(t, err, "refusing to acknowledge the publication", "an ambiguous post-dispatch failure must not accept an unrelated container identity")
				pending, err = svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
				require.NoError(t, err)
				require.True(t, pending, "the marker stays retained until identity verification resolves")
				return
			}
			require.NoError(t, err, "the retained marker makes the batch retryable")
			if failure == "consume" {
				require.EqualValues(t, 1, creates.Load(), "retry after verified publication must consume without recreating a second time")
			}
			pending, err = svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
			require.NoError(t, err)
			require.False(t, pending)
			consumed, err := svc.store.GetStagedRuntimeChange(ctx, row.ID)
			require.NoError(t, err)
			require.Equal(t, storage.StagedStatusConsumed, consumed.Status)
			open, err = svc.store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.Nil(t, open)
		})
	}
}

// TestManualRecreateConsumesAppliedRuntimeMarker proves the crash-window marker
// is cleared by a successful manual recreate, so later lifecycle calls replace
// the container exactly once.
func TestManualRecreateConsumesAppliedRuntimeMarker(t *testing.T) {
	ctx := context.Background()
	var creates atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/json"):
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":true,"Status":"running"}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/replacement/json"):
			_, _ = w.Write([]byte(`{"Id":"replacement","Name":"/replacement","State":{"Running":true,"Status":"running"}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			creates.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"replacement"}`))
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	svc, _ := newDockerPrivilegeTestService(t)
	_ = svc.docker.Close()
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	svc.docker, svc.pool = client, nil
	ensureLocalTestNode(t, svc.store, "test-node")

	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	server := &storage.Server{
		ID: "runtime-marker-recreate", Name: "Runtime Marker", NodeID: "test-node",
		ContainerID: "original", Status: storage.StatusRunning, DataPath: t.TempDir(), Port: 25752, Memory: 1024,
		MCVersion: "1.21.1", ModLoader: storage.ModLoaderFabric, LoaderVersion: "0.16.10", DockerImage: "java21",
		LastStarted: &started,
	}
	require.NoError(t, svc.store.CreateServer(ctx, server))
	require.NoError(t, svc.store.SaveServerConfig(ctx, svc.store.CreateDefaultServerConfig(server.ID)))

	row, err := svc.store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMCVersion: "1.20.6",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = svc.store.ApplyStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	pending, err := svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	require.NoError(t, err)
	require.True(t, pending)

	_, err = svc.RecreateServer(ctxWithRole("operator"), connect.NewRequest(&v1.RecreateServerRequest{Id: server.ID}))
	require.NoError(t, err)
	require.EqualValues(t, 1, creates.Load())

	pending, err = svc.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	require.NoError(t, err)
	require.False(t, pending, "the manual recreate consumes the crash-window marker")
	consumed, err := svc.store.GetStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StagedStatusConsumed, consumed.Status)

	_, err = svc.StartServer(ctxWithRole("operator"), connect.NewRequest(&v1.StartServerRequest{Id: server.ID}))
	require.NoError(t, err)
	_, err = svc.RestartServer(ctxWithRole("operator"), connect.NewRequest(&v1.RestartServerRequest{Id: server.ID}))
	require.NoError(t, err)
	require.EqualValues(t, 1, creates.Load(), "a later Start/Restart must not replace the container again")
}

func TestDiscardUpdateBatchRefusesAppliedEngineRuntimeMarker(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	server := &storage.Server{ID: "runtime-marker-discard", Name: "Runtime Marker", Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(server.ID)))

	row, err := store.StageServerRuntimeUpdateExpectingRevision(ctx, server.ID, map[string]any{
		storage.RuntimeFieldMCVersion: "1.20.6",
	}, storage.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	_, _, err = store.ApplyStagedRuntimeChange(ctx, row.ID)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	svc.SetEnforcer(runtimeBatchAuthorizer{allow: true})
	userCtx := ctxWithRole("operator")
	_, err = svc.DiscardUpdateBatch(userCtx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              server.ID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "the RPC reports the applied marker refusal")
	require.Contains(t, err.Error(), "applied runtime engine change")

	pending, err := store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	require.NoError(t, err)
	require.True(t, pending, "the marker survives the refused discard")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
}
