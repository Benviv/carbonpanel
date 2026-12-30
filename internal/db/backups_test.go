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
