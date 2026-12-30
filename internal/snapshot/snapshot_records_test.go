// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addSnapshotRecord records a snapshot of the given age with an archive and a
// checksum file in dir, and returns the archive's path.
func addSnapshotRecord(t *testing.T, store *storage.Store, dir, serverID, id string, age time.Duration) string {
	t.Helper()
	archive := filepath.Join(dir, id+".zip")
	for _, path := range []string{archive, archive + ".sha256"} {
		require.NoError(t, os.WriteFile(path, []byte("data"), 0o600))
	}
	require.NoError(t, store.CreateSnapshot(context.Background(), &storage.ServerSnapshot{
		ID: id, ServerID: serverID, Name: id, FilePath: archive, CreatedAt: time.Now().Add(-age),
	}))
	return archive
}

// holdInPlace puts a directory with something in it at path. Such a directory
// cannot be removed as a file, on any system. It returns what to call so that
// it can be.
func holdInPlace(t *testing.T, path string) (release func()) {
	t.Helper()
	require.NoError(t, os.RemoveAll(path))
	require.NoError(t, os.MkdirAll(path, 0o755))
	held := filepath.Join(path, "held")
	require.NoError(t, os.WriteFile(held, []byte("held"), 0o600))
	return func() { require.NoError(t, os.Remove(held)) }
}

func recordIDs(t *testing.T, e *Engine, serverID string) []string {
	t.Helper()
	snaps, err := e.ListSnapshots(context.Background(), serverID)
	require.NoError(t, err)
	ids := make([]string, 0, len(snaps))
	for _, s := range snaps {
		ids = append(ids, s.ID)
	}
	return ids
}

// linesAbout returns the log lines that hold the text.
func linesAbout(e *Engine, text string) []string {
	var lines []string
	for _, line := range e.log.GetRecentLogs() {
		if strings.Contains(line, text) {
			lines = append(lines, line)
		}
	}
	return lines
}

// Retention works from the records. A snapshot that is past retention and
// whose archive cannot be removed keeps its record, so that the next prune
// tries again. The record takes no place from a newer snapshot, and each prune
// says one line about it.
func TestPruneSnapshots_KeepsTheRecordOfAnArchiveItCannotRemove(t *testing.T) {
	e, store := newSnapshotTestEngine(t, 2)
	ctx := context.Background()
	dir := t.TempDir()
	const server = "srv-stuck"

	stuck := addSnapshotRecord(t, store, dir, server, "snap-stuck", 3*time.Hour)
	release := holdInPlace(t, stuck)
	older := addSnapshotRecord(t, store, dir, server, "snap-older", 2*time.Hour)
	newer := addSnapshotRecord(t, store, dir, server, "snap-newer", time.Hour)

	pruned, err := e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 0, pruned)
	assert.Equal(t, []string{"snap-newer", "snap-older", "snap-stuck"}, recordIDs(t, e, server))
	assert.DirExists(t, stuck)
	assert.FileExists(t, stuck+".sha256", "the checksum file stays with the archive it belongs to")
	said := linesAbout(e, "snap-stuck")
	require.Len(t, said, 1, "one line for a snapshot that cannot be removed: %v", said)
	assert.Contains(t, said[0], "ERROR")
	assert.Contains(t, said[0], "keeps its record")
	assert.Contains(t, said[0], stuck)

	// A newer snapshot pushes out the oldest that can go, and no more: the
	// kept record does not count against the two that are retained.
	newest := addSnapshotRecord(t, store, dir, server, "snap-newest", time.Minute)
	pruned, err = e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 1, pruned)
	assert.Equal(t, []string{"snap-newest", "snap-newer", "snap-stuck"}, recordIDs(t, e, server))
	assert.NoFileExists(t, older)
	assert.FileExists(t, newer)
	assert.FileExists(t, newest)
	assert.Len(t, linesAbout(e, "snap-stuck"), 2, "one more line for the second prune")

	// Once the archive can be removed, the next prune removes it.
	release()
	pruned, err = e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 1, pruned)
	assert.Equal(t, []string{"snap-newest", "snap-newer"}, recordIDs(t, e, server))
	assert.NoDirExists(t, stuck)
	assert.NoFileExists(t, stuck+".sha256")
}

// The age rule keeps the newest snapshot whatever its age. A record that was
// kept because its archive could not be removed is never that one: a newer
// snapshot is, and stays.
func TestPruneSnapshots_AKeptRecordIsNotTheNewestForTheAgeRule(t *testing.T) {
	e, store := newSnapshotTestEngine(t, 10)
	e.retentionDays = 7
	ctx := context.Background()
	dir := t.TempDir()
	const server = "srv-age"
	day := 24 * time.Hour

	old := addSnapshotRecord(t, store, dir, server, "snap-old", 14*day)
	stuck := addSnapshotRecord(t, store, dir, server, "snap-stuck", 10*day)
	holdInPlace(t, stuck)
	recent := addSnapshotRecord(t, store, dir, server, "snap-recent", 2*day)

	pruned, err := e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 1, pruned)
	assert.NoFileExists(t, old)
	assert.Equal(t, []string{"snap-recent", "snap-stuck"}, recordIDs(t, e, server))

	// The recent one grows older than the limit. It is still the newest.
	row, err := store.GetSnapshot(ctx, "snap-recent")
	require.NoError(t, err)
	row.CreatedAt = time.Now().Add(-8 * day)
	require.NoError(t, store.DB().Save(row).Error)

	pruned, err = e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 0, pruned)
	assert.FileExists(t, recent)
	assert.FileExists(t, recent+".sha256")
	assert.Equal(t, []string{"snap-recent", "snap-stuck"}, recordIDs(t, e, server))
	assert.Len(t, linesAbout(e, "snap-stuck"), 2, "the kept record is tried again by each prune")
}

