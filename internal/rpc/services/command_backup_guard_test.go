// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// guardRecorder records console commands and can hold one dispatch open so a
// test can race a backup against an admitted operator command.
type guardRecorder struct {
	mu        sync.Mutex
	commands  []string
	flushed   chan struct{}
	flushOnce sync.Once
	started   chan struct{}
	release   chan struct{}
	blockOnce sync.Once
	failOn    string
}

func (r *guardRecorder) ExecCommand(ctx context.Context, _ string, command string) (string, error) {
	r.mu.Lock()
	r.commands = append(r.commands, command)
	r.mu.Unlock()

	if r.flushed != nil && command == "save-all flush" {
		r.flushOnce.Do(func() { close(r.flushed) })
	}
	if r.release != nil {
		r.blockOnce.Do(func() {
			if r.started != nil {
				close(r.started)
			}
		})
		select {
		case <-r.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if r.failOn != "" && strings.EqualFold(strings.TrimSpace(command), r.failOn) {
		return "", errors.New("sender unavailable")
	}
	return "ok", nil
}

func (r *guardRecorder) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.commands...)
}

// prepareGuardBackupServer gives the audit fixture a real data path and a
// disabled RCON config so the backup pipeline can run with a fake sender.
func prepareGuardBackupServer(t *testing.T, ctx context.Context, store *storage.Store) (*storage.Server, *config.Config) {
	t.Helper()
	server, err := store.GetServer(ctx, "srv-command")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	server.DataPath = filepath.Join(root, "data", "server")
	if err := os.MkdirAll(filepath.Join(server.DataPath, "world"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server.DataPath, "world", "level.dat"), []byte("disposable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if err := store.SaveServerConfig(ctx, &storage.ServerConfig{ID: server.ID, ServerID: server.ID, EnableRCON: &disabled}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Storage: config.StorageConfig{
		DataDir:   filepath.Join(root, "data"),
		BackupDir: filepath.Join(root, "backups"),
	}}
	return server, cfg
}

func newGuardBackupService(t *testing.T, svc *ServerService, store *storage.Store, cfg *config.Config) *BackupService {
	t.Helper()
	backups := NewBackupService(store, svc.docker, nil, config.S3Config{}, logger.New())
	backups.SetScheduler(scheduler.NewScheduler(store, svc.docker, svc.sender, cfg, nil, logger.New()))
	backups.SetEnforcer(mustEnforcer(t, store))
	return backups
}

// journalFixtureBackup stores an active backup journal row without running a
// backup. The store rejects a second active row for the same server.
func journalFixtureBackup(t *testing.T, ctx context.Context, store *storage.Store, serverID string) *storage.ServerOperation {
	t.Helper()
	op, _, err := store.BeginServerOperation(ctx, serverID, "local", "cont-audit", "guard-backup-"+serverID, "backup", "fixture-digest")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	return op
}

// TestCurrentManualBackupAndOperatorResume is the reproduced fixture as a
// regression test: the operator save-on that used to succeed while the backup
// journal owned the server is now refused, and the backup keeps its own
// save-on/verified-quiesced path.
func TestCurrentManualBackupAndOperatorResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "fixture-admin", Username: "operator", Roles: []string{"admin"}})
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	rec := &guardRecorder{flushed: make(chan struct{})}
	svc, store := newCommandAuditTestService(t, rec)
	svc.logStreamer = logger.NewLogStreamer(nil, logger.New(), 100)
	server, cfg := prepareGuardBackupServer(t, ctx, store)
	backups := newGuardBackupService(t, svc, store, cfg)

	type outcome struct {
		response *connect.Response[v1.CreateBackupResponse]
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		r, err := backups.CreateBackup(ctx, connect.NewRequest(&v1.CreateBackupRequest{ServerId: server.ID, BackupName: "fixture"}))
		done <- outcome{r, err}
	}()

	select {
	case <-rec.flushed:
	case out := <-done:
		t.Fatalf("no flush before backup finished: %v", out.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	var active storage.ServerOperation
	check(store.DB().Where("active_server = ?", server.ID).First(&active).Error)
	if active.Kind != "backup" {
		t.Fatalf("expected backup journal: %+v", active)
	}

	_, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: server.ID, Command: "save-on"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("save-on during backup = %v, want failed_precondition", err)
	}
	if !strings.Contains(err.Error(), active.ID) {
		t.Fatalf("refusal does not name backup %s: %v", active.ID, err)
	}
	if !strings.Contains(err.Error(), "world saves stay off") {
		t.Fatalf("refusal does not state the save state: %v", err)
	}
	if got := rec.sent(); !reflect.DeepEqual(got, []string{"save-off", "save-all flush"}) {
		t.Fatalf("refused command was dispatched: %v", got)
	}
	if rows := commandAuditRows(t, store); len(rows) != 0 {
		t.Fatalf("refused command wrote %d audit rows: %+v", len(rows), rows)
	}
	if logs := svc.logStreamer.GetLogs("cont-audit", 0); len(logs) != 0 {
		t.Fatalf("refused command added %d log entries: %+v", len(logs), logs)
	}
	if !errors.Is(store.AssertNoServerOperation(ctx, server.ID), storage.ErrServerOperationActive) {
		t.Fatal("refused command released the backup journal")
	}

	var out outcome
	select {
	case out = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check(out.err)
	if !out.response.Msg.GetSuccess() || !strings.Contains(out.response.Msg.GetMessage(), "consistency: verified quiesced") {
		t.Fatalf("unexpected backup outcome: %v", out.response.Msg)
	}
	check(store.AssertNoServerOperation(ctx, server.ID))
	if got := rec.sent(); !reflect.DeepEqual(got, []string{"save-off", "save-all flush", "save-on"}) {
		t.Fatalf("backup lost its own resume: %v", got)
	}
	if out.response.Msg.GetBackup().GetId() == "" {
		t.Fatal("no backup record")
	}

	// After completion the operator save-on is admitted and audited.
	res, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: server.ID, Command: "Save-On"}))
	check(err)
	if !res.Msg.GetSuccess() {
		t.Fatalf("save-on after backup: %v", res.Msg.GetError())
	}
	if got := rec.sent(); !reflect.DeepEqual(got, []string{"save-off", "save-all flush", "save-on", "Save-On"}) {
		t.Fatalf("unexpected command sequence after completion: %v", got)
	}
	rows := commandAuditRows(t, store)
	if len(rows) != 1 || rows[0].ActorID != "fixture-admin" {
		t.Fatalf("operator audit rows = %+v, want one fixture-admin row", rows)
	}
}

