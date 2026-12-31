// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// deployFixture is a stopped Fabric 1.20.1 server and a NeoForge 1.21.1 pack.
type deployFixture struct {
	store   *storage.Store
	server  *storage.Server
	mgr     *packwiz.Manager
	pack    *packwiz.Pack
	handler *PackwizHandler

	dataRoot   string // the server's data directory for a mapped bake
	onDownload func() // runs when the bake downloads the pack's mod
	onMissing  func() // runs when it asks for one that packWith does not have
	noDownload bool   // every download ends in a 404
}

func newTestDeployEnforcer(t *testing.T, store *storage.Store) *rbac.Enforcer {
	t.Helper()
	enforcer, err := rbac.NewEnforcer(store.DB())
	require.NoError(t, err)
	require.NoError(t, enforcer.SeedDefaultPolicies(false))
	return enforcer
}

func testAdminContext(ctx context.Context) context.Context {
	return auth.WithUser(ctx, &auth.AuthenticatedUser{
		ID:       "admin",
		Username: "admin",
		Roles:    []string{"admin"},
	})
}

func newDeployFixture(t *testing.T, transport bool) *deployFixture {
	t.Helper()
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1") // for the pack's download
	f := &deployFixture{}
	// A database file, as in production: the requests here overlap, and an
	// in-memory database locks differently.
	store, err := storage.NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true, MaxConnections: 5,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	dir, nodeRoot := t.TempDir(), t.TempDir()
	storageRoot := nodeRoot
	if transport {
		storageRoot = filepath.Join(dir, "node-only-root")
	}
	server := seedRemoteModServer(t, store, "srv-deploy", filepath.Join(dir, "controller", "srv-data"), storageRoot)
	require.NoError(t, store.UpdateServerFields(context.Background(), server.ID, map[string]any{
		"container_id": "old-container", "pending_recreation_container_id": "old-container",
		"status": storage.StatusStopped, "port": 25565, "max_players": 20,
	}))
	// The seed adds a config beside the one the server was created with.
	require.NoError(t, store.DB().Where("server_id = ? AND id <> ?", server.ID, server.ID+"-cfg").Delete(&storage.ServerConfig{}).Error)
	server, err = store.GetServer(context.Background(), server.ID)
	require.NoError(t, err)
	require.NoError(t, store.SyncServerConfigWithServer(context.Background(), server))

	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f.onDownload != nil {
			f.onDownload()
		}
		f.answer(w)
	}))
	t.Cleanup(download.Close)
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{
		Name: "Deploy", MCVersion: "1.21.1", ModLoader: "neoforge",
		Mods: []packwiz.ModItem{{Name: "Example", FileName: "example.jar", Side: "server", DownloadURL: download.URL}},
	})
	require.NoError(t, err)

	handler := NewPackwizHandler(mgr, store, nil, logger.New(), nil, newTestDeployEnforcer(t, store), nil)
	if transport {
		handler.SetStorageResolver(nodestorage.NewResolver(&fakeNodeTransport{root: nodeRoot}))
	}
	f.store, f.server, f.mgr, f.pack, f.handler = store, server, mgr, pack, handler
	f.dataRoot = filepath.Join(nodeRoot, "srv-data")
	return f
}

// afterRead runs change once, after the deploy handler has read the server and
// its config and before it writes either.
func (f *deployFixture) afterRead(t *testing.T, change func()) {
	t.Helper()
	done := false
	require.NoError(t, f.store.DB().Callback().Query().After("gorm:query").Register("test:after_deploy_read", func(tx *gorm.DB) {
		if done || tx.Statement.Table != "server_configs" {
			return
		}
		done = true
		change()
	}))
}

// afterServerRead runs change once, after the deploy has read the server and
// before it reads the server's config.
func (f *deployFixture) afterServerRead(t *testing.T, change func()) {
	t.Helper()
	done := false
	require.NoError(t, f.store.DB().Callback().Query().After("gorm:query").Register("test:after_deploy_server_read", func(tx *gorm.DB) {
		if done || tx.Statement.Table != "servers" {
			return
		}
		done = true
		change()
	}))
}

// failDeploy makes the deploy fail after its first write to the server. A sync
// cannot save the config. A bake finds its pack gone, and beforeRollback, when
// it is set, then runs once before the rollback writes.
func (f *deployFixture) failDeploy(t *testing.T, mode string, beforeRollback func()) {
	t.Helper()
	deployed, rolledBack := false, false
	require.NoError(t, f.store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:fail_deploy", func(tx *gorm.DB) {
		switch {
		case mode == "sync":
			if writesPackwizURL(tx.Statement.Dest) {
				_ = tx.AddError(errors.New("config save failed"))
			}
		case !deployed && tx.Statement.Table == "server_configs":
			deployed = true
			require.NoError(t, f.mgr.DeletePack(f.pack.ID))
		case deployed && !rolledBack && tx.Statement.Table == "servers":
			rolledBack = true
			if beforeRollback != nil {
				beforeRollback()
			}
		}
	}))
}

func writesPackwizURL(dest any) bool {
	switch d := dest.(type) {
	case map[string]any:
		return d["packwiz_url"] != nil
	case *storage.ServerConfig:
		return d.PackwizURL != nil
	}
	return false
}

func (f *deployFixture) deploy(t *testing.T, mode string) *httptest.ResponseRecorder {
	t.Helper()
	return f.deployWith(t, context.Background(), mode)
}

func (f *deployFixture) deployWith(t *testing.T, ctx context.Context, mode string) *httptest.ResponseRecorder {
	t.Helper()
	return f.deployPack(ctx, f.server.ID, mode, f.pack.ID)
}

