// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/files"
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
// deadline of the run, whether or not its caller is still there. The disk pass
// removes unrecorded archives and keeps the archives of unstarted deletions.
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
			remaining, err := s.store.ListAllBackupRecords(context.Background(), server.ID)
			requireNoErr(t, err)
			if len(remaining) != 5 {
				t.Errorf("records remaining = %d, want 5", len(remaining))
			}
			for _, record := range remaining {
				if _, err := os.Stat(record.Path); err != nil {
					t.Errorf("unstarted deletion lost archive %s: %v", record.Name, err)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "srv_unrecorded.zip")); !os.IsNotExist(err) {
				t.Errorf("unrecorded archive stat = %v, want absent", err)
			}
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

// addBackup makes an archive in dir and its record, both dated made.
func addBackup(t *testing.T, s *Scheduler, serverID, dir, name, status string, made time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	requireNoErr(t, os.WriteFile(path, []byte(name), 0o600))
	requireNoErr(t, os.Chtimes(path, made, made))
	requireNoErr(t, s.store.CreateBackupRecord(context.Background(), &storage.BackupRecord{
		ID: name, ServerID: serverID, Name: name, Path: path, Status: status, CreatedAt: made,
	}))
}

// TestPruneKeepsTheArchiveOfTheNewestCompleteBackup: a restore that fails or
// is interrupted marks the backup it used. When that backup is the newest,
// the newest complete one is kept as well, and so is its archive.
func TestPruneKeepsTheArchiveOfTheNewestCompleteBackup(t *testing.T) {
	for _, status := range []string{"failed", storage.BackupStatusRestoring} {
		for _, tc := range []struct {
			name                                  string
			retentionDays, minBackups, maxBackups int
		}{
			{"expired", 5, 0, 0},
			{"expired with a floor of one", 5, 1, 0},
			{"over the cap", 0, 0, 1},
		} {
			t.Run(status+"/"+tc.name, func(t *testing.T) {
				s, server, _ := consistencyFixture(t)
				dir := t.TempDir()
				addBackup(t, s, server.ID, dir, "srv_old.zip", "complete", time.Now().AddDate(0, 0, -30))
				addBackup(t, s, server.ID, dir, "srv_good.zip", "complete", time.Now().AddDate(0, 0, -20))
				addBackup(t, s, server.ID, dir, "srv_tried.zip", status, time.Now().AddDate(0, 0, -10))

				pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", tc.retentionDays, tc.minBackups, tc.maxBackups)
				if pruned != 1 || err != nil {
					t.Errorf("pruned %d, %v; want 1", pruned, err)
				}
				checkBackups(t, s, dir, map[string]bool{"srv_old.zip": false, "srv_good.zip": true, "srv_tried.zip": true})
			})
		}
	}
}

// TestPruneKeepsRecordedArchivesBesideOnesWithoutARecord: an archive without a
// record is counted with the others, newest first. Three of them fill a cap of
// three. They do not push out the archives of the three records that are kept,
// and an older one still goes. A record names its archive by its path or by
// its own name, with or without the extension, as a locked one does.
func TestPruneKeepsRecordedArchivesBesideOnesWithoutARecord(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	dir := t.TempDir()
	ctx := context.Background()
	for name, days := range map[string]int{"srv_0.zip": 8, "srv_1.zip": 10, "srv_2.zip": 20, "srv_3.zip": 30} {
		addBackup(t, s, server.ID, dir, name, "complete", time.Now().AddDate(0, 0, -days))
	}
	// Two records have only a name, one of them without the extension, and
	// one has only its path.
	for id, change := range map[string]map[string]any{
		"srv_0.zip": {"path": "", "name": "srv_0"}, "srv_1.zip": {"path": ""}, "srv_2.zip": {"name": "second"},
	} {
		changed := s.store.DB().Model(&storage.BackupRecord{}).Where("id = ?", id).Updates(change)
		if changed.Error != nil || changed.RowsAffected != 1 {
			t.Fatalf("%s: changed %d records, %v", id, changed.RowsAffected, changed.Error)
		}
	}
	for name, days := range map[string]int{"srv_new_a.zip": 4, "srv_new_b.zip": 5, "srv_new_c.zip": 6, "srv_older.zip": 25} {
		path, made := filepath.Join(dir, name), time.Now().AddDate(0, 0, -days)
		requireNoErr(t, os.WriteFile(path, nil, 0o600))
		requireNoErr(t, os.Chtimes(path, made, made))
	}

	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 0, 1, 3)
	if pruned != 1 || err != nil {
		t.Errorf("pruned %d, %v; want 1", pruned, err)
	}
	checkBackups(t, s, dir, map[string]bool{"srv_0.zip": true, "srv_1.zip": true, "srv_2.zip": true, "srv_3.zip": false})
	checkLeft(t, s, server.ID, dir, 3, "srv_0.zip", "srv_1.zip", "srv_2.zip", "srv_new_a.zip", "srv_new_b.zip", "srv_new_c.zip")
}

