// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
)

// The rules the backup guide gives for the retention options
// (docs/carbon-panel/src/content/docs/guides/backups.mdx). Each row of
// retentionRows names the one that decides it.
const (
	ruleKeepForever = "retention 0 keeps forever and max 0 is unlimited"
	ruleExpiry      = "backups older than the retention are deleted"
	ruleNewest      = "the most recent backup is always kept"
	ruleFloor       = "age-based expiry never reduces the count below min"
	ruleCap         = "max is a hard cap, oldest deleted first"
	ruleUnderCap    = "a cap that is not exceeded deletes nothing"
	ruleCapOverMin  = "max takes precedence over min"
)

// retentionArchives are the backups every row starts with, newest first. A
// retention of 25 days expires the two oldest, and one of 5 days expires all.
// Like the archives of a backup task, their names sort oldest first, so a
// prune that kept them in name order would keep the wrong ones.
var retentionArchives = []struct {
	name string
	days int
}{
	{"srv_4_10d.zip", 10},
	{"srv_3_20d.zip", 20},
	{"srv_2_30d.zip", 30},
	{"srv_1_40d.zip", 40},
}

// otherTaskArchive belongs to another backup name. Retention is scoped to the
// name, so no row may remove it, however old it is.
const otherTaskArchive = "other_90d.zip"

// retentionRows covers min 0, 1, 2 and more than the number of backups, with
// max off, below, equal to and above min, and with retention off, expiring
// some and expiring all. keep is how many backups are left; they must be the
// newest.
var retentionRows = []struct {
	retentionDays, minBackups, maxBackups int
	keep                                  int
	rule                                  string
}{
	// Retention off.
	{0, 0, 0, 4, ruleKeepForever},
	{0, 2, 0, 4, ruleKeepForever},
	{0, 5, 0, 4, ruleKeepForever},
	{0, 0, 2, 2, ruleCap},
	{0, 1, 2, 2, ruleCap},
	{0, 2, 2, 2, ruleCap},
	{0, 2, 1, 1, ruleCapOverMin},
	{0, 5, 3, 3, ruleCapOverMin},
	{0, 2, 4, 4, ruleUnderCap},
	{0, 2, 6, 4, ruleUnderCap},

	// Retention expires the two oldest.
	{25, 0, 0, 2, ruleExpiry},
	{25, 1, 0, 2, ruleExpiry},
	{25, 2, 0, 2, ruleExpiry},
	{25, 3, 0, 3, ruleFloor},
	{25, 5, 0, 4, ruleFloor},
	{25, 0, 1, 1, ruleCap},
	{25, 1, 3, 2, ruleExpiry},
	{25, 2, 3, 2, ruleExpiry},
	{25, 3, 1, 1, ruleCapOverMin},
	{25, 3, 3, 3, ruleFloor},
	{25, 3, 4, 3, ruleFloor},
	{25, 5, 3, 3, ruleCapOverMin},

	// Retention expires every backup.
	{5, 0, 0, 1, ruleNewest},
	{5, 1, 0, 1, ruleFloor},
	{5, 2, 0, 2, ruleFloor},
	{5, 5, 0, 4, ruleFloor},
	{5, 0, 3, 1, ruleNewest},
	{5, 2, 1, 1, ruleCapOverMin},
	{5, 2, 2, 2, ruleFloor},
	{5, 2, 3, 2, ruleFloor},
	{5, 3, 2, 2, ruleCapOverMin},
	{5, 5, 3, 3, ruleCapOverMin},
}

// writeRetentionArchives writes the archives into dir with their ages, oldest
// first, and passes each to record.
func writeRetentionArchives(t *testing.T, dir string, record func(name, path string, made time.Time)) {
	t.Helper()
	write := func(name string, days int) {
		path, made := filepath.Join(dir, name), time.Now().AddDate(0, 0, -days)
		requireNoErr(t, os.WriteFile(path, []byte(name), 0o600))
		requireNoErr(t, os.Chtimes(path, made, made))
		record(name, path, made)
	}
	write(otherTaskArchive, 90)
	for _, archive := range slices.Backward(retentionArchives) {
		write(archive.name, archive.days)
	}
}

// wantLeft is the other task's archive and the newest keep archives, sorted
// by name.
func wantLeft(keep int) []string {
	left := []string{otherTaskArchive}
	for _, archive := range retentionArchives[:keep] {
		left = append(left, archive.name)
	}
	slices.Sort(left)
	return left
}

func archivesLeft(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	requireNoErr(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestPruneBackupsFloorAndCap: the archives on disk follow the documented
// retention rules, and the ones kept are the newest.
func TestPruneBackupsFloorAndCap(t *testing.T) {
	for _, row := range retentionRows {
		t.Run(fmt.Sprintf("retention=%d/min=%d/max=%d", row.retentionDays, row.minBackups, row.maxBackups), func(t *testing.T) {
			dir := t.TempDir()
			writeRetentionArchives(t, dir, func(string, string, time.Time) {})

			pruned, err := pruneBackups(dir, "srv_", row.retentionDays, row.minBackups, row.maxBackups)
			requireNoErr(t, err)
			if wantPruned := len(retentionArchives) - row.keep; pruned != wantPruned {
				t.Errorf("pruned %d; want %d: %s", pruned, wantPruned, row.rule)
			}
			if left, want := archivesLeft(t, dir), wantLeft(row.keep); !slices.Equal(left, want) {
				t.Errorf("archives left: %v; want %v: %s", left, want, row.rule)
			}
		})
	}
}

// TestPruneServerBackupsFloorAndCap: the backup records and their archives
// follow the same rules.
func TestPruneServerBackupsFloorAndCap(t *testing.T) {
	s, _, _ := consistencyFixture(t)
	ctx := context.Background()
	for i, row := range retentionRows {
		t.Run(fmt.Sprintf("retention=%d/min=%d/max=%d", row.retentionDays, row.minBackups, row.maxBackups), func(t *testing.T) {
			// The records of a server are pruned together, so each row has
			// its own server.
			server := &storage.Server{ID: fmt.Sprintf("srv-row-%d", i)}
			dir := t.TempDir()
			writeRetentionArchives(t, dir, func(name, path string, made time.Time) {
				requireNoErr(t, s.store.CreateBackupRecord(ctx, &storage.BackupRecord{
					ID: server.ID + "/" + name, ServerID: server.ID, Name: name, Path: path,
					Status: "complete", CreatedAt: made,
				}))
			})

			pruned, err := s.pruneServerBackups(ctx, server, dir, "srv_", row.retentionDays, row.minBackups, row.maxBackups)
			requireNoErr(t, err)
			if wantPruned := len(retentionArchives) - row.keep; pruned != wantPruned {
				t.Errorf("pruned %d; want %d: %s", pruned, wantPruned, row.rule)
			}
			want := wantLeft(row.keep)
			recs, err := s.store.ListBackupRecords(ctx, server.ID, 0)
			requireNoErr(t, err)
			records := make([]string, 0, len(recs))
			for _, rec := range recs {
				records = append(records, rec.Name)
			}
			slices.Sort(records)
			if !slices.Equal(records, want) {
				t.Errorf("records left: %v; want %v: %s", records, want, row.rule)
			}
			if left := archivesLeft(t, dir); !slices.Equal(left, want) {
				t.Errorf("archives left: %v; want %v: %s", left, want, row.rule)
			}
		})
	}
}
