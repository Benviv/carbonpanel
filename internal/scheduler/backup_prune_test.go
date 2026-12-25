// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"gorm.io/gorm"
)

// pruneFixture makes three archives, 30, 20 and 10 days old, with their records.
// The oldest is locked. Keeping one backup, a prune removes only the second.
func pruneFixture(t *testing.T) (*Scheduler, *storage.Server, string) {
	t.Helper()
	s, server, _ := consistencyFixture(t)
	dir := t.TempDir()
	for name, days := range map[string]int{"srv_locked.zip": 30, "srv_old.zip": 20, "srv_new.zip": 10} {
		path, made := filepath.Join(dir, name), time.Now().AddDate(0, 0, -days)
		requireNoErr(t, os.WriteFile(path, []byte(name), 0o600))
		requireNoErr(t, os.Chtimes(path, made, made))
		requireNoErr(t, s.store.CreateBackupRecord(context.Background(), &storage.BackupRecord{
			ID: name, ServerID: server.ID, Name: name, Path: path, Status: "complete",
			Locked: name == "srv_locked.zip", CreatedAt: made,
		}))
	}
	return s, server, dir
}

func checkBackups(t *testing.T, s *Scheduler, dir string, want map[string]bool) {
	t.Helper()
	for name, kept := range want {
		_, fileErr := os.Stat(filepath.Join(dir, name))
		_, recErr := s.store.GetBackupRecord(context.Background(), name)
		if (fileErr == nil) != kept || (recErr == nil) != kept {
			t.Errorf("%s: file %v, record %v; want both kept: %v", name, fileErr, recErr, kept)
		}
	}
}

// TestPruneNeedsTheBackupRecords: the records say which archives are locked,
// so nothing is removed when they cannot be read.
func TestPruneNeedsTheBackupRecords(t *testing.T) {
	s, server, dir := pruneFixture(t)
	unreadable := errors.New("the records cannot be read")
	reads, failing := 0, 0
	requireNoErr(t, s.store.DB().Callback().Query().Before("gorm:query").Register("test:unreadable", func(tx *gorm.DB) {
		if tx.Statement.Table != "backup_records" {
			return
		}
		if reads++; reads == failing {
			_ = tx.AddError(unreadable)
		}
	}))
	// The prune reads the records, and then the locked ones.
	for failing = 1; failing <= 2; failing++ {
		reads = 0
		pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 1, 1, 1)
		if pruned != 0 || !errors.Is(err, unreadable) {
			t.Errorf("read %d failed: pruned %d, %v; want none and the read error", failing, pruned, err)
		}
		checkBackups(t, s, dir, map[string]bool{"srv_locked.zip": true, "srv_old.zip": true, "srv_new.zip": true})
	}

	// The next prune does the work.
	_, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 1, 1, 1)
	requireNoErr(t, err)
	checkBackups(t, s, dir, map[string]bool{"srv_locked.zip": true, "srv_old.zip": false, "srv_new.zip": true})
}

// addOldBackups makes more old archives with records, and one without a record.
func addOldBackups(t *testing.T, s *Scheduler, serverID, dir string) {
	t.Helper()
	made := time.Now().AddDate(0, 0, -25)
	for _, name := range []string{"srv_a.zip", "srv_b.zip", "srv_c.zip", "srv_unrecorded.zip"} {
		path := filepath.Join(dir, name)
		requireNoErr(t, os.WriteFile(path, nil, 0o600))
		requireNoErr(t, os.Chtimes(path, made, made))
		if name != "srv_unrecorded.zip" {
			requireNoErr(t, s.store.CreateBackupRecord(context.Background(), &storage.BackupRecord{
				ID: name, ServerID: serverID, Name: name, Path: path, Status: "complete", CreatedAt: made,
			}))
		}
	}
}

// beforeEachDelete runs fn before a backup record is deleted. An error refuses
// the delete.
func beforeEachDelete(t *testing.T, s *Scheduler, fn func(n int) error) (deletes *int) {
	t.Helper()
	deletes = new(int)
	requireNoErr(t, s.store.DB().Callback().Delete().Before("gorm:delete").Register("test:delete", func(tx *gorm.DB) {
		*deletes++
		if err := fn(*deletes); err != nil {
			_ = tx.AddError(err)
		}
	}))
	return deletes
}

func checkLeft(t *testing.T, s *Scheduler, serverID, dir string, wantRecords int, wantFiles ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	requireNoErr(t, err)
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	if !slices.Equal(files, wantFiles) {
		t.Errorf("archives left: %v; want %v", files, wantFiles)
	}
	recs, err := s.store.ListBackupRecords(context.Background(), serverID, 0)
	requireNoErr(t, err)
	if len(recs) != wantRecords {
		t.Errorf("%d records left; want %d", len(recs), wantRecords)
	}
}

