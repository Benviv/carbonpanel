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
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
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
