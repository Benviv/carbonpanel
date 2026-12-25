// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/activity"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestReconcileInterruptedRestoreClearsWedgedStatus(t *testing.T) {
	tests := []struct {
		name           string
		records        []*storage.BackupRecord
		wantReconciled int
		wantAudits     int
		wantStatus     map[string]string
	}{
		{
			name: "wedged restoring row becomes failed",
			records: []*storage.BackupRecord{
				{ID: "b-restoring", ServerID: "srv-1", Name: "restoring.zip", Path: "/tmp/restoring.zip", Status: "restoring"},
			},
			wantReconciled: 1,
			wantAudits:     1,
			wantStatus:     map[string]string{"b-restoring": "failed"},
		},
		{
			name: "terminal rows are left alone",
			records: []*storage.BackupRecord{
				{ID: "b-complete", ServerID: "srv-2", Name: "complete.zip", Path: "/tmp/complete.zip", Status: "complete"},
				{ID: "b-failed", ServerID: "srv-3", Name: "failed.zip", Path: "/tmp/failed.zip", Status: "failed"},
			},
			wantReconciled: 0,
			wantAudits:     0,
			wantStatus:     map[string]string{"b-complete": "complete", "b-failed": "failed"},
		},
		{
			name: "every wedged row is reconciled once",
			records: []*storage.BackupRecord{
				{ID: "b-a", ServerID: "srv-a", Name: "a.zip", Path: "/tmp/a.zip", Status: "restoring"},
				{ID: "b-b", ServerID: "srv-b", Name: "b.zip", Path: "/tmp/b.zip", Status: "restoring"},
			},
			wantReconciled: 2,
			wantAudits:     2,
			wantStatus:     map[string]string{"b-a": "failed", "b-b": "failed"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := setupTestStore(t)
			defer func() { _ = store.Close() }()
			ctx := context.Background()
			svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, logger.New())

			for _, rec := range tt.records {
				if err := store.CreateBackupRecord(ctx, rec); err != nil {
					t.Fatalf("CreateBackupRecord(%s): %v", rec.ID, err)
				}
			}

			got, err := svc.ReconcileInterruptedRestores(ctx)
			if err != nil {
				t.Fatalf("ReconcileInterruptedRestores: %v", err)
			}
			if got != tt.wantReconciled {
				t.Fatalf("reconciled = %d, want %d", got, tt.wantReconciled)
			}
			for id, want := range tt.wantStatus {
				rec, err := store.GetBackupRecord(ctx, id)
				if err != nil {
					t.Fatalf("GetBackupRecord(%s): %v", id, err)
				}
				if rec.Status != want {
					t.Errorf("backup %s status = %q, want %q", id, rec.Status, want)
				}
			}
			audits := interruptedRestoreAudits(t, store)
			if len(audits) != tt.wantAudits {
				t.Fatalf("audit rows = %d, want %d", len(audits), tt.wantAudits)
			}
			for _, audit := range audits {
				var props map[string]any
				if err := json.Unmarshal([]byte(audit.Properties), &props); err != nil {
					t.Fatalf("decode audit properties: %v", err)
				}
				if props["previous_status"] != "restoring" || props["status"] != "failed" {
					t.Errorf("audit props = %+v, want restoring -> failed", props)
				}
				reason, _ := props["reason"].(string)
				if !strings.Contains(reason, "panel restarted") {
					t.Errorf("audit reason = %q, want crash-recovery explanation", reason)
				}
				if review, _ := props["requires_operator_review"].(bool); !review {
					t.Errorf("audit props = %+v, want operator review flag", props)
				}
			}

			// A second startup (new service instance, same store) must not
			// re-transition rows or duplicate the diagnostic audit row.
			restarted := NewBackupService(store, nil, nil, appconfig.S3Config{}, logger.New())
			again, err := restarted.ReconcileInterruptedRestores(ctx)
			if err != nil {
				t.Fatalf("second ReconcileInterruptedRestores: %v", err)
			}
			if again != 0 {
				t.Errorf("second reconcile = %d, want 0", again)
			}
			if got := len(interruptedRestoreAudits(t, store)); got != tt.wantAudits {
				t.Errorf("audit rows after restart = %d, want %d", got, tt.wantAudits)
			}
		})
	}
}

