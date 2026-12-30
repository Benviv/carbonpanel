// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"archive/zip"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A symbolic link below the top level that points to a file inside the data
// folder is archived once, as a file holding what the link's target held, which
// a rollback unpacks. Where the link was, the restored folder has that file.
//
// The second link is under a directory the snapshot's listing does not enter.
// The third points to a file that cannot be written: archived twice, the second
// copy could not be unpacked over the first by a process that is not root.
func TestSnapshot_RollsBackALinkToAFileInsideTheDataFolder(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	serverDir := filepath.Join(t.TempDir(), "server")
	writeSnapshotTree(t, serverDir)
	locked := filepath.Join(serverDir, "world", "locked.dat")
	require.NoError(t, os.WriteFile(locked, []byte("locked"), 0o444))
	links := map[string]struct{ target, content string }{
		"world/linked.properties": {filepath.Join(serverDir, "server.properties"), snapshotTree.archived["server.properties"]},
		"world/logs/level.dat":    {filepath.Join("..", "level.dat"), snapshotTree.archived["world/level.dat"]},
		"world/region/locked.dat": {locked, "locked"},
	}
	for rel, link := range links {
		if err := os.Symlink(link.target, filepath.Join(serverDir, filepath.FromSlash(rel))); err != nil {
			t.Skipf("cannot create a symbolic link here: %v", err)
		}
	}
	server := &storage.Server{ID: uuid.New().String(), Name: "inside-link", DataPath: serverDir, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: t.TempDir()})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "inside link")
	require.NoError(t, err)

	zr, err := zip.OpenReader(snap.FilePath)
	require.NoError(t, err)
	archived := make(map[string]int)
	for _, f := range zr.File {
		mode := f.Mode()
		assert.Truef(t, mode.IsDir() || mode.IsRegular(), "%s is archived as %s, which a rollback refuses", f.Name, mode.Type())
		archived[filepath.ToSlash(f.Name)]++
	}
	require.NoError(t, zr.Close())
	for rel := range links {
		assert.Equalf(t, 1, archived[rel], "%s is in the archive %d times", rel, archived[rel])
	}

	// What an update that went wrong leaves: a changed file and no links.
	require.NoError(t, os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte("changed"), 0o644))
	for rel := range links {
		require.NoError(t, os.Remove(filepath.Join(serverDir, filepath.FromSlash(rel))))
	}

	require.NoError(t, engine.Rollback(ctx, server, snap.ID))
	for rel, link := range links {
		full := filepath.Join(serverDir, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		require.NoError(t, lerr)
		assert.Truef(t, info.Mode().IsRegular(), "%s is restored as %s", rel, info.Mode().Type())
		got, rerr := os.ReadFile(full)
		require.NoError(t, rerr)
		assert.Equal(t, link.content, string(got), rel)
	}
	for rel, content := range snapshotTree.archived {
		got, rerr := os.ReadFile(filepath.Join(serverDir, filepath.FromSlash(rel)))
		require.NoError(t, rerr)
		assert.Equal(t, content, string(got), rel)
	}
}

