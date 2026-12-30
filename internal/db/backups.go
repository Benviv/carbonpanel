// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	BackupStatusRestoring         = "restoring"
	BackupStatusDeleting          = "deleting"
	backupStatusFailed            = "failed"
	EventBackupRestoreInterrupted = "backup.restore.interrupted"
)

var (
	ErrBackupDeletionInProgress = errors.New("backup deletion is in progress")
	ErrBackupSharesArtifact     = errors.New("another backup record references the same archive")
)

// CreateBackupRecord inserts a backup row.
func (s *Store) CreateBackupRecord(ctx context.Context, rec *BackupRecord) error {
	return s.db.WithContext(ctx).Create(rec).Error
}

// GetBackupRecord fetches one backup by ID.
func (s *Store) GetBackupRecord(ctx context.Context, id string) (*BackupRecord, error) {
	var rec BackupRecord
	if err := s.db.WithContext(ctx).First(&rec, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &rec, nil
}

// ListBackupRecords returns newest-first backups for a server.
func (s *Store) ListBackupRecords(ctx context.Context, serverID string, limit int) ([]*BackupRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []*BackupRecord
	return out, s.db.WithContext(ctx).
		Where("server_id = ?", serverID).
		Order("created_at DESC").Limit(limit).Find(&out).Error
}

// ListAllBackupRecords returns every backup of a server, newest first. It has
// no limit: retention removes the record of a backup only when it has read it.
func (s *Store) ListAllBackupRecords(ctx context.Context, serverID string) ([]*BackupRecord, error) {
	var out []*BackupRecord
	err := s.db.WithContext(ctx).
		Where("server_id = ?", serverID).
		Order("created_at DESC").Find(&out).Error
	return out, err
}

// ListLockedBackupRecords returns every backup of a server that retention must
// keep: those that are locked, and those whose name says so.
func (s *Store) ListLockedBackupRecords(ctx context.Context, serverID string) ([]*BackupRecord, error) {
	var out []*BackupRecord
	err := s.db.WithContext(ctx).
		Where("server_id = ? AND (locked = ? OR name LIKE ?)", serverID, true, "%.locked.zip").
		Find(&out).Error
	return out, err
}

// SetBackupLocked toggles the sticky flag.
func (s *Store) SetBackupLocked(ctx context.Context, id string, locked bool) error {
	result := s.db.WithContext(ctx).Model(&BackupRecord{}).
		Where("id = ? AND COALESCE(status, '') <> ?", id, BackupStatusDeleting).
		Update("locked", locked)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrBackupDeletionInProgress
	}
	return result.Error
}

// BeginBackupDeletion excludes a record from restore and retention's verified
// copies before any destructive side effect. A deleting record can be retried.
func (s *Store) BeginBackupDeletion(ctx context.Context, id, serverID string) (bool, error) {
	store := s.db.WithContext(ctx)
	backup := store.Model(&BackupRecord{}).
		Where("id = ? AND server_id = ?", id, serverID).
		Where("COALESCE(locked, false) = false AND COALESCE(status, '') <> ?", BackupStatusRestoring)
	aliases := store.Table("backup_records AS alias").Select("1").Where(`alias.id <> backup_records.id AND (
		(alias.server_id = backup_records.server_id AND alias.name = backup_records.name COLLATE NOCASE) OR
		(backup_records.path <> '' AND alias.path = backup_records.path COLLATE NOCASE) OR
		(backup_records.remote_key <> '' AND alias.remote_key = backup_records.remote_key)
	)`)
	pendingAlias := store.Model(&BackupUploadAttempt{}).Select("1").
		Where("backup_records.remote_key <> '' AND object_key = backup_records.remote_key")
	result := backup.Session(&gorm.Session{}).Where("NOT EXISTS (?) AND NOT EXISTS (?)", aliases, pendingAlias).
		Update("status", BackupStatusDeleting)
	if result.Error != nil || result.RowsAffected > 0 {
		return result.RowsAffected > 0 && result.Error == nil, result.Error
	}
	var conflicts int64
	if err := backup.Session(&gorm.Session{}).Where("(EXISTS (?) OR EXISTS (?))", aliases, pendingAlias).Count(&conflicts).Error; err != nil {
		return false, err
	}
	if conflicts > 0 {
		return false, ErrBackupSharesArtifact
	}
	return false, nil
}

