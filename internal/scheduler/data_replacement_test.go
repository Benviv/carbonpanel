// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/operation"
)

type countingSender struct{ sent int }

func (c *countingSender) SendCommand(context.Context, string, string) (string, error) {
	c.sent++
	return "ok", nil
}

func dataReplacementFixture(t *testing.T, kind storage.TaskType, taskConfig string) (*Scheduler, *storage.Store, *storage.ScheduledTask, *countingSender) {
	t.Helper()
	ctx := context.Background()
	s, store := newTriggerTestScheduler(t)
	sender := &countingSender{}
	s.sender = sender
	s.appConfig = &config.Config{Storage: config.StorageConfig{BackupDir: t.TempDir()}}
	server := &storage.Server{ID: "srv-" + t.Name(), Name: "server", Status: storage.StatusRunning, ContainerID: "container-1", DataPath: t.TempDir()}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatalf("create server: %v", err)
	}
	due := time.Now().Add(-time.Second)
	task := &storage.ScheduledTask{
		ID: "task-" + t.Name(), ServerID: server.ID, Name: "task", TaskType: kind, Config: taskConfig,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce, NextRun: &due,
	}
	if err := store.CreateScheduledTask(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return s, store, task, sender
}

func onlyExecution(t *testing.T, store *storage.Store, taskID string) *storage.TaskExecution {
	t.Helper()
	executions, err := store.ListTaskExecutions(context.Background(), taskID, 10)
	if err != nil || len(executions) != 1 {
		t.Fatalf("executions = %d, %v; want 1", len(executions), err)
	}
	return executions[0]
}

// replaceData puts the server where a restore replaces its data.
func replaceData(t *testing.T, serverID string) (end func()) {
	t.Helper()
	transition, err := docker.TryBeginServerTransition(serverID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transition.Release)
	end, err = operation.BeginDataReplacement(serverID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(end)
	return end
}

// TestTaskKindsWhileDataIsReplaced runs one due task of each kind while the
// server's data is replaced. The failure shows how far each one got.
func TestTaskKindsWhileDataIsReplaced(t *testing.T) {
	refused := operation.ErrDataBeingReplaced.Error()
	const transition = "server transition already in progress"
	for _, tc := range []struct {
		kind    storage.TaskType
		config  string
		failure string
	}{
		{storage.TaskTypeCommand, `{"command":"say hi"}`, refused},
		{storage.TaskTypeScript, `{"script_path":"/x"}`, refused},
		{storage.TaskTypeChunkyPregen, `{}`, refused},
		{storage.TaskTypeModpackUpdate, `{"git_url":"https://example.invalid/pack.git"}`, refused},
		{storage.TaskTypeStart, "", transition},
		{storage.TaskTypeStop, "", transition},
		{storage.TaskTypeRestart, "", transition},
		{storage.TaskTypeBackup, "", transition},
		// A webhook goes ahead. The rule against loopback receivers stops it.
		{storage.TaskTypeWebhook, `{"url":"http://127.0.0.1:1"}`, "webhook egress policy"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			s, store, task, sender := dataReplacementFixture(t, tc.kind, tc.config)
			replaceData(t, task.ServerID)
			s.checkAndRunDueTasks()
			s.wg.Wait()
			got := onlyExecution(t, store, task.ID)
			if got.Status != storage.ExecutionStatusFailed || !strings.Contains(got.Error, tc.failure) {
				t.Fatalf("execution = %s (%s); want failed: %s", got.Status, got.Error, tc.failure)
			}
			if sender.sent != 0 {
				t.Fatalf("commands sent = %d; want none", sender.sent)
			}
		})
	}
}