// deployPack does not use testing.T, so a test can call it from a goroutine.
func (f *deployFixture) deployPack(ctx context.Context, serverID, mode, packID string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"server_id":%q,"mode":%q}`, serverID, mode)
	rec := httptest.NewRecorder()
	f.handler.handleDeploy(rec, httptest.NewRequestWithContext(testAdminContext(ctx), http.MethodPost, "/deploy", strings.NewReader(body)), packID)
	return rec
}

// answer sends the pack's mod, or a 404 with noDownload, which makes every bake
// fail without a change to the server's files.
func (f *deployFixture) answer(w http.ResponseWriter) {
	if f.noDownload {
		w.WriteHeader(http.StatusNotFound)
	}
	_, _ = w.Write([]byte("jar"))
}

// blockingPack is a pack whose mod download reports that it started and then
// waits for release.
func (f *deployFixture) blockingPack(t *testing.T, version, loader string) (pack *packwiz.Pack, started <-chan struct{}, release func()) {
	t.Helper()
	begun, done := make(chan struct{}), make(chan struct{})
	var beginOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(done) }) }
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		beginOnce.Do(func() { close(begun) })
		<-done
		f.answer(w)
	}))
	t.Cleanup(download.Close)
	t.Cleanup(release)
	pack, err := f.mgr.CreatePack(&packwiz.Pack{
		Name: loader, MCVersion: version, ModLoader: loader,
		Mods: []packwiz.ModItem{{Name: loader, FileName: loader + ".jar", Side: "server", DownloadURL: download.URL}},
	})
	require.NoError(t, err)
	return pack, begun, release
}

func receive[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func (f *deployFixture) read(t *testing.T) (*storage.Server, *storage.ServerConfig) {
	t.Helper()
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	cfg, err := f.store.GetServerConfig(context.Background(), f.server.ID)
	require.NoError(t, err)
	return server, cfg
}

func TestPackwizDeployWritesOnlyWhatItChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		transport bool
		fail      bool // the deploy fails after its first write
	}{
		{name: "sync", mode: "sync"},
		{name: "failed sync", mode: "sync", fail: true},
		{name: "bake", mode: "bake"},
		{name: "bake rollback", mode: "bake", fail: true},
		{name: "transport bake", mode: "bake", transport: true},
		{name: "transport bake rollback", mode: "bake", transport: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeployFixture(t, tc.transport)

			// Another request replaces the container and edits the server and
			// its config while the deploy still holds what it read.
			var want *storage.Server
			var wantCfg *storage.ServerConfig
			edit := func() {
				require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{
					"container_id": "new-container", "pending_recreation_container_id": "",
					"status": storage.StatusRunning, "port": 25570, "max_players": 50,
					"name": "renamed", "description": "edited", "memory": 8192,
					"docker_image": "java21", "data_path": filepath.Join(t.TempDir(), "moved"), "auto_start": true,
				}))
				_, cfg := f.read(t)
				motd, opts, view := "edited", "-Dedited=true", 6
				cfg.MOTD, cfg.JVMOpts, cfg.ViewDistance = &motd, &opts, &view
				if tc.mode == "sync" {
					// Not the server row's values: a sync must not copy those.
					port, players := 26000, 60
					cfg.ServerPort, cfg.MaxPlayers = &port, &players
				}
				require.NoError(t, f.store.SaveServerConfig(ctx, cfg))
				want, wantCfg = f.read(t)
			}
			switch {
			case tc.fail && tc.mode == "bake":
				f.failDeploy(t, tc.mode, edit)
			case tc.fail:
				f.afterRead(t, edit)
				f.failDeploy(t, tc.mode, nil)
			default:
				f.afterRead(t, edit)
			}

			rec := f.deploy(t, tc.mode)
			wantCode, wantVersion, wantLoader := http.StatusOK, "1.21.1", storage.ModLoaderNeoForge
			if tc.fail {
				wantCode, wantVersion, wantLoader = http.StatusInternalServerError, "1.20.1", storage.ModLoaderFabric
			}
			require.Equal(t, wantCode, rec.Code, rec.Body.String())
			require.NotNil(t, wantCfg, "the concurrent edit did not run")

			got, cfg := f.read(t)
			require.Equal(t, "new-container", got.ContainerID)
			require.Empty(t, got.PendingRecreationContainerID)
			want.MCVersion, want.ModLoader, want.UpdatedAt = wantVersion, wantLoader, got.UpdatedAt
			require.Equal(t, want, got)

			wantPort, wantPlayers := 26000, 60
			if tc.mode == "bake" {
				// A bake copies these from the server row as it is now.
				wantPort, wantPlayers = 25570, 50
			}
			require.Equal(t, wantPort, *cfg.ServerPort)
			require.Equal(t, wantPlayers, *cfg.MaxPlayers)
			wantCfg.ServerPort, wantCfg.MaxPlayers = &wantPort, &wantPlayers
			// A failed sync leaves the config as the edit saved it.
			if tc.mode == "bake" || !tc.fail {
				wantType := storage.NormalizeModLoaderForType(wantLoader)
				wantCfg.Type, wantCfg.Version, wantCfg.UpdatedAt = &wantType, &wantVersion, cfg.UpdatedAt
			}
			if tc.mode == "sync" && !tc.fail {
				packURL := "http://example.com/api/v1/packwiz/" + f.pack.ID + "/pack.toml"
				wantCfg.PackwizURL = &packURL
			}
			require.Equal(t, wantCfg, cfg)
		})
	}
}

func TestPackwizFailedDeployKeepsANewerRuntime(t *testing.T) {
	const afterRead, beforeRollback = "after the read", "before the rollback"
	for _, tc := range []struct {
		name      string
		mode      string
		transport bool
		when      string
		version   string
		loader    storage.ModLoader
	}{
		{"sync, changed after the read", "sync", false, afterRead, "1.21.4", storage.ModLoaderQuilt},
		{"bake, changed after the read", "bake", false, afterRead, "1.21.4", storage.ModLoaderQuilt},
		{"bake, changed before the rollback", "bake", false, beforeRollback, "1.21.4", storage.ModLoaderQuilt},
		{"bake, only the version changed", "bake", false, beforeRollback, "1.21.4", storage.ModLoaderNeoForge},
		{"bake, only the loader changed", "bake", false, beforeRollback, "1.21.1", storage.ModLoaderQuilt},
		{"transport bake, changed after the read", "bake", true, afterRead, "1.21.4", storage.ModLoaderQuilt},
		{"transport bake, changed before the rollback", "bake", true, beforeRollback, "1.21.4", storage.ModLoaderQuilt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeployFixture(t, tc.transport)
			changed := false
			change := func() {
				changed = true
				server, _ := f.read(t)
				server.MCVersion, server.ModLoader = tc.version, tc.loader
				require.NoError(t, f.store.UpdateServer(ctx, server))
			}
			if tc.when == afterRead {
				f.afterRead(t, change)
				f.failDeploy(t, tc.mode, nil)
			} else {
				f.failDeploy(t, tc.mode, change)
			}

			rec := f.deploy(t, tc.mode)
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.True(t, changed)

			got, cfg := f.read(t)
			require.Equal(t, tc.version, got.MCVersion)
			require.Equal(t, tc.loader, got.ModLoader)
			require.Equal(t, tc.version, *cfg.Version)
			require.Equal(t, storage.NormalizeModLoaderForType(tc.loader), *cfg.Type)
		})
	}
}

func TestPackwizDeployToAServerThatAlreadyMatches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		transport bool
	}{
		{name: "sync", mode: "sync"},
		{name: "bake", mode: "bake"},
		{name: "transport bake", mode: "bake", transport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeployFixture(t, tc.transport)
			f.server.MCVersion, f.server.ModLoader = "1.21.1", storage.ModLoaderNeoForge
			require.NoError(t, f.store.UpdateServer(ctx, f.server))
			_, cfg := f.read(t)
			port, players := 26000, 60 // not the server row's values
			cfg.ServerPort, cfg.MaxPlayers = &port, &players
			require.NoError(t, f.store.SaveServerConfig(ctx, cfg))
			want, wantCfg := f.read(t)

			rec := f.deploy(t, tc.mode)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			// A sync still has its URL to store. A bake has nothing to write.
			got, cfg := f.read(t)
			if tc.mode == "sync" {
				packURL := "http://example.com/api/v1/packwiz/" + f.pack.ID + "/pack.toml"
				wantCfg.PackwizURL = &packURL
				want.UpdatedAt, wantCfg.UpdatedAt = got.UpdatedAt, cfg.UpdatedAt
			}
			require.Equal(t, want, got)
			require.Equal(t, wantCfg, cfg)
		})
	}
}

// Another request changes the version and loader after the deploy read a server
// that already matched the pack. The bake sets the pack's again before it
// installs anything, and a bake that fails puts the other request's back.
func TestPackwizBakeComparesTheRuntimeWhenItWrites(t *testing.T) {
	for _, transport := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("transport %v, fails %v", transport, fail), func(t *testing.T) {
				ctx := context.Background()
				f := newDeployFixture(t, transport)
				f.server.MCVersion, f.server.ModLoader = "1.21.1", storage.ModLoaderNeoForge
				require.NoError(t, f.store.UpdateServer(ctx, f.server))
				f.afterRead(t, func() {
					server, _ := f.read(t)
					server.MCVersion, server.ModLoader = "1.21.4", storage.ModLoaderQuilt
					require.NoError(t, f.store.UpdateServer(ctx, server))
				})
				code, version, loader := http.StatusOK, "1.21.1", storage.ModLoaderNeoForge
				if fail {
					code, version, loader = http.StatusInternalServerError, "1.21.4", storage.ModLoaderQuilt
					f.failDeploy(t, "bake", nil)
				}

				rec := f.deploy(t, "bake")
				require.Equal(t, code, rec.Code, rec.Body.String())
				got, cfg := f.read(t)
				require.Equal(t, version, got.MCVersion)
				require.Equal(t, loader, got.ModLoader)
				require.Equal(t, version, *cfg.Version)
				require.Equal(t, storage.NormalizeModLoaderForType(loader), *cfg.Type)
			})
		}
	}
}

// A bake that replaced no version and loader has none to put back, so its
// answer does not say that they could not be. A server that cannot be read then
// is not reported as deleted.
func TestPackwizBakeThatFailsOnAServerThatMatches(t *testing.T) {
	for _, transport := range []bool{false, true} {
		t.Run(fmt.Sprintf("transport %v", transport), func(t *testing.T) {
			f := newDeployFixture(t, transport)
			f.server.MCVersion, f.server.ModLoader = "1.21.1", storage.ModLoaderNeoForge
			require.NoError(t, f.store.UpdateServer(context.Background(), f.server))
			locked, unreadable := f.refuseWrites(t)
			// The comparison takes the write lock. After that the pack is gone,
			// so the bake fails, and so would every later write and read.
			require.NoError(t, f.store.DB().Callback().Update().After("gorm:update").Register("test:fail_later", func(tx *gorm.DB) {
				if tx.Statement.Table == "servers" && !locked.Swap(true) {
					require.NoError(t, f.mgr.DeletePack(f.pack.ID))
				}
			}))
			require.NoError(t, f.store.DB().Callback().Query().After("gorm:query").Register("test:unreadable_later", func(tx *gorm.DB) {
				if tx.Statement.Table == "servers" && locked.Load() {
					unreadable.Store(true)
				}
			}))

			rec := f.deploy(t, "bake")
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "failed to bake to server")
			require.NotContains(t, rec.Body.String(), "put back")
			require.True(t, unreadable.Load())
			require.Contains(t, strings.Join(f.handler.log.GetRecentLogs(), "\n"), "packwiz bake: failed to read server srv-deploy after bake error: ")
		})
	}
}

// Another request changes or deletes the server while the bake installs the
// pack. Its change is kept, and the answer says so instead of success. A server
// that cannot be read after the bake does not make the bake a failure.
func TestPackwizBakeReadsTheServerAgainWhenItEnds(t *testing.T) {
	ctx := context.Background()
	const changed = "the server was changed to Minecraft %s and the %s loader while the pack was installed, " +
		"and the pack is for Minecraft 1.21.1 and neoforge; deploy again to use the pack's"
	setRuntime := func(version, loader string) func(*testing.T, *deployFixture, *atomic.Bool) {
		return func(t *testing.T, f *deployFixture, _ *atomic.Bool) {
			require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"mc_version": version, "mod_loader": loader}))
		}
	}
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, f *deployFixture, unreadable *atomic.Bool)
		code   int
		body   string
		logged string
	}{
		{"changed", setRuntime("1.21.4", "quilt"), http.StatusConflict, fmt.Sprintf(changed, "1.21.4", "quilt"),
			`WARN: packwiz bake: server srv-deploy was changed to "1.21.4" "quilt" while a pack for "1.21.1" "neoforge" was installed`},
		{"only the version changed", setRuntime("1.21.4", "neoforge"), http.StatusConflict, fmt.Sprintf(changed, "1.21.4", "neoforge"), "WARN: packwiz bake"},
		{"only the loader changed", setRuntime("1.21.1", "quilt"), http.StatusConflict, fmt.Sprintf(changed, "1.21.1", "quilt"), "WARN: packwiz bake"},
		{"deleted", func(t *testing.T, f *deployFixture, _ *atomic.Bool) {
			require.NoError(t, f.store.DeleteServer(ctx, f.server.ID))
		}, http.StatusNotFound, "server not found", ""},
		{"unreadable", func(_ *testing.T, _ *deployFixture, unreadable *atomic.Bool) { unreadable.Store(true) }, http.StatusOK,
			"; the server could not be read again, so check that it still has Minecraft 1.21.1 and the neoforge loader",
			"ERROR: packwiz bake: failed to read server srv-deploy after the bake: disk I/O error"},
	} {
		for _, transport := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, transport %v", tc.name, transport), func(t *testing.T) {
				f := newDeployFixture(t, transport)
				_, unreadable := f.refuseWrites(t)
				f.onDownload = func() { tc.during(t, f, unreadable) }

				rec := f.deploy(t, "bake")
				unreadable.Store(false)
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), tc.body)
				require.Contains(t, strings.Join(f.handler.log.GetRecentLogs(), "\n"), tc.logged)
			})
		}
	}
}

// The server is also read again for a client that has left, so that the panel
// log says that the server was changed.
func TestPackwizBakeReadsTheServerAgainAfterTheClientLeaves(t *testing.T) {
	f := newDeployFixture(t, false)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	f.onDownload = func() {
		require.NoError(t, f.store.UpdateServerFields(context.Background(), f.server.ID, map[string]any{"mod_loader": "quilt"}))
		leave()
	}

	rec := f.deployWith(t, ctx, "bake")
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the mod was not downloaded")
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, strings.Join(f.handler.log.GetRecentLogs(), "\n"), `was changed to "1.21.1" "quilt"`)
}

// packWith is a pack of the fixture's version and loader with the fixture's
// working download under each name in found, and a refused one under each name
// in gone. The names in optional are of optional ones. The first download of a
// found one runs onDownload.
func (f *deployFixture) packWith(t *testing.T, found, gone []string, optional ...string) *packwiz.Pack {
	t.Helper()
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.onMissing != nil {
			f.onMissing()
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(none.Close)
	var mods []packwiz.ModItem
	for _, name := range found {
		mods = append(mods, packwiz.ModItem{Name: name, FileName: name + ".jar", Side: "server", DownloadURL: f.pack.Mods[0].DownloadURL})
	}
	for _, name := range gone {
		mods = append(mods, packwiz.ModItem{Name: name, FileName: name + ".jar", Side: "server", DownloadURL: none.URL, Optional: slices.Contains(optional, name)})
	}
	pack, err := f.mgr.CreatePack(&packwiz.Pack{Name: "Parts", MCVersion: "1.21.1", ModLoader: "neoforge", Mods: mods})
	require.NoError(t, err)
	return pack
}

const whatToDo = ". Deploy again, or in Modpack Studio replace or remove what is missing, " +
	"or set its side to client if the server does not need it\n"

// A bake that could not install a required mod says which and why. The server
// keeps the pack's version and loader if a file was installed for them, and
// gets its own back if not.
func TestPackwizBakeThatMissesAMod(t *testing.T) {
	ctx := context.Background()
	const pin = "0.16.10"
	newer := func(t *testing.T, f *deployFixture) {
		require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"mc_version": "1.21.4", "mod_loader": "quilt"}))
	}
	for _, tc := range []struct {
		name        string
		found, gone []string
		optional    []string // of the ones in gone
		matches     bool     // the server already has the pack's version and loader
		during      func(t *testing.T, f *deployFixture)
		locked      bool // the rollback finds the database locked
		code        int
		body        string
		version     string
		loader      storage.ModLoader
		pin         string
	}{
		{
			name: "some installed", found: []string{"A", "B"}, gone: []string{"C"}, code: http.StatusInternalServerError,
			body: "failed to bake to server: 1 of 3 server-side item(s) were not installed: C (the download answered 404)" +
				"; 2 were, and the server stays on Minecraft 1.21.1 and the neoforge loader" + whatToDo,
			version: "1.21.1", loader: storage.ModLoaderNeoForge,
		},
		{
			name: "none installed", gone: []string{"C", "D"}, code: http.StatusInternalServerError,
			body: "failed to bake to server: 2 of 2 server-side item(s) were not installed: C (the download answered 404), D (the download answered 404)" +
				"; no file on the server was changed" + whatToDo,
			version: "1.20.1", loader: storage.ModLoaderFabric, pin: pin,
		},
		{
			name: "none installed on a server that matches", gone: []string{"C"}, matches: true, code: http.StatusInternalServerError,
			body:    "; no file on the server was changed" + whatToDo,
			version: "1.21.1", loader: storage.ModLoaderNeoForge, pin: pin,
		},
		{
			name: "none installed and nothing to put back", gone: []string{"C"}, matches: true, locked: true, code: http.StatusInternalServerError,
			body:    "; no file on the server was changed" + whatToDo,
			version: "1.21.1", loader: storage.ModLoaderNeoForge, pin: pin,
		},
		{
			name: "none installed and not put back", gone: []string{"C"}, locked: true, code: http.StatusInternalServerError,
			body:    "; no file on the server was changed" + notPutBack + `, and it cleared the pinned loader build "0.16.10"` + whatToDo,
			version: "1.21.1", loader: storage.ModLoaderNeoForge,
		},
		{
			name: "more than an answer lists", gone: []string{"C", "D", "E", "F", "G", "H", "I"}, code: http.StatusInternalServerError,
			body:    "G (the download answered 404) and 2 more, which the panel log names; no file",
			version: "1.20.1", loader: storage.ModLoaderFabric, pin: pin,
		},
		{
			name: "a required and an optional one missing", gone: []string{"C", "D"}, optional: []string{"C"}, code: http.StatusInternalServerError,
			body:    "2 of 2 server-side item(s) were not installed: D (the download answered 404), C (the download answered 404); no file",
			version: "1.20.1", loader: storage.ModLoaderFabric, pin: pin,
		},
		{
			name: "server changed meanwhile", found: []string{"A"}, gone: []string{"C"}, during: newer, code: http.StatusInternalServerError,
			body: "1 of 2 server-side item(s) were not installed: C (the download answered 404); the server was changed to Minecraft 1.21.4 " +
				"and the quilt loader while the pack was installed, and the pack is for Minecraft 1.21.1 and neoforge; deploy again to use the pack's" + whatToDo,
			version: "1.21.4", loader: storage.ModLoaderQuilt,
		},
		{
			name: "server deleted meanwhile", found: []string{"A"}, gone: []string{"C"}, code: http.StatusNotFound, body: "server not found\n",
			during: func(t *testing.T, f *deployFixture) { require.NoError(t, f.store.DeleteServer(ctx, f.server.ID)) },
		},
		{
			name: "none installed, server deleted meanwhile", gone: []string{"C"}, code: http.StatusNotFound, body: "server not found\n",
			during: func(t *testing.T, f *deployFixture) { require.NoError(t, f.store.DeleteServer(ctx, f.server.ID)) },
		},
		{
			name: "none installed, server that matches deleted meanwhile", gone: []string{"C"}, matches: true, code: http.StatusNotFound, body: "server not found\n",
			during: func(t *testing.T, f *deployFixture) { require.NoError(t, f.store.DeleteServer(ctx, f.server.ID)) },
		},
		{
			name: "only an optional one missing", found: []string{"A"}, gone: []string{"C"}, optional: []string{"C"}, code: http.StatusOK,
			body:    "; 1 optional item(s) were not installed: C (the download answered 404)\"",
			version: "1.21.1", loader: storage.ModLoaderNeoForge,
		},
	} {
		for _, transport := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, transport %v", tc.name, transport), func(t *testing.T) {
				f := newDeployFixture(t, transport)
				require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"loader_version": pin}))
				if tc.matches {
					require.NoError(t, f.store.UpdateServerFields(ctx, f.server.ID, map[string]any{"mc_version": "1.21.1", "mod_loader": "neoforge"}))
				}
				pack := f.packWith(t, tc.found, tc.gone, tc.optional...)
				f.onDownload = func() {
					if tc.during != nil {
						tc.during(t, f)
					}
				}
				if len(tc.found) == 0 {
					f.onMissing = f.onDownload
				}
				locked, _ := f.refuseWrites(t)
				if tc.locked {
					// The first write to the config is the bake's own. If the server
					// matches, there is only the write that takes the lock.
					require.NoError(t, f.store.DB().Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:lock_after_bake_write", func(tx *gorm.DB) {
						if tx.Statement.Table == "server_configs" || tc.matches && tx.Statement.Table == "servers" {
							locked.Store(true)
						}
					}))
				}

				rec := f.deployPack(ctx, f.server.ID, "bake", pack.ID)
				locked.Store(false)
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), tc.body)
				logs := strings.Join(f.handler.log.GetRecentLogs(), "\n")
				for _, name := range tc.gone {
					if tc.code != http.StatusOK {
						require.Contains(t, logs, `"`+name+` (the download answered 404)"`)
					}
				}
				if tc.version == "" {
					return
				}
				got, cfg := f.read(t)
				require.Equal(t, tc.version, got.MCVersion)
				require.Equal(t, tc.loader, got.ModLoader)
				require.Equal(t, tc.pin, got.LoaderVersion)
				if tc.during == nil && !tc.matches {
					require.Equal(t, tc.version, *cfg.Version)
				}
			})
		}
	}
}

// On a transport node the bake ends when its client leaves. The items that are
// left were not installed, so it does not count as done.
func TestPackwizTransportBakeWhoseClientLeaves(t *testing.T) {
	for _, tc := range []struct {
		name    string
		leaveAt int32 // the download during which the client leaves
		version string
		loader  storage.ModLoader
	}{
		{"before anything is installed", 1, "1.20.1", storage.ModLoaderFabric},
		{"after one mod", 2, "1.21.1", storage.ModLoaderNeoForge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeployFixture(t, true)
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			var downloads atomic.Int32
			download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if downloads.Add(1) == tc.leaveAt {
					leave()
					<-r.Context().Done() // the bake gave this download up
				}
				_, _ = w.Write([]byte("jar"))
			}))
			t.Cleanup(download.Close)
			f.pack.Mods[0].DownloadURL = download.URL
			rec := f.deployPack(ctx, f.server.ID, "bake", f.packWith(t, []string{"A", "B", "C"}, nil).ID)
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Equal(t, tc.leaveAt, downloads.Load())
			got, _ := f.read(t)
			require.Equal(t, tc.version, got.MCVersion)
			require.Equal(t, tc.loader, got.ModLoader)
		})
	}
}

// storedPack is a pack with a mod and a datapack that are stored in it, as after
// an upload. Their URLs are at an address that a download is refused for, as on
// a panel in a home network.
func (f *deployFixture) storedPack(t *testing.T) (pack *packwiz.Pack, mod, datapack []byte) {
	t.Helper()
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "")
	const panel = "http://192.168.1.10:8080/api/v1/packwiz/"
	mod = bytes.Repeat([]byte("stored mod"), 10_000) // more than one read
	sum := sha512.Sum512(mod)
	pack, err := f.mgr.CreatePack(&packwiz.Pack{Name: "Stored", MCVersion: "1.21.1", ModLoader: "neoforge", Mods: []packwiz.ModItem{{
		Name: "Mod", FileName: "mod.jar", Side: "server", DownloadURL: panel + "stored/mods/mod.jar",
		HashFormat: "sha512", Hash: hex.EncodeToString(sum[:]),
	}}})
	require.NoError(t, err)
	require.NoError(t, f.mgr.SavePackFile(pack.ID, "mods/mod.jar", bytes.NewReader(mod)))

	datapack = testZipBytes(t, map[string]string{"pack.mcmeta": `{"pack":{"pack_format":48,"description":"stored"}}`})
	_, err = f.mgr.AddContentFile(pack.ID, packwiz.ContentKindDatapack, "data.zip", packwiz.ContentUploadMetadata{Name: "Data"},
		panel+pack.ID+"/datapacks/data.zip", bytes.NewReader(datapack))
	require.NoError(t, err)
	return pack, mod, datapack
}

// Files that are stored in the pack are installed from there. The panel cannot
// download them from itself if it has a private address.
func TestPackwizBakeInstallsTheFilesStoredInThePack(t *testing.T) {
	for _, transport := range []bool{false, true} {
		t.Run(fmt.Sprintf("transport %v", transport), func(t *testing.T) {
			f := newDeployFixture(t, transport)
			pack, mod, datapack := f.storedPack(t)

			rec := f.deployPack(context.Background(), f.server.ID, "bake", pack.ID)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "Baked 1 mod(s) and 1 datapack(s)")
			root := f.dataRoot
			if transport {
				root = filepath.Dir(root) // what the fake transport opens
			}
			for name, want := range map[string][]byte{"mods/mod.jar": mod, "world/datapacks/data.zip": datapack} {
				got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
				require.NoError(t, err)
				require.True(t, bytes.Equal(want, got), name)
			}
		})
	}
}

// leavingTransport is a node whose client leaves at the first write to it.
type leavingTransport struct {
	fakeNodeTransport
	leave func()
}

func (l *leavingTransport) Open(ctx context.Context, node nodestorage.NodeInfo, path string) (nodestorage.Accessor, error) {
	accessor, err := l.fakeNodeTransport.Open(ctx, node, path)
	return leavingAccessor{accessor, l.leave}, err
}

type leavingAccessor struct {
	nodestorage.Accessor
	leave func()
}

func (a leavingAccessor) BeginWrite(ctx context.Context, rel string, limit int64) (storageworker.AtomicWriter, error) {
	w, err := a.Accessor.BeginWrite(ctx, rel, limit)
	return leavingWriter{w, a.leave}, err
}

type leavingWriter struct {
	storageworker.AtomicWriter
	leave func()
}

func (w leavingWriter) Write(p []byte) (int, error) {
	w.leave()
	return w.AtomicWriter.Write(p)
}

// The client leaves while a stored file is copied to a transport node. The copy
// stops there, nothing is installed, and the server gets its runtime back.
func TestPackwizTransportBakeWhoseClientLeavesDuringACopy(t *testing.T) {
	f := newDeployFixture(t, true)
	pack, _, _ := f.storedPack(t)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	root := filepath.Dir(f.dataRoot)
	f.handler.SetStorageResolver(nodestorage.NewResolver(&leavingTransport{fakeNodeTransport{root: root}, leave}))

	rec := f.deployPack(ctx, f.server.ID, "bake", pack.ID)
	require.ErrorIs(t, ctx.Err(), context.Canceled, "nothing was copied")
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "2 of 2 server-side item(s) were not installed")
	require.Contains(t, rec.Body.String(), "; no file on the server was changed")
	require.NoFileExists(t, filepath.Join(root, "mods", "mod.jar"))
	require.NoFileExists(t, filepath.Join(root, "world", "datapacks", "data.zip"))
	got, _ := f.read(t)
	require.Equal(t, "1.20.1", got.MCVersion)
	require.Equal(t, storage.ModLoaderFabric, got.ModLoader)
}

// A bake whose datapack directory cannot be made fails before it writes a mod,
// so that the server gets its runtime back without the pack's mods.
func TestPackwizBakeWithoutADatapackDirectoryWritesNoMod(t *testing.T) {
	f := newDeployFixture(t, false)
	f.onDownload = func() { t.Error("a mod was downloaded") }
	require.NoError(t, os.MkdirAll(f.dataRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.dataRoot, "world"), nil, 0o600))

	rec := f.deploy(t, "bake")
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to create content directory")
	require.NoFileExists(t, filepath.Join(f.dataRoot, "mods", "example.jar"))
	got, _ := f.read(t)
	require.Equal(t, "1.20.1", got.MCVersion)
	require.Equal(t, storage.ModLoaderFabric, got.ModLoader)
}

// failingNodeWrites is a node storage whose writes fail at one step.
type failingNodeWrites struct {
	nodestorage.Accessor
	step string
}

func (a failingNodeWrites) BeginWrite(context.Context, string, int64) (storageworker.AtomicWriter, error) {
	if a.step == "begin" {
		return nil, errors.New("begin failed")
	}
	return failingNodeWriter{a.step}, nil
}

type failingNodeWriter struct{ step string }

func (w failingNodeWriter) Write(p []byte) (int, error) {
	if w.step == "write" {
		return 0, errors.New("write failed")
	}
	return len(p), nil
}
func (w failingNodeWriter) Close() error  { return nil }
func (w failingNodeWriter) Commit() error { return errors.New("commit failed") }

// Only a commit that failed can have left the archive in place.
func TestNodeArchiveSinkSaysWhatMayHaveChanged(t *testing.T) {
	for step, want := range map[string]bool{"begin": false, "write": false, "commit": true} {
		changed, err := nodeArchiveSink{accessor: failingNodeWrites{step: step}, dir: "mods"}.WriteArchive(context.Background(), "a.jar", strings.NewReader("jar"), 10)
		require.EqualError(t, err, step+" failed")
		require.Equal(t, want, changed, step)
	}
}

func TestPackwizBakeRollsBackAfterTheClientLeaves(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	f := newDeployFixture(t, false)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	f.onDownload = leave
	f.noDownload = true

	rec := f.deployWith(t, ctx, "bake")
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the mod was not downloaded")

	got, cfg := f.read(t)
	require.Equal(t, "1.20.1", got.MCVersion)
	require.Equal(t, storage.ModLoaderFabric, got.ModLoader)
	require.Equal(t, "1.20.1", *cfg.Version)
	require.Equal(t, "FABRIC", *cfg.Type)
}

// A pinned loader build belongs to the loader. A deploy that changes the loader
// clears it, one that keeps the loader keeps it, and a rollback puts it back
// together with the loader.
func TestPackwizDeployAndThePinnedLoaderBuild(t *testing.T) {
	const pin = "0.16.10"
	pinNow := func(t *testing.T, f *deployFixture, build string) {
		require.NoError(t, f.store.UpdateServerFields(context.Background(), f.server.ID, map[string]any{"loader_version": build}))
	}
	for _, tc := range []struct {
		name   string
		loader string // the pack's
		fail   bool   // the bake fails, and the server is on fabric again
		during string // another build pinned before the rollback
		want   string
	}{
		{name: "another loader", loader: "neoforge", want: ""},
		{name: "same loader", loader: "fabric", want: pin},
		{name: "another loader, rolled back", loader: "neoforge", fail: true, want: pin},
		{name: "another loader, build pinned for it, rolled back", loader: "neoforge", fail: true, during: "21.1.84", want: pin},
		{name: "same loader, newer build pinned, rolled back", loader: "fabric", fail: true, during: "0.17.2", want: "0.17.2"},
	} {
		for _, kind := range []string{"sync", "bake", "transport bake"} {
			if tc.fail && kind == "sync" {
				continue // a failed sync has written nothing
			}
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				f := newDeployFixture(t, kind == "transport bake")
				f.pack.ModLoader = tc.loader
				require.NoError(t, f.mgr.UpdatePack(f.pack))
				pinNow(t, f, pin)
				mode, code := strings.TrimPrefix(kind, "transport "), http.StatusOK
				if tc.fail {
					code = http.StatusInternalServerError
					f.failDeploy(t, mode, func() {
						if tc.during != "" {
							pinNow(t, f, tc.during)
						}
					})
				}

				rec := f.deploy(t, mode)
				require.Equal(t, code, rec.Code, rec.Body.String())
				got, _ := f.read(t)
				require.Equal(t, tc.want, got.LoaderVersion)
				if tc.fail {
					require.Equal(t, storage.ModLoaderFabric, got.ModLoader)
				}
			})
		}
	}
}

// A rollback that fails says which pinned loader build the deploy cleared.
func TestPackwizBakeReportsAPinItCouldNotPutBack(t *testing.T) {
	const pin = "0.16.10"
	for _, tc := range []struct{ loader, note string }{
		{"neoforge", notPutBack + `, and it cleared the pinned loader build "0.16.10"`},
		{"fabric", strings.Replace(notPutBack, "neoforge", "fabric", 1)},
	} {
		t.Run(tc.loader, func(t *testing.T) {
			f := newDeployFixture(t, false)
			f.pack.ModLoader = tc.loader
			require.NoError(t, f.mgr.UpdatePack(f.pack))
			require.NoError(t, f.store.UpdateServerFields(context.Background(), f.server.ID, map[string]any{"loader_version": pin}))
			locked, _ := f.refuseWrites(t)
			f.failDeploy(t, "bake", func() { locked.Store(true) })

			rec := f.deploy(t, "bake")
			locked.Store(false)
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.True(t, strings.HasSuffix(rec.Body.String(), tc.note+"\n"), rec.Body.String())
			require.Contains(t, strings.Join(f.handler.log.GetRecentLogs(), "\n"), `back to "1.20.1" "fabric", loader build "0.16.10"`)
		})
	}
}

// notPutBack is what the answer for a failed bake adds when its rollback failed.
const notPutBack = `; the server's Minecraft version and mod loader could not be put back: ` +
	`this deploy set them to "1.21.1" and "neoforge", so they may no longer match the server's files`