func TestReconcileInterruptedRestoreRollsBackWithoutAudit(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, logger.New())

	const backupID, serverID, operationID = "b-orphan", "srv-orphan", "op-recovered-restore"
	if err := store.CreateBackupRecord(ctx, &storage.BackupRecord{
		ID: backupID, ServerID: serverID, Name: "orphan.zip", Path: "/tmp/orphan.zip", Status: "restoring",
	}); err != nil {
		t.Fatalf("CreateBackupRecord: %v", err)
	}
	// A historical orphan can have a journal entry that no longer owns the lock.
	if err := store.DB().Create(&storage.ServerOperation{
		ID: operationID, ServerID: serverID, RequestKey: "restore-request",
		Kind: "restore", Phase: storage.ServerOperationRecovered,
	}).Error; err != nil {
		t.Fatalf("create released restore operation: %v", err)
	}

	assertState := func(wantStatus string) {
		t.Helper()
		rec, err := store.GetBackupRecord(ctx, backupID)
		if err != nil || rec.Status != wantStatus {
			t.Fatalf("backup after reconcile = %+v, err = %v, want status %q", rec, err, wantStatus)
		}
		op, err := store.GetServerOperation(ctx, operationID)
		if err != nil || op.Phase != storage.ServerOperationRecovered || op.ActiveServer != nil {
			t.Fatalf("restore operation after reconcile = %+v, err = %v, want recovered with no lock", op, err)
		}
	}

	if err := store.DB().Exec(`CREATE TRIGGER fixture_refuse_interruption_audit
		BEFORE INSERT ON activity_logs WHEN NEW.event = 'backup.restore.interrupted'
		BEGIN SELECT RAISE(ABORT, 'fixture interruption audit failed'); END`).Error; err != nil {
		t.Fatalf("create interruption audit trigger: %v", err)
	}
	if got, err := svc.ReconcileInterruptedRestores(ctx); got != 0 || err == nil || !strings.Contains(err.Error(), "fixture interruption audit failed") {
		t.Fatalf("reconcile with refused audit = %d, %v, want zero and the trigger error", got, err)
	}
	assertState("restoring")
	if audits := interruptedRestoreAudits(t, store); len(audits) != 0 {
		t.Fatalf("audits after failed reconciliation = %+v, want zero", audits)
	}

	if err := store.DB().Exec("DROP TRIGGER fixture_refuse_interruption_audit").Error; err != nil {
		t.Fatalf("drop interruption audit trigger: %v", err)
	}
	restarted := NewBackupService(store, nil, nil, appconfig.S3Config{}, logger.New())
	if got, err := restarted.ReconcileInterruptedRestores(ctx); got != 1 || err != nil {
		t.Fatalf("retry reconcile = %d, %v, want one and no error", got, err)
	}
	assertState("failed")
	if got, err := restarted.ReconcileInterruptedRestores(ctx); got != 0 || err != nil {
		t.Fatalf("reconcile after retry = %d, %v, want zero and no error", got, err)
	}
	if audits := interruptedRestoreAudits(t, store); len(audits) != 1 || audits[0].SubjectID != backupID || audits[0].ServerID != serverID {
		t.Fatalf("audits after retry = %+v, want one for backup %s on server %s", audits, backupID, serverID)
	}
}

func TestReconcileInterruptedRestoreKeepsActiveOp(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, logger.New())

	const serverID = "srv-active"
	if err := store.CreateBackupRecord(ctx, &storage.BackupRecord{
		ID: "b-active", ServerID: serverID, Name: "active.zip", Path: "/tmp/active.zip", Status: "restoring",
	}); err != nil {
		t.Fatalf("CreateBackupRecord: %v", err)
	}
	op := &storage.ServerOperation{
		ID:           "op-active-restore",
		ServerID:     serverID,
		RequestKey:   "restore-request",
		NodeID:       "node-1",
		ContainerID:  "container-1",
		Kind:         "restore",
		Phase:        storage.ServerOperationExecuting,
		ActiveServer: stringPtr(serverID),
	}
	if err := store.DB().Create(op).Error; err != nil {
		t.Fatalf("create active restore operation: %v", err)
	}

	got, err := svc.ReconcileInterruptedRestores(ctx)
	if err != nil {
		t.Fatalf("ReconcileInterruptedRestores: %v", err)
	}
	if got != 0 {
		t.Fatalf("reconciled = %d, want 0 while restore operation is active", got)
	}
	rec, err := store.GetBackupRecord(ctx, "b-active")
	if err != nil {
		t.Fatalf("GetBackupRecord: %v", err)
	}
	if rec.Status != "restoring" {
		t.Fatalf("active restore backup status = %q, want restoring", rec.Status)
	}
	if audits := interruptedRestoreAudits(t, store); len(audits) != 0 {
		t.Fatalf("audit rows = %d, want 0 for an active operation", len(audits))
	}
	active, err := store.ListActiveServerOperations(ctx)
	if err != nil {
		t.Fatalf("ListActiveServerOperations: %v", err)
	}
	if len(active) != 1 || active[0].ID != op.ID || active[0].ActiveServer == nil {
		t.Fatalf("active operations = %+v, want the restore lock retained", active)
	}
}

func interruptedRestoreAudits(t *testing.T, store *storage.Store) []storage.ActivityLog {
	t.Helper()
	var audits []storage.ActivityLog
	if err := store.DB().Where("event = ?", activity.EventBackupRestoreInterrupted).Find(&audits).Error; err != nil {
		t.Fatalf("list interrupted-restore audits: %v", err)
	}
	return audits
}

func stringPtr(value string) *string { return &value }
