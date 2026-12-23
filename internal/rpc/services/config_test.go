// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

func setupConfigTestService(t *testing.T) (*ConfigService, *storage.Store) {
	t.Helper()

	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:           fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName),
			AutoMigrate:    true,
			MaxConnections: 5,
		},
	})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatalf("failed to migrate: %v", err)
	}
	return NewConfigService(store, &config.Config{}, nil, nil, logger.New()), store
}

func mountConfigTestClient(t *testing.T, svc *ConfigService) carbonpanelv1connect.ConfigServiceClient {
	t.Helper()
	pattern, handler := carbonpanelv1connect.NewConfigServiceHandler(svc)
	mux := http.NewServeMux()
	mux.Handle(pattern, handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return carbonpanelv1connect.NewConfigServiceClient(server.Client(), server.URL)
}

type configRecreatorFake struct {
	result *docker.RecreateContainerResult
	err    error
}

func (f configRecreatorFake) RecreateContainer(context.Context, string, *storage.Server, *storage.ServerConfig) (*docker.RecreateContainerResult, error) {
	return f.result, f.err
}

func TestConfigRecreatePersistsPartialReplacementOnStartFailure(t *testing.T) {
	ctx := context.Background()
	_, store := setupConfigTestService(t)
	server := &storage.Server{
		ID: "config-recreate-test", Name: "Config Recreate", NodeID: "node-1",
		Port: 25565, Memory: 2048, ContainerID: "old-container", Status: storage.StatusRunning,
	}
	require.NoError(t, store.CreateServer(ctx, server))
	dockerErr := fmt.Errorf("replacement failed to start")
	recreator := configRecreatorFake{
		result: &docker.RecreateContainerResult{NewContainerID: "replacement-container", WasRunning: true},
		err:    dockerErr,
	}

	err := recreateServerContainerWithClient(ctx, store, recreator, logger.New(), server, &storage.ServerConfig{ServerID: server.ID})
	require.ErrorIs(t, err, dockerErr)
	updated, getErr := store.GetServer(ctx, server.ID)
	require.NoError(t, getErr)
	assert.Equal(t, "replacement-container", updated.ContainerID)
	assert.Equal(t, storage.StatusError, updated.Status)
}

func TestConfigRecreateClearsStaleContainerIDWhenReplacementIsAbsent(t *testing.T) {
	ctx := context.Background()
	_, store := setupConfigTestService(t)
	server := &storage.Server{
		ID: "config-recreate-empty", Name: "Config Recreate Empty", NodeID: "node-1",
		Port: 25566, Memory: 2048, ContainerID: "old-container", Status: storage.StatusRunning,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	err := recreateServerContainerWithClient(ctx, store, configRecreatorFake{err: fmt.Errorf("create failed")}, logger.New(), server, &storage.ServerConfig{ServerID: server.ID})
	require.Error(t, err)
	updated, getErr := store.GetServer(ctx, server.ID)
	require.NoError(t, getErr)
	assert.Empty(t, updated.ContainerID)
	assert.Equal(t, storage.StatusError, updated.Status)
}

func TestConfigRecreateRetainsOriginalContainerIDWhenStopFails(t *testing.T) {
	ctx := context.Background()
	_, store := setupConfigTestService(t)
	server := &storage.Server{
		ID: "config-recreate-stop-failure", Name: "Config Recreate Stop Failure", NodeID: "node-1",
		Port: 25567, Memory: 2048, ContainerID: "old-container", Status: storage.StatusRunning,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	err := recreateServerContainerWithClient(ctx, store, configRecreatorFake{
		result: &docker.RecreateContainerResult{NewContainerID: "old-container", WasRunning: true},
		err:    fmt.Errorf("docker stop failed"),
	}, logger.New(), server, &storage.ServerConfig{ServerID: server.ID})
	require.Error(t, err)
	updated, getErr := store.GetServer(ctx, server.ID)
	require.NoError(t, getErr)
	assert.Equal(t, "old-container", updated.ContainerID)
	assert.Equal(t, storage.StatusError, updated.Status)
}

func TestUpdateServerConfigStageDoesNotRecreate(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	statuses := []storage.ServerStatus{storage.StatusRunning, storage.StatusDeepSleep, storage.StatusPaused}
	for i, status := range statuses {
		id := "stage-" + string(status)
		require.NoError(t, store.CreateServer(ctx, &storage.Server{
			ID: id, Name: id, NodeID: "node-1", Port: 26000 + i, Memory: 1024,
			ContainerID: "container-" + string(status), Status: status,
		}))
		cfg := store.CreateDefaultServerConfig(id)
		motd := "live"
		cfg.MOTD = &motd
		require.NoError(t, store.SaveServerConfig(ctx, cfg))

		res, err := svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
			ServerId:    id,
			Updates:     map[string]string{"motd": "staged-" + string(status)},
			Stage:       true,
			Window:      v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_AT_TIME,
			ApplyAtUnix: time.Now().UTC().Add(time.Hour).Unix(),
		}))
		require.NoError(t, err)
		assert.True(t, res.Msg.GetStaged())

		got, err := store.GetServer(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, status, got.Status)
		assert.Equal(t, "container-"+string(status), got.ContainerID)
		live, err := store.GetServerConfig(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, live.MOTD)
		assert.Equal(t, "live", *live.MOTD)
	}

	// An immediate apply while running is refused before it can write the live
	// row or ask Docker to recreate the container.
	_, err := svc.UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId: "stage-" + string(storage.StatusRunning),
		Updates:  map[string]string{"motd": "applied-now"},
	}))
	require.Error(t, err)
	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "Schedule these changes instead")
	live, err := store.GetServerConfig(ctx, "stage-"+string(storage.StatusRunning))
	require.NoError(t, err)
	require.NotNil(t, live.MOTD)
	assert.Equal(t, "live", *live.MOTD)
}