// refuseWrites makes every write to the store fail as on a locked database, and
// every read of a server fail, while the switch it returns for each is on.
func (f *deployFixture) refuseWrites(t *testing.T) (locked, unreadable *atomic.Bool) {
	t.Helper()
	locked, unreadable = &atomic.Bool{}, &atomic.Bool{}
	// Later in a statement than failDeploy's hook, so a switch that hook turns
	// on already holds for the first write of the rollback.
	require.NoError(t, f.store.DB().Callback().Update().Before("gorm:update").Register("test:locked", func(tx *gorm.DB) {
		if locked.Load() {
			_ = tx.AddError(errors.New("database is locked"))
		}
	}))
	require.NoError(t, f.store.DB().Callback().Query().Before("gorm:query").Register("test:unreadable", func(tx *gorm.DB) {
		if unreadable.Load() && tx.Statement.Table == "servers" {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	return locked, unreadable
}

// A bake fails after it wrote the version and loader, and its rollback then
// fails or is skipped. The answer is the bake error, and after it notPutBack
// unless the server has another version and loader by then. If the server is
// gone, the answer is that.
func TestPackwizBakeReportsARollbackThatFailed(t *testing.T) {
	const failed = "ERROR: packwiz bake rollback failed after bake error: "
	const values = `); server srv-deploy, from "1.21.1" "neoforge" back to "1.20.1" "fabric"`
	deleteServer := func(t *testing.T, f *deployFixture) {
		require.NoError(t, f.store.DeleteServer(context.Background(), f.server.ID))
	}
	newerRuntime := func(t *testing.T, f *deployFixture) {
		server, _ := f.read(t)
		server.MCVersion, server.ModLoader = "1.21.4", storage.ModLoaderQuilt
		require.NoError(t, f.store.UpdateServer(context.Background(), server))
	}
	for _, tc := range []struct {
		name           string
		beforeRollback func(t *testing.T, f *deployFixture)
		locked         bool   // the rollback's write finds the database locked
		unreadable     bool   // and the server cannot be read either
		note           string // what the answer adds to the bake error
		version        string // what the server is left on, or blank when it is gone
		loader         storage.ModLoader
		logged         []string // what the log says about the rollback
	}{
		{name: "put back", version: "1.20.1", loader: storage.ModLoaderFabric},
		{
			name: "database locked", locked: true, note: notPutBack, version: "1.21.1", loader: storage.ModLoaderNeoForge,
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "database locked and unreadable", locked: true, unreadable: true, note: notPutBack,
			version: "1.21.1", loader: storage.ModLoaderNeoForge,
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "database locked, newer version and loader", locked: true, beforeRollback: newerRuntime,
			version: "1.21.4", loader: storage.ModLoaderQuilt,
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "database locked, only the loader is newer", locked: true, version: "1.21.1", loader: storage.ModLoaderQuilt,
			beforeRollback: func(t *testing.T, f *deployFixture) {
				server, _ := f.read(t)
				server.ModLoader = storage.ModLoaderQuilt
				require.NoError(t, f.store.UpdateServer(context.Background(), server))
			},
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "database locked, only the version is newer", locked: true, version: "1.21.4", loader: storage.ModLoaderNeoForge,
			beforeRollback: func(t *testing.T, f *deployFixture) {
				server, _ := f.read(t)
				server.MCVersion = "1.21.4"
				require.NoError(t, f.store.UpdateServer(context.Background(), server))
			},
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "database locked, server deleted", locked: true, beforeRollback: deleteServer,
			logged: []string{failed + "database is locked (original: ", values},
		},
		{
			name: "config row deleted", note: notPutBack, version: "1.21.1", loader: storage.ModLoaderNeoForge,
			beforeRollback: func(t *testing.T, f *deployFixture) {
				require.NoError(t, f.store.DB().Where("server_id = ?", f.server.ID).Delete(&storage.ServerConfig{}).Error)
			},
			logged: []string{failed + "server config not found (original: ", values},
		},
		{
			name: "server deleted", beforeRollback: deleteServer,
			logged: []string{failed + "server not found (original: ", values},
		},
		{
			name: "server deleted and unreadable", unreadable: true, beforeRollback: deleteServer,
			logged: []string{failed + "server not found (original: ", values},
		},
		{
			name: "newer version and loader", beforeRollback: newerRuntime, version: "1.21.4", loader: storage.ModLoaderQuilt,
			logged: []string{"WARN: packwiz bake rollback skipped: server srv-deploy has a newer version or loader"},
		},
	} {
		for _, transport := range []bool{false, true} {
			name := tc.name
			if transport {
				name += ", transport node"
			}
			t.Run(name, func(t *testing.T) {
				f := newDeployFixture(t, transport)
				locked, unreadable := f.refuseWrites(t)
				reached := false
				f.failDeploy(t, "bake", func() {
					reached = true
					if tc.beforeRollback != nil {
						tc.beforeRollback(t, f)
					}
					locked.Store(tc.locked)
					unreadable.Store(tc.unreadable)
				})

				rec := f.deploy(t, "bake")
				locked.Store(false)
				unreadable.Store(false)
				require.True(t, reached, "the deploy did not reach its rollback")
				_, bakeErr := f.mgr.GetPack(f.pack.ID)
				require.Error(t, bakeErr, "the bake did not fail on its missing pack")

				code, body := http.StatusInternalServerError, "failed to bake to server: "+bakeErr.Error()+tc.note+"\n"
				if tc.version == "" {
					code, body = http.StatusNotFound, "server not found\n"
				}
				require.Equal(t, code, rec.Code)
				require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
				require.Equal(t, body, rec.Body.String())

				logs := strings.Join(f.handler.log.GetRecentLogs(), "\n")
				if len(tc.logged) == 0 {
					require.NotContains(t, logs, "rollback")
				}
				for _, want := range tc.logged {
					require.Contains(t, logs, want)
				}

				got, err := f.store.GetServer(context.Background(), f.server.ID)
				if tc.version == "" {
					require.ErrorIs(t, err, storage.ErrServerNotFound)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tc.version, got.MCVersion)
				require.Equal(t, tc.loader, got.ModLoader)
			})
		}
	}
}

// The client leaves during a bake that then fails, and the rollback fails too.
// The rollback is still tried, and what it could not do is still logged.
func TestPackwizBakeLogsAFailedRollbackAfterTheClientLeaves(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	f := newDeployFixture(t, false)
	locked, _ := f.refuseWrites(t)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	// The download comes after the deploy's own write.
	f.onDownload = func() {
		leave()
		locked.Store(true)
	}
	f.noDownload = true

	rec := f.deployWith(t, ctx, "bake")
	locked.Store(false)
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the mod was not downloaded")
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.True(t, strings.HasPrefix(rec.Body.String(), "failed to bake to server: "), rec.Body.String())
	require.True(t, strings.HasSuffix(rec.Body.String(), notPutBack+whatToDo), rec.Body.String())
	require.Contains(t, strings.Join(f.handler.log.GetRecentLogs(), "\n"),
		"ERROR: packwiz bake rollback failed after bake error: database is locked (original: ")

	got, _ := f.read(t)
	require.Equal(t, "1.21.1", got.MCVersion)
	require.Equal(t, storage.ModLoaderNeoForge, got.ModLoader)
}

// Two bakes of different packs overlap and both fail. Whatever the second one is
// told, the server and its config must end as they were before both.
func TestPackwizOverlappingBakesThatFailKeepTheOriginalRuntime(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	f := newDeployFixture(t, false)
	f.noDownload = true
	want, wantCfg := f.read(t)
	first, firstStarted, releaseFirst := f.blockingPack(t, "1.21.1", "neoforge")
	second, secondStarted, releaseSecond := f.blockingPack(t, "1.21.4", "quilt")
	bake := func(pack *packwiz.Pack) <-chan *httptest.ResponseRecorder {
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- f.deployPack(context.Background(), f.server.ID, "bake", pack.ID) }()
		return result
	}

	firstDone := bake(first)
	receive(t, firstStarted, "the first bake to download")
	server, _ := f.read(t)
	require.Equal(t, "1.21.1", server.MCVersion, "the first bake is past its write")

	// The second one either is refused now or runs into its own download. The
	// first to start then also fails first.
	secondDone := bake(second)
	var secondRec *httptest.ResponseRecorder
	select {
	case secondRec = <-secondDone:
	case <-secondStarted:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the second bake")
	}
	releaseFirst()
	firstRec := receive(t, firstDone, "the first bake to finish")
	releaseSecond()
	if secondRec == nil {
		secondRec = receive(t, secondDone, "the second bake to finish")
	}

	requireOriginal := func() {
		t.Helper()
		got, cfg := f.read(t)
		want.UpdatedAt, wantCfg.UpdatedAt = got.UpdatedAt, cfg.UpdatedAt
		require.Equal(t, want, got)
		require.Equal(t, wantCfg, cfg)
	}
	requireOriginal()
	require.Equal(t, http.StatusInternalServerError, firstRec.Code, firstRec.Body.String())
	require.Equal(t, http.StatusConflict, secondRec.Code, secondRec.Body.String())

	// The refused one runs once the first has finished, and fails cleanly too.
	retry := receive(t, bake(second), "the retried bake to finish")
	require.Equal(t, http.StatusInternalServerError, retry.Code, retry.Body.String())
	requireOriginal()
}

func TestPackwizDeployRefusesASecondOnTheSameServer(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	ctx := context.Background()
	f := newDeployFixture(t, false)
	pack, started, release := f.blockingPack(t, "1.21.1", "neoforge")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.deployPack(ctx, f.server.ID, "bake", pack.ID) }()
	receive(t, started, "the bake to download")

	// Only another deploy is refused. Stopping or backing up the server is not.
	transition, err := docker.TryBeginServerTransition(f.server.ID)
	require.NoError(t, err)
	transition.Release()
	want, wantCfg := f.read(t)
	rec := f.deploy(t, "sync")
	require.Equal(t, http.StatusConflict, rec.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Contains(t, body["error"], "a modpack deploy is already running on this server")
	got, cfg := f.read(t)
	require.Equal(t, want, got)
	require.Equal(t, wantCfg, cfg)

	// Another server is not held up.
	other := seedRemoteModServer(t, f.store, "srv-other", filepath.Join(t.TempDir(), "other"), t.TempDir())
	require.Equal(t, http.StatusOK, f.deployPack(ctx, other.ID, "sync", f.pack.ID).Code)

	release()
	require.Equal(t, http.StatusOK, receive(t, done, "the bake to finish").Code)
	require.Equal(t, http.StatusOK, f.deploy(t, "sync").Code)
}

func TestPackwizDeployCanRunAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  string
		setup func(t *testing.T, f *deployFixture)
		code  int
	}{
		{"sync", "sync", nil, http.StatusOK},
		{"failed sync", "sync", func(t *testing.T, f *deployFixture) { f.failDeploy(t, "sync", nil) }, http.StatusInternalServerError},
		{"bake", "bake", nil, http.StatusOK},
		{"failed bake", "bake", func(_ *testing.T, f *deployFixture) { f.noDownload = true }, http.StatusInternalServerError},
		{"missing server", "bake", func(t *testing.T, f *deployFixture) {
			require.NoError(t, f.store.DeleteServer(context.Background(), f.server.ID))
		}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeployFixture(t, false)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			for range 2 {
				rec := f.deploy(t, tc.mode)
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
			}
		})
	}
}

