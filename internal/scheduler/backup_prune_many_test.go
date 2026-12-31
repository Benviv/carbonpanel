// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"gorm.io/gorm"
)

// addDailyBackups makes n backups named prefix_000.zip onwards, the first made
// at newest and each one a day older than the one before.
func addDailyBackups(t *testing.T, s *Scheduler, serverID, dir, prefix, status string, n int, newest time.Time) {
	t.Helper()
	for i := range n {
		addBackup(t, s, serverID, dir, fmt.Sprintf("%s_%03d.zip", prefix, i), status, newest.AddDate(0, 0, -i))
	}
}

// checkEveryRecordHasItsArchive counts the records of a server and the archives
// in dir, however many there are, and reports each record without an archive.
func checkEveryRecordHasItsArchive(t *testing.T, s *Scheduler, serverID, dir string, want int) {
	t.Helper()
	var names []string
	requireNoErr(t, s.store.DB().Model(&storage.BackupRecord{}).Where("server_id = ?", serverID).
		Order("created_at DESC").Pluck("name", &names).Error)
	var without []string
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			without = append(without, name)
		}
	}
	archives, err := filepath.Glob(filepath.Join(dir, "*.zip"))
	requireNoErr(t, err)
	if len(names) != want || len(archives) != want || len(without) != 0 {
		t.Errorf("%d records and %d archives; want %d of each. %d records have no archive: %v",
			len(names), len(archives), want, len(without), without)
	}
}

// TestPruneSeesEveryBackupRecord: a server can have more backups than one page
// of its list. The prune removes the record of every backup it removes, and
// keeps the archive of every backup it keeps.
func TestPruneSeesEveryBackupRecord(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		retentionDays, minBackups, maxBackups int
		alreadyWithoutArchive, want           int
	}{
		{"expired", 120, 1, 0, 0, 120},
		{"over a cap above one hundred", 0, 1, 110, 0, 110},
		{"over a cap below one hundred", 0, 1, 50, 0, 50},
		// Nothing to prune: these two pass with the list of 100 as well.
		{"inside the cap", 0, 1, 130, 0, 130},
		{"not expired", 130, 1, 0, 0, 130},
		// An earlier prune removed the oldest archives and left their records.
		{"over a cap, with the oldest archives already gone", 0, 1, 110, 20, 110},
		{"expired, with the oldest archives already gone", 120, 1, 0, 10, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, server, _ := consistencyFixture(t)
			dir := t.TempDir()
			// The newest is half a day old, so the 121st is past 120 days and
			// the 120th is not, whatever the clocks did in between.
			addDailyBackups(t, s, server.ID, dir, "srv", "complete", 130, time.Now().Add(-12*time.Hour))
			for i := 130 - tc.alreadyWithoutArchive; i < 130; i++ {
				requireNoErr(t, os.Remove(filepath.Join(dir, fmt.Sprintf("srv_%03d.zip", i))))
			}

			pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", tc.retentionDays, tc.minBackups, tc.maxBackups)
			if pruned != 130-tc.want || err != nil {
				t.Errorf("pruned %d, %v; want %d", pruned, err, 130-tc.want)
			}
			checkEveryRecordHasItsArchive(t, s, server.ID, dir, tc.want)
			kept := map[string]bool{"srv_000.zip": true, fmt.Sprintf("srv_%03d.zip", tc.want-1): true}
			if tc.want < 130 {
				kept[fmt.Sprintf("srv_%03d.zip", tc.want)] = false
				kept["srv_129.zip"] = false
			}
			checkBackups(t, s, dir, kept)
		})
	}
}

// TestPruneSeesTheBackupsOfATaskBehindAnothers: the backups of every task of a
// server are in one list. A task that runs seldom still has its own old
// backups pruned when another task has made a hundred since.
func TestPruneSeesTheBackupsOfATaskBehindAnothers(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	dir := t.TempDir()
	addDailyBackups(t, s, server.ID, dir, "hourly", "complete", 100, time.Now().Add(-time.Minute))
	addDailyBackups(t, s, server.ID, dir, "weekly", "complete", 4, time.Now().AddDate(0, 0, -200))

	pruned, err := s.pruneServerBackups(context.Background(), server, dir, "weekly_", 0, 1, 2)
	if pruned != 2 || err != nil {
		t.Errorf("pruned %d, %v; want 2", pruned, err)
	}
	checkEveryRecordHasItsArchive(t, s, server.ID, dir, 102)
	checkBackups(t, s, dir, map[string]bool{
		"weekly_000.zip": true, "weekly_001.zip": true, "weekly_002.zip": false, "weekly_003.zip": false,
		"hourly_000.zip": true, "hourly_099.zip": true,
	})
}

