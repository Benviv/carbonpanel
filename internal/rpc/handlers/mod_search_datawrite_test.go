// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"context"
	"net/http"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestModInstallRefusesWhenModuleGateHeld(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	server := &storage.Server{
		ID:        "srv-mod-install-fence",
		Name:      "Mod Install Fence",
		NodeID:    "local",
		Port:      25565,
		Memory:    2048,
		MaxPlayers: 20,
		Status:    storage.StatusStopped,
		ModLoader: storage.ModLoaderFabric,
		MCVersion: "1.21.1",
		DataPath:  t.TempDir(),
	}
	require.NoError(t, store.CreateServer(ctx, server))

	mgr := NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{})
	pub, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err)
	defer pub.Release()

	_, browseErr := mgr.Install(ctx, server, []InstallModItem{{Name: "test-mod", DownloadURL: "https://example.invalid/test.jar"}}, ModInstallActor{Name: "tester"})
	require.NotNil(t, browseErr)
	require.Equal(t, http.StatusConflict, browseErr.Status)
	require.Contains(t, browseErr.Message, module.ErrStagedPublication.Error())
}
