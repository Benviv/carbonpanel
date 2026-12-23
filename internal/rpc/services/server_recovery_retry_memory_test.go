// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// TestUpdateServerRetriesIdenticalMemoryAfterFailedRecreation reproduces
// OSS-526 at the RPC seam. A stopped-mode recreation persists the requested
// Memory before Docker replaces the container. When that replacement fails the
// row keeps the desired Memory, the old container identity and an error status.
// A whole-form retry then sends the identical Memory value. UpdateServer must
// finish the pending recovery instead of treating the already-stored value as a
// no-op and reporting a successful Save against the unchanged container.
func TestUpdateServerRetriesIdenticalMemoryAfterFailedRecreation(t *testing.T) {
	ctx := context.Background()
	svc, _ := newDockerPrivilegeTestService(t)
	api, creates, mu := memoryDockerAPI(t)
	_ = svc.docker.Close()
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	svc.docker, svc.pool = client, nil

	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	server := &storage.Server{
		ID:          "oss526-memory-recovery",
		Name:        "OSS-526 Memory Recovery",
		NodeID:      "test-node",
		Status:      storage.StatusError,
		ContainerID: "observed",
		Port:        25764,
		Memory:      4096,
		MCVersion:   "1.21.1",
		ModLoader:   storage.ModLoaderVanilla,
		DockerImage: "java21",
		DataPath:    t.TempDir(),
		LastStarted: &started,
	}
	require.NoError(t, svc.store.CreateServer(ctx, server))
	require.NoError(t, svc.store.SaveServerConfig(ctx, svc.store.CreateDefaultServerConfig(server.ID)))

	response, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.NoError(t, err, "the retry itself must not refuse")
	require.NotNil(t, response)

	mu.Lock()
	createCount := len(*creates)
	mu.Unlock()
	require.Equal(t, 1, createCount,
		"identical Memory retry must attempt the pending container recreation, not report success without Docker")

	live, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement-1", live.ContainerID,
		"Save reported success while the tracked container still had the old identity")
	require.Equal(t, storage.StatusStopped, live.Status)
	require.Equal(t, 4096, live.Memory)
}

// recoveryDockerAPI is a mutable stopped/running container fixture. It records
// every create request so a regression can prove whether a Save reached Docker,
// and can withhold the first create response to simulate an ambiguous outcome.
type recoveryDockerAPI struct {
	mu          sync.Mutex
	creates     []map[string]any
	status      string
	firstCreate func(context.Context)
}

func newRecoveryDockerAPI(t *testing.T) (*httptest.Server, *recoveryDockerAPI) {
	t.Helper()
	fake := &recoveryDockerAPI{status: "exited"}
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
			fake.mu.Lock()
			status := fake.status
			fake.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"Id":"observed","Name":"/observed","State":{"Running":%t,"Status":%q}}`,
				status == "running", status)
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			fake.mu.Lock()
			fake.creates = append(fake.creates, body)
			attempt := len(fake.creates)
			firstCreate := fake.firstCreate
			fake.mu.Unlock()
			if attempt == 1 && firstCreate != nil {
				firstCreate(r.Context())
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"Id":"replacement-%d"}`, attempt)
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case strings.HasSuffix(r.URL.Path, "/stop"):
			fake.setStatus("exited")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return api, fake
}

func (f *recoveryDockerAPI) setStatus(status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

func (f *recoveryDockerAPI) setFirstCreate(fn func(context.Context)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.firstCreate = fn
}

func (f *recoveryDockerAPI) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.creates)
}

func newRecoveryMemoryService(t *testing.T, id string, status storage.ServerStatus, memory int) (*ServerService, *storage.Server, *recoveryDockerAPI) {
	t.Helper()
	ctx := context.Background()
	svc, _ := newDockerPrivilegeTestService(t)
	api, fake := newRecoveryDockerAPI(t)
	_ = svc.docker.Close()
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	svc.docker, svc.pool = client, nil

	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	server := &storage.Server{
		ID:          id,
		Name:        "OSS-526 Memory Recovery",
		NodeID:      "test-node",
		Status:      status,
		ContainerID: "observed",
		Port:        25764,
		Memory:      memory,
		MCVersion:   "1.21.1",
		ModLoader:   storage.ModLoaderVanilla,
		DockerImage: "java21",
		DataPath:    t.TempDir(),
		LastStarted: &started,
	}
	require.NoError(t, svc.store.CreateServer(ctx, server))
	require.NoError(t, svc.store.SaveServerConfig(ctx, svc.store.CreateDefaultServerConfig(server.ID)))
	return svc, server, fake
}

