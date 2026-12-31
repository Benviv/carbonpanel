// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// TestSaveServerConfigTakesWriterLockWithoutConfigRow proves the writer lock
// does not depend on the row existing: a legacy server can reach the guard and
// the save with no persisted config yet.
func TestSaveServerConfigTakesWriterLockWithoutConfigRow(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	open := func() *Store {
		store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
			Path: path, AutoMigrate: true, MaxConnections: 5,
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	store := open()
	competing := open()

	server := &Server{
		ID: "config-writer-lock-absent", Name: "config-writer-lock-absent",
		ModLoader: ModLoaderFabric, MCVersion: "1.21.1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	_, err := store.AddStagedContent(ctx, reviewedModCandidateRow(server.ID))
	require.NoError(t, err)
	saved, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NoError(t, store.DB().Where("server_id = ?", server.ID).Delete(&ServerConfig{}).Error)
	stop := make(chan struct{})
	var writers sync.WaitGroup
	writers.Add(1)
	go func() {
		defer writers.Done()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = competing.DB().Exec("UPDATE servers SET name = name WHERE id = ?", server.ID).Error
			}
		}
	}()

	var failures atomic.Int64
	for i := 0; i < 600; i++ {
		motd := fmt.Sprintf("absent-%d", i)
		saved.MOTD = &motd
		if saveErr := store.SaveServerConfig(ctx, saved); saveErr != nil {
			failures.Add(1)
		}
	}
	close(stop)
	writers.Wait()
	require.Zero(t, failures.Load(), "config saves without a config row must still take the writer lock first")
}

// TestSaveServerConfigTakesWriterLockBeforeGuardReads is the regression for
// SQLITE_BUSY_SNAPSHOT on concurrent config saves. The reviewed-mod guard used
// to read first inside a deferred transaction; a competing commit between that
// read and the save turned the write upgrade into "database is locked" (busy
// snapshot), which busy_timeout does not retry. The save must take SQLite's
// writer lock before any guard read, so the read and the save share one writer
// snapshot.
func TestSaveServerConfigTakesWriterLockBeforeGuardReads(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	open := func() *Store {
		store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
			Path: path, AutoMigrate: true, MaxConnections: 5,
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	// Two handles on one database file: the subject save and the competing
	// writer each own a connection pool, as two panel processes or a WAL reader
	// would.
	store := open()
	competing := open()

	server := &Server{
		ID: "config-writer-lock", Name: "config-writer-lock",
		ModLoader: ModLoaderFabric, MCVersion: "1.21.1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	_, err := store.AddStagedContent(ctx, reviewedModCandidateRow(server.ID))
	require.NoError(t, err, "the fixture needs a staged reviewed candidate so the guard reads run")

	stop := make(chan struct{})
	var writers sync.WaitGroup
	writers.Add(1)
	go func() {
		defer writers.Done()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// Any commit advances the WAL snapshot the save must not
				// straddle.
				_ = competing.DB().Exec("UPDATE servers SET name = name WHERE id = ?", server.ID).Error
			}
		}
	}()

	live, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	const iterations = 3000
	var failures atomic.Int64
	var mu sync.Mutex
	byMessage := map[string]int{}
	for i := 0; i < iterations; i++ {
		next := *live
		motd := fmt.Sprintf("motd-%d", i)
		next.MOTD = &motd
		if saveErr := store.SaveServerConfig(ctx, &next); saveErr != nil {
			failures.Add(1)
			mu.Lock()
			byMessage[saveErr.Error()]++
			mu.Unlock()
			continue
		}
		*live = next
	}
	close(stop)
	writers.Wait()

	require.Zero(t, failures.Load(),
		"%d/%d config saves failed against a competing writer: %v",
		failures.Load(), iterations, byMessage)

	// The guard itself stays intact: a runtime-target move is refused and
	// leaves the live row unchanged, while non-runtime saves above succeeded.
	moved, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("motd-%d", iterations-1), *moved.MOTD,
		"a non-runtime save under a staged reviewed mod must persist")
	version := "1.21.4"
	moved.Version = &version
	require.ErrorIs(t, store.SaveServerConfig(ctx, moved), ErrStagedModVersionChange)

	after, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "1.21.1", *after.Version, "a refused runtime save must not commit")
	require.True(t, strings.EqualFold("fabric", *after.Type))
}

