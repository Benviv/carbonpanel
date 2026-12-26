// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// snapshotTree is a data folder with files one to four levels down, an empty
// directory, and the top-level directories a snapshot leaves out. Three things
// in it are archived although their names say otherwise: a directory further
// down that has one of those names, a file that has one, and what a directory
// with the name of an unfinished write holds.
var snapshotTree = struct {
	archived map[string]string
	emptyDir string
	leftOut  map[string]string
}{
	archived: map[string]string{
		"server.properties":                         "server-port=25565\n",
		".git":                                      "gitdir: a file, not a directory",
		"world/level.dat":                           "level",
		"world/region/r.0.0.mca":                    "overworld region",
		"world/DIM-1/region/r.0.0.mca":              "nether region",
		"world/logs/kept.log":                       "a logs directory below the top level",
		"world/.carbon-write-0a1b.partial/held.dat": "in a directory named like an unfinished write",
	},
	emptyDir: "world/playerdata",
	leftOut: map[string]string{
		"logs/latest.log":                                   "log",
		"crash-reports/crash.txt":                           "crash",
		".carbon-panel_modpack_git/pack.toml":               "clone",
		".carbon-panel_modpack_staged/staged_manifest.json": "{}",
		".carbon-panel_snapshots/snap-earlier.zip":          "an earlier snapshot",
	},
}

func writeSnapshotTree(t *testing.T, root string) {
	t.Helper()
	for _, set := range []map[string]string{snapshotTree.archived, snapshotTree.leftOut} {
		for rel, content := range set {
			full := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
		}
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.FromSlash(snapshotTree.emptyDir)), 0o755))
}

// archiveEntries counts how often each name is in the archive. Directory
// entries keep their trailing slash.
func archiveEntries(t *testing.T, archivePath string) map[string]int {
	t.Helper()
	zr, err := zip.OpenReader(archivePath)
	require.NoError(t, err)
	defer func() { _ = zr.Close() }()
	entries := make(map[string]int)
	for _, f := range zr.File {
		entries[filepath.ToSlash(f.Name)]++
	}
	return entries
}

// requireArchivedOnce fails when the archive holds a name twice, misses a file
// of the tree, or holds a file the snapshot leaves out.
func requireArchivedOnce(t *testing.T, snap *storage.ServerSnapshot) {
	t.Helper()
	entries := archiveEntries(t, snap.FilePath)
	var gotFiles []string
	for name, n := range entries {
		assert.Equalf(t, 1, n, "%s is in the archive %d times", name, n)
		if !strings.HasSuffix(name, "/") {
			gotFiles = append(gotFiles, name)
		}
	}
	var wantFiles []string
	for rel := range snapshotTree.archived {
		wantFiles = append(wantFiles, rel)
	}
	sort.Strings(gotFiles)
	sort.Strings(wantFiles)
	require.Equal(t, wantFiles, gotFiles)
	assert.Contains(t, entries, snapshotTree.emptyDir+"/")
	assert.Equal(t, len(wantFiles), snap.FileCount)
}

func TestSnapshot_ArchivesEachFileOnce(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	serverDir := filepath.Join(t.TempDir(), "server")
	writeSnapshotTree(t, serverDir)
	server := &storage.Server{ID: uuid.New().String(), Name: "archive-once", DataPath: serverDir, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: t.TempDir()})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "each file once")
	require.NoError(t, err)
	requireArchivedOnce(t, snap)

	// The archive still restores the whole tree.
	require.NoError(t, os.RemoveAll(filepath.Join(serverDir, "world")))
	require.NoError(t, os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte("changed"), 0o644))
	require.NoError(t, engine.Rollback(ctx, server, snap.ID))
	for rel, content := range snapshotTree.archived {
		got, rerr := os.ReadFile(filepath.Join(serverDir, filepath.FromSlash(rel)))
		require.NoError(t, rerr)
		assert.Equal(t, content, string(got), rel)
	}
	assert.DirExists(t, filepath.Join(serverDir, filepath.FromSlash(snapshotTree.emptyDir)))
}