// TestPruneKeepsTheNewestCompleteBackupBehindAHundredOthers: the last verified
// copy is kept wherever it is in the list, with its archive.
func TestPruneKeepsTheNewestCompleteBackupBehindAHundredOthers(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	dir := t.TempDir()
	addDailyBackups(t, s, server.ID, dir, "srv", "failed", 101, time.Now().Add(-time.Minute))
	addBackup(t, s, server.ID, dir, "srv_good.zip", "complete", time.Now().AddDate(0, 0, -200))

	pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 0, 1, 1)
	if pruned != 100 || err != nil {
		t.Errorf("pruned %d, %v; want 100", pruned, err)
	}
	checkEveryRecordHasItsArchive(t, s, server.ID, dir, 2)
	checkBackups(t, s, dir, map[string]bool{"srv_000.zip": true, "srv_001.zip": false, "srv_100.zip": false, "srv_good.zip": true})
}

// TestPruneKeepsALockedBackupBehindAHundredOthers: a locked backup is kept
// wherever it is in the list, and the unlocked ones around it are pruned.
func TestPruneKeepsALockedBackupBehindAHundredOthers(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	dir := t.TempDir()
	ctx := context.Background()
	addDailyBackups(t, s, server.ID, dir, "srv", "complete", 106, time.Now().Add(-time.Minute))
	requireNoErr(t, s.store.SetBackupLocked(ctx, "srv_103.zip", true))

	pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", 0, 1, 5)
	if pruned != 100 || err != nil {
		t.Errorf("pruned %d, %v; want 100", pruned, err)
	}
	checkEveryRecordHasItsArchive(t, s, server.ID, dir, 6)
	checkBackups(t, s, dir, map[string]bool{
		"srv_004.zip": true, "srv_005.zip": false, "srv_102.zip": false, "srv_103.zip": true, "srv_104.zip": false, "srv_105.zip": false,
	})
}

// TestBackupPrunesExpiredBackupsBehindAHundredOthers: a backup started from the
// panel keeps backups for seven days, and the test asks for the same. With more
// than a hundred inside those seven days, the ones that expire are removed with
// their records.
func TestBackupPrunesExpiredBackupsBehindAHundredOthers(t *testing.T) {
	s, server, sender := consistencyFixture(t)
	s.sender = sender
	ctx := context.Background()
	dir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	requireNoErr(t, os.MkdirAll(dir, 0o700))
	// 110 backups an hour apart, the oldest under five days old, and ten
	// that are a month old and more.
	for i := range 110 {
		addBackup(t, s, server.ID, dir, fmt.Sprintf("nightly_new_%03d.zip", i), "complete", time.Now().Add(-time.Duration(i+1)*time.Hour))
	}
	addDailyBackups(t, s, server.ID, dir, "nightly_old", "complete", 10, time.Now().AddDate(0, 0, -30))

	_, _, err := s.RunManualBackup(ctx, server, BackupTaskConfig{BackupName: "nightly", Compress: true, RetentionDays: 7, MinBackups: 1})
	requireNoErr(t, err)
	checkEveryRecordHasItsArchive(t, s, server.ID, dir, 111)
	checkBackups(t, s, dir, map[string]bool{"nightly_new_109.zip": true, "nightly_old_000.zip": false, "nightly_old_009.zip": false})
}