// A deploy whose read of the server fails does not say that the server is
// missing: for the server, only a row that is gone is 404. The cause goes to
// the log and not to the caller, and a request that is over is not logged as
// a fault.
func TestPackwizDeployReportsAFailedServerRead(t *testing.T) {
	const cause = "database is locked"
	for _, tc := range []struct {
		name   string
		err    error
		over   bool // the request ends while the read runs
		code   int
		body   string
		logged bool
	}{
		{name: "database error", err: errors.New(cause), code: http.StatusInternalServerError, body: "failed to get server\n", logged: true},
		{name: "request over", err: errors.New("interrupted (9)"), over: true, code: http.StatusInternalServerError, body: "failed to get server\n"},
		{name: "row gone", err: gorm.ErrRecordNotFound, code: http.StatusNotFound, body: "server not found\n"},
	} {
		for _, mode := range []string{"sync", "bake"} {
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				f := newDeployFixture(t, false)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				reads := 0
				require.NoError(t, f.store.DB().Callback().Query().Before("gorm:query").Register("test:fail_deploy_server_read", func(tx *gorm.DB) {
					if tx.Statement.Table != "servers" {
						return
					}
					reads++
					if tc.over {
						cancel()
					}
					_ = tx.AddError(tc.err)
				}))

				rec := f.deployWith(t, ctx, mode)
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				require.Equal(t, tc.body, rec.Body.String())
				require.Equal(t, 1, reads, "the deploy stops at the read that failed")
				logs := strings.Join(f.handler.log.GetRecentLogs(), "\n")
				if tc.logged {
					require.Contains(t, logs, "ERROR: Failed to get server: "+cause)
				} else {
					require.NotContains(t, logs, "Failed to get server")
				}
			})
		}
	}
}

