// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

// TestRestoreRefusedWhileOpenBatchExists pins the staged-batch gate: a restore
// may not swap data while the owning server has reviewed config, content or
// runtime work that the swap would invalidate.
func TestRestoreRefusedWhileOpenBatchExists(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)

	if _, err := store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, ""); err != nil {
		t.Fatalf("stage config: %v", err)
	}
	restoreBackupRecord(t, store, ctx, "b-open-batch", serverID, "motd=Restored\n")

	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-open-batch"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("restore code = %v, err = %v; want CodeFailedPrecondition", connect.CodeOf(err), err)
	}
	if !errors.Is(err, ErrRestoreBlockedByOpenBatch) {
		t.Fatalf("restore error = %v; want ErrRestoreBlockedByOpenBatch", err)
	}
	if _, statErr := os.Stat(filepath.Join(serverDataDir, "server.properties")); !os.IsNotExist(statErr) {
		t.Fatalf("restore mutated data despite refusal: %v", statErr)
	}
	rec, getErr := store.GetBackupRecord(ctx, "b-open-batch")
	if getErr != nil || rec.Status != "complete" {
		t.Fatalf("backup record changed on refusal: %+v, %v", rec, getErr)
	}
}

// TestRestoreRefusedWhileBatchHoldsOnlyContent pins the same gate for staged
// content. Its files wait under .carbon-panel/staged in the data a restore
// replaces, so a restore would remove them and leave rows that still say staged.
func TestRestoreRefusedWhileBatchHoldsOnlyContent(t *testing.T) {
	stagers := map[string]func(context.Context, *storage.Store, *storage.Server) (*storage.StagedContentChange, error){
		"mod": func(ctx context.Context, store *storage.Store, server *storage.Server) (*storage.StagedContentChange, error) {
			return stageContentBytes(ctx, store, server, nil, storage.StagedKindMod, storage.StagedActionReplace, "mods/example.jar", "example.jar", []byte("jar"))
		},
		"modpack": func(ctx context.Context, store *storage.Store, server *storage.Server) (*storage.StagedContentChange, error) {
			src := t.TempDir()
			if err := os.MkdirAll(filepath.Join(src, "config"), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(src, "config", "pack.toml"), []byte("version = 2\n"), 0o644); err != nil {
				return nil, err
			}
			return staging.StageModpackTree(ctx, store, server, src, "modpack")
		},
		// A staged delete has no file of its own, but it was reviewed against the
		// data the restore would replace.
		"delete": func(ctx context.Context, store *storage.Store, server *storage.Server) (*storage.StagedContentChange, error) {
			return stageContentBytes(ctx, store, server, nil, storage.StagedKindFile, storage.StagedActionDelete, "ops.json", "ops.json", nil)
		},
	}
	for name, stage := range stagers {
		t.Run(name, func(t *testing.T) {
			svc, store, serverID, serverDataDir := restoreFixture(t)
			ctx := restoreContext(t)
			server, err := store.GetServer(ctx, serverID)
			if err != nil {
				t.Fatalf("get server: %v", err)
			}
			row, err := stage(ctx, store, server)
			if err != nil {
				t.Fatalf("stage content: %v", err)
			}
			restoreBackupRecord(t, store, ctx, "b-content-batch", serverID, "motd=Restored\n")

			_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-content-batch"}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, ErrRestoreBlockedByOpenBatch) {
				t.Fatalf("restore error = %v; want ErrRestoreBlockedByOpenBatch as CodeFailedPrecondition", err)
			}
			if _, statErr := os.Stat(filepath.Join(serverDataDir, "server.properties")); !os.IsNotExist(statErr) {
				t.Fatalf("restore mutated data despite refusal: %v", statErr)
			}
			if row.StagePath != "" {
				if _, statErr := os.Stat(filepath.Join(serverDataDir, filepath.FromSlash(row.StagePath))); statErr != nil {
					t.Fatalf("staged files after refusal: %v", statErr)
				}
			}
			kept, getErr := store.GetStagedContent(ctx, row.ID)
			if getErr != nil || kept.Status != storage.StagedStatusStaged {
				t.Fatalf("staged content after refusal = %+v, %v; want it still staged", kept, getErr)
			}
			rec, getErr := store.GetBackupRecord(ctx, "b-content-batch")
			if getErr != nil || rec.Status != "complete" {
				t.Fatalf("backup record changed on refusal: %+v, %v", rec, getErr)
			}
			if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
				t.Fatalf("refused restore kept the server: %v", err)
			}
			refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
			if len(refused) != 1 || decodeRestoreAuditProps(t, refused[0])["reason"] != "open_staged_batch" {
				t.Fatalf("refused rows = %+v; want one open_staged_batch row", refused)
			}
		})
	}
}