// TestPruneGoesOnAfterAFailedDelete: a record that cannot be deleted does not
// keep the other old backups, nor an old archive without a record.
func TestPruneGoesOnAfterAFailedDelete(t *testing.T) {
	refused := errors.New("the record cannot be deleted")
	for _, tc := range []struct {
		name            string
		failing         int // the first deletes that fail
		pruned, records int
	}{
		{"one record", 1, 3, 3},
		{"every record", 4, 0, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, server, dir := pruneFixture(t)
			addOldBackups(t, s, server.ID, dir)
			deletes := beforeEachDelete(t, s, func(n int) error {
				if n <= tc.failing {
					return refused
				}
				return nil
			})
			pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 1, 1, 1)
			if pruned != tc.pruned || *deletes != 4 || !errors.Is(err, refused) {
				t.Errorf("pruned %d with %d deletes, %v; want %d with 4, and the first error", pruned, *deletes, err, tc.pruned)
			}
			checkLeft(t, s, server.ID, dir, tc.records, "srv_locked.zip", "srv_new.zip")
		})
	}
}

// TestPruneEndsWithTheTimeOfTheRun: no further record is deleted after the
// deadline of the run, whether or not its caller is still there. The archives on
// disk are still cleaned up.
func TestPruneEndsWithTheTimeOfTheRun(t *testing.T) {
	for _, callerLeft := range []bool{false, true} {
		t.Run(fmt.Sprintf("caller left %v", callerLeft), func(t *testing.T) {
			s, server, dir := pruneFixture(t)
			addOldBackups(t, s, server.ID, dir)
			caller, leave := context.WithCancel(context.Background())
			defer leave()
			deadline := time.Now().Add(2 * time.Second)
			run, cancel := context.WithDeadline(caller, deadline)
			defer cancel()
			if callerLeft {
				leave()
			}
			deletes := beforeEachDelete(t, s, func(int) error {
				time.Sleep(time.Until(deadline.Add(10 * time.Millisecond)))
				return nil
			})
			pruned, err := s.pruneServerBackups(run, server, dir, "srv_", 1, 1, 1)
			if pruned != 1 || *deletes != 1 || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("pruned %d with %d deletes, %v; want 1 with 1, and the deadline", pruned, *deletes, err)
			}
			checkLeft(t, s, server.ID, dir, 5, "srv_locked.zip", "srv_new.zip")
		})
	}
}

// TestPruneKeepsABackupLockedMeanwhile locks a backup after the prune has read
// the records, and before it reads the locked ones.
func TestPruneKeepsABackupLockedMeanwhile(t *testing.T) {
	s, server, dir := pruneFixture(t)
	var once sync.Once
	var lockErr error
	requireNoErr(t, s.store.DB().Callback().Query().After("gorm:query").Register("test:lock", func(tx *gorm.DB) {
		if tx.Statement.Table == "backup_records" {
			once.Do(func() { lockErr = s.store.SetBackupLocked(context.Background(), "srv_old.zip", true) })
		}
	}))
	pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 1, 1, 1)
	requireNoErr(t, lockErr)
	if pruned != 0 || err != nil {
		t.Errorf("pruned %d, %v; want none", pruned, err)
	}
	checkBackups(t, s, dir, map[string]bool{"srv_locked.zip": true, "srv_old.zip": true, "srv_new.zip": true})
}

// TestPruneKnowsEveryLockedBackup: every locked archive is kept, whether its
// record is marked, its name says so, or its record has no path.
func TestPruneKnowsEveryLockedBackup(t *testing.T) {
	s, server, dir := pruneFixture(t)
	ctx := context.Background()
	add := func(name, file string, made time.Time) {
		path := filepath.Join(dir, file)
		requireNoErr(t, os.WriteFile(path, nil, 0o600))
		requireNoErr(t, os.Chtimes(path, made, made))
		requireNoErr(t, s.store.CreateBackupRecord(ctx, &storage.BackupRecord{
			ID: name, ServerID: server.ID, Name: name, Path: path, Status: "complete", CreatedAt: made,
		}))
	}
	add("srv_named.locked.zip", "srv_named.zip", time.Now().AddDate(0, 0, -30))
	add("srv_nopath.zip", "srv_nopath.zip", time.Now().AddDate(0, 0, -30))
	requireNoErr(t, s.store.DB().Model(&storage.BackupRecord{}).Where("id = ?", "srv_nopath.zip").
		Updates(map[string]any{"locked": true, "path": ""}).Error)
	for i := range 120 {
		name := fmt.Sprintf("srv_%03d.zip", i)
		add(name, name, time.Now())
	}
	_, err := s.pruneServerBackups(ctx, server, dir, "srv_", 0, 1, 50)
	requireNoErr(t, err)
	for _, file := range []string{"srv_locked.zip", "srv_named.zip", "srv_nopath.zip"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Errorf("a locked archive is gone: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "srv_old.zip")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an old archive that is not locked: %v; want it gone", err)
	}
}

// TestPruneDoesNotNeedItsCaller: the prune of a finished backup reads and removes
// records under its own time limit.
func TestPruneDoesNotNeedItsCaller(t *testing.T) {
	s, server, dir := pruneFixture(t)
	ctx, leave := context.WithCancel(context.Background())
	leave()
	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1)
	if pruned != 1 || err != nil {
		t.Errorf("pruned %d, %v; want 1", pruned, err)
	}
	checkBackups(t, s, dir, map[string]bool{"srv_locked.zip": true, "srv_old.zip": false, "srv_new.zip": true})
}