// A deploy to a server deleted between the deploy's read of the server and its
// read of the config answers as for a server that was never there. A server
// that is still there without a config row is an internal error, as before.
func TestPackwizDeployToAServerDeletedBeforeTheConfigRead(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(f *deployFixture) error
		code   int
		body   string
	}{
		{"server deleted", func(f *deployFixture) error { return f.store.DeleteServer(ctx, f.server.ID) },
			http.StatusNotFound, "server not found\n"},
		{"config row missing", func(f *deployFixture) error {
			return f.store.DB().Where("server_id = ?", f.server.ID).Delete(&storage.ServerConfig{}).Error
		}, http.StatusInternalServerError, "failed to get server config\n"},
	} {
		for _, mode := range []string{"sync", "bake"} {
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				f := newDeployFixture(t, false)
				f.afterServerRead(t, func() { require.NoError(t, tc.change(f)) })

				rec := f.deploy(t, mode)
				require.Equal(t, tc.code, rec.Code, rec.Body.String())
				require.Equal(t, tc.body, rec.Body.String())
			})
		}
	}
}

// A deploy that changes the runtime of a server deleted after the deploy read
// it and its config answers as for a server that was never there, and does not
// bring it back.
func TestPackwizDeployToAServerDeletedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		transport  bool
	}{
		{name: "sync", mode: "sync"},
		{name: "bake", mode: "bake"},
		{name: "bake on a transport-only node", mode: "bake", transport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeployFixture(t, tc.transport)
			f.afterRead(t, func() { require.NoError(t, f.store.DeleteServer(ctx, f.server.ID)) })

			rec := f.deploy(t, tc.mode)
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.Equal(t, "server not found\n", rec.Body.String())
			_, err := f.store.GetServer(ctx, f.server.ID)
			require.ErrorIs(t, err, storage.ErrServerNotFound)
			_, err = f.store.GetServerConfig(ctx, f.server.ID)
			require.ErrorIs(t, err, storage.ErrServerConfigNotFound)
		})
	}
}
