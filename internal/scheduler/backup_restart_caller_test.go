// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// TestServerStoppedForABackupStartsAgain ends a backup that stops its server in
// different ways, and says for each whether the server runs afterwards.
func TestServerStoppedForABackupStartsAgain(t *testing.T) {
	const (
		up         = `{"Status":"running","Running":true}`
		starting   = `{"Status":"running","Running":true,"Health":{"Status":"starting"}}`
		unhealthy  = `{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}}`
		restarting = `{"Status":"restarting","Running":true,"Restarting":true}`
		paused     = `{"Status":"paused","Running":true,"Paused":true}`
		down       = `{"Status":"exited"}`
		unknown    = `{"Status":"not-a-docker-state"}`
	)
	for _, tc := range []struct {
		name         string
		before       string               // the container's state before the backup, if not running
		failed       bool                 // the panel has marked the server as failed
		row          storage.ServerStatus // the status the panel has recorded, if not unhealthy
		noContainer  bool
		leaveAt      string // the Docker call during which the caller leaves
		leaveAtSave  bool   // the caller leaves when the archive is recorded
		cancelAt     string // the Docker call during which the run is cancelled
		shutDownAt   string // the Docker call during which the panel shuts down
		stopAt       string // the Docker call during which the scheduler stops
		timeout      int    // the time that the task has, in seconds: enough to reach the stop
		stopFails    bool
		exits        bool // the server exits before Docker is asked to kill it
		archiveFails bool
		limit        time.Duration // how long the restart goes on without its caller, if not a minute
		startHangs   bool
		running      bool // the server is up afterwards
	}{
		{name: "caller stays", running: true},
		{name: "caller stays, archive fails", archiveFails: true, running: true},
		{name: "caller stays, restart takes longer than the limit", limit: time.Millisecond, running: true},
		{name: "caller leaves during the stop", leaveAt: "stop", running: true},
		{name: "caller leaves during the stop, archive fails", leaveAt: "stop", archiveFails: true, running: true},
		{name: "caller leaves as the server exits", leaveAt: "stop", exits: true, running: true},
		{name: "caller leaves during the archive", leaveAtSave: true, running: true},
		{name: "caller leaves during the restart", leaveAt: "start", running: true},
		{name: "time runs out during the stop", timeout: 10, running: true},
		{name: "run is cancelled during the stop", cancelAt: "stop", running: true},
		{name: "run is cancelled during the restart", cancelAt: "start", running: true},
		{name: "caller leaves, restart hangs", leaveAt: "stop", limit: 3 * time.Second, startHangs: true},
		{name: "panel shuts down during the stop", leaveAt: "stop", shutDownAt: "stop"},
		{name: "panel shuts down during the restart", leaveAt: "start", shutDownAt: "start", startHangs: true},
		{name: "scheduler stops during the stop", stopAt: "stop"},
		{name: "scheduler stops during the restart", stopAt: "start", startHangs: true},
		{name: "server was not running", before: down, leaveAtSave: true},
		{name: "server has no container", before: down, noContainer: true},
		{name: "server is paused", before: paused, running: true},
		{name: "server is paused, recorded as stopped", before: paused, row: storage.StatusStopped, running: true},
		{name: "server is in a state the panel does not know", before: unknown, running: true},
		{name: "server is in a state the panel does not know, recorded as stopped", before: unknown, row: storage.StatusStopped, running: true},
		{name: "server is in a state the panel does not know, world was flushed", before: unknown, row: storage.StatusRunning, running: true},
		{name: "server is unhealthy", before: unhealthy, running: true},
		{name: "server is still starting", before: starting, running: true},
		{name: "server is between two attempts to start", before: restarting, running: true},
		{name: "server keeps crashing", before: restarting, failed: true, running: true},
		{name: "server is still starting, stop fails", before: starting, leaveAt: "stop", stopFails: true, running: true},
		{name: "stop fails", leaveAt: "stop", stopFails: true, running: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func(limit time.Duration) { restartLimit = limit }(restartLimit)
			restartLimit = time.Minute
			if tc.limit > 0 {
				restartLimit = tc.limit
			}
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			fixture, server, _ := consistencyFixture(t)
			store, config := fixture.store, fixture.appConfig
			var s *Scheduler

			var state atomic.Value // of the container
			state.Store(up)
			if tc.before != "" {
				state.Store(tc.before)
			}
			var starts atomic.Int32
			ends := tc.leaveAt == "stop" || tc.cancelAt == "stop" || tc.stopAt == "stop" || tc.timeout > 0
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := path.Base(r.URL.Path)
				if call == tc.leaveAt {
					leave()
				}
				switch call {
				case tc.cancelAt:
					runs, err := store.ListServerTaskExecutions(context.Background(), server.ID, 1)
					if err != nil || len(runs) != 1 || s.CancelExecution(runs[0].ID) != nil {
						t.Errorf("cancel: runs %v, %v", runs, err)
					}
				case tc.shutDownAt:
					s.BeginShutdown()
				case tc.stopAt:
					_ = s.Stop()
				}
				w.Header().Set("Content-Type", "application/json")
				switch call {
				case "_ping":
					w.Header().Set("Api-Version", "1.45")
				case "json":
					_, _ = w.Write([]byte(`{"Id":"c-1","State":` + state.Load().(string) + `}`))
				case "stop", "start":
					var wait time.Duration
					if call == "start" {
						starts.Add(1)
						if tc.limit > 0 {
							wait = 300 * time.Millisecond // Longer than the limit of a caller who stays.
						}
						if tc.leaveAt == call || tc.cancelAt == call {
							wait = 2 * time.Second // Time for a restart that ends with its caller to end.
						}
					}
					if call == "stop" && ends || call == "start" && tc.startHangs {
						wait = time.Minute // The panel ends this request.
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(wait):
					}
					state.Store(map[string]string{"stop": down, "start": up}[call])
					w.WriteHeader(http.StatusNoContent)
				case "kill":
					if tc.stopFails {
						http.Error(w, `{"message":"refused"}`, http.StatusInternalServerError)
						return
					}
					state.Store(down)
					if tc.exits {
						http.Error(w, `{"message":"container is not running"}`, http.StatusConflict)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			client, err := docker.NewClient("tcp://"+strings.TrimPrefix(daemon.URL, "http://"), logger.New())
			requireNoErr(t, err)
			defer func() { _ = client.Close() }()
			s = NewScheduler(store, client, nil, config, nil, logger.New(), Config{Admission: serverruntime.NewAdmissionCoordinator()})
			s.running = true
			if tc.archiveFails {
				config.Storage.DataDir = filepath.Join(t.TempDir(), "missing")
			}
			// Unhealthy: the backup stops the server, and sends it no commands first.
			server.Name, server.Status = "server", storage.StatusUnhealthy
			if tc.failed {
				server.Status = storage.StatusError
			}
			if tc.noContainer {
				server.ContainerID = ""
			}
			if tc.row != "" {
				server.Status = tc.row
				s.sender = &fakeWorldSender{}
			}
			requireNoErr(t, store.CreateServer(ctx, server))
			requireNoErr(t, store.CreateScheduledTask(ctx, &storage.ScheduledTask{
				ID: "task", Name: "task", ServerID: server.ID, TaskType: storage.TaskTypeBackup, Config: `{"stop_for_backup":true}`,
				Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce, Timeout: tc.timeout,
			}))
			leftAlone := tc.before == down || tc.before == paused || tc.before == unknown || tc.failed
			archived := false
			leaveOn(t, store, "backup_records", func() {
				if now := state.Load(); !archived && !leftAlone && now != down {
					t.Errorf("the server was archived while it was up: %v", now)
				}
				archived = true
				if tc.leaveAtSave {
					leave()
				}
			})

			ended := tc.cancelAt != "" || tc.timeout > 0
			if ended {
				parent := "task"
				requireNoErr(t, store.CreateScheduledTask(ctx, &storage.ScheduledTask{
					ID: "next", Name: "next", ServerID: server.ID, ParentTaskID: &parent, TaskType: storage.TaskTypeStop,
					Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce,
				}))
			}

			run, runErr := s.TriggerTask(ctx, "task")
			if run == nil {
				t.Fatal(runErr)
			}
			if running := state.Load() != down; running != tc.running {
				t.Errorf("server runs = %v, want %v; the run: %v", running, tc.running, runErr)
			}
			if tc.archiveFails && (runErr == nil || !strings.HasPrefix(runErr.Error(), "installation identity")) {
				t.Errorf("the run: %v; want the archive's own error", runErr)
			}
			if want := !tc.archiveFails && !tc.stopFails; archived != want {
				t.Errorf("an archive was recorded = %v, want %v; the run: %v", archived, want, runErr)
			}
			level := "verified stopped"
			if leftAlone && tc.before != down {
				level = "crash-consistent"
				if tc.row == storage.StatusRunning {
					level = "verified quiesced"
				}
			}
			if runErr == nil && !strings.Contains(run.Output, "consistency: "+level) {
				t.Errorf("output = %q, want the archive recorded as %s", run.Output, level)
			}
			wantStarts := int32(1)
			if leftAlone || tc.stopFails || tc.shutDownAt == "stop" || tc.stopAt == "stop" {
				wantStarts = 0
			}
			if starts.Load() != wantStarts {
				t.Fatalf("server was started %d times, want %d", starts.Load(), wantStarts)
			}
			if tc.before != "" && wantStarts == 0 && state.Load() != tc.before {
				t.Fatalf("state = %v, was %s; want the server left alone", state.Load(), tc.before)
			}
			if ended {
				runs, err := store.ListServerTaskExecutions(context.Background(), server.ID, 10)
				requireNoErr(t, err)
				if len(runs) != 1 || run.Status != storage.ExecutionStatusCancelled && run.Status != storage.ExecutionStatusTimeout {
					t.Fatalf("run = %s, %d runs; want it cancelled or timed out, and no next step", run.Status, len(runs))
				}
			}
			got, err := store.GetServer(context.Background(), server.ID)
			requireNoErr(t, err)
			if started := got.Status == storage.StatusStarting; started != (starts.Load() > 0 && tc.running) {
				t.Fatalf("status = %s with the server running %v", got.Status, tc.running)
			}
			next, err := docker.TryBeginServerTransition(server.ID)
			if err != nil {
				t.Fatalf("the server is still held: %v", err)
			}
			next.Release()
		})
	}
}

// TestRestartContextIsReleased: what watches for the caller ends with the
// restart, also if the caller never leaves.
func TestRestartContextIsReleased(t *testing.T) {
	const restarts = 100
	s := &Scheduler{shutDown: make(chan struct{})}
	before := runtime.NumGoroutine()
	for range restarts {
		_, done := s.restartContext(context.Background())
		done()
	}
	for deadline := time.Now().Add(time.Minute); runtime.NumGoroutine() >= before+restarts; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before %d restarts", runtime.NumGoroutine(), before, restarts)
		}
	}
}

// TestRestartIsNotStartedByAPanelThatShutsDown: once the panel shuts down, a
// restart whose caller is gone has ended before it begins.
func TestRestartIsNotStartedByAPanelThatShutsDown(t *testing.T) {
	caller, leave := context.WithCancel(context.Background())
	leave()
	s := &Scheduler{shutDown: make(chan struct{})}
	ctx, done := s.restartContext(caller)
	defer done()
	if ctx.Err() != nil {
		t.Fatalf("restart after the caller left = %v; want it to go on", ctx.Err())
	}
	s.BeginShutdown()
	ctx, done = s.restartContext(caller)
	defer done()
	if ctx.Err() == nil {
		t.Fatal("a panel that shuts down starts the server")
	}
}