// TestRestoreAllowedAfterDiscardingContentWithoutFiles starts from what a
// restore used to leave behind: a content row that still says staged, with its
// files gone. That batch refuses a restore like any other. Discarding it needs
// no staged file, and the restore then goes through.
func TestRestoreAllowedAfterDiscardingContentWithoutFiles(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)
	server, err := store.GetServer(ctx, serverID)
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	row, err := stageContentBytes(ctx, store, server, nil, storage.StagedKindMod, storage.StagedActionReplace, "mods/example.jar", "example.jar", []byte("jar"))
	if err != nil {
		t.Fatalf("stage content: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(serverDataDir, ".carbon-panel")); err != nil {
		t.Fatalf("remove staged files: %v", err)
	}
	restoreBackupRecord(t, store, ctx, "b-stale-content", serverID, "motd=Restored\n")

	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-stale-content"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, ErrRestoreBlockedByOpenBatch) {
		t.Fatalf("restore error = %v; want ErrRestoreBlockedByOpenBatch as CodeFailedPrecondition", err)
	}

	batch, err := store.OpenUpdateBatch(ctx, serverID)
	if err != nil || batch == nil {
		t.Fatalf("open batch = %+v, %v; want the batch that holds the row", batch, err)
	}
	batches := NewConfigService(store, &config.Config{}, nil, nil, logger.New())
	if _, err := batches.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
		ServerId:              serverID,
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	})); err != nil {
		t.Fatalf("discard the batch: %v", err)
	}
	discarded, getErr := store.GetStagedContent(ctx, row.ID)
	if getErr != nil || discarded.Status != storage.StagedStatusDiscarded {
		t.Fatalf("content after discard = %+v, %v; want it discarded", discarded, getErr)
	}

	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-stale-content"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("restore after discard failed: %v %+v", err, resp)
	}
	if got, readErr := os.ReadFile(filepath.Join(serverDataDir, "server.properties")); readErr != nil || string(got) != "motd=Restored\n" {
		t.Fatalf("restored content = %q, err = %v", got, readErr)
	}
}

// beforeFirstQuery runs fn once, right before the store's first read of table.
// It places a concurrent write at a fixed point of a restore without timing.
func beforeFirstQuery(t *testing.T, store *storage.Store, table string, fn func()) {
	t.Helper()
	var done atomic.Bool
	if err := store.DB().Callback().Query().Before("gorm:query").Register("test:first-query-"+table, func(tx *gorm.DB) {
		// fn may read the same table, so mark it done before it runs.
		if tx.Statement.Table == table && done.CompareAndSwap(false, true) {
			fn()
		}
	}); err != nil {
		t.Fatalf("register query hook: %v", err)
	}
}

// TestRestoreRefusesBatchStagedBeforeOwnership stages config at the last moment
// before the restore owns the server: just before the first read of the
// transaction that records its operation. Only a batch check made after that
// transaction can see the change.
func TestRestoreRefusesBatchStagedBeforeOwnership(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-late-batch", serverID, "motd=Restored\n")

	var staged *storage.StagedConfigChange
	stageErr := errors.New("the restore never recorded its operation")
	beforeFirstQuery(t, store, "server_operations", func() {
		if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
			stageErr = err
			return
		}
		staged, stageErr = store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, "")
	})

	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-late-batch"}))
	if stageErr != nil {
		t.Fatalf("stage config before ownership: %v", stageErr)
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, ErrRestoreBlockedByOpenBatch) {
		t.Fatalf("restore error = %v; want ErrRestoreBlockedByOpenBatch as CodeFailedPrecondition", err)
	}
	if _, statErr := os.Stat(filepath.Join(serverDataDir, "server.properties")); !os.IsNotExist(statErr) {
		t.Fatalf("restore mutated data despite refusal: %v", statErr)
	}
	rec, getErr := store.GetBackupRecord(ctx, "b-late-batch")
	if getErr != nil || rec.Status != "complete" {
		t.Fatalf("backup record changed on refusal: %+v, %v", rec, getErr)
	}
	kept, getErr := store.GetStagedConfigChange(ctx, staged.ID)
	if getErr != nil || kept.Status != storage.StagedStatusStaged {
		t.Fatalf("staged change after refusal = %+v, %v; want it still staged", kept, getErr)
	}
	if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
		t.Fatalf("refused restore kept the server: %v", err)
	}
	refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
	if len(refused) != 1 || decodeRestoreAuditProps(t, refused[0])["reason"] != "open_staged_batch" {
		t.Fatalf("refused rows = %+v; want one open_staged_batch row", refused)
	}
}

