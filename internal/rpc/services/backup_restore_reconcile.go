// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"

	storage "github.com/athNdev/carbon-panel/internal/db"
)

// ReconcileInterruptedRestores settles backup rows left in "restoring" by a
// panel crash. RestoreBackup marks a row restoring before touching server data,
// but its completion closure only runs on a handled return; process death used
// to leave the row restoring forever, which permanently blocked both restore
// and delete.
//
// A crashed restore normally leaves an active "restore" journal row holding
// the server's world lock. Recovery keeps that lock on purpose, so a restoring
// row with an active restore operation is deliberately left untouched here:
// only an operator can decide the world is safe. A restoring row with no
// active restore operation is no longer progressing, so it is moved to the
// terminal failed state and gets one audit row explaining the crash recovery
// and requesting operator review. The scan is status-scoped and the update is
// conditional, so repeated startup passes are idempotent and never duplicate
// the audit entry.
func (s *BackupService) ReconcileInterruptedRestores(ctx context.Context) (int, error) {
	if s == nil || s.store == nil || s.store.DB() == nil {
		return 0, errors.New("backup restore reconciliation requires an initialized database")
	}

	records, err := s.store.ListBackupRecordsByStatus(ctx, storage.BackupStatusRestoring)
	if err != nil {
		return 0, fmt.Errorf("list restoring backup records: %w", err)
	}
	if len(records) == 0 {
		return 0, nil
	}

	active, err := s.store.ListActiveServerOperations(ctx)
	if err != nil {
		return 0, fmt.Errorf("list active server operations: %w", err)
	}
	activeRestores := make(map[string]string, len(active))
	for _, op := range active {
		if op.Kind == "restore" && op.ActiveServer != nil {
			activeRestores[op.ServerID] = op.ID
		}
	}

	reconciled := 0
	for _, rec := range records {
		if rec == nil {
			continue
		}
		if opID, ok := activeRestores[rec.ServerID]; ok {
			// The journal still owns this server's world lock. Never settle the
			// backup row out from under an operation that may be mid-swap.
			if s.log != nil {
				s.log.Warn("Backup %s remains restoring for server %s: restore operation %s still owns the world lock", rec.ID, rec.ServerID, opID)
			}
			continue
		}

		changed, err := s.store.ReconcileInterruptedBackupRestore(ctx, rec.ID, rec.ServerID)
		if err != nil {
			return reconciled, fmt.Errorf("mark interrupted restore %s failed: %w", rec.ID, err)
		}
		if !changed {
			// Another pass or the restore itself settled the row between the
			// scan and this update; leave its audit trail alone.
			continue
		}
		reconciled++

		if s.log != nil {
			s.log.Warn("Backup %s restore was interrupted before completion; marked failed for operator review (server %s)", rec.ID, rec.ServerID)
		}
	}
	return reconciled, nil
}
