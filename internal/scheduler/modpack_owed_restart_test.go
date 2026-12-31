// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// owedRestartDocker is a Docker API that records the stops and starts that it is
// asked for. It has one container, "container".
type owedRestartDocker struct {
	mu        sync.Mutex
	calls     []string
	failStop  bool
	failStart bool
	gone      bool
	onStop    func()
	onStart   func()
}

func (d *owedRestartDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	asked := func(call string) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/container/"+call)
	}
	answer := func(call string, hook func(), fail bool) {
		d.mu.Lock()
		d.calls = append(d.calls, call)
		d.mu.Unlock()
		if hook != nil {
			hook()
		}
		switch {
		case d.gone:
			http.NotFound(w, r)
		case fail:
			http.Error(w, `{"message":"the daemon refused"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
	switch {
	case r.URL.Path == "/_ping":
		w.Header().Set("Api-Version", "1.45")
		w.Header().Set("Ostype", "linux")
	case strings.HasSuffix(r.URL.Path, "/info"):
		_, _ = w.Write([]byte(`{"MemTotal":4294967296}`))
	case strings.HasSuffix(r.URL.Path, "/json"):
		_, _ = w.Write([]byte(`{"Id":"container","State":{"Running":true,"Status":"running"}}`))
	case asked("stop"):
		answer("stop", d.onStop, d.failStop)
	case asked("start"):
		answer("start", d.onStart, d.failStart)
	case asked("kill"):
		// A stop that the daemon refused is followed by a kill, which it refuses too.
		http.Error(w, `{"message":"the daemon refused"}`, http.StatusInternalServerError)
	default:
		http.NotFound(w, r)
	}
}

func (d *owedRestartDocker) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.calls...)
}

// owedRestartSender records what the players are told.
type owedRestartSender struct {
	mu     sync.Mutex
	said   []string
	onSend func()
}

func (s *owedRestartSender) SendCommand(_ context.Context, _, command string) (string, error) {
	s.mu.Lock()
	s.said = append(s.said, command)
	s.mu.Unlock()
	if s.onSend != nil {
		s.onSend()
	}
	return "", nil
}

// owedRestartFixture is a running server with a container, whose modpack tasks
// run against a local repository.
type owedRestartFixture struct {
	*modpackStageFixture
	docker *owedRestartDocker
	sender *owedRestartSender
}

func newOwedRestartFixture(t *testing.T) *owedRestartFixture {
	t.Helper()
	f := &owedRestartFixture{modpackStageFixture: newModpackStageFixture(t), docker: &owedRestartDocker{}, sender: &owedRestartSender{}}
	ctx := context.Background()
	require.NoError(t, f.store.CreateNode(ctx, &storage.Node{ID: "node", Name: "Node", IsLocal: true, Enabled: true}))
	require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{
		"node_id": "node", "container_id": "container", "last_started": time.Now().Add(-time.Hour),
	}))
	require.NoError(t, f.store.SaveServerConfig(ctx, f.store.CreateDefaultServerConfig(f.server.ID)))
	api := httptest.NewServer(f.docker)
	t.Cleanup(api.Close)
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), logger.New())
	require.NoError(t, err)
	f.s = NewScheduler(f.store, client, nil, nil, nil, logger.New(), Config{Admission: serverruntime.NewAdmissionCoordinator()})
	f.s.sender = f.sender
	return f
}

// dailyAt is a maintenance window that opens each day at the minute of at.
func dailyAt(at time.Time) string {
	return fmt.Sprintf("%d %d * * *", at.Minute(), at.Hour())
}

// configure saves cfg as the task's settings, as an edit of the task does.
func (f *owedRestartFixture) configure(task *storage.ScheduledTask, cfg ModpackUpdateTaskConfig) *storage.ScheduledTask {
	f.t.Helper()
	ctx := context.Background()
	cfg.GitURL = "https://example.invalid/modpack.git"
	body, err := json.Marshal(cfg)
	require.NoError(f.t, err)
	saved, err := f.store.GetScheduledTask(ctx, task.ID)
	require.NoError(f.t, err)
	saved.Config = string(body)
	require.NoError(f.t, f.store.UpdateScheduledTask(ctx, saved))
	return saved
}

// owing adds a task that copies the newest pack while its maintenance window is
// shut, and so puts the restart off.
func (f *owedRestartFixture) owing(name string) *storage.ScheduledTask {
	f.t.Helper()
	task := f.configure(f.task(name), ModpackUpdateTaskConfig{MaintenanceWindowCron: dailyAt(time.Now().Add(4 * time.Hour))})
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(f.t, execution.Output, "server restart deferred to scheduled maintenance")
	require.Empty(f.t, f.docker.asked())
	return f.reload(task)
}

// holdRecord makes Git wait with the record of a commit that a run of the task
// copied, until the test has seen that the record is about to be written. It
// returns a func that gives the time at which the test saw that. A time that the
// run took before the record is not later than it, and one that the run took
// after the record is later.
func (f *owedRestartFixture) holdRecord(task *storage.ScheduledTask) (began func() time.Time) {
	f.t.Helper()
	dir := filepath.ToSlash(f.t.TempDir())
	about, hold := dir+"/about", dir+"/hold"
	require.NoError(f.t, os.WriteFile(hold, nil, 0o600))
	// Git runs this once it holds the refs of an update and before it writes them.
	// The update fails when nothing lets the record go on.
	hook := fmt.Sprintf(`#!/bin/sh
[ "$1" = prepared ] || exit 0
while read -r old new ref; do
	case "$ref $new" in
	"%s "*[!0]*)
		: >'%s'
		n=0
		while [ -e '%s' ]; do
			[ "$n" -lt 6000 ] || exit 1
			sleep 0.02
			n=$((n + 1))
		done
		;;
	esac
done
`, deliveredModpackRef(task.ID), about, hold)
	require.NoError(f.t, os.WriteFile(dir+"/reference-transaction", []byte(hook), 0o700))
	f.t.Setenv("GIT_CONFIG_COUNT", "1")
	f.t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	f.t.Setenv("GIT_CONFIG_VALUE_0", dir)

	over, seen := make(chan struct{}), make(chan time.Time, 1)
	go func() {
		var at time.Time
		for last := false; at.IsZero() && !last; time.Sleep(time.Millisecond) {
			select {
			case <-over:
				last = true
			default:
			}
			if _, err := os.Stat(about); err == nil {
				at = time.Now()
			}
		}
		if err := os.Remove(hold); err != nil {
			f.t.Errorf("the record of the copied commit stays held: %v", err)
		}
		seen <- at
	}()
	return func() time.Time {
		close(over)
		return <-seen
	}
}

func (f *owedRestartFixture) reload(task *storage.ScheduledTask) *storage.ScheduledTask {
	f.t.Helper()
	saved, err := f.store.GetScheduledTask(context.Background(), task.ID)
	require.NoError(f.t, err)
	return saved
}

// inWindow opens the task's maintenance window a minute ago.
func (f *owedRestartFixture) inWindow(task *storage.ScheduledTask, cfg ModpackUpdateTaskConfig) *storage.ScheduledTask {
	f.t.Helper()
	cfg.MaintenanceWindowCron = dailyAt(time.Now().Add(-time.Minute))
	return f.configure(task, cfg)
}

// runs sets the server's row as it is once a started server is up.
func (f *owedRestartFixture) runs() {
	f.t.Helper()
	require.NoError(f.t, f.store.UpdateServerFields(context.Background(), f.server.ID, map[string]any{"status": storage.StatusRunning}))
}

func (f *owedRestartFixture) restartTask(change func(*storage.ScheduledTask)) *storage.ScheduledTask {
	f.t.Helper()
	due := time.Now().Add(10 * time.Minute)
	task := &storage.ScheduledTask{
		ID: uuid.NewString(), ServerID: f.server.ID, Name: "nightly-restart", TaskType: storage.TaskTypeRestart,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeCron, CronExpr: dailyAt(due), NextRun: &due,
	}
	if change != nil {
		change(task)
	}
	require.NoError(f.t, f.store.CreateScheduledTask(context.Background(), task))
	return task
}

// upToDate checks that a run found nothing new and made no restart.
func (f *owedRestartFixture) upToDate(task *storage.ScheduledTask) {
	f.t.Helper()
	asked := f.docker.asked()
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Regexp(f.t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)$`, execution.Output)
	require.Equal(f.t, asked, f.docker.asked())
}