// What a prune does with the two files of a snapshot that is past retention.
func TestPruneSnapshots_RemovesBothFilesOrKeepsTheRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare changes the files of the snapshot before the prune.
		prepare      func(t *testing.T, archive string)
		wantRecord   bool
		wantArchive  bool
		wantChecksum bool
	}{
		{name: "both files there", prepare: func(*testing.T, string) {}},
		{name: "the archive is already gone", prepare: func(t *testing.T, archive string) {
			require.NoError(t, os.Remove(archive))
		}},
		{name: "the checksum file is already gone", prepare: func(t *testing.T, archive string) {
			require.NoError(t, os.Remove(archive+".sha256"))
		}},
		{name: "the checksum file cannot be removed", prepare: func(t *testing.T, archive string) {
			holdInPlace(t, archive+".sha256")
		}, wantRecord: true, wantChecksum: true},
		{name: "the archive cannot be removed", prepare: func(t *testing.T, archive string) {
			holdInPlace(t, archive)
		}, wantRecord: true, wantArchive: true, wantChecksum: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, store := newSnapshotTestEngine(t, 1)
			dir := t.TempDir()
			const server = "srv-files"
			archive := addSnapshotRecord(t, store, dir, server, "snap-expired", time.Hour)
			tc.prepare(t, archive)
			addSnapshotRecord(t, store, dir, server, "snap-current", time.Minute)

			_, err := e.PruneSnapshots(context.Background(), server)
			assert.NoError(t, err)

			want := []string{"snap-current"}
			if tc.wantRecord {
				want = append(want, "snap-expired")
			}
			assert.Equal(t, want, recordIDs(t, e, server))
			_, aerr := os.Stat(archive)
			assert.Equal(t, tc.wantArchive, aerr == nil, "archive: %v", aerr)
			_, cerr := os.Stat(archive + ".sha256")
			assert.Equal(t, tc.wantChecksum, cerr == nil, "checksum file: %v", cerr)
		})
	}
}

// A record with no archive path names no file. Its checksum path would be
// ".sha256" in the working directory, and a file of that name there is not a
// snapshot's.
func TestPruneAndDeleteRemoveNoFileForARecordWithNoPath(t *testing.T) {
	e, store := newSnapshotTestEngine(t, 1)
	ctx := context.Background()
	const server = "srv-no-path"
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(".sha256", []byte("not a snapshot"), 0o600))
	for id, age := range map[string]time.Duration{"snap-a": 3 * time.Hour, "snap-b": 2 * time.Hour, "snap-c": time.Hour} {
		require.NoError(t, store.CreateSnapshot(ctx, &storage.ServerSnapshot{
			ID: id, ServerID: server, Name: id, CreatedAt: time.Now().Add(-age),
		}))
	}

	pruned, err := e.PruneSnapshots(ctx, server)
	assert.NoError(t, err)
	assert.Equal(t, 2, pruned)
	assert.FileExists(t, ".sha256", "a prune removed a file outside the snapshots")

	require.NoError(t, e.DeleteSnapshot(ctx, "snap-c"))
	assert.FileExists(t, ".sha256", "a delete removed a file outside the snapshots")
	assert.Empty(t, recordIDs(t, e, server))
}

// Deleting one snapshot follows the same rule as a prune: the record goes only
// when both files are gone.
func TestDeleteSnapshot_KeepsTheRecordOfAnArchiveItCannotRemove(t *testing.T) {
	e, store := newSnapshotTestEngine(t, 5)
	ctx := context.Background()
	const server = "srv-delete"
	stuck := addSnapshotRecord(t, store, t.TempDir(), server, "snap-stuck", time.Hour)
	release := holdInPlace(t, stuck)

	err := e.DeleteSnapshot(ctx, "snap-stuck")
	require.Error(t, err)
	assert.ErrorContains(t, err, "snap-stuck")
	assert.ErrorContains(t, err, "keeps its record")
	assert.Equal(t, []string{"snap-stuck"}, recordIDs(t, e, server))
	assert.FileExists(t, stuck+".sha256")

	release()
	require.NoError(t, e.DeleteSnapshot(ctx, "snap-stuck"))
	assert.Empty(t, recordIDs(t, e, server))
	assert.NoDirExists(t, stuck)
	assert.NoFileExists(t, stuck+".sha256")
}