// TestUpdateServerRetriesIdenticalMemoryAfterUncertainRecreateTimeout covers an
// ambiguous replace outcome: the create request never completes inside the
// caller's deadline, so the tracked container cannot be confirmed. The failed
// Save must leave the desired value pending, and the identical retry must
// replace the container instead of reporting that nothing changed.
func TestUpdateServerRetriesIdenticalMemoryAfterUncertainRecreateTimeout(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "oss526-memory-timeout", storage.StatusStopped, 2048)
	watchdog, stopWatchdog := context.WithTimeout(ctx, 15*time.Second)
	defer stopWatchdog()
	timedCtx, cancel := context.WithCancelCause(watchdog)
	defer cancel(nil)
	createCanceled := make(chan struct{})
	fake.setFirstCreate(func(requestCtx context.Context) {
		// Expire the caller only after the daemon has received the create.
		cancel(context.DeadlineExceeded)
		select {
		case <-requestCtx.Done():
			close(createCanceled)
		case <-watchdog.Done():
		}
	})
	_, err := svc.UpdateServer(timedCtx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.Error(t, err, "an unconfirmed replacement must not report a successful Save")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	require.Equal(t, 1, fake.createCount(), "the daemon must have received the first create")
	select {
	case <-createCanceled:
	case <-watchdog.Done():
		t.Fatal("first create did not observe the caller deadline")
	}
	require.NoError(t, watchdog.Err(), "the watchdog must not provide the caller deadline")

	pending, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusError, pending.Status, "the failed replacement stays explicitly pending")
	require.Equal(t, 4096, pending.Memory, "the desired value is retained for the retry")
	require.Equal(t, "observed", pending.ContainerID, "the old container identity is still authoritative")

	_, err = svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.NoError(t, err, "the identical retry recovers the pending recreation")
	require.Equal(t, 2, fake.createCount(), "the retry must attempt the replacement again")

	live, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement-2", live.ContainerID)
	require.Equal(t, storage.StatusStopped, live.Status)
	require.Equal(t, 4096, live.Memory)
}

// TestUpdateServerRefusesIdenticalMemoryRetryAfterConcurrentStart covers a
// lifecycle change between the failed replacement and the retry. The stored
// row is still StatusError with the desired Memory, but Docker now reports the
// tracked container as running. Replacing it would restart a running server,
// so the retry must refuse and leave every stored value untouched.
func TestUpdateServerRefusesIdenticalMemoryRetryAfterConcurrentStart(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "oss526-memory-racing-start", storage.StatusError, 4096)
	fake.setStatus("running")

	_, err := svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.Error(t, err, "a running container must invalidate the confirmed-stopped retry window")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.Contains(t, err.Error(), "stop the server and retry the same Save")
	require.Zero(t, fake.createCount(), "a refused retry must not touch Docker")

	live, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusError, live.Status)
	require.Equal(t, 4096, live.Memory)
	require.Equal(t, "observed", live.ContainerID)
}

// TestUpdateServerIdenticalMemoryRetryIsIdempotentAfterRecovery proves the
// recovered replacement is not recreated by the next whole-form Save.
func TestUpdateServerIdenticalMemoryRetryIsIdempotentAfterRecovery(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "oss526-memory-idempotent", storage.StatusError, 4096)

	_, err := svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.NoError(t, err)
	require.Equal(t, 1, fake.createCount())

	recovered, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement-1", recovered.ContainerID)
	require.Equal(t, storage.StatusStopped, recovered.Status)
	require.Equal(t, 4096, recovered.Memory)

	_, err = svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:     server.ID,
		Memory: 4096,
	}))
	require.NoError(t, err, "the already-applied value is a normal no-op")
	require.Equal(t, 1, fake.createCount(), "a completed replacement must not be replaced again")
}