// restarted checks that a run found nothing new and made the restart.
func (f *owedRestartFixture) restarted(task *storage.ScheduledTask) {
	f.t.Helper()
	asked := f.docker.asked()
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Regexp(f.t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)\nThe restart that was put off: server restarted successfully$`, execution.Output)
	require.Equal(f.t, append(asked, "stop", "start"), f.docker.asked())
}

// failRows makes statements on a table fail while it is on.
func (f *owedRestartFixture) failRows(update bool, table string) (on func(), off func()) {
	f.t.Helper()
	var failing bool
	var mu sync.Mutex
	fail := func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if stmt := tx.Statement; failing && stmt != nil {
			if err := stmt.Parse(stmt.Model); err == nil && stmt.Schema != nil && stmt.Schema.Table == table {
				_ = tx.AddError(errors.New("the database refused"))
			}
		}
	}
	name := "test:fail_" + table + "_" + uuid.NewString()
	if update {
		require.NoError(f.t, f.store.DB().Callback().Update().Before("gorm:update").Register(name, fail))
	} else {
		require.NoError(f.t, f.store.DB().Callback().Query().Before("gorm:query").Register(name, fail))
	}
	set := func(to bool) func() {
		return func() {
			mu.Lock()
			failing = to
			mu.Unlock()
		}
	}
	return set(true), set(false)
}

// A copy outside the window puts the restart off and says so. Before this, no
// later run made that restart: a run inside the window that found nothing new
// said "up to date", and the server kept running the pack from before the copy.
func TestModpackRunMakesTheRestartThatAnEarlierRunPutOff(t *testing.T) {
	f := newOwedRestartFixture(t)
	before := time.Now()
	task := f.configure(f.task("git-modpack-window"), ModpackUpdateTaskConfig{MaintenanceWindowCron: dailyAt(time.Now().Add(4 * time.Hour))})
	recordBegan := f.holdRecord(task)
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, execution.Output, "server restart deferred to scheduled maintenance")
	require.Empty(t, f.docker.asked())
	task = f.reload(task)
	require.NotNil(t, task.RestartOwedSince)
	require.False(t, task.RestartOwedSince.Before(before.Truncate(time.Second)))
	// It is the time at which the copy ended. The run records the commit after it has
	// let go of the server, and a restart from then on settles the owed one. The
	// two times are from one clock: the time of the record's file can lag it.
	began := recordBegan()
	require.False(t, began.IsZero(), "Git did not hold the record of the copied commit")
	require.False(t, task.RestartOwedSince.After(began))
	require.FileExists(t, filepath.Join(f.cacheDir, ".git", filepath.FromSlash(deliveredModpackRef(task.ID))))

	// While the window is shut the restart stays owed.
	f.upToDate(task)

	task = f.inWindow(task, ModpackUpdateTaskConfig{})
	f.s.copyRestarts.Store("a-task-of-another-server", "another-server")
	f.restarted(task)
	require.Empty(t, f.sender.said)
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusStarting, server.Status)
	require.True(t, server.LastStarted.After(*task.RestartOwedSince))

	// The server has started since: nothing is owed.
	f.upToDate(task)
	f.runs()
	f.upToDate(task)
}

// The restart is made as the task is set to make one after a copy.
func TestOwedModpackRestartWarnsThePlayersWhenTheTaskDoes(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{GracefulCountdownSeconds: 1})
	f.restarted(task)
	require.Equal(t, []string{
		"say [Auto-Update] Modpack update installed. Server restarting in 1 seconds for maintenance...",
		"say [Auto-Update] Restarting in 1 seconds...",
	}, f.sender.said)
}

// A run whose time ends during the warning leaves the server as it is, and the
// restart owed.
func TestOwedModpackRestartThatEndsDuringTheWarning(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{GracefulRestart: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.sender.onSend = cancel
	server, err := f.store.GetServer(ctx, f.server.ID)
	require.NoError(t, err)

	out, err := f.s.executeModpackUpdateTask(ctx, server, task)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "the restart that an earlier run put off")
	require.Contains(t, out, "Modpack is up to date")
	require.Equal(t, []string{"say [Auto-Update] Modpack update installed. Server restarting in 10 seconds for maintenance..."}, f.sender.said[:1])
	require.Empty(t, f.docker.asked())

	f.sender.onSend = nil
	f.restarted(f.inWindow(task, ModpackUpdateTaskConfig{}))
}

// The warning to the players holds nothing, so the server can be stopped or
// started while it runs. The restart is then not made: it would start a server
// that an operator stopped, or restart one that has the new files.
func TestOwedModpackRestartAfterAStopOrStartDuringTheWarning(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		during func(*owedRestartFixture, *storage.ScheduledTask) map[string]any
		want   string
		asked  []string
		owed   bool
	}{
		"stopped": {func(*owedRestartFixture, *storage.ScheduledTask) map[string]any {
			return map[string]any{"status": storage.StatusStopped}
		}, "not made, because the server was stopped or started meanwhile", []string{}, true},
		"started": {func(_ *owedRestartFixture, task *storage.ScheduledTask) map[string]any {
			return map[string]any{"last_started": task.RestartOwedSince.Add(time.Millisecond)}
		}, "not made, because the server was stopped or started meanwhile", []string{}, false},
		// The container is the one of the row as it is after the warning.
		"given another container": {func(f *owedRestartFixture, _ *storage.ScheduledTask) map[string]any {
			require.NoError(f.t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"container_id": "container"}))
			return nil
		}, "server restarted successfully", []string{"stop", "start"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{GracefulCountdownSeconds: 1})
			if name == "given another container" {
				require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"container_id": "replaced"}))
			}
			var once sync.Once
			f.sender.onSend = func() {
				once.Do(func() {
					if fields := tc.during(f, task); fields != nil {
						require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, fields))
					}
				})
			}
			execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Regexp(t, `\(no updates\)\nThe restart that was put off: `+tc.want+`$`, execution.Output)
			require.Equal(t, tc.asked, f.docker.asked())

			f.runs()
			f.sender.onSend = nil
			if tc.owed {
				f.restarted(task)
			} else {
				f.upToDate(task)
			}
		})
	}
}

// A server that has an enabled restart task is left to that task: the two never
// make two restarts, and the restart task is never refused because a modpack
// run holds the server for the owed restart.
func TestOwedModpackRestartAndARestartTaskInTheSameWindow(t *testing.T) {
	type result struct {
		status storage.ExecutionStatus
		output string
	}
	run := func(f *owedRestartFixture, task *storage.ScheduledTask) result {
		execution, _ := f.s.executeTask(context.Background(), task, "scheduled", 0, nil)
		return result{execution.Status, execution.Output + execution.Error}
	}
	completed := func(t *testing.T, got result) {
		t.Helper()
		require.Equal(t, storage.ExecutionStatusCompleted, got.status, got.output)
	}

	t.Run("the restart task is due later", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		restart := f.restartTask(nil)
		f.upToDate(task)
		got := run(f, restart)
		completed(t, got)
		require.Equal(t, "server restarted successfully", got.output)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
		f.runs()
		f.upToDate(task)
	})

	t.Run("both are due at the same time", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		restart := f.restartTask(func(task *storage.ScheduledTask) { now := time.Now(); task.NextRun = &now })
		results := make(chan result, 2)
		go func() { results <- run(f, restart) }()
		go func() { results <- run(f, task) }()
		completed(t, <-results)
		completed(t, <-results)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	})

	t.Run("the restart task is running", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		restart := f.restartTask(nil)
		var during result
		f.docker.onStop = func() { during = run(f, task) }
		got := run(f, restart)
		completed(t, got)
		completed(t, during)
		require.Regexp(t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)$`, during.output)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	})

	t.Run("the restart task has finished", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		completed(t, run(f, f.restartTask(nil)))
		f.runs()
		f.upToDate(task)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	})

	t.Run("the restart task has failed", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		restart := f.restartTask(nil)
		f.docker.failStop = true
		got := run(f, restart)
		require.Equal(t, storage.ExecutionStatusFailed, got.status, got.output)
		f.upToDate(task)
		f.docker.failStop = false
		completed(t, run(f, restart))
		require.Equal(t, []string{"stop", "stop", "start"}, f.docker.asked())
	})
}

