// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var (
	fabricRuntime   = ServerRuntime{MCVersion: "1.20.1", ModLoader: ModLoaderFabric}
	neoForgeRuntime = ServerRuntime{MCVersion: "1.21.1", ModLoader: ModLoaderNeoForge}
	quiltRuntime    = ServerRuntime{MCVersion: "1.21.4", ModLoader: ModLoaderQuilt}
)

func newRuntimeStore(t *testing.T) *Store {
	t.Helper()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateServer(context.Background(), &Server{
		ID: "srv", Name: "srv", MCVersion: fabricRuntime.MCVersion, ModLoader: fabricRuntime.ModLoader,
	}))
	return store
}

func requireRuntime(t *testing.T, store *Store, want ServerRuntime) {
	t.Helper()
	server, err := store.GetServer(context.Background(), "srv")
	require.NoError(t, err)
	require.Equal(t, want, ServerRuntime{MCVersion: server.MCVersion, ModLoader: server.ModLoader})
}

func TestServerRuntimeSetAndRestore(t *testing.T) {
	ctx := context.Background()
	store := newRuntimeStore(t)

	previous, err := store.SetServerRuntime(ctx, "srv", neoForgeRuntime, nil)
	require.NoError(t, err)
	require.Equal(t, fabricRuntime, previous)
	requireRuntime(t, store, neoForgeRuntime)

	restored, err := store.RestoreServerRuntime(ctx, "srv", quiltRuntime, previous)
	require.NoError(t, err)
	require.False(t, restored)
	requireRuntime(t, store, neoForgeRuntime)

	restored, err = store.RestoreServerRuntime(ctx, "srv", neoForgeRuntime, previous)
	require.NoError(t, err)
	require.True(t, restored)
	requireRuntime(t, store, fabricRuntime)
}

func TestSetServerRuntimeWithoutAConfigWritesNothing(t *testing.T) {
	ctx := context.Background()
	store := newRuntimeStore(t)
	require.NoError(t, store.DB().Where("server_id = ?", "srv").Delete(&ServerConfig{}).Error)

	_, err := store.SetServerRuntime(ctx, "srv", neoForgeRuntime, nil)
	require.ErrorIs(t, err, ErrServerConfigNotFound)
	requireRuntime(t, store, fabricRuntime)
}

func TestSetServerRuntimeOnAMissingServer(t *testing.T) {
	_, err := newRuntimeStore(t).SetServerRuntime(context.Background(), "gone", neoForgeRuntime, nil)
	require.ErrorIs(t, err, ErrServerNotFound)
}

// A writer that arrives between the read and the write must wait, or the
// restore would replace a runtime it did not check.
func TestRestoreServerRuntimeBlocksWritersAfterItsRead(t *testing.T) {
	ctx := context.Background()
	store := newRuntimeStore(t)

	started := false
	wrote := make(chan error, 1)
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("test:write_after_read", func(tx *gorm.DB) {
		if started || tx.Statement.Table != "servers" {
			return
		}
		started = true
		go func() {
			wrote <- store.UpdateServerFields(ctx, "srv", map[string]any{
				"mc_version": quiltRuntime.MCVersion, "mod_loader": quiltRuntime.ModLoader,
			})
		}()
		select {
		case err := <-wrote:
			t.Errorf("another writer got in after the read: %v", err)
			wrote <- err
		case <-time.After(300 * time.Millisecond):
		}
	}))

	restored, err := store.RestoreServerRuntime(ctx, "srv", fabricRuntime, neoForgeRuntime)
	require.NoError(t, err)
	require.True(t, restored)
	require.NoError(t, <-wrote)
	requireRuntime(t, store, quiltRuntime)
}