func TestStagedRuntimeChangeBlockedWithReviewedModCandidate(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true, MaxConnections: 1,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	server := &Server{
		ID: "rt-guard", Name: "rt-guard",
		ModLoader: ModLoaderFabric, MCVersion: "1.21.1",
	}
	require.NoError(t, store.CreateServer(ctx, server))
	candidate := reviewedModCandidateRow(server.ID)
	staged, err := store.AddStagedContent(ctx, candidate)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	// Staging a runtime target move while a reviewed mod candidate is staged
	// must be refused before any row is created.
	_, _, err = store.StageServerRuntimeUpdateExpectingRevisionReceipt(
		ctx, server.ID, map[string]any{RuntimeFieldMCVersion: "1.21.4"},
		UpdateWindowNextRestart, nil, 0, staged.BatchID, batch.Revision,
	)
	require.ErrorIs(t, err, ErrStagedModVersionChange)

	// Display metadata remains allowed.
	_, _, err = store.StageServerRuntimeUpdateExpectingRevisionReceipt(
		ctx, server.ID, map[string]any{RuntimeFieldName: "rt-guard-renamed"},
		UpdateWindowNextRestart, nil, 0, staged.BatchID, batch.Revision,
	)
	require.NoError(t, err)

	// A pre-existing runtime target row (e.g. legacy DB) must block
	// publication compatibility checks for the batch and unbatched rows.
	require.NoError(t, store.DB().Create(&StagedRuntimeChange{
		ID: "legacy-rt-row", ServerID: server.ID, BatchID: staged.BatchID,
		Payload: `{"mc_version":"1.21.4"}`, BasePayload: `{"mc_version":"1.21.1"}`,
		Status: StagedStatusStaged,
	}).Error)
	require.ErrorIs(t, store.RequireNoPendingReviewedModRuntimeChanges(ctx, server.ID, staged.BatchID), ErrStagedModVersionChange)
}

func TestMissingServerConfigRespectsDockerOverridesAndNoDeadlock(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true, MaxConnections: 1,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	server := &Server{
		ID: "missing-cfg-override", Name: "missing-cfg-override",
		ModLoader: ModLoaderFabric, MCVersion: "1.21.1",
		DockerOverrides: &v1.DockerOverrides{Environment: map[string]string{"TYPE": "FABRIC", "VERSION": "1.21.1"}},
	}
	require.NoError(t, store.CreateServer(ctx, server))
	_, err = store.AddStagedContent(ctx, reviewedModCandidateRow(server.ID))
	require.NoError(t, err)
	require.NoError(t, store.DB().Where("server_id = ?", server.ID).Delete(&ServerConfig{}).Error)

	// Changing DockerOverrides.VERSION with no ServerConfig row must fail.
	moved := *server
	moved.DockerOverrides = &v1.DockerOverrides{Environment: map[string]string{"TYPE": "FABRIC", "VERSION": "1.21.4"}}
	_, err = store.CommitServerSettings(ctx, ServerSettingsCommit{
		ServerID: server.ID, Base: server, Proposed: &moved,
	})
	require.ErrorIs(t, err, ErrStagedModVersionChange)

	// SaveServerConfig with a diverging version and no live row must fail when
	// DockerOverrides does not pin VERSION (clear overrides on the server row
	// first to exercise the server-row fallback branch, then restore).
	savedOverrides := server.DockerOverrides
	noOverrides := *server
	noOverrides.DockerOverrides = nil
	require.NoError(t, store.DB().Save(&noOverrides).Error)
	diverging := store.CreateDefaultServerConfig(server.ID)
	v := "1.21.4"
	diverging.Version = &v
	require.ErrorIs(t, store.SaveServerConfig(ctx, diverging), ErrStagedModVersionChange)
	server.DockerOverrides = savedOverrides
	require.NoError(t, store.DB().Save(server).Error)

	// Non-runtime CommitServerSettings with MaxConnections=1 and missing
	// ServerConfig must succeed without deadlocking in createDefaultServerConfig.
	renamed := *server
	renamed.Name = "missing-cfg-renamed"
	saved, err := store.CommitServerSettings(ctx, ServerSettingsCommit{
		ServerID: server.ID, Base: server, Proposed: &renamed,
	})
	require.NoError(t, err)
	require.Equal(t, "missing-cfg-renamed", saved.Name)
	gotCfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, gotCfg)

	// A request that does not say what it read, or what it proposes, is refused.
	for _, commit := range []ServerSettingsCommit{
		{ServerID: server.ID, Proposed: &renamed},
		{ServerID: server.ID, Base: server},
		{ServerID: "another", Base: server, Proposed: &renamed},
		{ServerID: server.ID, Base: server, Proposed: &renamed, SaveConfig: true, ProposedConfig: gotCfg},
		{ServerID: server.ID, Base: server, Proposed: &renamed, SaveConfig: true, BaseConfig: gotCfg},
	} {
		_, err := store.CommitServerSettings(ctx, commit)
		require.ErrorContains(t, err, "requires")
	}
}
