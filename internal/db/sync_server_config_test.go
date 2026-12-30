// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newSyncStore(t *testing.T) (*Store, *Server) {
	t.Helper()
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true, MaxConnections: 5,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	server := &Server{ID: "server-1", Name: "One", NodeID: "local", ModLoader: ModLoaderForge, MCVersion: "1.20.1", Status: StatusStopped, DataPath: "/data"}
	require.NoError(t, store.CreateServer(context.Background(), server))
	return store, server
}

// The repair reads both rows after it has the writer lock.
func TestSyncServerConfigWithServerKeepsWhatIsSavedBeforeItsWrite(t *testing.T) {
	ctx := context.Background()
	store, server := newSyncStore(t)
	require.NoError(t, store.DB().Exec("UPDATE server_configs SET version = 'LATEST'").Error)
	deployed := false
	require.NoError(t, store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:deploy", func(*gorm.DB) {
		if deployed {
			return
		}
		deployed = true
		url := "http://panel/pack.toml"
		_, err := store.SetServerRuntime(ctx, server.ID, ServerRuntime{MCVersion: "1.21.4", ModLoader: ModLoaderFabric}, &url)
		require.NoError(t, err)
	}))
	require.NoError(t, store.SyncServerConfigWithServer(ctx, server))
	require.True(t, deployed)
	got, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.21.4", *got.Version)
	require.NotNil(t, got.PackwizURL)
	require.Equal(t, "http://panel/pack.toml", *got.PackwizURL)
}

func TestSyncServerConfigWithServerReportsAFailedRead(t *testing.T) {
	store, server := newSyncStore(t)
	failed := errors.New("read failed")
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:fail_read", func(tx *gorm.DB) {
		_ = tx.AddError(failed)
	}))
	require.ErrorIs(t, store.SyncServerConfigWithServer(context.Background(), server), failed)
}