// failBackupRecordInserts makes every insert of a backup record fail.
func failBackupRecordInserts(t *testing.T, s *Scheduler) {
	t.Helper()
	requireNoErr(t, s.store.DB().Callback().Create().Before("gorm:create").Register("test:no-record", func(tx *gorm.DB) {
		if tx.Statement.Table == "backup_records" {
			_ = tx.AddError(errors.New("the record cannot be stored"))
		}
	}))
}

// A failed catalog insert leaves a verified local archive with no usable
// catalog identity. Publication and retention wait for a recorded backup.
func TestBackupKeepsEarlierArchivesWhenItsRecordIsNotStored(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	addBackup(t, s, server.ID, dir, "nightly_old.zip", "complete", time.Now().AddDate(0, 0, -30))
	failBackupRecordInserts(t, s)
	var uploads atomic.Int32
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	s.appConfig.Storage.S3.DeleteLocalCopy = true

	output, made, err := s.RunManualBackup(t.Context(), server, BackupTaskConfig{
		BackupName: "nightly", Compress: true, RetentionDays: 7, MinBackups: 1,
	})
	requireNoErr(t, err)
	if made != nil || !strings.Contains(output, "catalog: FAILED") || !strings.Contains(output, "offsite: skipped") {
		t.Errorf("want a local archive with no catalog identity and a clear report, got %+v, %s", made, output)
	}
	if got := uploads.Load(); got != 0 {
		t.Errorf("attempted %d offsite requests without a record", got)
	}
	archives, err := filepath.Glob(filepath.Join(dir, "nightly_*-*.zip"))
	requireNoErr(t, err)
	if len(archives) != 1 {
		t.Fatalf("expected the new local archive, got %v", archives)
	}
	digest, err := sha256File(archives[0])
	requireNoErr(t, err)
	sidecar, err := os.ReadFile(archives[0] + ".sha256")
	requireNoErr(t, err)
	if !strings.HasPrefix(string(sidecar), digest+"  ") {
		t.Errorf("the local archive does not match its checksum sidecar")
	}
	checkBackups(t, s, dir, map[string]bool{"nightly_old.zip": true})
}

// TestBackupKeepsItsArchiveBehindAFailedRecordDatedLater: the clock was set
// back, so an earlier backup is dated after the one just made, and a restore of
// it failed. The new backup is the newest complete one. Retention keeps its
// record, and must keep its archive.
func TestBackupKeepsItsArchiveBehindAFailedRecordDatedLater(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	addBackup(t, s, server.ID, dir, "nightly_later.zip", "failed", time.Now().AddDate(0, 0, 1))

	_, made, err := s.RunManualBackup(context.Background(), server, BackupTaskConfig{
		BackupName: "nightly", Compress: true, MaxBackups: 1,
	})
	requireNoErr(t, err)
	if _, err := s.store.GetBackupRecord(context.Background(), made.ID); err != nil {
		t.Errorf("the record of the new backup: %v", err)
	}
	if _, err := os.Stat(made.Path); err != nil {
		t.Errorf("the archive of the new backup: %v", err)
	}
	checkBackups(t, s, dir, map[string]bool{"nightly_later.zip": true})
}

