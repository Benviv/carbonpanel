// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// TestBeginServerLifecycleTransitionErrors guards the regression where a
// missing server id produced the misleading "server transition already in
// progress" (TryBeginServerTransition("") fails), wasting integrators' time.
func TestBeginServerLifecycleTransitionErrors(t *testing.T) {
	for _, id := range []string{"", "   "} {
		_, err := beginServerLifecycleTransition(id)
		if err == nil {
			t.Fatalf("id %q: want error", id)
		}
		if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
			t.Fatalf("id %q: code = %v, want invalid_argument", id, got)
		}
	}

	transition, err := beginServerLifecycleTransition("srv-guard")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	defer transition.Release()

	_, err = beginServerLifecycleTransition("srv-guard")
	if err == nil {
		t.Fatal("contended claim: want error")
	}
	if got := connect.CodeOf(err); got != connect.CodeAborted {
		t.Fatalf("contended claim: code = %v, want aborted", got)
	}
}

// TestAwaitInFlightStopProceedsWhenSettled covers the start-behind-stop wait:
// a stop that has finished (or never held the transition) lets the start
// proceed without touching the transition waiter.
func TestAwaitInFlightStopProceedsWhenSettled(t *testing.T) {
	waited := false
	err := awaitInFlightStop(context.Background(), "srv-wait", 5*time.Second, time.Millisecond,
		func() bool { return false },
		func(context.Context) { waited = true },
		func() bool { return true })
	if err != nil {
		t.Fatalf("settled wait: %v", err)
	}
	if waited {
		t.Fatal("transition waiter must not run when nothing is in flight")
	}
}

// TestAwaitInFlightStopTimesOutWithClearMessage covers a stop that never
// finishes: the start is refused with aborted and a message naming the wait,
// after blocking on the in-flight transition.
func TestAwaitInFlightStopTimesOutWithClearMessage(t *testing.T) {
	waited := false
	err := awaitInFlightStop(context.Background(), "srv-wait", 40*time.Millisecond, time.Millisecond,
		func() bool { return true },
		func(context.Context) { waited = true },
		func() bool { return false })
	if err == nil {
		t.Fatal("unsettled stop: want timeout error")
	}
	if got := connect.CodeOf(err); got != connect.CodeAborted {
		t.Fatalf("code = %v, want aborted", got)
	}
	if !strings.Contains(err.Error(), "server is still stopping") || !strings.Contains(err.Error(), "waited") {
		t.Fatalf("message must explain the unfinished stop: %v", err)
	}
	if !waited {
		t.Fatal("transition waiter was not invoked while the stop held the lock")
	}
}

// TestWaitForInFlightStopIgnoresNonStoppingServers keeps the wait scoped to a
// server whose recorded status is stopping.
func TestWaitForInFlightStopIgnoresNonStoppingServers(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	svc := &ServerService{store: store, config: &config.Config{}, log: logger.New()}
	for _, status := range []storage.ServerStatus{storage.StatusRunning, storage.StatusStopped, storage.StatusPaused} {
		server := &storage.Server{ID: "srv-" + string(status), Status: status}
		if err := svc.waitForInFlightStop(context.Background(), server); err != nil {
			t.Fatalf("status %s: %v", status, err)
		}
	}
}

func TestStartServerWaitsForStopToReleaseLifecycle(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	t.Cleanup(func() { _ = svc.store.Close() })
	server := createRoutingClaimServer(t, svc.store, "start-behind-stop")
	ctx, cancel := context.WithTimeout(ctxWithRole("docker-admin"), 10*time.Second)
	stopReachedDocker, finishStop := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseStop := func() { releaseOnce.Do(func() { close(finishStop) }) }
	var workers sync.WaitGroup
	defer func() {
		releaseStop()
		cancel()
		workers.Wait()
	}()
	require.NoError(t, svc.store.UpdateServerFields(ctx, server.ID, map[string]any{"status": storage.StatusRunning}))

	var running atomic.Bool
	running.Store(true)
	var stopCalls, startCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/stop"):
			if stopCalls.Add(1) == 1 {
				close(stopReachedDocker)
			}
			<-finishStop
			running.Store(false)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/original/start"):
			startCalls.Add(1)
			running.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/original/json"):
			status, isRunning := "exited", running.Load()
			if isRunning {
				status = "running"
			}
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":` + boolText(isRunning) + `,"Status":"` + status + `"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	attachClaimDocker(t, svc, api)

	waitLog := &startStopWaitLog{waiting: make(chan struct{})}
	svc.log.SetOutput(waitLog)
	stopped := make(chan error, 1)
	workers.Go(func() {
		_, err := svc.StopServer(ctx, connect.NewRequest(&v1.StopServerRequest{Id: server.ID, RequestId: "fixture-stop"}))
		stopped <- err
	})
	select {
	case <-stopReachedDocker:
	case err := <-stopped:
		t.Fatalf("stop returned before reaching the Docker fixture: %v", err)
	case <-ctx.Done():
		t.Fatal("stop did not reach the Docker fixture")
	}
	duringStop, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusStopping, duringStop.Status)

	started := make(chan error, 1)
	workers.Go(func() {
		_, err := svc.StartServer(ctx, connect.NewRequest(&v1.StartServerRequest{Id: server.ID, RequestId: "fixture-start"}))
		started <- err
	})
	select {
	case <-waitLog.waiting:
	case err := <-started:
		t.Fatalf("start returned while the stop still owned the lifecycle transition: %v", err)
	case <-ctx.Done():
		t.Fatal("start did not enter the in-flight stop wait")
	}
	require.Zero(t, startCalls.Load(), "Docker must not receive a start while the stop is in flight")
	releaseStop()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("stop did not settle")
	}
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("start did not resume after stop")
	}

	afterStart, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusStarting, afterStart.Status)
	require.Equal(t, server.ContainerID, afterStart.ContainerID)
	require.EqualValues(t, 1, stopCalls.Load())
	require.EqualValues(t, 1, startCalls.Load())
}

type startStopWaitLog struct {
	waiting chan struct{}
	once    sync.Once
}

func (l *startStopWaitLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "start waiting for in-flight stop") {
		l.once.Do(func() { close(l.waiting) })
	}
	return len(p), nil
}