func TestConfigService_GetGlobalSettings(t *testing.T) {
	svc, _ := setupConfigTestService(t)

	res, err := svc.GetGlobalSettings(context.Background(), connect.NewRequest(&v1.GetGlobalSettingsRequest{}))
	require.NoError(t, err)
	assert.NotEmpty(t, res.Msg.Categories)
}

func TestMountedGlobalConfigSyncPreservesWorldBindTarget(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	global, _, err := store.GetGlobalSettings(ctx)
	require.NoError(t, err)
	level, props, motd := "global-level", "level-name=global-override", "global message"
	global.Level, global.CustomServerProperties, global.MOTD = &level, &props, &motd
	require.NoError(t, store.UpdateGlobalSettings(ctx, global))

	locked, available := "global-sync-world-owner", "global-sync-available"
	for i, id := range []string{locked, available} {
		require.NoError(t, store.CreateServer(ctx, &storage.Server{
			ID: id, Name: id, Port: 27000 + i, Status: storage.StatusStopped,
		}))
	}
	cfg, err := store.GetServerConfig(ctx, locked)
	require.NoError(t, err)
	oldLevel, oldProps := "local-level", "level-name=local-override"
	cfg.Level, cfg.CustomServerProperties = &oldLevel, &oldProps
	require.NoError(t, store.SaveServerConfig(ctx, cfg))
	op, _, err := store.BeginServerOperation(ctx, locked, "", "", "test-world-owner", "world-bind", "test-digest")
	require.NoError(t, err)

	client := mountConfigTestClient(t, svc)
	res, err := client.SyncGlobalSettingsToServers(ctx, connect.NewRequest(&v1.SyncGlobalSettingsToServersRequest{}))
	require.NoError(t, err)
	require.EqualValues(t, 2, res.Msg.GetUpdatedServersCount())
	protected, err := store.GetServerConfig(ctx, locked)
	require.NoError(t, err)
	require.Equal(t, &oldLevel, protected.Level)
	require.Equal(t, &oldProps, protected.CustomServerProperties)
	require.Equal(t, &motd, protected.MOTD)
	unlocked, err := store.GetServerConfig(ctx, available)
	require.NoError(t, err)
	require.Equal(t, &level, unlocked.Level)
	require.Equal(t, &props, unlocked.CustomServerProperties)

	// A sync limited to the protected fields performs no write for the owner.
	require.NoError(t, store.UpdateGlobalSettings(ctx, &storage.ServerConfig{
		Level: &level, CustomServerProperties: &props,
	}))
	res, err = client.SyncGlobalSettingsToServers(ctx, connect.NewRequest(&v1.SyncGlobalSettingsToServersRequest{}))
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Msg.GetUpdatedServersCount())

	require.NoError(t, store.AdvanceServerOperation(ctx, op.ID, storage.ServerOperationPrepared, storage.ServerOperationFailed, "fixture released"))
	_, err = client.SyncGlobalSettingsToServers(ctx, connect.NewRequest(&v1.SyncGlobalSettingsToServersRequest{}))
	require.NoError(t, err)
	released, err := store.GetServerConfig(ctx, locked)
	require.NoError(t, err)
	require.Equal(t, &level, released.Level)
	require.Equal(t, &props, released.CustomServerProperties)
}