// TestPruneCatchesUpOverSeveralRuns: the prune runs while world saves are off
// or the server is stopped, so one run removes at most a hundred backups, the
// oldest. A backup that is due and left for a later run keeps its archive. The
// runs end where one prune without that limit would.
func TestPruneCatchesUpOverSeveralRuns(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		backups                               int
		retentionDays, minBackups, maxBackups int
		// The records left after each run, and how many runs said they left some.
		left    []int
		lateFor int
	}{
		{"over a cap", 250, 0, 1, 10, []int{150, 50, 10, 10}, 2},
		{"expired", 250, 20, 1, 0, []int{150, 50, 20, 20}, 2},
		{"one more than a run removes", 111, 0, 1, 10, []int{11, 10, 10}, 1},
		{"as many as a run removes", 110, 0, 1, 10, []int{10, 10}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, server, _ := consistencyFixture(t)
			var logged bytes.Buffer
			s.log.SetOutput(&logged)
			dir := t.TempDir()
			addDailyBackups(t, s, server.ID, dir, "srv", "complete", tc.backups, time.Now().Add(-12*time.Hour))

			before := tc.backups
			for run, want := range tc.left {
				pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", tc.retentionDays, tc.minBackups, tc.maxBackups)
				if pruned != before-want || pruned > maxBackupsPrunedPerRun || err != nil {
					t.Errorf("run %d pruned %d, %v; want %d", run+1, pruned, err, before-want)
				}
				// The newest are left, each with its archive, and the oldest are gone.
				checkEveryRecordHasItsArchive(t, s, server.ID, dir, want)
				kept := map[string]bool{"srv_000.zip": true, fmt.Sprintf("srv_%03d.zip", want-1): true}
				if want < tc.backups {
					kept[fmt.Sprintf("srv_%03d.zip", want)] = false
				}
				checkBackups(t, s, dir, kept)
				before = want
			}
			if said := strings.Count(logged.String(), "for later runs"); said != tc.lateFor {
				t.Errorf("%d runs said they left backups for later; want %d:\n%s", said, tc.lateFor, logged.String())
			}
			if tc.lateFor > 0 && !strings.Contains(logged.String(), fmt.Sprintf("leaves %d for later runs", tc.backups-tc.left[len(tc.left)-1]-maxBackupsPrunedPerRun)) {
				t.Errorf("the first run did not say how many it left:\n%s", logged.String())
			}
		})
	}
}

// TestPruneDeletesTheS3CopyOnlyOfABackupItRemoves: the copy in S3 goes with the
// record, in the run that removes the record. A backup that is kept, or that
// is due and left for a later run, keeps its copy.
func TestPruneDeletesTheS3CopyOnlyOfABackupItRemoves(t *testing.T) {
	s, server, _ := consistencyFixture(t)
	var mu sync.Mutex
	var deleted, other []string
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodHead && r.URL.Path == "/backups/offsite/srv_000.zip" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodDelete {
			other = append(other, r.Method+" "+r.URL.Path)
			return
		}
		deleted = append(deleted, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer bucket.Close()
	s.appConfig.Storage.S3 = appconfig.S3Config{
		Enabled: true, Bucket: "backups", ForcePathStyle: true,
		Endpoint: bucket.URL, AccessKey: "fixture", SecretKey: "fixture",
	}
	dir := t.TempDir()
	addDailyBackups(t, s, server.ID, dir, "srv", "complete", 205, time.Now().Add(-12*time.Hour))
	requireNoErr(t, s.store.DB().Model(&storage.BackupRecord{}).Where("server_id = ?", server.ID).
		Update("remote_key", gorm.Expr("'offsite/' || name")).Error)

	// 200 are over the cap of five: srv_005 to srv_204.
	for run, oldest := range []int{105, 5} {
		pruned, err := s.pruneServerBackups(context.Background(), server, dir, "srv_", 0, 1, 5)
		if pruned != 100 || err != nil {
			t.Errorf("run %d pruned %d, %v; want 100", run+1, pruned, err)
		}
		want := make([]string, 0, 100)
		for i := oldest; i < oldest+100; i++ {
			want = append(want, fmt.Sprintf("/backups/offsite/srv_%03d.zip", i))
		}
		mu.Lock()
		slices.Sort(deleted)
		if !slices.Equal(deleted, want) || len(other) != 0 {
			t.Errorf("run %d deleted %d copies in S3, %v; want the 100 from srv_%03d. Other requests: %v", run+1, len(deleted), deleted, oldest, other)
		}
		deleted = nil
		mu.Unlock()
		checkEveryRecordHasItsArchive(t, s, server.ID, dir, oldest)
	}
}