// TestBackupKeepsEarlierArchivesBesideOneLeftByAFailedRun: a backup that fails
// after its archive is written leaves the archive without a record. The next
// backup counts it on disk, where it is newer than the earlier backups. The
// ones retention keeps must keep their archives.
func TestBackupKeepsEarlierArchivesBesideOneLeftByAFailedRun(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	ctx := context.Background()
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	addBackup(t, s, server.ID, dir, "nightly_1.zip", "complete", time.Now().AddDate(0, 0, -3))
	addBackup(t, s, server.ID, dir, "nightly_2.zip", "complete", time.Now().AddDate(0, 0, -2))
	config := BackupTaskConfig{BackupName: "nightly", Compress: true, MaxBackups: 3}

	// The run fails on the encryption key, after the archive is in place.
	s.appConfig.Storage.BackupEncryption = appconfig.BackupEncryptionConfig{KeyID: "key-1", Key: "not a key"}
	if _, _, err := s.RunManualBackup(ctx, server, config); err == nil {
		t.Fatal("the backup with a key that cannot be read succeeded")
	}
	s.appConfig.Storage.BackupEncryption = appconfig.BackupEncryptionConfig{}
	left, err := filepath.Glob(filepath.Join(dir, "nightly_*-*.zip"))
	requireNoErr(t, err)
	if len(left) != 1 {
		t.Fatalf("archives left by the failed run: %v; want one", left)
	}
	// It failed a day ago. Two runs in one second would share a file name.
	leftover, made := filepath.Join(dir, "nightly_left.zip"), time.Now().AddDate(0, 0, -1)
	requireNoErr(t, os.Rename(left[0], leftover))
	requireNoErr(t, os.Chtimes(leftover, made, made))

	_, _, err = s.RunManualBackup(ctx, server, config)
	requireNoErr(t, err)
	checkBackups(t, s, dir, map[string]bool{"nightly_1.zip": true, "nightly_2.zip": true})
	recs, err := s.store.ListBackupRecords(ctx, server.ID, 0)
	requireNoErr(t, err)
	if len(recs) != 3 {
		t.Errorf("%d records; want the two earlier backups and the new one", len(recs))
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Errorf("the archive left by the failed run is the second newest, inside the cap of three: %v", err)
	}
}

func setPruneS3Endpoint(t *testing.T, s *Scheduler, handler http.Handler) {
	t.Helper()
	bucket := httptest.NewServer(handler)
	t.Cleanup(bucket.Close)
	s.appConfig.Storage.S3 = appconfig.S3Config{
		Enabled: true, Bucket: "backups", Endpoint: bucket.URL, ForcePathStyle: true,
		AccessKey: "fixture", SecretKey: "fixture",
	}
}

func TestPruneRetainsAnArchiveWhenItsOffsiteDeleteCannotRun(t *testing.T) {
	s, server, dir := pruneFixture(t)
	ctx := t.Context()
	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_old.zip", "remote-old", false))
	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_new.zip", "remote-new", false))
	_, err := s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1)
	if err == nil || !strings.Contains(err.Error(), "offsite storage is not configured") {
		t.Fatalf("unconfigured offsite deletion should be reported: %v", err)
	}
	want := map[string]bool{"srv_locked.zip": true, "srv_old.zip": true, "srv_new.zip": true}
	checkBackups(t, s, dir, want)

	var reject atomic.Bool
	reject.Store(true)
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/backups/remote-new" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodDelete || r.URL.Path != "/backups/remote-old" {
			t.Errorf("unexpected offsite request: %s %s", r.Method, r.URL.Path)
		}
		if reject.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if _, err = s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1); err == nil || !strings.Contains(err.Error(), "failed to delete remote backup") {
		t.Fatalf("the remote deletion refusal should be reported: %v", err)
	}
	checkBackups(t, s, dir, want)

	reject.Store(false)
	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1)
	requireNoErr(t, err)
	if pruned != 1 {
		t.Errorf("pruned %d after retry, want 1", pruned)
	}
	want["srv_old.zip"] = false
	checkBackups(t, s, dir, want)
}