func TestOwedModpackRestartIsLeftToAnEnabledRestartTaskOfAnyKind(t *testing.T) {
	parent := "a-parent-task"
	ran := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		other func(*storage.ScheduledTask)
		made  bool
	}{
		"on a schedule":       {func(*storage.ScheduledTask) {}, false},
		"started by an event": {func(task *storage.ScheduledTask) { task.Schedule, task.NextRun = storage.ScheduleTypeEvent, nil }, false},
		"a step of a chain":   {func(task *storage.ScheduledTask) { task.ParentTaskID, task.NextRun = &parent, nil }, false},
		"once, still to run":  {func(task *storage.ScheduledTask) { task.Schedule = storage.ScheduleTypeOnce }, false},
		"once, set to run again": {func(task *storage.ScheduledTask) {
			task.Schedule, task.LastRun = storage.ScheduleTypeOnce, &ran
		}, false},
		"once, with no time of a run": {func(task *storage.ScheduledTask) {
			task.Schedule, task.NextRun = storage.ScheduleTypeOnce, nil
		}, false},
		// It may be running now: a run is recorded when it begins.
		"once, and it ran since the copy": {func(task *storage.ScheduledTask) {
			now := time.Now()
			task.Schedule, task.NextRun, task.LastRun = storage.ScheduleTypeOnce, nil, &now
		}, false},
		"by an event, and it ran before the copy": {func(task *storage.ScheduledTask) {
			task.Schedule, task.NextRun, task.LastRun = storage.ScheduleTypeEvent, nil, &ran
		}, false},
		"once, and it ran before the copy": {func(task *storage.ScheduledTask) {
			task.Schedule, task.NextRun, task.LastRun = storage.ScheduleTypeOnce, nil, &ran
		}, true},
		"disabled":               {func(task *storage.ScheduledTask) { task.Status = storage.TaskStatusDisabled }, true},
		"a task of another kind": {func(task *storage.ScheduledTask) { task.TaskType = storage.TaskTypeBackup }, true},
		"no other task":          {nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
			if tc.other != nil {
				f.restartTask(tc.other)
			}
			if tc.made {
				f.restarted(task)
			} else {
				f.upToDate(task)
			}
		})
	}
}

