// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestPackwizBakeDeployRefusesWhenModuleGateHeld(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{
		Name: "GatePack", Author: "Tester", Version: "1.0.0", MCVersion: "1.21.1", ModLoader: "fabric", LoaderVersion: "0.16.0",
	})
	require.NoError(t, err)

	server := &storage.Server{
		ID:         "srv-packwiz-fence",
		Name:       "Fence Test",
		NodeID:     "local",
		Port:       25565,
		Memory:     2048,
		MaxPlayers: 20,
		Status:     storage.StatusStopped,
		ModLoader:  storage.ModLoaderFabric,
		MCVersion:  "1.21.1",
		DataPath:   t.TempDir(),
	}
	require.NoError(t, store.CreateServer(ctx, server))

	h := NewPackwizHandler(mgr, store, nil, logger.New(), nil, newTestDeployEnforcer(t, store), nil)
	pub, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err)
	defer pub.Release()

	req := httptest.NewRequestWithContext(testAdminContext(ctx), http.MethodPost, "/api/v1/packwiz/"+pack.ID+"/deploy", bytes.NewReader([]byte(`{"server_id":"`+server.ID+`","mode":"bake"}`)))
	rec := httptest.NewRecorder()
	h.handleDeploy(rec, req, pack.ID)
	require.Equal(t, http.StatusConflict, rec.Code)
}

func TestStagedConfigOperationsRefuseWhenModuleGateHeld(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	server := &storage.Server{
		ID:        "srv-staged-fence",
		Name:      "Staged Fence",
		NodeID:    "local",
		Port:      25565,
		Memory:    2048,
		MaxPlayers: 20,
		Status:    storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	ops := NewStagedConfigOperations(store)
	_, err := ops.Stage(ctx, "   ", map[string]any{"motd": "x"}, storage.StagedApplyOnRestart, "")
	var stagedErr *StagedConfigError
	require.ErrorAs(t, err, &stagedErr)
	require.Equal(t, http.StatusBadRequest, stagedErr.Status)

	archive, err := module.TryBeginServerModuleArchive(server.ID)
	require.NoError(t, err)
	defer archive.Release()

	_, err = ops.Stage(ctx, server.ID, map[string]any{"motd": "x"}, storage.StagedApplyOnRestart, "")
	require.ErrorAs(t, err, &stagedErr)
	require.Equal(t, http.StatusConflict, stagedErr.Status)
}