// TestSaveOnHeldBeforeBackupStartsRefusesBackup is the inverse race: a save-on
// admitted before the journal exists holds the lifecycle transition across
// dispatch, so the backup refuses with ErrTransitionInFlight instead of
// archiving against resumed saves.
func TestSaveOnHeldBeforeBackupStartsRefusesBackup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "fixture-admin", Username: "operator", Roles: []string{"admin"}})

	rec := &guardRecorder{started: make(chan struct{}), release: make(chan struct{})}
	svc, store := newCommandAuditTestService(t, rec)
	server, cfg := prepareGuardBackupServer(t, ctx, store)
	backups := newGuardBackupService(t, svc, store, cfg)

	if err := store.AssertNoServerOperation(ctx, server.ID); err != nil {
		t.Fatalf("journal existed before the race: %v", err)
	}

	type outcome struct {
		response *connect.Response[v1.SendCommandResponse]
		err      error
	}
	commandDone := make(chan outcome, 1)
	go func() {
		r, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: server.ID, Command: "Save-On"}))
		commandDone <- outcome{r, err}
	}()

	select {
	case <-rec.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := docker.TryBeginServerTransition(server.ID); !errors.Is(err, docker.ErrTransitionInFlight) {
		t.Fatalf("save-on dispatch did not hold the transition: %v", err)
	}

	backupDone := make(chan error, 1)
	go func() {
		_, err := backups.CreateBackup(ctx, connect.NewRequest(&v1.CreateBackupRequest{ServerId: server.ID, BackupName: "race"}))
		backupDone <- err
	}()
	select {
	case err := <-backupDone:
		if !errors.Is(err, docker.ErrTransitionInFlight) {
			t.Fatalf("backup error = %v, want ErrTransitionInFlight", err)
		}
	case <-ctx.Done():
		t.Fatal("backup did not refuse while save-on held the transition")
	}
	if err := store.AssertNoServerOperation(ctx, server.ID); err != nil {
		t.Fatalf("backup wrote a journal row despite the race: %v", err)
	}

	close(rec.release)
	select {
	case out := <-commandDone:
		if out.err != nil {
			t.Fatalf("admitted save-on failed: %v", out.err)
		}
		if !out.response.Msg.GetSuccess() {
			t.Fatalf("admitted save-on response: %v", out.response.Msg.GetError())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := store.AssertNoServerOperation(ctx, server.ID); err != nil {
		t.Fatalf("save-on left a journal row: %v", err)
	}
}

// TestSaveOnVariantsRefusedWhileBackupJournalActive covers normalization and
// proves a refused command writes no audit row, no log entry and no dispatch.
func TestSaveOnVariantsRefusedWhileBackupJournalActive(t *testing.T) {
	for _, command := range []string{"save-on", "Save-On", "  save on  ", "SAVE\tON"} {
		t.Run(command, func(t *testing.T) {
			ctx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "operator-1", Username: "operator"})
			rec := &guardRecorder{}
			svc, store := newCommandAuditTestService(t, rec)
			svc.logStreamer = logger.NewLogStreamer(nil, logger.New(), 100)
			backup := journalFixtureBackup(t, ctx, store, "srv-command")

			_, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: "srv-command", Command: command}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("%q = %v, want failed_precondition", command, err)
			}
			if !strings.Contains(err.Error(), backup.ID) {
				t.Fatalf("refusal does not name backup %s: %v", backup.ID, err)
			}
			if got := rec.sent(); len(got) != 0 {
				t.Fatalf("refused %q was dispatched: %v", command, got)
			}
			if rows := commandAuditRows(t, store); len(rows) != 0 {
				t.Fatalf("refused %q wrote %d audit rows", command, len(rows))
			}
			if logs := svc.logStreamer.GetLogs("cont-audit", 0); len(logs) != 0 {
				t.Fatalf("refused %q added %d log entries", command, len(logs))
			}
		})
	}
}