// Each of these leaves the server as it is, as before the change.
func TestOwedModpackRestartIsNotMade(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		cfg   ModpackUpdateTaskConfig
		state func(*owedRestartFixture, *storage.ScheduledTask)
	}{
		"for a task whose row has no time of a put-off restart": {state: func(f *owedRestartFixture, task *storage.ScheduledTask) {
			require.NoError(f.t, f.store.DB().Model(&storage.ScheduledTask{}).Where("id = ?", task.ID).Update("restart_owed_since", nil).Error)
		}},
		"for a server that is stopped": {state: func(f *owedRestartFixture, _ *storage.ScheduledTask) {
			require.NoError(f.t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"status": storage.StatusStopped}))
		}},
		"for a server that has started since": {state: func(f *owedRestartFixture, task *storage.ScheduledTask) {
			require.NotNil(f.t, task.RestartOwedSince)
			require.NoError(f.t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"last_started": task.RestartOwedSince.Add(time.Millisecond)}))
		}},
		"while a run of another task has copied and has not ended": {state: func(f *owedRestartFixture, _ *storage.ScheduledTask) {
			// The map has no fixed order: the mark has to count wherever it comes.
			f.s.copyRestarts.Store("another-task", f.server.ID)
			for i := range 500 {
				f.s.copyRestarts.Store(fmt.Sprint("a-task-of-another-server-", i), "another-server")
			}
		}},
		"by a task that now stages":             {cfg: ModpackUpdateTaskConfig{StageIntoBatch: true}},
		"by a task that now restarts at a copy": {cfg: ModpackUpdateTaskConfig{RestartImmediately: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), tc.cfg)
			if tc.state != nil {
				tc.state(f, task)
			}
			f.upToDate(f.reload(task))
		})
	}

	t.Run("by a task without a maintenance window", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.owing("git-modpack-window")
		f.upToDate(f.configure(task, ModpackUpdateTaskConfig{}))
		require.False(t, f.logged("Invalid maintenance window"))
	})
}

