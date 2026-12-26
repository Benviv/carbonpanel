// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func TestUpdateModuleStageLeavesTheLiveModule(t *testing.T) {
	ctx := context.Background()
	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:           fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName),
			AutoMigrate:    true,
			MaxConnections: 5,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	data := t.TempDir()
	server := &storage.Server{ID: "mod-stage", Name: "mod-stage", DataPath: data, Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.CreateModuleTemplate(ctx, &storage.ModuleTemplate{
		ID: "tpl", Name: "Baseline", DockerImage: "alpine:latest",
	}))
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "map", Name: "map", ServerID: server.ID, TemplateID: "tpl", Status: "stopped", Config: "old",
	}).Error)

	svc := NewModuleService(store, nil, nil, nil, nil, nil, nil, logger.New())
	next := "new"
	staged, err := svc.UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{
		Id:     "map",
		Config: &next,
		Stage:  true,
	}))
	require.NoError(t, err)
	require.True(t, staged.Msg.GetStaged())
	require.Equal(t, "old", staged.Msg.GetModule().GetConfig())

	live, err := store.GetModule(ctx, "map")
	require.NoError(t, err)
	require.Equal(t, "old", live.Config)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	rows, err := store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, storage.StagedKindModule, rows[0].Kind)
}

// A shared-batch refusal from StageModuleChange is a precondition failure, not
// an internal error, so the UI can surface the same conflict reason as the
// Configuration path.
func TestUpdateModuleStageMapsBatchConflictToFailedPrecondition(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	server := &storage.Server{ID: "mod-stage-conflict", Name: "mod-stage-conflict", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.CreateModuleTemplate(ctx, &storage.ModuleTemplate{
		ID: "tpl-conflict", Name: "Baseline", DockerImage: "alpine:latest",
	}))
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "map-conflict", Name: "map", ServerID: server.ID, TemplateID: "tpl-conflict", Status: "stopped", Config: "old",
	}).Error)
	_, err := store.StageConfigChange(ctx, server.ID, map[string]any{"motd": "cron"}, storage.StagedApplyScheduled, "0 3 * * *")
	require.NoError(t, err)

	svc := NewModuleService(store, nil, nil, nil, nil, nil, nil, logger.New())
	next := "new"
	_, err = svc.UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{
		Id:     "map-conflict",
		Config: &next,
		Stage:  true,
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err),
		"a shared-batch conflict is a precondition failure")

	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "the refused stage added no content row")
}

// A staged module change is refused before it writes while a staged update or a
// backup restore owns the server's data path. That is a refusal to retry, not
// an internal error.
func TestUpdateModuleStageRefusedWhileTheDataPathIsOwned(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	server := &storage.Server{ID: "mod-stage-owned", Name: "mod-stage-owned", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.CreateModuleTemplate(ctx, &storage.ModuleTemplate{
		ID: "tpl-owned", Name: "Baseline", DockerImage: "alpine:latest",
	}))
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "map-owned", Name: "map", ServerID: server.ID, TemplateID: "tpl-owned", Status: "stopped", Config: "old",
	}).Error)
	owner, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err)
	t.Cleanup(owner.Release)

	svc := NewModuleService(store, nil, nil, nil, nil, nil, nil, logger.New())
	next := "new"
	_, err = svc.UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{
		Id:     "map-owned",
		Config: &next,
		Stage:  true,
	}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "refusal = %v", err)
	require.Empty(t, stagedFiles(t, server.DataPath), "the refused stage wrote no file")
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "the refused stage added no content row")
}
