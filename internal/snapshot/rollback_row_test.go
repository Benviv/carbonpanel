// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

// TestRollbackKeepsWhatWasSavedMeanwhile rolls back with a server that its
// caller read before a setting was saved, as a modpack update does after its
// restart countdown.
func TestRollbackKeepsWhatWasSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/containers/live/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"live","State":{"Status":"running","Running":true}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/live/stop"), strings.HasSuffix(r.URL.Path, "/containers/live/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	cli, err := docker.NewClient(strings.Replace(daemon.URL, "http://", "tcp://", 1), logger.New())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })

	dir := t.TempDir()
	world := filepath.Join(dir, "srv")
	require.NoError(t, os.MkdirAll(world, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(world, "server.properties"), []byte("motd=hi"), 0o644))
	server := &storage.Server{ID: "srv", Name: "before", DataPath: world, ContainerID: "live",
		Status: storage.StatusStopped, MCVersion: "1.21.1", ModLoader: storage.ModLoaderPaper}
	require.NoError(t, store.CreateServer(ctx, server))
	engine := NewEngine(store, cli, nil, logger.New(), Config{BackupDir: filepath.Join(dir, "backups")})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "before an update")
	require.NoError(t, err)

	_, err = store.SetServerRuntime(ctx, server.ID, storage.ServerRuntime{MCVersion: "1.21.4", ModLoader: storage.ModLoaderFabric}, nil)
	require.NoError(t, err)
	require.NoError(t, engine.Rollback(ctx, server, snap.ID))

	got, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.21.4", got.MCVersion)
	require.Equal(t, storage.ModLoaderFabric, got.ModLoader)
	require.Equal(t, storage.StatusStarting, got.Status)
	require.NotNil(t, got.LastStarted)
}