func TestPruneKeepsTheLastOffsiteCopyUntilAnOffsiteReplacement(t *testing.T) {
	s, server, dir := pruneFixture(t)
	ctx := t.Context()
	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_old.zip", "remote-old", false))
	var deletes atomic.Int32
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/backups/remote-new" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodDelete || r.URL.Path != "/backups/remote-old" {
			t.Errorf("unexpected offsite request: %s %s", r.Method, r.URL.Path)
		}
		deletes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1)
	requireNoErr(t, err)
	if pruned != 0 || deletes.Load() != 0 {
		t.Errorf("removed %d backup records and tried %d offsite deletions with no replacement", pruned, deletes.Load())
	}
	want := map[string]bool{"srv_locked.zip": true, "srv_old.zip": true, "srv_new.zip": true}
	checkBackups(t, s, dir, want)

	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_new.zip", "remote-new", false))
	pruned, err = s.pruneServerBackups(ctx, server, dir, "srv_", 1, 1, 1)
	requireNoErr(t, err)
	if pruned != 1 || deletes.Load() != 1 {
		t.Errorf("removed %d backup records and tried %d offsite deletions, want one of each", pruned, deletes.Load())
	}
	want["srv_old.zip"] = false
	checkBackups(t, s, dir, want)
}

func TestPruneDoesNotTrustAStaleCompleteOffsiteRecord(t *testing.T) {
	s, server, dir := pruneFixture(t)
	ctx := t.Context()
	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_old.zip", "remote-old", false))
	requireNoErr(t, s.store.CommitBackupRemote(ctx, "srv_new.zip", "remote-new", false))
	requireNoErr(t, s.store.DB().Model(&storage.BackupRecord{}).Where("id = ?", "srv_new.zip").Update("size_bytes", 32).Error)
	var responseCode atomic.Int32
	var witnessSize atomic.Int64
	var oldExists atomic.Bool
	oldExists.Store(true)
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/backups/remote-new":
			w.Header().Set("Content-Length", fmt.Sprint(witnessSize.Load()))
			w.WriteHeader(int(responseCode.Load()))
		case r.Method == http.MethodDelete && r.URL.Path == "/backups/remote-old":
			oldExists.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected S3 request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusOK} {
		responseCode.Store(int32(status))
		witnessSize.Store(31)
		pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 0, 1, 1)
		if pruned != 0 || err == nil || !strings.Contains(err.Error(), "the protected copy could not be verified") {
			t.Fatalf("witness response %d: pruned %d, %v; expected refusal", status, pruned, err)
		}
		if !oldExists.Load() {
			t.Fatalf("witness response %d: previous known offsite object was removed", status)
		}
		checkBackups(t, s, dir, map[string]bool{"srv_old.zip": true, "srv_new.zip": true})
	}

	witnessSize.Store(32)
	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 0, 1, 1)
	requireNoErr(t, err)
	if pruned != 1 || oldExists.Load() {
		t.Fatalf("verified witness must permit retirement: pruned %d, previous object exists = %t", pruned, oldExists.Load())
	}
	checkBackups(t, s, dir, map[string]bool{"srv_old.zip": false, "srv_new.zip": true})
}

func TestBackupLongNameKeepsLegacyRetentionScope(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	name := strings.Repeat("nightly", 28) + "🌏west"
	legacyPrefix := files.SanitizePathName(name)
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	old, orphan, other := legacyPrefix+"_old.zip", legacyPrefix+"_orphan.zip", legacyPrefix+"-different_old.zip"
	then := time.Now().AddDate(0, 0, -20)
	addBackup(t, s, server.ID, dir, old, "complete", then)
	addBackup(t, s, server.ID, dir, other, "complete", then)
	orphanPath := filepath.Join(dir, orphan)
	requireNoErr(t, os.WriteFile(orphanPath, []byte("legacy archive"), 0o600))
	requireNoErr(t, os.Chtimes(orphanPath, then, then))
	config := BackupTaskConfig{BackupName: name, MaxBackups: 1}
	_, first, err := s.RunManualBackup(t.Context(), server, config)
	requireNoErr(t, err)
	if first == nil || len(first.Name+".partial") > 255 || !strings.Contains(first.Name, "_"+first.ID+".zip") {
		t.Fatalf("first archive does not fit with staging or carry its ID: %+v", first)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("legacy orphan still exists: %v", err)
	}
	checkBackups(t, s, dir, map[string]bool{old: false, other: true})
	if _, err := os.Stat(first.Path); err != nil {
		t.Fatalf("first new archive was not retained: %v", err)
	}
	_, second, err := s.RunManualBackup(t.Context(), server, config)
	requireNoErr(t, err)
	if second == nil || second.Name == first.Name || !strings.Contains(second.Name, "_"+second.ID+".zip") {
		t.Fatalf("expected independent archive identity; first %+v, second %+v", first, second)
	}
	checkBackups(t, s, dir, map[string]bool{other: true})
	if _, err := os.Stat(first.Path); !os.IsNotExist(err) {
		t.Fatalf("first new archive still exists: %v", err)
	}
	if _, err := s.store.GetBackupRecord(t.Context(), first.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("first new archive is still in the catalog: %v", err)
	}
	if _, err := os.Stat(second.Path); err != nil {
		t.Fatalf("second new archive was not retained: %v", err)
	}
	config.BackupName += "-sibling"
	_, sibling, err := s.RunManualBackup(t.Context(), server, config)
	requireNoErr(t, err)
	if sibling == nil || sibling.Name == second.Name {
		t.Fatalf("a distinct long task should create a separate archive: %+v", sibling)
	}
	if _, err := os.Stat(second.Path); err != nil {
		t.Fatalf("a neighboring long task pruned another task's archive: %v", err)
	}
}