// A run can last long before it finds nothing new. The restart goes by the
// server's row as it is then, not as it was when the run began.
func TestOwedModpackRestartGoesByTheServersRowAsItIsNow(t *testing.T) {
	for name, cfg := range map[string]ModpackUpdateTaskConfig{
		"without a warning": {},
		"with a warning":    {GracefulCountdownSeconds: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), cfg)
			loaded, err := f.store.GetServer(context.Background(), f.server.ID)
			require.NoError(t, err)
			loaded.ContainerID, loaded.Status = "replaced-since", storage.StatusStopped

			out, err := f.s.executeModpackUpdateTask(context.Background(), loaded, task)
			require.NoError(t, err)
			require.Regexp(t, `\(no updates\)\nThe restart that was put off: server restarted successfully$`, out)
			require.Equal(t, []string{"stop", "start"}, f.docker.asked())
			require.Len(t, f.sender.said, 2*cfg.GracefulCountdownSeconds)
		})
	}
}

// A server whose row holds no start time has not started since the copy. A
// start time that equals the time of the put-off restart does not show which
// came first, and the restart is made.
func TestOwedModpackRestartIsMadeForAServerWithNoLaterStart(t *testing.T) {
	for name, started := range map[string]func(*storage.ScheduledTask) any{
		"no start time":                func(*storage.ScheduledTask) any { return nil },
		"a start at that very instant": func(task *storage.ScheduledTask) any { return *task.RestartOwedSince },
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
			require.NotNil(t, task.RestartOwedSince)
			require.NoError(t, f.store.UpdateServerFields(context.Background(), f.server.ID, map[string]any{"last_started": started(task)}))
			f.restarted(task)
		})
	}
}

