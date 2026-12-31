// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

// The files of a modpack clone, and of two folders that are not the clone: one
// whose name only begins like it, and one of its name further down.
var (
	modpackCloneFiles = []string{
		".carbon-panel_modpack_git/.git/HEAD",
		".carbon-panel_modpack_git/.git/refs/heads/main",
		".carbon-panel_modpack_git/mods/pack.jar",
	}
	notTheModpackClone = []string{
		".carbon-panel_modpack_git.bak/kept.txt",
		"world/.carbon-panel_modpack_git/kept.txt",
	}
)

func writeModpackClone(t *testing.T, root string) {
	t.Helper()
	for _, rel := range append(append([]string{}, modpackCloneFiles...), notTheModpackClone...) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(rel), 0o600))
	}
}

// archivedFiles returns the files of the one backup archive of the server. On
// Windows the plain zip archive of named paths separates with backslashes.
func archivedFiles(t *testing.T, s *Scheduler, server *storage.Server) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath), "*.zip"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	zr, err := zip.OpenReader(matches[0])
	require.NoError(t, err)
	defer func() { _ = zr.Close() }()
	var names []string
	for _, f := range zr.File {
		if f.Name != ".worldstore-manifest.json" && !strings.HasSuffix(f.Name, "/") {
			names = append(names, strings.ReplaceAll(f.Name, `\`, "/"))
		}
	}
	sort.Strings(names)
	return names
}

// A backup of the whole data folder leaves the modpack clone out, and nothing
// else: a folder that only looks like the clone is archived.
func TestFolderBackupLeavesTheModpackCloneOut(t *testing.T) {
	s, server := backupTaskFixture(t)
	writeModpackClone(t, server.DataPath)

	out, err := s.executeBackupTask(context.Background(), server, &storage.ScheduledTask{Name: "nightly"})
	require.NoError(t, err)
	require.Contains(t, out, "(6 files,")
	require.Equal(t, []string{
		".carbon-panel_modpack_git.bak/kept.txt",
		"cache/scratch.cache",
		"logs/latest.log",
		"server.properties",
		"world/.carbon-panel_modpack_git/kept.txt",
		"world/level.dat",
	}, archivedFiles(t, s, server))
}

// The task's own exclude list still applies, beside the clone.
func TestFolderBackupLeavesTheModpackCloneOutBesideTheTasksExcludes(t *testing.T) {
	s, server := backupTaskFixture(t)
	writeModpackClone(t, server.DataPath)

	_, err := s.executeBackupTask(context.Background(), server, &storage.ScheduledTask{
		Name:   "nightly",
		Config: `{"exclude":["cache","*.bak"]}`,
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"logs/latest.log",
		"server.properties",
		"world/.carbon-panel_modpack_git/kept.txt",
		"world/level.dat",
	}, archivedFiles(t, s, server))
}

// A backup of named paths archives what it names, as before, the clone too.
func TestBackupOfNamedPathsStillArchivesAModpackCloneThatItNames(t *testing.T) {
	s, server := backupTaskFixture(t)
	writeModpackClone(t, server.DataPath)

	_, err := s.executeBackupTask(context.Background(), server, &storage.ScheduledTask{
		Name:   "clone-and-world",
		Config: `{"paths":[".carbon-panel_modpack_git","world"]}`,
	})
	require.NoError(t, err)
	require.Equal(t, append(append([]string{}, modpackCloneFiles...),
		"world/.carbon-panel_modpack_git/kept.txt",
		"world/level.dat",
	), archivedFiles(t, s, server))
}

// changedAfterListing calls change once, when the backup opens its first file:
// by then it has listed the whole folder and read nothing.
type changedAfterListing struct {
	nodestorage.Accessor
	change func()
	done   bool
}

func (c *changedAfterListing) OpenRead(ctx context.Context, rel string) (storageworker.ReadHandle, error) {
	if !c.done {
		c.done = true
		c.change()
	}
	return c.Accessor.OpenRead(ctx, rel)
}

type changingTransport struct {
	root   string
	change func()
}

func (c *changingTransport) Open(context.Context, nodestorage.NodeInfo, string) (nodestorage.Accessor, error) {
	acc, err := nodestorage.NewLocal(c.root)
	if err != nil {
		return nil, err
	}
	return &changedAfterListing{Accessor: acc, change: c.change}, nil
}

// A modpack run that changes the clone while a backup is being written does
// not reach the backup. The backup failed when a file of the clone that it had
// listed was gone before it read it. This is the backup of a node with its own
// storage, where the test can come between the listing and the reads.
func TestFolderBackupIsWrittenWhileTheModpackCloneChanges(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(&appconfig.Config{
		Database: appconfig.DatabaseConfig{Path: filepath.Join(dir, "panel.sqlite")},
	})
	require.NoError(t, err)
	require.NoError(t, store.Migrate())
	t.Cleanup(func() { _ = store.Close() })

	workerRoot := filepath.Join(t.TempDir(), "worker-data")
	require.NoError(t, os.MkdirAll(filepath.Join(workerRoot, "world"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workerRoot, "world", "level.dat"), []byte("level"), 0o600))
	writeModpackClone(t, workerRoot)

	ctx := context.Background()
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "transport-node", Name: "transport-node", Host: "tcp://10.0.0.50:2375", Enabled: true,
		StorageRoot: filepath.Join(t.TempDir(), "node-root"),
	}))
	server := &storage.Server{
		ID: "srv-transport", Name: "srv-transport", NodeID: "transport-node",
		DataPath: filepath.Join("var", "data", "servers", "srv-transport"),
	}
	require.NoError(t, store.CreateServer(ctx, server))

	// What a run does to the clone when it brings a new commit: a ref gets a
	// new value through a new file, and a file of the pack goes.
	clone := filepath.Join(workerRoot, ".carbon-panel_modpack_git")
	changed := false
	transport := &changingTransport{root: workerRoot, change: func() {
		changed = true
		require.NoError(t, os.Remove(filepath.Join(clone, ".git", "refs", "heads", "main")))
		require.NoError(t, os.Remove(filepath.Join(clone, "mods", "pack.jar")))
	}}
	s := &Scheduler{
		store: store,
		appConfig: &appconfig.Config{
			Storage: appconfig.StorageConfig{DataDir: dir, BackupDir: filepath.Join(dir, "backups")},
		},
		log:             logger.New(),
		storageResolver: nodestorage.NewResolver(transport),
	}

	_, err = s.executeBackupTask(ctx, server, &storage.ScheduledTask{Name: "nightly"})
	require.NoError(t, err)
	require.True(t, changed, "the clone was not changed after the listing")
	require.Equal(t, []string{
		".carbon-panel_modpack_git.bak/kept.txt",
		"world/.carbon-panel_modpack_git/kept.txt",
		"world/level.dat",
	}, archivedFiles(t, s, server))
}

func TestLeftOutOfFolderBackup(t *testing.T) {
	for rel, want := range map[string]bool{
		".carbon-panel_modpack_git":                true,
		".carbon-panel_modpack_git/.git/HEAD":      true,
		".carbon-panel_modpack_git/mods/pack.jar":  true,
		".carbon-panel_modpack_git.bak/kept.txt":   false,
		".carbon-panel_modpack_git2":               false,
		"world/.carbon-panel_modpack_git":          false,
		"world/.carbon-panel_modpack_git/kept.txt": false,
		"world/level.dat":                          false,
		".tmp/modrinth.mrpack":                     true,
		"world/session.lock":                       true,
	} {
		if got := leftOutOfFolderBackup(rel, defaultBackupExcludes); got != want {
			t.Errorf("%s: left out %v, want %v", rel, got, want)
		}
	}
	if !leftOutOfFolderBackup("cache/scratch.cache", []string{"cache"}) {
		t.Error("a path that the task excludes must be left out")
	}
}