func TestBackupReportsWhenAnUploadedCopyCannotBeCataloged(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	addBackup(t, s, server.ID, dir, "nightly_old.zip", "complete", time.Now().AddDate(0, 0, -30))
	requireNoErr(t, s.store.DB().Exec("CREATE TRIGGER refuse_offsite_catalog BEFORE UPDATE OF remote_key ON backup_records BEGIN SELECT RAISE(ABORT, 'offsite catalog unavailable'); END").Error)
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected offsite request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	s.appConfig.Storage.S3.DeleteLocalCopy = true
	output, made, err := s.RunManualBackup(t.Context(), server, BackupTaskConfig{BackupName: "nightly", Compress: true, MaxBackups: 1})
	requireNoErr(t, err)
	if made == nil {
		t.Fatal("catalog lost the local backup")
	}
	key := server.ID + "/" + made.Name
	if !strings.Contains(output, "catalog update FAILED after S3 upload ("+key+")") ||
		!strings.Contains(output, "Only the local copy is cataloged") || strings.Contains(output, "offsite: FAILED (") {
		t.Errorf("backup output must separate upload and catalog results: %s", output)
	}
	record, err := s.store.GetBackupRecord(t.Context(), made.ID)
	requireNoErr(t, err)
	if made.RemoteKey != "" || record.RemoteKey != "" || record.Path == "" {
		t.Errorf("backup and catalog should still point only to the local archive: %+v, %+v", made, record)
	}
	if _, err := os.Stat(record.Path); err != nil {
		t.Errorf("local backup did not survive the offsite catalog refusal: %v", err)
	}
	checkBackups(t, s, dir, map[string]bool{"nightly_old.zip": true})
}

func TestBackupSettlesAcceptedOffsiteUploadAfterCallerCancellation(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	setPruneS3Endpoint(t, s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected offsite request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	s.appConfig.Storage.S3.DeleteLocalCopy = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requireNoErr(t, s.store.DB().Callback().Update().Before("gorm:update").Register("test:cancel-catalog-caller", func(tx *gorm.DB) {
		updates, _ := tx.Statement.Dest.(map[string]any)
		if tx.Statement.Table == "backup_records" && updates["remote_key"] != nil {
			cancel()
		}
	}))

	output, made, err := s.RunManualBackup(ctx, server, BackupTaskConfig{BackupName: "nightly", Compress: true})
	requireNoErr(t, err)
	if ctx.Err() == nil {
		t.Fatal("fixture never canceled the caller during offsite catalog settlement")
	}
	if made == nil || !strings.Contains(output, "offsite: S3 (") {
		t.Fatalf("accepted upload should settle after cancellation: %+v, %s", made, output)
	}
	record, err := s.store.GetBackupRecord(t.Context(), made.ID)
	requireNoErr(t, err)
	if record.RemoteKey == "" || record.Path != "" {
		t.Errorf("catalog did not record the accepted remote-only copy: %+v", record)
	}
}
