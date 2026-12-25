// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
)

// A scheduled command task is unattended, so a schedule that turns world saves
// back on must not reach the server while a backup owns it (OSS-358).
func TestCommandTaskSaveOnRefusedWhileBackupOwnsServer(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	ctx := context.Background()
	requireNoErr(t, s.store.CreateServer(ctx, server))
	op, _, err := s.store.BeginServerOperation(ctx, server.ID, "local", "cont", "sched-guard", "backup", "digest")
	requireNoErr(t, err)

	task := &storage.ScheduledTask{Name: "resume saves", Config: `{"command":"save-on"}`}
	out, err := s.executeCommandTask(ctx, server, task)
	if err == nil {
		t.Fatal("save-on command task ran while a backup owned the server")
	}
	if !strings.Contains(err.Error(), op.ID) || !strings.Contains(err.Error(), "world saves stay off") {
		t.Fatalf("refusal = %v, want it to name backup %s and the save state", err, op.ID)
	}
	if out != "" {
		t.Fatalf("refused task reported output %q", out)
	}
	if sender.sent("save-on") {
		t.Fatal("refused save-on was still dispatched")
	}
	// The refusal must not keep the transition, or the next save-on would
	// report a phantom operation in flight.
	tr, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		t.Fatalf("refusal kept the transition: %v", err)
	}
	tr.Release()
}

// The guard follows `execute ... run`, so a nested save-on is refused too.
func TestCommandTaskNestedSaveOnRefusedWhileBackupOwnsServer(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	ctx := context.Background()
	requireNoErr(t, s.store.CreateServer(ctx, server))
	_, _, err := s.store.BeginServerOperation(ctx, server.ID, "local", "cont", "sched-guard", "backup", "digest")
	requireNoErr(t, err)

	task := &storage.ScheduledTask{Name: "nested", Config: `{"command":"execute as @a run save-on"}`}
	if _, err := s.executeCommandTask(ctx, server, task); err == nil {
		t.Fatal("nested save-on command task ran while a backup owned the server")
	}
	if sender.sent("execute as @a run save-on") {
		t.Fatal("refused nested save-on was still dispatched")
	}
}

// Ordinary command tasks are unchanged: a backup does not block them, because
// only the save-enabling path can corrupt the backup's world state.
func TestCommandTaskOrdinaryCommandRunsWhileBackupOwnsServer(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	ctx := context.Background()
	requireNoErr(t, s.store.CreateServer(ctx, server))
	_, _, err := s.store.BeginServerOperation(ctx, server.ID, "local", "cont", "sched-guard", "backup", "digest")
	requireNoErr(t, err)

	task := &storage.ScheduledTask{Name: "list", Config: `{"command":"list"}`}
	out, err := s.executeCommandTask(ctx, server, task)
	requireNoErr(t, err)
	if out != "ok" {
		t.Fatalf("output = %q, want the sender's reply", out)
	}
	if !sender.sent("list") {
		t.Fatal("ordinary command was not dispatched")
	}
}
