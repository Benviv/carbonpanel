// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/auth"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// runningServerRestore is a running server whose container answers a Docker
// API that records each stop and start, and a restore service for it.
type runningServerRestore struct {
	svc    *BackupService
	store  *storage.Store
	server *storage.Server
	ctx    context.Context

	mu      sync.Mutex
	running bool
	asked   []string
}

func newRunningServerRestore(t *testing.T) *runningServerRestore {
	t.Helper()
	base, _ := newDockerPrivilegeTestService(t)
	log := logger.New()
	f := &runningServerRestore{store: base.store, running: true}
	f.svc = NewBackupService(f.store, nil, nil, appconfig.S3Config{}, log)
	enforcer, err := rbac.NewEnforcer(f.store.DB())
	require.NoError(t, err)
	require.NoError(t, enforcer.SeedDefaultPolicies(false))
	f.svc.SetEnforcer(enforcer)
	f.svc.SetWorldDataDir(t.TempDir())
	f.ctx = auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})
	f.server = createRoutingClaimServer(t, f.store, "restore-running")
	require.NoError(t, f.store.UpdateServerFields(f.ctx, f.server.ID, map[string]interface{}{"status": storage.StatusRunning}))
	writeTree(t, f.server.DataPath, map[string]string{"world/level.dat": "level of the running server"})

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/stop"):
			f.running, f.asked = false, append(f.asked, "stop")
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/original/start"):
			f.running, f.asked = true, append(f.asked, "start")
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			state := "exited"
			if f.running {
				state = "running"
			}
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":` + boolText(f.running) + `,"Status":"` + state + `"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	f.svc.docker, f.svc.pool = client, nil
	ensureLocalTestNode(t, f.store, "test-node")

	oldTimeout := restorePlayabilityTimeout
	restorePlayabilityTimeout = 100 * time.Millisecond
	t.Cleanup(func() { restorePlayabilityTimeout = oldTimeout })
	return f
}

// archive writes an archive of one level file with the given manifest and
// records it as a backup of the server.
func (f *runningServerRestore) archive(t *testing.T, level, manifest string) *storage.BackupRecord {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.zip")
	out, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(out)
	for name, content := range map[string]string{"world/level.dat": level, ".worldstore-manifest.json": manifest} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, out.Close())
	sum, err := files.SHA256File(path)
	require.NoError(t, err)
	rec := newBackupRecord("b-running", f.server.ID, path)
	rec.SHA256 = sum
	require.NoError(t, f.store.CreateBackupRecord(f.ctx, rec))
	return rec
}

func (f *runningServerRestore) state() (asked []string, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.asked...), f.running
}

func levelManifest(version int, path, content string) string {
	sum := sha256.Sum256([]byte(content))
	return fmt.Sprintf(`{"version":%d,"files":[{"path":%q,"size":%d,"sha256":%q}]}`, version, path, len(content), hex.EncodeToString(sum[:]))
}

// An archive that the restore refuses for its manifest is refused while the
// server still runs. Before, the server was stopped for it and stayed stopped.
func TestRestoreOfAnArchiveRefusedForItsManifestLeavesTheServerRunning(t *testing.T) {
	for name, test := range map[string]struct{ manifest, want string }{
		"a manifest of a later version":      {levelManifest(2, "world/level.dat", "level"), "unsupported manifest version 2"},
		"a manifest that names another file": {levelManifest(1, "world/other.dat", "level"), "missing from manifest"},
		"a manifest with another size":       {levelManifest(1, "world/level.dat", "levels"), "size mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRunningServerRestore(t)
			rec := f.archive(t, "level", test.manifest)

			_, err := f.svc.RestoreBackup(f.ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: rec.ID}))
			require.ErrorContains(t, err, "failed to restore backup: worldstore: ")
			require.ErrorContains(t, err, test.want)
			require.Equal(t, connect.CodeInternal, connect.CodeOf(err))

			asked, running := f.state()
			require.Empty(t, asked, "the server was stopped for an archive that is refused")
			require.True(t, running)
			require.Equal(t, "level of the running server", readTreeFile(t, f.server.DataPath, "world/level.dat"))
			saved, err := f.store.GetBackupRecord(f.ctx, rec.ID)
			require.NoError(t, err)
			require.Equal(t, "failed", saved.Status)
		})
	}
}

// What refused a restore before its archive was opened still does, and first:
// the archive is checked where the server would be stopped, not earlier. The
// record keeps its status, as before.
func TestRestoreRefusedForADataWriteIsNotRefusedForItsArchiveFirst(t *testing.T) {
	f := newRunningServerRestore(t)
	rec := f.archive(t, "level", levelManifest(2, "world/level.dat", "level"))
	claim, err := module.TryBeginServerDataWrite(f.server.ID)
	require.NoError(t, err)
	t.Cleanup(claim.Release)

	_, err = f.svc.RestoreBackup(f.ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: rec.ID}))
	require.ErrorIs(t, err, ErrRestoreBlockedByDataWrite)

	asked, running := f.state()
	require.Empty(t, asked)
	require.True(t, running)
	saved, err := f.store.GetBackupRecord(f.ctx, rec.ID)
	require.NoError(t, err)
	require.Equal(t, rec.Status, saved.Status)
}

// An archive whose manifest fits is restored as before: the server is stopped
// for it and started again.
func TestRestoreOfAnArchiveWithAManifestStopsAndStartsARunningServer(t *testing.T) {
	f := newRunningServerRestore(t)
	rec := f.archive(t, "level at the backup", levelManifest(1, "world/level.dat", "level at the backup"))

	resp, err := f.svc.RestoreBackup(f.ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: rec.ID}))
	require.NoError(t, err)
	require.True(t, resp.Msg.Success)

	asked, running := f.state()
	require.Equal(t, []string{"stop", "start"}, asked)
	require.True(t, running)
	require.Equal(t, "level at the backup", readTreeFile(t, f.server.DataPath, "world/level.dat"))
}
