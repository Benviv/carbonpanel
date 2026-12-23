// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// afterDeployReadsServer runs change once, after the deploy handler has read
// the server and its config and before it writes either.
func afterDeployReadsServer(t *testing.T, store *storage.Store, change func()) {
	t.Helper()
	done := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:after_deploy_read", func(tx *gorm.DB) {
		if done || tx.Statement.Table != "server_configs" {
			return
		}
		done = true
		change()
	}))
}

func deployPack(t *testing.T, handler *PackwizHandler, serverID, mode, packID string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(DeployPackRequest{ServerID: serverID, Mode: mode})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	handler.handleDeploy(rec, httptest.NewRequest(http.MethodPost, "/deploy", bytes.NewReader(body)), packID)
	return rec
}

func TestPackwizDeployWritesOnlyTheRuntimeColumns(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		transport bool
		fail      bool // the deploy fails after its first write and rolls back
	}{
		{name: "sync", mode: "sync"},
		{name: "sync rollback", mode: "sync", fail: true},
		{name: "bake", mode: "bake"},
		{name: "bake rollback", mode: "bake", fail: true},
		{name: "transport bake", mode: "bake", transport: true},
		{name: "transport bake rollback", mode: "bake", transport: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := setupTestStore(t)
			dir := t.TempDir()
			nodeRoot := t.TempDir()
			storageRoot := nodeRoot
			if tc.transport {
				storageRoot = filepath.Join(dir, "node-only-root")
			}
			server := seedRemoteModServer(t, store, "srv-deploy", filepath.Join(dir, "controller", "srv-data"), storageRoot)
			require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{
				"container_id": "old-container", "pending_recreation_container_id": "old-container",
				"status": storage.StatusStopped, "port": 25565, "max_players": 20,
			}))

			// Another request replaces the container while the deploy still
			// holds the row it read.
			replaced := false
			var want *storage.Server
			replaceContainer := func() {
				replaced = true
				require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{
					"container_id": "new-container", "pending_recreation_container_id": "",
					"status": storage.StatusRunning, "port": 25570, "max_players": 50,
					"name": "renamed", "description": "edited", "memory": 8192,
					"docker_image": "java21", "data_path": filepath.Join(dir, "moved"), "auto_start": true,
				}))
				var err error
				want, err = store.GetServer(ctx, server.ID)
				require.NoError(t, err)
			}
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("jar"))
			}))
			t.Cleanup(download.Close)
			mgr := packwiz.NewManager(t.TempDir(), logger.New())
			pack, err := mgr.CreatePack(&packwiz.Pack{
				Name: "Deploy", MCVersion: "1.21.1", ModLoader: "neoforge",
				Mods: []packwiz.ModItem{{Name: "Example", FileName: "example.jar", Side: "server", DownloadURL: download.URL}},
			})
			require.NoError(t, err)

			switch {
			case !tc.fail:
				afterDeployReadsServer(t, store, replaceContainer)
			case tc.mode == "sync":
				require.NoError(t, store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:fail_sync_config", func(tx *gorm.DB) {
					if cfg, ok := tx.Statement.Dest.(*storage.ServerConfig); ok && cfg.PackwizURL != nil {
						replaceContainer()
						_ = tx.AddError(errors.New("config save failed"))
					}
				}))
			default:
				// A pack that is gone when the bake starts fails the bake.
				require.NoError(t, store.DB().Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:fail_bake", func(tx *gorm.DB) {
					if replaced || tx.Statement.Table != "servers" {
						return
					}
					replaceContainer()
					require.NoError(t, mgr.DeletePack(pack.ID))
				}))
			}

			handler := NewPackwizHandler(mgr, store, nil, logger.New(), nil, nil, nil)
			if tc.transport {
				handler.SetStorageResolver(nodestorage.NewResolver(&fakeNodeTransport{root: nodeRoot}))
			}

			rec := deployPack(t, handler, server.ID, tc.mode, pack.ID)
			wantCode, wantVersion, wantLoader := http.StatusOK, "1.21.1", storage.ModLoaderNeoForge
			if tc.fail {
				wantCode, wantVersion, wantLoader = http.StatusInternalServerError, "1.20.1", storage.ModLoaderFabric
			}
			require.Equal(t, wantCode, rec.Code, rec.Body.String())
			require.True(t, replaced)

			got, err := store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, "new-container", got.ContainerID)
			require.Empty(t, got.PendingRecreationContainerID)
			want.MCVersion, want.ModLoader, want.UpdatedAt = wantVersion, wantLoader, got.UpdatedAt
			require.Equal(t, want, got)

			cfg, err := store.GetServerConfig(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, cfg.Version)
			require.NotNil(t, cfg.Type)
			require.Equal(t, wantVersion, *cfg.Version)
			require.Equal(t, storage.NormalizeModLoaderForType(wantLoader), *cfg.Type)
			// A successful sync then saves the config it read at the start.
			if tc.mode == "bake" || tc.fail {
				require.Equal(t, 25570, *cfg.ServerPort)
				require.Equal(t, 50, *cfg.MaxPlayers)
			}
		})
	}
}

func TestPackwizDeployDoesNotBringBackADeletedServer(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	server := seedRemoteModServer(t, store, "srv-deleted", filepath.Join(t.TempDir(), "srv-data"), t.TempDir())
	afterDeployReadsServer(t, store, func() { require.NoError(t, store.DeleteServer(ctx, server.ID)) })

	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{Name: "Deploy", MCVersion: "1.21.1", ModLoader: "neoforge"})
	require.NoError(t, err)

	rec := deployPack(t, NewPackwizHandler(mgr, store, nil, logger.New(), nil, nil, nil), server.ID, "sync", pack.ID)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	_, err = store.GetServer(ctx, server.ID)
	require.ErrorIs(t, err, storage.ErrServerNotFound)
	_, err = store.GetServerConfig(ctx, server.ID)
	require.ErrorIs(t, err, storage.ErrServerConfigNotFound)
}
