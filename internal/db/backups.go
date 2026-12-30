// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	BackupStatusRestoring         = "restoring"
	backupStatusFailed            = "failed"
	EventBackupRestoreInterrupted = "backup.restore.interrupted"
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
	return s.db.WithContext(ctx).Model(&BackupRecord{}).
		Where("id = ?", id).Update("locked", locked).Error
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
	updates := map[string]any{"remote_key": key}
	if clearLocal {
		updates["path"] = ""
	}
	result := s.db.WithContext(ctx).Model(&BackupRecord{}).Where("id = ?", id).Updates(updates)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// DeleteBackupRecord removes a backup row.
func (s *Store) DeleteBackupRecord(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Where("id = ?", id).Delete(&BackupRecord{}).Error
}