// ListBackupRecordsByStatus returns every backup in one lifecycle state. Startup
// reconciliation uses it to find rows wedged in "restoring" without scanning
// unrelated servers.
func (s *Store) ListBackupRecordsByStatus(ctx context.Context, status string) ([]*BackupRecord, error) {
	var out []*BackupRecord
	err := s.db.WithContext(ctx).
		Where("status = ?", status).
		Order("created_at ASC").Find(&out).Error
	return out, err
}

// SetBackupStatus updates the status field.
func (s *Store) SetBackupStatus(ctx context.Context, id, status string) error {
	return s.db.WithContext(ctx).Model(&BackupRecord{}).
		Where("id = ?", id).Update("status", status).Error
}

// ReconcileInterruptedBackupRestore settles an orphaned restoring record and
// writes its audit only if an active restore still has no claim on the server.
func (s *Store) ReconcileInterruptedBackupRestore(ctx context.Context, backupID, serverID string) (bool, error) {
	var changed bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		changed, err = settleInterruptedRestore(tx, backupID, serverID, "")
		return err
	})
	return changed && err == nil, err
}

func settleResolvedRestores(tx *gorm.DB, serverID, operationID string) error {
	// The journal permits one active restore per server. Any still-restoring
	// records on this server are now interrupted or historical orphan rows.
	var ids []string
	if err := tx.Model(&BackupRecord{}).Where("server_id = ? AND status = ?", serverID, BackupStatusRestoring).
		Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := settleInterruptedRestore(tx, id, serverID, operationID); err != nil {
			return err
		}
	}
	return nil
}

func settleInterruptedRestore(tx *gorm.DB, backupID, serverID, operationID string) (bool, error) {
	active := tx.Model(&ServerOperation{}).Select("1").Where("active_server = ? AND kind = ?", serverID, "restore")
	result := tx.Model(&BackupRecord{}).
		Where("id = ? AND server_id = ? AND status = ?", backupID, serverID, BackupStatusRestoring).
		Where("NOT EXISTS (?)", active).Update("status", backupStatusFailed)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	properties := map[string]any{
		"previous_status":          BackupStatusRestoring,
		"status":                   backupStatusFailed,
		"reason":                   "panel restarted while a restore was in progress and no active restore operation owns the server",
		"requires_operator_review": operationID == "",
	}
	if operationID != "" {
		properties["operation_id"] = operationID
		properties["reason"] = "operator released the interrupted restore lock"
	}
	encoded, err := json.Marshal(properties)
	if err != nil {
		return false, err
	}
	if err := tx.Create(&ActivityLog{
		ID: uuid.NewString(), Event: EventBackupRestoreInterrupted, SubjectTyp: "backup",
		SubjectID: backupID, ServerID: serverID, Properties: string(encoded),
	}).Error; err != nil {
		return false, err
	}
	return true, nil
}

// SetBackupRemoteKey records the S3 object key.
func (s *Store) SetBackupRemoteKey(ctx context.Context, id, key string) error {
	return s.db.WithContext(ctx).Model(&BackupRecord{}).
		Where("id = ?", id).Update("remote_key", key).Error
}

// CommitBackupRemote records the object key and, when clearLocal is set,
// clears the local path in the same write. Callers delete local files only
// after this returns nil so a failed row update cannot drop the only copy.
func (s *Store) CommitBackupRemote(ctx context.Context, id, key string, clearLocal bool) error {
	query := s.db.WithContext(ctx).Model(&BackupRecord{}).Where("id = ?", id)
	return commitBackupRemote(query, key, clearLocal)
}

// BeginBackupRemoteUpload records the object identity before publication. A
// single insert makes the claim conditional on the current local archive row.
func (s *Store) BeginBackupRemoteUpload(ctx context.Context, attempt BackupUploadAttempt) error {
	result := s.db.WithContext(ctx).Exec(`INSERT INTO backup_upload_attempts
		(backup_id, server_id, backend, object_key, size_bytes, sha256, created_at)
		SELECT id, server_id, ?, ?, size_bytes, sha256, ? FROM backup_records
		WHERE id = ? AND server_id = ? AND status = 'complete' AND path <> ''
		  AND size_bytes = ? AND sha256 = ? AND COALESCE(remote_key, '') = ''
		  AND NOT EXISTS (SELECT 1 FROM backup_records AS alias WHERE alias.remote_key = ?)`,
		attempt.Backend, attempt.ObjectKey, time.Now().UTC(), attempt.BackupID, attempt.ServerID,
		attempt.SizeBytes, attempt.SHA256, attempt.ObjectKey)
	return requireBackupUpdate(result)
}