// failRecreationOnce leaves a server with its requested memory stored and its
// old container still tracked, as a failed replacement does.
func failRecreationOnce(t *testing.T, svc *ServerService, server *storage.Server, fake *recoveryDockerAPI, memory int32) {
	t.Helper()
	fake.setFirstCreate(func(context.Context) { panic(http.ErrAbortHandler) })
	_, err := svc.UpdateServer(context.Background(), connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, Memory: memory}))
	require.ErrorContains(t, err, "pending and were not applied")
	require.Equal(t, 1, fake.createCount())
	row, err := svc.store.GetServer(context.Background(), server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusError, row.Status)
	require.Equal(t, int(memory), row.Memory)
	require.Equal(t, "observed", row.ContainerID)
}

// TestUpdateServerRetriesPendingRecreationAfterStop follows the instruction the
// refused retry gives: stop the server, then send the same Save. The stop
// records its own status, so the pending replacement must not depend on it.
func TestUpdateServerRetriesPendingRecreationAfterStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		// adopted is a status another writer records before the stop.
		adopted storage.ServerStatus
	}{
		{name: "error status until the stop"},
		{name: "running status recorded before the stop", adopted: storage.StatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, server, fake := newRecoveryMemoryService(t, "pending-recreation-stop", storage.StatusStopped, 2048)
			save := func() error {
				_, err := svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, Memory: 4096}))
				return err
			}
			failRecreationOnce(t, svc, server, fake, 4096)

			fake.setStatus("running")
			if tc.adopted == "" {
				require.ErrorContains(t, save(), "stop the server and retry the same Save")
			} else {
				require.NoError(t, svc.store.UpdateServerStatus(ctx, server.ID, tc.adopted))
			}

			_, err := svc.StopServer(ctx, connect.NewRequest(&v1.StopServerRequest{Id: server.ID}))
			require.NoError(t, err)
			stopped, err := svc.store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, storage.StatusStopped, stopped.Status)
			require.Equal(t, "observed", stopped.ContainerID)
			require.Equal(t, 1, fake.createCount())

			require.NoError(t, save())
			require.Equal(t, 2, fake.createCount(), "the same Save after the stop must replace the container")
			live, err := svc.store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, "replacement-2", live.ContainerID)
			require.Equal(t, storage.StatusStopped, live.Status)
			require.Equal(t, 4096, live.Memory)

			require.NoError(t, save())
			require.Equal(t, 2, fake.createCount(), "a completed replacement must not be replaced again")
		})
	}
}

// TestUpdateServerRefusesPendingRecreationAfterStopWhileRunning covers a
// container that runs again after the stop while the row still says stopped.
func TestUpdateServerRefusesPendingRecreationAfterStopWhileRunning(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "pending-recreation-running", storage.StatusStopped, 2048)
	failRecreationOnce(t, svc, server, fake, 4096)
	_, err := svc.StopServer(ctx, connect.NewRequest(&v1.StopServerRequest{Id: server.ID}))
	require.NoError(t, err)
	fake.setStatus("running")

	_, err = svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, Memory: 4096}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "stop the server and retry the same Save")
	require.Equal(t, 1, fake.createCount(), "a refused retry must not touch Docker")
}

// TestUpdateServerPendingRecreationEndsWithTheContainer covers a row that
// tracks another container than the one the failed update had to replace.
// Nothing is pending for it, so the same values are a no-op.
func TestUpdateServerPendingRecreationEndsWithTheContainer(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "pending-recreation-replaced", storage.StatusStopped, 2048)
	failRecreationOnce(t, svc, server, fake, 4096)
	require.NoError(t, svc.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
		"container_id": "replaced-elsewhere",
		"status":       storage.StatusStopped,
	}))

	_, err := svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, Memory: 4096}))
	require.NoError(t, err)
	require.Equal(t, 1, fake.createCount(), "a container replaced since the failure must not be replaced again")
}