// duringTheStop starts a run of the task once, when the server is being
// stopped, and returns where its record arrives. The remote gets a new commit
// first when version is set.
func (f *owedRestartFixture) duringTheStop(task *storage.ScheduledTask, version string) <-chan *storage.TaskExecution {
	done := make(chan *storage.TaskExecution, 1)
	var once sync.Once
	f.docker.onStop = func() {
		once.Do(func() {
			if version != "" {
				f.push(version)
			}
			go func() {
				execution, _ := f.s.executeTask(context.Background(), task, "scheduled", 0, nil)
				done <- execution
			}()
		})
	}
	return done
}

// Two tasks of a server may each have put a restart off. One restart serves
// both: the second waits for its turn on the clone, and then finds the server
// started since.
func TestTwoModpackTasksThatOweARestartMakeOne(t *testing.T) {
	f := newOwedRestartFixture(t)
	first := f.inWindow(f.owing("git-modpack-first"), ModpackUpdateTaskConfig{})
	f.push(`{"version": "1.1.0"}`)
	second := f.inWindow(f.owing("git-modpack-second"), ModpackUpdateTaskConfig{})
	during := f.duringTheStop(second, "")
	f.restarted(first)
	f.runs()
	execution := <-during
	require.Equal(t, storage.ExecutionStatusCompleted, execution.Status, execution.Error)
	require.Regexp(t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)$`, execution.Output)
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
}

// A copy by another task of the server waits for the restart to end. It is not
// refused because the restart holds the server.
func TestModpackCopyWaitsForAnOwedRestartOfAnotherTask(t *testing.T) {
	f := newOwedRestartFixture(t)
	owing := f.inWindow(f.owing("git-modpack-owing"), ModpackUpdateTaskConfig{})
	copying := f.configure(f.task("git-modpack-copying"), ModpackUpdateTaskConfig{})
	during := f.duringTheStop(copying, `{"version": "1.1.0"}`)
	f.restarted(owing)
	execution := <-during
	require.Equal(t, storage.ExecutionStatusCompleted, execution.Status, execution.Error)
	require.Contains(t, execution.Output, "server restart deferred to scheduled maintenance")
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
}

// A run that has copied a pack inside its window restarts the server itself.
// A run of another task that owes a restart leaves the server to it: the two
// would make two restarts, or the first would find the server held.
func TestOwedModpackRestartIsLeftToARunThatCopied(t *testing.T) {
	f := newOwedRestartFixture(t)
	owing := f.inWindow(f.owing("git-modpack-owing"), ModpackUpdateTaskConfig{})
	copying := f.inWindow(f.task("git-modpack-copying"), ModpackUpdateTaskConfig{GracefulCountdownSeconds: 1})
	f.push(`{"version": "1.1.0"}`)
	var once sync.Once
	var during *storage.TaskExecution
	f.sender.onSend = func() {
		once.Do(func() { during, _ = f.s.executeTask(context.Background(), owing, "scheduled", 0, nil) })
	}
	execution := f.run(copying, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, execution.Output, "server restarted successfully")
	require.Equal(t, storage.ExecutionStatusCompleted, during.Status, during.Error)
	require.Regexp(t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)$`, during.Output)
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())

	// The copying run has ended and the server has started since.
	f.runs()
	f.upToDate(owing)
	_, held := f.s.copyRestarts.Load(copying.ID)
	require.False(t, held)
}