// PendingBackupRemoteUploads selects a small batch for one bounded recovery
// operation. An attempt whose catalog row was retired remains recorded but is
// no longer eligible for recovery or a provider request.
func (s *Store) PendingBackupRemoteUploads(ctx context.Context, serverID, backend string) ([]BackupUploadAttempt, error) {
	var attempts []BackupUploadAttempt
	err := s.db.WithContext(ctx).
		Joins(`JOIN backup_records ON backup_records.id = backup_upload_attempts.backup_id
			AND backup_records.server_id = backup_upload_attempts.server_id
			AND backup_records.size_bytes = backup_upload_attempts.size_bytes
			AND backup_records.sha256 = backup_upload_attempts.sha256`).
		Where("backup_upload_attempts.server_id = ? AND backend = ?", serverID, backend).
		Where("COALESCE(backup_records.remote_key, '') = '' AND backup_records.status = 'complete'").
		Order("backup_upload_attempts.last_checked_at, backup_upload_attempts.created_at, backup_upload_attempts.backup_id").
		Limit(3).Find(&attempts).Error
	return attempts, err
}

// MarkBackupRemoteUploadChecked keeps a repeatedly unavailable object from
// starving older or previously unchecked attempts during bounded recovery.
func (s *Store) MarkBackupRemoteUploadChecked(ctx context.Context, attempt BackupUploadAttempt) error {
	query := exactBackupUploadAttempt(s.db.WithContext(ctx), attempt)
	return requireBackupUpdate(query.Update("last_checked_at", time.Now().UTC()))
}

// ConfirmBackupRemoteUpload publishes an accepted or read-verified object and
// clears its attempt in the same transaction. A removed row cannot be recreated.
func (s *Store) ConfirmBackupRemoteUpload(ctx context.Context, attempt BackupUploadAttempt, clearLocal bool) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		pending := exactBackupUploadAttempt(tx, attempt)
		record := tx.Model(&BackupRecord{}).
			Where("id = ? AND server_id = ? AND sha256 = ? AND size_bytes = ?", attempt.BackupID, attempt.ServerID, attempt.SHA256, attempt.SizeBytes).
			Where("status = 'complete' AND COALESCE(remote_key, '') = ''").
			Where("EXISTS (?)", pending.Session(&gorm.Session{}).Select("1"))
		if err := commitBackupRemote(record, attempt.ObjectKey, clearLocal); err != nil {
			return err
		}
		return requireBackupUpdate(pending.Delete(&BackupUploadAttempt{}))
	})
}

// ClearUncommittedBackupRemoteUpload clears only a known pre-publication
// failure. It does not authorize deleting an object.
func (s *Store) ClearUncommittedBackupRemoteUpload(ctx context.Context, attempt BackupUploadAttempt) error {
	query := exactBackupUploadAttempt(s.db.WithContext(ctx), attempt)
	return requireBackupUpdate(query.Delete(&BackupUploadAttempt{}))
}

func exactBackupUploadAttempt(db *gorm.DB, attempt BackupUploadAttempt) *gorm.DB {
	return db.Model(&BackupUploadAttempt{}).
		Where("backup_id = ? AND server_id = ? AND backend = ? AND object_key = ? AND size_bytes = ? AND sha256 = ?",
			attempt.BackupID, attempt.ServerID, attempt.Backend, attempt.ObjectKey, attempt.SizeBytes, attempt.SHA256)
}

func commitBackupRemote(query *gorm.DB, key string, clearLocal bool) error {
	updates := map[string]any{"remote_key": key}
	if clearLocal {
		updates["path"] = ""
	}
	return requireBackupUpdate(query.Updates(updates))
}

func requireBackupUpdate(result *gorm.DB) error {
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// DeleteBackupRecord removes a backup row.
func (s *Store) DeleteBackupRecord(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Where("id = ?", id).Delete(&BackupRecord{}).Error
}