func TestMountedGlobalConfigSyncRestoresOnlyMissingDefaults(t *testing.T) {
	ctx := context.Background()
	svc, store := setupConfigTestService(t)
	require.NoError(t, store.UpdateGlobalSettings(ctx, &storage.ServerConfig{}))
	existing, missing := "global-sync-existing", "global-sync-missing"
	for i, id := range []string{existing, missing} {
		require.NoError(t, store.CreateServer(ctx, &storage.Server{
			ID: id, Name: id, Port: 27100 + i, Status: storage.StatusStopped,
		}))
	}
	before, err := store.GetServerConfig(ctx, existing)
	require.NoError(t, err)
	require.NoError(t, store.DB().Where("server_id = ?", missing).Delete(&storage.ServerConfig{}).Error)
	_, err = store.GetServerConfig(ctx, missing)
	require.ErrorIs(t, err, storage.ErrServerConfigNotFound)

	client := mountConfigTestClient(t, svc)
	res, err := client.SyncGlobalSettingsToServers(ctx, connect.NewRequest(&v1.SyncGlobalSettingsToServersRequest{}))
	require.NoError(t, err)
	assert.EqualValues(t, 1, res.Msg.GetUpdatedServersCount())
	restored, err := store.GetServerConfig(ctx, missing)
	require.NoError(t, err)
	require.NotNil(t, restored.RCONPassword)
	require.NotEmpty(t, *restored.RCONPassword)
	after, err := store.GetServerConfig(ctx, existing)
	require.NoError(t, err)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt)
}

func TestConfigService_GetServerConfig_NotFound(t *testing.T) {
	svc, _ := setupConfigTestService(t)

	_, err := svc.GetServerConfig(context.Background(), connect.NewRequest(&v1.GetServerConfigRequest{
		ServerId: "no-such-server",
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok, "expected connect error, got %T", err)
	assert.Equal(t, connect.CodeNotFound, connectErr.Code())
}

func TestApplyConfigUpdates(t *testing.T) {
	type sample struct {
		Name    string  `json:"name"`
		Port    int     `json:"port"`
		Enabled *bool   `json:"enabled"`
		Ratio   float64 `json:"ratio"`
	}

	cfg := &sample{}
	require.NoError(t, applyConfigUpdates(cfg, map[string]string{
		"name":    "srv",
		"port":    "25565",
		"enabled": "true",
		"ratio":   "1.5",
		"unknown": "ignored",
	}))
	assert.Equal(t, "srv", cfg.Name)
	assert.Equal(t, 25565, cfg.Port)
	require.NotNil(t, cfg.Enabled)
	assert.True(t, *cfg.Enabled)
	assert.Equal(t, 1.5, cfg.Ratio)

	// Empty string unsets (zeroes) the field.
	require.NoError(t, applyConfigUpdates(cfg, map[string]string{"name": "", "enabled": ""}))
	assert.Equal(t, "", cfg.Name)
	assert.Nil(t, cfg.Enabled)

	// Bad values are errors, not silent coercions.
	assert.Error(t, applyConfigUpdates(cfg, map[string]string{"port": "not-a-number"}))
}

func TestApplyConfigUpdates_RejectsInt32AndIntOverflow(t *testing.T) {
	type intSample struct {
		Count int   `json:"count"`
		Port  int32 `json:"port"`
		Big   int64 `json:"big"`
	}

	cfg := &intSample{}
	require.NoError(t, applyConfigUpdates(cfg, map[string]string{
		"count": "2147483647",
		"port":  "2147483647",
		"big":   "9223372036854775807",
	}))
	assert.Equal(t, int(2147483647), cfg.Count)
	assert.Equal(t, int32(2147483647), cfg.Port)
	assert.Equal(t, int64(9223372036854775807), cfg.Big)

	assert.Error(t, applyConfigUpdates(cfg, map[string]string{"port": "2147483648"}))
	assert.Error(t, applyConfigUpdates(cfg, map[string]string{"port": "-2147483649"}))
	assert.Error(t, applyConfigUpdates(cfg, map[string]string{"count": "9223372036854775808"}))
	assert.Equal(t, int32(2147483647), cfg.Port, "failed update must not overwrite existing value")
}

func TestGetSelectOptionsAndCategoryIndex(t *testing.T) {
	assert.Equal(t, []string{"peaceful", "easy", "normal", "hard"}, getSelectOptions("difficulty"))
	assert.Empty(t, getSelectOptions("no-such-key"))

	assert.Equal(t, 0, getCategoryIndex("memory"))
	assert.Equal(t, -1, getCategoryIndex("no-such-key"))
}