// A server that something else holds is not restarted, and the run is not a
// failed one: the restart stays owed and the next run in the window makes it.
func TestOwedModpackRestartThatIsRefusedStaysOwed(t *testing.T) {
	t.Run("another lifecycle operation holds the server", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		held, err := docker.TryBeginServerTransition(f.server.ID)
		require.NoError(t, err)
		execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
		held.Release()
		require.Regexp(t, `\(no updates\)\nThe restart that was put off stays owed: server transition already in progress$`, execution.Output)
		require.Empty(t, f.docker.asked())
		f.restarted(task)
	})

	t.Run("a journaled operation owns the server", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		op, _, err := f.store.BeginServerOperation(context.Background(), f.server.ID, "node", "container", "request", "restore", "digest")
		require.NoError(t, err)
		execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
		require.Regexp(t, `\(no updates\)\nThe restart that was put off stays owed: refused while another operation owns the server: `, execution.Output)
		require.Empty(t, f.docker.asked())
		require.NoError(t, f.store.AdvanceServerOperation(context.Background(), op.ID, op.Phase, storage.ServerOperationComplete, ""))
		f.restarted(task)
	})
}

// A restart that fails makes the run a failed one. What the next run in the
// window does follows from the server's row, which holds no start since the copy.
func TestOwedModpackRestartThatFails(t *testing.T) {
	failed := func(f *owedRestartFixture, task *storage.ScheduledTask, text string, asked ...string) {
		f.t.Helper()
		execution := f.run(task, storage.ExecutionStatusFailed, []string{})
		require.Contains(f.t, execution.Output, "Modpack is up to date")
		require.Contains(f.t, execution.Error, "the restart that an earlier run put off: "+text)
		require.Equal(f.t, asked, f.docker.asked())
		server, err := f.store.GetServer(context.Background(), f.server.ID)
		require.NoError(f.t, err)
		require.Equal(f.t, storage.StatusRunning, server.Status)
		require.True(f.t, server.LastStarted.Before(*task.RestartOwedSince))
	}

	t.Run("the server is not stopped", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		f.docker.failStop = true
		failed(f, task, "failed to stop", "stop")
		f.docker.failStop = false
		f.restarted(task)
	})

	t.Run("the server is stopped and not started", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		f.docker.failStart = true
		failed(f, task, "failed to start", "stop", "start")
		f.docker.failStart = false
		f.restarted(task)
	})
}

// A container that is gone is not a failed restart: the server is marked as
// stopped, as a restart task marks it, and nothing is owed to a stopped server.
func TestOwedModpackRestartOfAServerWhoseContainerIsGone(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
	f.docker.gone = true
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Regexp(t, `\(no updates\)\nThe restart that was put off: container not found, marked as stopped$`, execution.Output)
	require.Equal(t, []string{"stop"}, f.docker.asked())
	f.docker.gone = false
	f.upToDate(task)
}

// A row that cannot be read is not a row that says the restart is owed: the run
// makes no restart, and the next run in the window reads again.
func TestOwedModpackRestartWhenARowCannotBeRead(t *testing.T) {
	for _, table := range []string{"servers", "scheduled_tasks"} {
		t.Run(table, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
			server, err := f.store.GetServer(context.Background(), f.server.ID)
			require.NoError(t, err)
			on, off := f.failRows(false, table)
			fetch := fetchFn
			fetchFn = func(ctx context.Context, dir, branch string) ([]byte, error) {
				defer on()
				return fetch(ctx, dir, branch)
			}
			out, err := f.s.executeModpackUpdateTask(context.Background(), server, task)
			off()
			fetchFn = fetch
			require.NoError(t, err)
			require.Regexp(t, `^Modpack is up to date at commit [0-9a-f]{8} \(no updates\)$`, out)
			require.Empty(t, f.docker.asked())
			f.restarted(task)
		})
	}
}

// A copy whose put-off restart cannot be recorded is still a finished copy. No
// later run makes the restart, as before the change.
func TestModpackCopyWhosePutOffRestartIsNotRecorded(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.configure(f.task("git-modpack-window"), ModpackUpdateTaskConfig{MaintenanceWindowCron: dailyAt(time.Now().Add(4 * time.Hour))})
	on, off := f.failRows(true, "scheduled_tasks")
	on()
	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	off()
	require.Contains(t, execution.Output, "server restart deferred to scheduled maintenance")
	require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
	task = f.reload(task)
	require.Nil(t, task.RestartOwedSince)
	f.upToDate(f.inWindow(task, ModpackUpdateTaskConfig{}))
}