func TestSnapshot_TransportOnlyArchivesEachFileOnce(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	workerRoot := filepath.Join(t.TempDir(), "worker-data")
	writeSnapshotTree(t, workerRoot)
	// What an interrupted restore leaves behind is left out on this path.
	require.NoError(t, os.MkdirAll(filepath.Join(workerRoot, ".carbon-restore-old", "world"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workerRoot, ".carbon-restore-old", "world", "level.dat"), []byte("moved aside"), 0o644))
	resolver := nodestorage.NewResolver(&recordingTransport{workerRoot: workerRoot})
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "transport-once", Name: "transport-once", Host: "tcp://10.4.0.8:2375", Enabled: true,
		StorageRoot: filepath.Join(t.TempDir(), "phantom-node-root"),
	}))
	server := &storage.Server{
		ID: uuid.New().String(), Name: "archive-once-transport", NodeID: "transport-once",
		DataPath: filepath.Join("var", "data", "servers", "archive-once-transport"), Status: storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: t.TempDir(), StorageResolver: resolver})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "each file once")
	require.NoError(t, err)
	requireArchivedOnce(t, snap)
}

// Archives made before each file was written once hold a file once for every
// level of its path. They are still on disk and must keep restoring.
func TestSnapshot_RollsBackAnArchiveThatRepeatsItsFiles(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	serverDir := filepath.Join(t.TempDir(), "server")
	writeSnapshotTree(t, serverDir)
	server := &storage.Server{ID: uuid.New().String(), Name: "repeated-archive", DataPath: serverDir, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	archivePath := filepath.Join(t.TempDir(), "snap-earlier.zip")
	listed := []string{
		"server.properties",
		".git",
		"world",
		filepath.Join("world", "DIM-1"),
		filepath.Join("world", "DIM-1", "region"),
		filepath.Join("world", "DIM-1", "region", "r.0.0.mca"),
		filepath.Join("world", "level.dat"),
		filepath.Join("world", "playerdata"),
		filepath.Join("world", "region"),
		filepath.Join("world", "region", "r.0.0.mca"),
	}
	_, err := files.CreateZipArchive(listed, serverDir, archivePath, true)
	require.NoError(t, err)
	require.Equal(t, 4, archiveEntries(t, archivePath)["world/DIM-1/region/r.0.0.mca"], "the archive must have the earlier shape")
	snap := &storage.ServerSnapshot{ID: "snap-" + uuid.New().String(), ServerID: server.ID, Name: "earlier", FilePath: archivePath}
	require.NoError(t, store.CreateSnapshot(ctx, snap))

	require.NoError(t, os.RemoveAll(filepath.Join(serverDir, "world")))
	require.NoError(t, os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte("changed"), 0o644))
	engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: t.TempDir()})
	require.NoError(t, engine.Rollback(ctx, server, snap.ID))
	for rel, content := range snapshotTree.archived {
		got, rerr := os.ReadFile(filepath.Join(serverDir, filepath.FromSlash(rel)))
		require.NoError(t, rerr)
		assert.Equal(t, content, string(got), rel)
	}
	assert.DirExists(t, filepath.Join(serverDir, filepath.FromSlash(snapshotTree.emptyDir)))
}

// A link below the top level that points to a file outside the data folder
// stops the snapshot. Leaving the link out would let a rollback remove it.
func TestSnapshot_RefusesALinkToAFileOutsideTheDataFolder(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	serverDir := filepath.Join(t.TempDir(), "server")
	writeSnapshotTree(t, serverDir)
	outside := filepath.Join(t.TempDir(), "shared.toml")
	require.NoError(t, os.WriteFile(outside, []byte("shared"), 0o644))
	if err := os.Symlink(outside, filepath.Join(serverDir, "world", "shared.toml")); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}
	server := &storage.Server{ID: uuid.New().String(), Name: "outside-link", DataPath: serverDir, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))

	engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: t.TempDir()})
	_, err := engine.CreatePreUpdateSnapshot(ctx, server, "outside link")
	require.ErrorContains(t, err, "invalid path: "+filepath.Join("world", "shared.toml"))
	snaps, lerr := engine.ListSnapshots(ctx, server.ID)
	require.NoError(t, lerr)
	assert.Empty(t, snaps)
}