// TestRestoreRefusesContentStagedBeforeOwnership stages a mod at the same last
// moment. The check before ownership finds no batch, so only the check made
// once the restore owns the server keeps the staged file.
func TestRestoreRefusesContentStagedBeforeOwnership(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)
	server, err := store.GetServer(ctx, serverID)
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	restoreBackupRecord(t, store, ctx, "b-late-content", serverID, "motd=Restored\n")

	var staged *storage.StagedContentChange
	stageErr := errors.New("the restore never recorded its operation")
	beforeFirstQuery(t, store, "server_operations", func() {
		if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
			stageErr = err
			return
		}
		staged, stageErr = stageContentBytes(ctx, store, server, nil, storage.StagedKindMod, storage.StagedActionReplace, "mods/example.jar", "example.jar", []byte("jar"))
	})

	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-late-content"}))
	if stageErr != nil {
		t.Fatalf("stage content before ownership: %v", stageErr)
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, ErrRestoreBlockedByOpenBatch) {
		t.Fatalf("restore error = %v; want ErrRestoreBlockedByOpenBatch as CodeFailedPrecondition", err)
	}
	if _, statErr := os.Stat(filepath.Join(serverDataDir, "server.properties")); !os.IsNotExist(statErr) {
		t.Fatalf("restore mutated data despite refusal: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(serverDataDir, filepath.FromSlash(staged.StagePath))); statErr != nil {
		t.Fatalf("staged file after refusal: %v", statErr)
	}
	kept, getErr := store.GetStagedContent(ctx, staged.ID)
	if getErr != nil || kept.Status != storage.StagedStatusStaged {
		t.Fatalf("staged content after refusal = %+v, %v; want it still staged", kept, getErr)
	}
	if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
		t.Fatalf("refused restore kept the server: %v", err)
	}
}

// TestStagingRefusedWhileRestoreOwnsServer stages config from inside the
// restore, after it owns the server and has checked the batch. The world
// binding check runs there.
func TestStagingRefusedWhileRestoreOwnsServer(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-owned", serverID, "motd=Restored\n")

	var ownedErr, stageErr error
	beforeFirstQuery(t, store, "world_bindings", func() {
		ownedErr = store.AssertNoServerOperation(ctx, serverID)
		_, stageErr = store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, "")
	})

	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-owned"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("restore failed: %v %+v", err, resp)
	}
	if !errors.Is(ownedErr, storage.ErrServerOperationActive) {
		t.Fatalf("operation while staging = %v; want the restore to own the server", ownedErr)
	}
	if !errors.Is(stageErr, storage.ErrUpdateBatchConflict) {
		t.Fatalf("staging during the restore = %v; want ErrUpdateBatchConflict", stageErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(serverDataDir, "server.properties")); readErr != nil || string(got) != "motd=Restored\n" {
		t.Fatalf("restored content = %q, err = %v", got, readErr)
	}
	if batch, err := store.OpenUpdateBatch(ctx, serverID); err != nil || batch != nil {
		t.Fatalf("refused staging left an open batch: %+v, %v", batch, err)
	}
	if _, err := store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, ""); err != nil {
		t.Fatalf("staging after the restore finished: %v", err)
	}
}

// TestRestoreRefusedWhileTaskExecutionRunning pins the execution gate: a
// scheduled task recorded as running for the owning server blocks the restore
// before it stops the container.
func TestRestoreRefusedWhileTaskExecutionRunning(t *testing.T) {
	svc, store, serverID, _ := restoreFixture(t)
	ctx := restoreContext(t)

	task := &storage.ScheduledTask{
		ID:       "task-restore-gate",
		ServerID: serverID,
		Name:     "restore-gate",
		TaskType: storage.TaskTypeCommand,
		Status:   storage.TaskStatusEnabled,
		Schedule: storage.ScheduleTypeOnce,
	}
	if err := store.CreateScheduledTask(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := store.CreateTaskExecution(ctx, &storage.TaskExecution{
		ID:        "exec-restore-gate",
		TaskID:    task.ID,
		ServerID:  serverID,
		Status:    storage.ExecutionStatusRunning,
		StartedAt: time.Now(),
		Trigger:   "scheduled",
	}); err != nil {
		t.Fatalf("create running execution: %v", err)
	}
	restoreBackupRecord(t, store, ctx, "b-running-task", serverID, "motd=Restored\n")

	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-running-task"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("restore code = %v, err = %v; want CodeFailedPrecondition", connect.CodeOf(err), err)
	}
	if !errors.Is(err, ErrRestoreBlockedByRunningExecution) {
		t.Fatalf("restore error = %v; want ErrRestoreBlockedByRunningExecution", err)
	}
	rec, getErr := store.GetBackupRecord(ctx, "b-running-task")
	if getErr != nil || rec.Status != "complete" {
		t.Fatalf("backup record changed on refusal: %+v, %v", rec, getErr)
	}
}

