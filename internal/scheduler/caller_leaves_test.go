// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"gorm.io/gorm"
)

// leavingSender ends the caller's context while a command is being sent. The
// command then fails with the context, or succeeds if delivered is set.
type leavingSender struct {
	leave     context.CancelFunc
	delivered bool
	sent      int
}

func (l *leavingSender) SendCommand(ctx context.Context, _, _ string) (string, error) {
	l.sent++
	l.leave()
	if l.delivered {
		return "ok", nil
	}
	return "", ctx.Err()
}

// TestManualRunIsRecordedAfterItsCallerLeaves triggers a command whose caller
// leaves while it is being sent.
func TestManualRunIsRecordedAfterItsCallerLeaves(t *testing.T) {
	const stopped = "chain stopped at child-1; remaining steps were not run"
	for _, tc := range []struct {
		name      string
		delivered bool
		children  bool
		goOn      bool // the parent continues on failure
		status    storage.ExecutionStatus
		output    string
	}{
		{name: "command fails", status: storage.ExecutionStatusCancelled},
		{name: "command fails, no steps to go on with", goOn: true, status: storage.ExecutionStatusCancelled},
		{name: "command fails, steps to go on with", goOn: true, children: true, status: storage.ExecutionStatusCancelled, output: stopped},
		{name: "command is sent", delivered: true, status: storage.ExecutionStatusCompleted, output: "ok"},
		{name: "command is sent, steps follow", delivered: true, children: true, status: storage.ExecutionStatusCompleted, output: "ok\n" + stopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, store := newTriggerTestScheduler(t)
			if err := store.CreateServer(ctx, &storage.Server{ID: "srv", Name: "server", Status: storage.StatusRunning, ContainerID: "container-1"}); err != nil {
				t.Fatal(err)
			}
			create := func(id string, parent *string) {
				t.Helper()
				if err := store.CreateScheduledTask(ctx, &storage.ScheduledTask{
					ID: id, Name: id, ServerID: "srv", ParentTaskID: parent, TaskType: storage.TaskTypeCommand, Config: `{"command":"say hi"}`,
					Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce, ContinueOnFailure: tc.goOn,
				}); err != nil {
					t.Fatal(err)
				}
			}
			create("parent", nil)
			if tc.children {
				parent := "parent"
				create("child-1", &parent)
				create("child-2", &parent)
			}
			callCtx, leave := context.WithCancel(ctx)
			defer leave()
			sender := &leavingSender{leave: leave, delivered: tc.delivered}
			s.sender = sender

			_, _ = s.TriggerTask(callCtx, "parent")
			runs, err := store.ListServerTaskExecutions(ctx, "srv", 10)
			if err != nil || len(runs) != 1 || sender.sent != 1 {
				t.Fatalf("runs = %d, %v, commands sent %d; want the parent's alone", len(runs), err, sender.sent)
			}
			if got := runs[0]; got.Status != tc.status || got.EndedAt == nil || got.Output != tc.output {
				t.Fatalf("run = %s, ended %v, output %q; want %s with output %q", got.Status, got.EndedAt, got.Output, tc.status, tc.output)
			}

			// What refuses a restore, and what refuses the next run.
			if running, err := store.HasRunningExecutionForServer(ctx, "srv"); err != nil || running {
				t.Fatalf("running = %v, %v; want nothing left running", running, err)
			}
			if _, err := s.TriggerTask(ctx, "parent"); err != nil || sender.sent < 2 {
				t.Fatalf("next run = %v, commands sent %d; want it to run", err, sender.sent)
			}
		})
	}
}

// leaveOn ends the caller's context when the store first reads or writes table.
func leaveOn(t *testing.T, store *storage.Store, table string, leave context.CancelFunc) {
	t.Helper()
	hook := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			leave()
		}
	}
	for _, err := range []error{
		store.DB().Callback().Query().After("gorm:query").Register("test:leave-after-read", hook),
		store.DB().Callback().Create().Before("*").Register("test:leave-before-write", hook),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestSkippedRunIsRecordedAfterItsCallerLeaves skips a run because its server is
// offline. The caller leaves when the server has been read.
func TestSkippedRunIsRecordedAfterItsCallerLeaves(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	s, store := newTriggerTestScheduler(t)
	requireNoErr(t, store.CreateServer(ctx, &storage.Server{ID: "srv", Name: "server", Status: storage.StatusStopped}))
	requireNoErr(t, store.CreateScheduledTask(ctx, &storage.ScheduledTask{
		ID: "task", Name: "task", ServerID: "srv", TaskType: storage.TaskTypeCommand, Config: `{"command":"say hi"}`,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce, RequireOnline: true,
	}))
	leaveOn(t, store, "servers", leave)
	_, _ = s.TriggerTask(ctx, "task")
	runs, err := store.ListServerTaskExecutions(context.Background(), "srv", 10)
	if ctx.Err() == nil || err != nil || len(runs) != 1 || runs[0].Status != storage.ExecutionStatusSkipped {
		t.Fatalf("caller = %v, runs = %+v, %v; want one skipped run", ctx.Err(), runs, err)
	}
}

// TestBackupIsListedAfterItsCallerLeaves finishes an archive. The caller leaves
// before the panel records it.
func TestBackupIsListedAfterItsCallerLeaves(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	leaveOn(t, s.store, "backup_records", leave)
	if _, err := s.executeBackupTask(ctx, server, &storage.ScheduledTask{Name: "backup"}); err != nil {
		t.Fatal(err)
	}
	var recorded int64
	requireNoErr(t, s.store.DB().Model(&storage.BackupRecord{}).Count(&recorded).Error)
	if ctx.Err() == nil || recorded != 1 {
		t.Fatalf("caller = %v, backup records = %d; want 1", ctx.Err(), recorded)
	}
}

// TestRecordContext: a record outlives the caller, for a short time. A run
// without a caller gets no limit.
func TestRecordContext(t *testing.T) {
	caller, leave := context.WithCancel(context.Background())
	leave()
	ctx, done := recordContext(caller)
	defer done()
	if deadline, limited := ctx.Deadline(); ctx.Err() != nil || !limited || time.Until(deadline) > 5*time.Second {
		t.Fatalf("after the caller left: %v, deadline %v (%v); want up to 5 seconds", ctx.Err(), deadline, limited)
	}
	ctx, done = recordContext(context.Background())
	defer done()
	if _, limited := ctx.Deadline(); limited {
		t.Fatal("a run without a caller has a limit")
	}
}
