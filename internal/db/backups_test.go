// SPDX-License-Identifier: MPL-2.0

package db

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestCommitBackupRemoteRequiresAnExistingRecord(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	err := store.CommitBackupRemote(t.Context(), "missing-backup", "offsite/backup.zip", true)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing catalog entry must refuse offsite publication: %v", err)
	}
}

func TestClearUncommittedUploadKeepsTheLocalArchiveAndChecksIdentity(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := t.Context()
	backup := &BackupRecord{ID: "backup", ServerID: "server", Name: "archive.zip", Path: "retained/archive.zip", Status: "complete", SizeBytes: 12, SHA256: "fixture-digest"}
	if err := store.CreateBackupRecord(ctx, backup); err != nil {
		t.Fatal(err)
	}
	attempt := BackupUploadAttempt{BackupID: backup.ID, ServerID: backup.ServerID, Backend: "fixture-backend", ObjectKey: "pending-key", SizeBytes: backup.SizeBytes, SHA256: backup.SHA256}
	if err := store.BeginBackupRemoteUpload(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	wrong := attempt
	wrong.Backend = "wrong-backend"
	if err := store.ClearUncommittedBackupRemoteUpload(ctx, wrong); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("mismatched pending identity must be refused: %v", err)
	}
	if err := store.ClearUncommittedBackupRemoteUpload(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetBackupRecord(ctx, backup.ID)
	if err != nil || row.RemoteKey != "" || row.Path != backup.Path || row.Status != backup.Status {
		t.Fatalf("clearing a precommit attempt must preserve the verified local row: %+v / %v", row, err)
	}
	available, err := store.PendingBackupRemoteUploads(ctx, backup.ServerID, attempt.Backend)
	if err != nil || len(available) != 0 {
		t.Fatalf("precommit attempt was not cleared: %+v / %v", available, err)
	}
}

func TestRetiredBackupKeepsUnsettledObjectIdentity(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := t.Context()
	backup := &BackupRecord{ID: "older", ServerID: "server", Name: "old.zip", Path: "old.zip", Status: "complete", SizeBytes: 12, SHA256: "digest"}
	if err := store.CreateBackupRecord(ctx, backup); err != nil {
		t.Fatal(err)
	}
	attempt := BackupUploadAttempt{BackupID: backup.ID, ServerID: backup.ServerID, Backend: "backend", ObjectKey: "server/old.zip", SizeBytes: backup.SizeBytes, SHA256: backup.SHA256}
	if err := store.BeginBackupRemoteUpload(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	alias := &BackupRecord{ID: "alias", ServerID: backup.ServerID, Name: "alias.zip", Status: "complete", RemoteKey: attempt.ObjectKey}
	if err := store.CreateBackupRecord(ctx, alias); err != nil {
		t.Fatal(err)
	}
	if started, err := store.BeginBackupDeletion(ctx, alias.ID, alias.ServerID); started || !errors.Is(err, ErrBackupSharesArtifact) {
		t.Fatalf("deleting a catalog alias would remove an ambiguous object: started=%v err=%v", started, err)
	}
	if started, err := store.BeginBackupDeletion(ctx, backup.ID, backup.ServerID); !started || err != nil {
		t.Fatalf("retiring the local archive should be allowed: started=%v err=%v", started, err)
	}
	if err := store.DeleteBackupRecord(ctx, backup.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmBackupRemoteUpload(ctx, attempt, false); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("settlement resurrected a retired backup: %v", err)
	}
	available, err := store.PendingBackupRemoteUploads(ctx, backup.ServerID, attempt.Backend)
	if err != nil || len(available) != 0 {
		t.Fatalf("retired backup should not produce a recovery read: %+v / %v", available, err)
	}
	var recorded BackupUploadAttempt
	if err := store.DB().Where("backup_id = ?", backup.ID).First(&recorded).Error; err != nil {
		t.Fatal(err)
	}
	if recorded.Backend != attempt.Backend || recorded.ObjectKey != attempt.ObjectKey || recorded.SHA256 != attempt.SHA256 || recorded.SizeBytes != attempt.SizeBytes {
		t.Fatalf("retirement changed the provider identity: %+v", recorded)
	}
}

func TestConfirmBackupRemoteUploadRollsBackIfAttemptCannotBeCleared(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := t.Context()
	backup := &BackupRecord{ID: "backup", ServerID: "server", Name: "backup.zip", Path: "local.zip", Status: "complete", SizeBytes: 12, SHA256: "digest"}
	if err := store.CreateBackupRecord(ctx, backup); err != nil {
		t.Fatal(err)
	}
	attempt := BackupUploadAttempt{BackupID: backup.ID, ServerID: backup.ServerID, Backend: "backend", ObjectKey: "server/backup.zip", SizeBytes: backup.SizeBytes, SHA256: backup.SHA256}
	if err := store.BeginBackupRemoteUpload(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Exec(`CREATE TRIGGER block_attempt_delete BEFORE DELETE ON backup_upload_attempts
		BEGIN SELECT RAISE(ABORT, 'injected attempt deletion failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmBackupRemoteUpload(ctx, attempt, true); err == nil {
		t.Fatal("settlement succeeded while clearing the attempt was blocked")
	}
	row, err := store.GetBackupRecord(ctx, backup.ID)
	if err != nil || row.RemoteKey != "" || row.Path != backup.Path {
		t.Fatalf("failed settlement changed the catalog: %+v / %v", row, err)
	}
	pending, err := store.PendingBackupRemoteUploads(ctx, backup.ServerID, attempt.Backend)
	if err != nil || len(pending) != 1 || pending[0].ObjectKey != attempt.ObjectKey {
		t.Fatalf("failed settlement lost the recovery attempt: %+v / %v", pending, err)
	}
	if err := store.DB().Exec("DROP TRIGGER block_attempt_delete").Error; err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmBackupRemoteUpload(ctx, attempt, true); err != nil {
		t.Fatal(err)
	}
	row, err = store.GetBackupRecord(ctx, backup.ID)
	if err != nil || row.RemoteKey != attempt.ObjectKey || row.Path != "" {
		t.Fatalf("successful settlement did not update the catalog: %+v / %v", row, err)
	}
	if err := store.DB().First(&BackupUploadAttempt{}, "backup_id = ?", backup.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("successful settlement did not clear the attempt: %v", err)
	}
}