// TestRefusedAttemptIsRetried refuses the first attempt, and lets the retry
// after it do the work.
func TestRefusedAttemptIsRetried(t *testing.T) {
	s, store, task, sender := dataReplacementFixture(t, storage.TaskTypeChunkyPregen, `{}`)
	requireNoErr(t, store.DB().Model(task).Updates(map[string]any{"retry_count": 9, "retry_delay": 1}).Error)
	end := replaceData(t, task.ServerID)
	s.checkAndRunDueTasks()
	refused := operation.ErrDataBeingReplaced.Error()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(strings.Join(s.log.GetRecentLogs(), "\n"), refused); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first attempt was not refused")
		}
	}
	end()
	s.wg.Wait()
	got := onlyExecution(t, store, task.ID)
	if got.Status != storage.ExecutionStatusCompleted || got.RetryNum == 0 || sender.sent == 0 {
		t.Fatalf("execution = %s (%s), retry %d, commands sent %d; want it done by a retry", got.Status, got.Error, got.RetryNum, sender.sent)
	}
}

// replacingSender tries to replace the data while a command is being sent, and
// then panics if told to.
type replacingSender struct {
	err    error
	panics bool
}

func (r *replacingSender) SendCommand(_ context.Context, serverID, _ string) (string, error) {
	end, err := operation.BeginDataReplacement(serverID)
	if err == nil {
		end()
	}
	r.err = err
	if r.panics {
		panic("send")
	}
	return "ok", nil
}

// TestAttemptIsRegisteredWhileItWorks: a restore may not replace the data under
// an attempt, and may do so afterwards, also if the attempt panicked.
func TestAttemptIsRegisteredWhileItWorks(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(fmt.Sprintf("panic %v", panics), func(t *testing.T) {
			s, _, task, _ := dataReplacementFixture(t, storage.TaskTypeCommand, `{"command":"say hi"}`)
			sender := &replacingSender{panics: panics}
			s.sender = sender
			func() {
				defer func() {
					if got := recover(); (got != nil) != panics {
						t.Fatalf("panic = %v; want one: %v", got, panics)
					}
				}()
				_, _ = s.TriggerTask(context.Background(), task.ID)
			}()
			if !errors.Is(sender.err, operation.ErrDataInUse) {
				t.Fatalf("replacing the data under a command: %v; want it refused", sender.err)
			}
			end, err := operation.BeginDataReplacement(task.ServerID)
			if err != nil {
				t.Fatalf("after the attempt: %v", err)
			}
			end()
		})
	}
}

// TestRefusalIsNotRecordedAsATimeout lets the task's timeout end while a refused
// attempt waits for its retry.
func TestRefusalIsNotRecordedAsATimeout(t *testing.T) {
	s, store, task, _ := dataReplacementFixture(t, storage.TaskTypeScript, `{"script_path":"/x"}`)
	requireNoErr(t, store.DB().Model(task).Updates(map[string]any{"timeout": 1, "retry_count": 1, "retry_delay": 60}).Error)
	replaceData(t, task.ServerID)
	s.checkAndRunDueTasks()
	s.wg.Wait()
	got := onlyExecution(t, store, task.ID)
	if got.Status != storage.ExecutionStatusFailed || got.Error != operation.ErrDataBeingReplaced.Error() {
		t.Fatalf("execution = %s (%s); want failed because of the restore", got.Status, got.Error)
	}
}

// TestRefusedCommandIsNotCalledDelivered: the note that a command may have been
// delivered already is wrong for one that was refused.
func TestRefusedCommandIsNotCalledDelivered(t *testing.T) {
	s, store, task, _ := dataReplacementFixture(t, storage.TaskTypeCommand, `{"command":"say hi"}`)
	if err := store.DB().Model(task).Update("retry_count", 2).Error; err != nil {
		t.Fatal(err)
	}
	replaceData(t, task.ServerID)
	s.checkAndRunDueTasks()
	s.wg.Wait()
	if got := onlyExecution(t, store, task.ID); got.Error != operation.ErrDataBeingReplaced.Error() || got.Output != "" || got.RetryNum != 0 {
		t.Fatalf("execution = %q, output %q, retry %d; want the refusal alone", got.Error, got.Output, got.RetryNum)
	}
}