// TestOtherCommandsWorkWhileBackupJournalOwnsServer keeps list, say and
// save-all usable: only saves-enabling commands take the guard.
func TestOtherCommandsWorkWhileBackupJournalOwnsServer(t *testing.T) {
	ctx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "operator-2", Username: "operator"})
	rec := &guardRecorder{}
	svc, store := newCommandAuditTestService(t, rec)
	journalFixtureBackup(t, ctx, store, "srv-command")

	for _, command := range []string{"list", "say hello", "save-all"} {
		res, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: "srv-command", Command: command}))
		if err != nil {
			t.Fatalf("%q during backup: %v", command, err)
		}
		if !res.Msg.GetSuccess() {
			t.Fatalf("%q during backup: %v", command, res.Msg.GetError())
		}
	}
	if got := rec.sent(); !reflect.DeepEqual(got, []string{"list", "say hello", "save-all"}) {
		t.Fatalf("commands dispatched during backup = %v", got)
	}
	if rows := commandAuditRows(t, store); len(rows) != 3 {
		t.Fatalf("audit rows = %d, want three for the admitted commands", len(rows))
	}
}

// TestFailedSaveOnDispatchReleasesTransition proves a failed send releases the
// lifecycle claim and leaves no journal row (the existing failure audit stays).
func TestFailedSaveOnDispatchReleasesTransition(t *testing.T) {
	ctx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "operator-3", Username: "operator"})
	rec := &guardRecorder{failOn: "save-on"}
	svc, store := newCommandAuditTestService(t, rec)

	res, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: "srv-command", Command: "save-on"}))
	if err != nil {
		t.Fatalf("SendCommand returned transport error %v, want a soft failure", err)
	}
	if res.Msg.GetSuccess() {
		t.Fatal("failed dispatch reported success")
	}
	transition, err := docker.TryBeginServerTransition("srv-command")
	if err != nil {
		t.Fatalf("failed dispatch leaked the transition: %v", err)
	}
	transition.Release()
	if err := store.AssertNoServerOperation(ctx, "srv-command"); err != nil {
		t.Fatalf("failed dispatch stored a journal row: %v", err)
	}
	if rows := commandAuditRows(t, store); len(rows) != 1 {
		t.Fatalf("failed dispatch audit rows = %d, want the existing one", len(rows))
	}
}

// TestBackupRefusesWhileOperatorTransitionHeld covers a non-backup lifecycle
// holder: the saves command is refused without a backup name.
func TestSaveOnRefusedWhileAnotherLifecycleOperationRuns(t *testing.T) {
	ctx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "operator-4", Username: "operator"})
	rec := &guardRecorder{}
	svc, _ := newCommandAuditTestService(t, rec)

	held, err := docker.TryBeginServerTransition("srv-command")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	_, err = svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: "srv-command", Command: "save-on"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("save-on with a held transition = %v, want failed_precondition", err)
	}
	if !strings.Contains(err.Error(), "another lifecycle operation is in progress") {
		t.Fatalf("refusal does not name the lifecycle holder: %v", err)
	}
	if got := rec.sent(); len(got) != 0 {
		t.Fatalf("refused save-on was dispatched: %v", got)
	}

	// Other commands never claim the lifecycle transition, so they still run
	// while an unrelated operation holds it.
	res, err := svc.SendCommand(ctx, connect.NewRequest(&v1.SendCommandRequest{Id: "srv-command", Command: "save-all"}))
	if err != nil {
		t.Fatalf("save-all while a transition is held: %v", err)
	}
	if !res.Msg.GetSuccess() {
		t.Fatalf("save-all while a transition is held: %v", res.Msg.GetError())
	}
	if got := rec.sent(); !reflect.DeepEqual(got, []string{"save-all"}) {
		t.Fatalf("unexpected commands after the refusal: %v", got)
	}
}