// warnings returns the warning lines the log holds.
func warnings(log *logger.Logger) []string {
	var lines []string
	for _, line := range log.GetRecentLogs() {
		if strings.Contains(line, "] WARN: ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// A rollback unpacks at most a set number of bytes. A snapshot of a data folder
// that holds more is still made and kept, and the log says, when it is made,
// that a rollback will refuse it. The limit is lowered here to stand for the
// real one, which a new engine has.
func TestSnapshot_SaysWhenARollbackCannotUnpackIt(t *testing.T) {
	var treeBytes int64
	for _, content := range snapshotTree.archived {
		treeBytes += int64(len(content))
	}
	const unchanged = -1
	for _, tc := range []struct {
		name    string
		limit   int64
		refused bool
	}{
		{"the limit a new engine has", unchanged, false},
		{"as many bytes as the limit", treeBytes, false},
		{"one byte more than the limit", treeBytes - 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupTestStore(t)
			defer func() { _ = store.Close() }()
			ctx := context.Background()

			serverDir := filepath.Join(t.TempDir(), "server")
			writeSnapshotTree(t, serverDir)
			// An empty file that is archived after every byte. At exactly the
			// limit it is unpacked with no budget left.
			const lastAndEmpty = "zz-last.empty"
			require.NoError(t, os.WriteFile(filepath.Join(serverDir, lastAndEmpty), nil, 0o644))
			server := &storage.Server{ID: uuid.New().String(), Name: "rollback-limit", DataPath: serverDir, Status: storage.StatusStopped}
			require.NoError(t, store.CreateServer(ctx, server))

			log := logger.New()
			engine := NewEngine(store, nil, nil, log, Config{BackupDir: t.TempDir()})
			if tc.limit == unchanged {
				require.Equal(t, files.DefaultMaxExtractedBytes, engine.rollbackMaxBytes)
			} else {
				engine.rollbackMaxBytes = tc.limit
			}
			snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "rollback limit")
			require.NoError(t, err)
			said := warnings(log)
			zr, err := zip.OpenReader(snap.FilePath)
			require.NoError(t, err)
			require.Equal(t, lastAndEmpty, zr.File[len(zr.File)-1].Name)
			require.NoError(t, zr.Close())

			properties := filepath.Join(serverDir, "server.properties")
			require.NoError(t, os.WriteFile(properties, []byte("changed"), 0o644))
			rollbackErr := engine.Rollback(ctx, server, snap.ID)
			after, err := os.ReadFile(properties)
			require.NoError(t, err)

			if !tc.refused {
				assert.Empty(t, said)
				require.NoError(t, rollbackErr)
				assert.Equal(t, snapshotTree.archived["server.properties"], string(after))
				assert.FileExists(t, filepath.Join(serverDir, lastAndEmpty))
				return
			}
			require.ErrorContains(t, rollbackErr, fmt.Sprintf("archive exceeds maximum extracted size of %d bytes", tc.limit))
			assert.Equal(t, "changed", string(after), "a refused rollback leaves the data folder as it was")

			require.Len(t, said, 1)
			assert.Contains(t, said[0], "Pre-update snapshot "+snap.ID+" for server rollback-limit")
			assert.Contains(t, said[0], fmt.Sprintf("unpacks to %d bytes and a rollback unpacks at most %d bytes", treeBytes, tc.limit))
			assert.Contains(t, said[0], "a rollback to this snapshot will be refused")
			assert.Contains(t, said[0], snap.FilePath)

			// The snapshot is kept: its archive and its record.
			assert.FileExists(t, snap.FilePath)
			snaps, err := engine.ListSnapshots(ctx, server.ID)
			require.NoError(t, err)
			require.Len(t, snaps, 1)
			assert.Equal(t, snap.ID, snaps[0].ID)
		})
	}
}

// When the archive's listing cannot be read, the log says that it is not known
// whether a rollback can unpack the snapshot.
func TestSnapshot_SaysWhenAnArchiveSizeCannotBeRead(t *testing.T) {
	log := logger.New()
	engine := NewEngine(nil, nil, nil, log, Config{BackupDir: t.TempDir()})
	snap := &storage.ServerSnapshot{ID: "snap-unreadable", FilePath: filepath.Join(t.TempDir(), "missing.zip")}

	engine.warnIfRollbackCannotUnpack(snap, "unreadable")

	said := warnings(log)
	require.Len(t, said, 1)
	assert.Contains(t, said[0], "pre-update snapshot snap-unreadable for server unreadable")
	assert.Contains(t, said[0], "it is not known whether a rollback can unpack it")
}

// An archive whose listing states more bytes than an int64 holds is one a
// rollback cannot unpack, and the warning says so. The sizes are counted up to
// the largest int64 and no further: a single size above it, a sum above it, and
// a sum that no longer fits in 64 bits.
func TestSnapshot_SaysWhenAnArchiveListsMoreBytesThanCanBeCounted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []uint64
	}{
		{"one size above the largest int64", []uint64{1 << 63}},
		{"two sizes that add up above it", []uint64{1 << 62, 1 << 62}},
		{"two sizes that add up past 64 bits", []uint64{1 << 62, math.MaxUint64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "listing.zip")
			out, err := os.Create(archive)
			require.NoError(t, err)
			zw := zip.NewWriter(out)
			for i, size := range tc.sizes {
				_, err := zw.CreateRaw(&zip.FileHeader{Name: fmt.Sprintf("file-%d", i), Method: zip.Store, UncompressedSize64: size})
				require.NoError(t, err)
			}
			require.NoError(t, zw.Close())
			require.NoError(t, out.Close())

			unpacked, err := unpackedBytes(archive)
			require.NoError(t, err)
			assert.Equal(t, int64(math.MaxInt64), unpacked)

			log := logger.New()
			engine := NewEngine(nil, nil, nil, log, Config{BackupDir: t.TempDir()})
			engine.warnIfRollbackCannotUnpack(&storage.ServerSnapshot{ID: "snap-listing", FilePath: archive}, "listing")
			said := warnings(log)
			require.Len(t, said, 1, "no warning for an archive a rollback cannot unpack")
			assert.Contains(t, said[0], fmt.Sprintf("unpacks to %d bytes", int64(math.MaxInt64)))
			assert.Contains(t, said[0], "a rollback to this snapshot will be refused")
		})
	}
}