// TestRestoreAllowsWhenNoBatchOrExecution keeps the gate narrow: a clean server
// still restores normally and does not leave a staged batch behind.
func TestRestoreAllowsWhenNoBatchOrExecution(t *testing.T) {
	svc, store, serverID, serverDataDir := restoreFixture(t)
	ctx := restoreContext(t)

	restoreBackupRecord(t, store, ctx, "b-clear", serverID, "motd=Restored\n")

	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-clear"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("restore failed: %v %+v", err, resp)
	}
	got, readErr := os.ReadFile(filepath.Join(serverDataDir, "server.properties"))
	if readErr != nil || string(got) != "motd=Restored\n" {
		t.Fatalf("restored content = %q, err = %v", got, readErr)
	}
	batch, err := store.OpenUpdateBatch(ctx, serverID)
	if err != nil || batch != nil {
		t.Fatalf("restore left an open batch: %+v, %v", batch, err)
	}
}

// TestRestoreWritesAuditRows pins one refused row and one accepted row for the
// same backup, including the stable reason code on the refusal.
func TestRestoreWritesAuditRows(t *testing.T) {
	svc, store, serverID, _ := restoreFixture(t)
	ctx := restoreContext(t)

	staged, err := store.StageConfigChange(ctx, serverID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, "")
	if err != nil {
		t.Fatalf("stage config: %v", err)
	}
	restoreBackupRecord(t, store, ctx, "b-audit", serverID, "motd=Restored\n")

	if _, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-audit"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("refusal code = %v, err = %v; want CodeFailedPrecondition", connect.CodeOf(err), err)
	}
	refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
	if len(refused) != 1 {
		t.Fatalf("refused rows = %d, want 1: %+v", len(refused), refused)
	}
	refusedProps := decodeRestoreAuditProps(t, refused[0])
	if refusedProps["backup_id"] != "b-audit" || refusedProps["reason"] != "open_staged_batch" {
		t.Fatalf("refused properties = %+v", refusedProps)
	}
	if refused[0].ActorID != "u-admin" || refused[0].SubjectID != serverID {
		t.Fatalf("refused row identity = actor %q subject %q", refused[0].ActorID, refused[0].SubjectID)
	}

	if err := store.DiscardStagedConfigChange(ctx, staged.ID); err != nil {
		t.Fatalf("discard staged config: %v", err)
	}
	batch, err := store.OpenUpdateBatch(ctx, serverID)
	if err != nil {
		t.Fatalf("open batch after discard: %v", err)
	}
	if batch != nil {
		if err := store.DiscardOpenUpdateBatchExpecting(ctx, serverID, batch.ID, batch.Revision); err != nil {
			t.Fatalf("discard open batch: %v", err)
		}
	}
	if batch, err := store.OpenUpdateBatch(ctx, serverID); err != nil || batch != nil {
		t.Fatalf("batch still open after discard: %+v, %v", batch, err)
	}

	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-audit"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("accepted restore failed: %v %+v", err, resp)
	}
	accepted := restoreAuditRows(t, store, serverID, activity.EventBackupRestore)
	if len(accepted) != 1 {
		t.Fatalf("accepted rows = %d, want 1: %+v", len(accepted), accepted)
	}
	acceptedProps := decodeRestoreAuditProps(t, accepted[0])
	if acceptedProps["backup_id"] != "b-audit" {
		t.Fatalf("accepted properties = %+v", acceptedProps)
	}
	if refusedAfter := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused); len(refusedAfter) != 1 {
		t.Fatalf("refused rows after accepted restore = %d, want 1", len(refusedAfter))
	}
}

func restoreAuditRows(t *testing.T, store *storage.Store, serverID, event string) []storage.ActivityLog {
	t.Helper()
	var rows []storage.ActivityLog
	if err := store.DB().Where("server_id = ? AND event = ?", serverID, event).
		Order("created_at asc, id asc").Find(&rows).Error; err != nil {
		t.Fatalf("list %s rows: %v", event, err)
	}
	return rows
}

func decodeRestoreAuditProps(t *testing.T, row storage.ActivityLog) map[string]string {
	t.Helper()
	var props map[string]string
	if err := json.Unmarshal([]byte(row.Properties), &props); err != nil {
		t.Fatalf("decode properties %q: %v", row.Properties, err)
	}
	return props
}
