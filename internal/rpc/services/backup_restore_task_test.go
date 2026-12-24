// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// restoreTaskDaemon is a Docker daemon with one running container. It counts
// the scripts it is asked to run, and whether a stop came while one ran.
type restoreTaskDaemon struct {
	mu               sync.Mutex
	running          bool
	scripts          int
	activeScripts    int
	stops            int
	failStop         bool
	stoppedUnderTask bool
	onScript, onStop func()
	onStart          func()
}

func (d *restoreTaskDaemon) counts() (scripts, stops int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.scripts, d.stops
}

func (d *restoreTaskDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	call := func(fn func()) {
		if fn != nil {
			fn()
		}
	}
	switch {
	case r.URL.Path == "/_ping":
		w.Header().Set("Api-Version", "1.45")
		w.Header().Set("Ostype", "linux")
	case strings.HasSuffix(r.URL.Path, "/info"):
		_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
	case strings.HasSuffix(r.URL.Path, "/exec"):
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		if bytes.Contains(body, []byte("rcon-cli")) {
			// The panel asks the game to stop before it stops the container.
			d.stoppedUnderTask = d.stoppedUnderTask || d.activeScripts > 0
			d.mu.Unlock()
			http.Error(w, `{"message":"no console"}`, http.StatusInternalServerError)
			return
		}
		d.scripts++
		d.activeScripts++
		d.mu.Unlock()
		call(d.onScript)
		d.mu.Lock()
		d.activeScripts--
		d.mu.Unlock()
		http.Error(w, `{"message":"the script failed"}`, http.StatusInternalServerError)
	case strings.HasSuffix(r.URL.Path, "/stop"):
		d.mu.Lock()
		d.stops++
		d.stoppedUnderTask = d.stoppedUnderTask || d.activeScripts > 0
		d.running = d.failStop
		d.mu.Unlock()
		call(d.onStop)
		if d.failStop {
			http.Error(w, `{"message":"the stop failed"}`, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/start"):
		d.mu.Lock()
		d.running = true
		d.mu.Unlock()
		call(d.onStart)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/json"):
		d.mu.Lock()
		running := d.running
		d.mu.Unlock()
		state := "exited"
		if running {
			state = "running"
		}
		_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":` + boolText(running) + `,"Status":"` + state + `"}}`))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// restoreTaskFixture joins a backup service and a scheduler to one daemon. The
// returned run starts a script task on the server and waits for its result.
func restoreTaskFixture(t *testing.T, daemon *restoreTaskDaemon) (svc *BackupService, store *storage.Store, serverID string, run func() error) {
	t.Helper()
	svc, store, serverID, _ = restoreFixture(t)
	ctx := restoreContext(t)
	daemon.running = true
	api := httptest.NewServer(daemon)
	t.Cleanup(api.Close)
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), logger.New())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	svc.docker = client
	require.NoError(t, store.UpdateServerFields(ctx, serverID, map[string]any{"container_id": "original", "status": storage.StatusRunning}))

	oldTimeout := restorePlayabilityTimeout
	restorePlayabilityTimeout = 50 * time.Millisecond
	t.Cleanup(func() { restorePlayabilityTimeout = oldTimeout })

	sched := scheduler.NewScheduler(store, client, nil, nil, nil, logger.New())
	task := &storage.ScheduledTask{
		ID: "script", ServerID: serverID, Name: "script",
		TaskType: storage.TaskTypeScript, Config: `{"script_path":"/x"}`,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce,
	}
	require.NoError(t, store.CreateScheduledTask(ctx, task))
	return svc, store, serverID, func() error {
		_, err := sched.TriggerTask(context.Background(), task.ID)
		return err
	}
}

// restoreUnderTask starts a script once the restore owns the server, and calls
// the restore while it works. atWork runs before the restore goes on. It returns
// when both have ended.
func restoreUnderTask(t *testing.T, store *storage.Store, daemon *restoreTaskDaemon, atWork, work func(), run, restore func() error) error {
	t.Helper()
	started, ended := make(chan struct{}), make(chan struct{})
	daemon.onScript = func() { atWork(); close(started); work() }
	beforeFirstQuery(t, store, "world_bindings", func() {
		go func() { defer close(ended); _ = run() }()
		<-started
	})
	err := restore()
	<-ended
	return err
}

// TestRestoreRefusedWhileALaterTaskWorks starts a script after the restore has
// checked for running tasks and owns the server. The script is still at work
// when the archive is ready, so the restore must be refused and change nothing.
func TestRestoreRefusedWhileALaterTaskWorks(t *testing.T) {
	unchanged := func(*storage.Store) error { return nil }
	for _, tc := range []struct {
		name string
		edit func(*storage.Store) error
	}{
		{"task unchanged", unchanged},
		{"server already stopped", unchanged},
		{"task made a webhook", func(store *storage.Store) error {
			return store.DB().Model(&storage.ScheduledTask{}).Where("id = ?", "script").Update("task_type", storage.TaskTypeWebhook).Error
		}},
		{"task deleted", func(store *storage.Store) error { return store.DeleteScheduledTask(context.Background(), "script") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := &restoreTaskDaemon{}
			svc, store, serverID, run := restoreTaskFixture(t, daemon)
			ctx := restoreContext(t)
			if tc.name == "server already stopped" {
				daemon.running = false
				require.NoError(t, store.UpdateServerFields(ctx, serverID, map[string]any{"status": storage.StatusStopped}))
			}
			restoreBackupRecord(t, store, ctx, "b-later-task", serverID, "motd=Restored\n")
			server, err := store.GetServer(ctx, serverID)
			require.NoError(t, err)
			properties := filepath.Join(server.DataPath, "server.properties")
			require.NoError(t, os.WriteFile(properties, []byte("motd=Live\n"), 0o600))
			restore := func() error {
				_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-later-task"}))
				return err
			}

			finish := make(chan struct{})
			var editErr error
			err = restoreUnderTask(t, store, daemon, func() { editErr = tc.edit(store) }, func() { <-finish }, run, func() error {
				defer close(finish)
				return restore()
			})
			require.NoError(t, editErr)
			require.ErrorIs(t, err, ErrRestoreBlockedByRunningExecution)
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			_, stops := daemon.counts()
			require.Zero(t, stops)
			require.False(t, daemon.stoppedUnderTask, "the game was asked to stop under a working task")
			after, err := os.ReadFile(properties)
			require.NoError(t, err)
			require.Equal(t, "motd=Live\n", string(after))
			rec, err := store.GetBackupRecord(ctx, "b-later-task")
			require.NoError(t, err)
			require.Equal(t, "complete", rec.Status)
			require.NoError(t, store.AssertNoServerOperation(ctx, serverID))
			refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
			require.Len(t, refused, 1)
			require.Equal(t, "task_execution_running", decodeRestoreAuditProps(t, refused[0])["reason"])

			require.NoError(t, restore(), "a restore after the task has ended")
		})
	}
}

// whilePreparing runs fn once, when a restore has marked its backup as being
// restored. It prepares the archive next.
func whilePreparing(t *testing.T, store *storage.Store, fn func()) {
	t.Helper()
	var once sync.Once
	require.NoError(t, store.DB().Callback().Update().After("*").Register("test:preparing", func(tx *gorm.DB) {
		if tx.Statement.Table == "backup_records" {
			once.Do(fn)
		}
	}))
}

// TestTasksAroundTheReplacedData runs the script at four points of one restore.
// Only the two between the stop and the end of the restart are refused.
func TestTasksAroundTheReplacedData(t *testing.T) {
	daemon := &restoreTaskDaemon{}
	svc, store, serverID, run := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-around", serverID, "motd=Restored\n")

	var preparing, stopped, restarting, playable error
	whilePreparing(t, store, func() { preparing = run() })
	daemon.onStop = func() { stopped = run() }
	daemon.onStart = func() {
		restarting = run()
		// Once the server is up again, the restore reads its node to find where
		// players connect.
		beforeFirstQuery(t, store, "nodes", func() { playable = run() })
	}
	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-around"}))
	require.NoError(t, err)
	require.True(t, resp.Msg.Success)

	require.ErrorContains(t, preparing, "the script failed", "while the archive is prepared")
	require.ErrorIs(t, stopped, operation.ErrDataBeingReplaced, "after the stop")
	require.ErrorIs(t, restarting, operation.ErrDataBeingReplaced, "during the restart")
	require.ErrorContains(t, playable, "the script failed", "after the restart")
	scripts, _ := daemon.counts()
	require.Equal(t, 2, scripts)
}

// TestFailedRestoreLetsTasksBackIn fails the stop. The server is still up, so a
// later task must reach it.
func TestFailedRestoreLetsTasksBackIn(t *testing.T) {
	daemon := &restoreTaskDaemon{failStop: true}
	svc, store, serverID, run := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-failed", serverID, "motd=Restored\n")
	var stopping error
	var once sync.Once
	daemon.onStop = func() { once.Do(func() { stopping = run() }) }
	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-failed"}))
	require.Error(t, err)
	require.ErrorIs(t, stopping, operation.ErrDataBeingReplaced)
	require.ErrorContains(t, run(), "the script failed")
}

// TestPanicInARestoreLetsTasksBackIn panics when the restore records that the
// server starts again, before it has let tasks back in.
func TestPanicInARestoreLetsTasksBackIn(t *testing.T) {
	daemon := &restoreTaskDaemon{}
	svc, store, serverID, run := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-panic", serverID, "motd=Restored\n")
	var once sync.Once
	daemon.onStart = func() {
		require.NoError(t, store.DB().Callback().Update().Before("*").Register("test:panic", func(tx *gorm.DB) {
			if tx.Statement.Table == "servers" {
				once.Do(func() { panic("restore") })
			}
		}))
	}
	require.PanicsWithValue(t, "restore", func() {
		_, _ = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-panic"}))
	})
	require.ErrorContains(t, run(), "the script failed")
	end, err := operation.BeginDataReplacement(serverID)
	require.NoError(t, err, "a later replacement")
	end()
}

// TestRestoreGoesOnBesideATaskThatIsNotAtWork records a running execution
// without an attempt at work, as between two retries.
func TestRestoreGoesOnBesideATaskThatIsNotAtWork(t *testing.T) {
	svc, store, serverID, _ := restoreTaskFixture(t, &restoreTaskDaemon{})
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-beside", serverID, "motd=Restored\n")
	beforeFirstQuery(t, store, "world_bindings", func() {
		require.NoError(t, store.CreateTaskExecution(ctx, &storage.TaskExecution{
			ID: "beside", TaskID: "script", ServerID: serverID, Status: storage.ExecutionStatusRunning, StartedAt: time.Now(),
		}))
	})
	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-beside"}))
	require.NoError(t, err)
}

// TestRestoreThatFailsEarlyLetsTasksRun runs a modpack task while a restore
// prepares an archive that is missing. It must get as far as its own checks.
func TestRestoreThatFailsEarlyLetsTasksRun(t *testing.T) {
	daemon := &restoreTaskDaemon{}
	svc, store, serverID, run := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	require.NoError(t, store.CreateBackupRecord(ctx, &storage.BackupRecord{ID: "b-early", ServerID: serverID, Path: filepath.Join(t.TempDir(), "missing.zip"), Status: "complete"}))
	require.NoError(t, store.DB().Model(&storage.ScheduledTask{}).Where("id = ?", "script").
		Updates(map[string]any{"task_type": storage.TaskTypeModpackUpdate, "config": "{}"}).Error)
	var during error
	whilePreparing(t, store, func() { during = run() })
	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-early"}))
	require.ErrorContains(t, err, "backup archive not found")
	require.ErrorContains(t, during, "git_url is required")
	require.ErrorContains(t, run(), "git_url is required")
}

// TestRestoreChecksForTasksBeforeTheArchive refuses a restore for a running task
// although the archive is missing, so nobody waits for a download first.
func TestRestoreChecksForTasksBeforeTheArchive(t *testing.T) {
	daemon := &restoreTaskDaemon{}
	svc, store, serverID, run := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	require.NoError(t, store.CreateBackupRecord(ctx, &storage.BackupRecord{ID: "b-missing", ServerID: serverID, Path: filepath.Join(t.TempDir(), "missing.zip"), Status: "complete"}))
	var restoreErr error
	daemon.onScript = func() {
		_, restoreErr = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-missing"}))
	}
	require.ErrorContains(t, run(), "the script failed")
	require.ErrorIs(t, restoreErr, ErrRestoreBlockedByRunningExecution)
}
