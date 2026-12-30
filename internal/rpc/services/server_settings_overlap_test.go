// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const deployedPackURL = "http://panel/api/v1/packwiz/pack/pack.toml"

// deployPack writes what a packwiz deploy in sync mode writes.
func deployPack(t *testing.T, store *db.Store, id string) {
	t.Helper()
	url := deployedPackURL
	_, err := store.SetServerRuntime(context.Background(), id, db.ServerRuntime{MCVersion: "1.21.4", ModLoader: db.ModLoaderFabric}, &url)
	require.NoError(t, err)
}

func requireDeployKept(t *testing.T, store *db.Store, id string) (*db.Server, *db.ServerConfig) {
	t.Helper()
	server, err := store.GetServer(context.Background(), id)
	require.NoError(t, err)
	config, err := store.GetServerConfig(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, "1.21.4", server.MCVersion)
	require.Equal(t, db.ModLoaderFabric, server.ModLoader)
	require.Equal(t, "1.21.4", *config.Version)
	require.Equal(t, "FABRIC", strings.ToUpper(*config.Type))
	require.NotNil(t, config.PackwizURL)
	require.Equal(t, deployedPackURL, *config.PackwizURL)
	return server, config
}

// beforeFirstWrite runs change once, after everything that the request read
// first and just before its first write to one of the tables.
func beforeFirstWrite(t *testing.T, store *db.Store, change func(), tables ...string) {
	t.Helper()
	done := false
	hook := func(tx *gorm.DB) {
		for _, table := range tables {
			if !done && tx.Statement.Table == table {
				done = true
				change()
			}
		}
	}
	require.NoError(t, store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:before_update", hook))
	require.NoError(t, store.DB().Callback().Create().Before("gorm:begin_transaction").Register("test:before_create", hook))
	t.Cleanup(func() { require.True(t, done, "nothing was changed") })
}

func newOverlapConfigServer(t *testing.T) (*ConfigService, *db.Store) {
	t.Helper()
	svc, store := setupConfigTestService(t)
	createConfigServer(t, store, &db.Server{
		ID: "server-1", Name: "One", NodeID: "local", Port: 25565, Memory: 1024, MaxPlayers: 20,
		MCVersion: "1.20.1", ModLoader: db.ModLoaderForge, Status: db.StatusStopped, DataPath: t.TempDir(),
	})
	return svc, store
}

func readServerConfig(t *testing.T, svc *ConfigService) map[string]string {
	t.Helper()
	res, err := svc.GetServerConfig(context.Background(), connect.NewRequest(&v1.GetServerConfigRequest{ServerId: "server-1"}))
	require.NoError(t, err)
	values := map[string]string{}
	for _, category := range res.Msg.Categories {
		for _, property := range category.Properties {
			values[property.Key] = property.GetValue()
		}
	}
	return values
}

func TestGetServerConfigKeepsADeployMadeMeanwhile(t *testing.T) {
	for _, table := range []string{"servers", "server_configs"} {
		t.Run("after it read "+table, func(t *testing.T) {
			svc, store := newOverlapConfigServer(t)
			onFirstRead(t, store, table, func() { deployPack(t, store, "server-1") })
			values := readServerConfig(t, svc)
			requireDeployKept(t, store, "server-1")
			require.Equal(t, "1.21.4", values["version"])
			require.Equal(t, deployedPackURL, values["packwizUrl"])
		})
	}
}

func TestUpdateServerConfigKeepsADeployMadeMeanwhile(t *testing.T) {
	svc, store := newOverlapConfigServer(t)
	beforeFirstWrite(t, store, func() { deployPack(t, store, "server-1") }, "server_configs")
	_, err := svc.UpdateServerConfig(context.Background(), connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId: "server-1", Updates: map[string]string{"motd": "Saved", "difficulty": ""},
	}))
	require.NoError(t, err)
	_, config := requireDeployKept(t, store, "server-1")
	require.Equal(t, "Saved", *config.MOTD)
	require.Nil(t, config.Difficulty, "a cleared field stays cleared")
}

// The container is replaced with the server and the config of one moment.
func TestUpdateServerConfigRecreatesWithTheDeployMadeMeanwhile(t *testing.T) {
	svc, store := newOverlapConfigServer(t)
	api, fake := newRecoveryDockerAPI(t)
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), svc.log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	svc.docker, svc.pool = client, docker.NewClientPool(store, client, svc.log)
	require.NoError(t, store.UpdateServerFields(context.Background(), "server-1", map[string]any{"container_id": "observed", "docker_image": "java21"}))
	beforeFirstWrite(t, store, func() { deployPack(t, store, "server-1") }, "server_configs")

	_, err = svc.UpdateServerConfig(context.Background(), connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId: "server-1", Updates: map[string]string{"motd": "Saved"},
	}))
	require.NoError(t, err)
	require.Equal(t, 1, fake.createCount())
	created := fake.creates[0]
	require.Contains(t, created["Env"], "VERSION=1.21.4")
	require.Contains(t, created["Env"], "PACKWIZ_URL="+deployedPackURL)
	require.Equal(t, "1.21.4", created["Labels"].(map[string]any)["carbon-panel.server.version"])
}

func TestUpdateServerConfigSavesNothingFromARefusedRequest(t *testing.T) {
	svc, store := newOverlapConfigServer(t)
	seedConfigMOTD(t, store, "server-1", "Before")
	_, err := svc.UpdateServerConfig(context.Background(), connect.NewRequest(&v1.UpdateServerConfigRequest{
		ServerId: "server-1", Updates: map[string]string{"motd": "After", "enableJmx": "perhaps"},
	}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.Equal(t, "Before", *liveMOTD(t, store, "server-1"))
}

func TestGetServerConfigWritesOnlyToRepair(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change string
		writes bool
	}{
		"nothing to repair":       {change: "UPDATE server_configs SET motd = 'Saved'"},
		"another version":         {change: "UPDATE server_configs SET version = 'LATEST'", writes: true},
		"another loader":          {change: "UPDATE server_configs SET type = NULL", writes: true},
		"another port":            {change: "UPDATE server_configs SET server_port = 1", writes: true},
		"another limit":           {change: "UPDATE server_configs SET max_players = 1", writes: true},
		"a server with no config": {change: "DELETE FROM server_configs", writes: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store := newOverlapConfigServer(t)
			require.NoError(t, store.DB().Exec(tc.change).Error)
			wrote := false
			note := func(*gorm.DB) { wrote = true }
			require.NoError(t, store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:note_update", note))
			require.NoError(t, store.DB().Callback().Create().Before("gorm:begin_transaction").Register("test:note_create", note))
			first := readServerConfig(t, svc)
			require.Equal(t, tc.writes, wrote)

			wrote = false
			require.Equal(t, first, readServerConfig(t, svc), "a second read gives the same values, the RCON password included")
			require.False(t, wrote)
			stored, err := store.GetServerConfig(ctx, "server-1")
			require.NoError(t, err)
			require.Equal(t, "1.20.1", *stored.Version)
			require.Equal(t, "FORGE", strings.ToUpper(*stored.Type))
			require.Equal(t, 25565, *stored.ServerPort)
			require.Equal(t, 20, *stored.MaxPlayers)
		})
	}
}

// A config is not made for a server that was deleted while it was read.
func TestGetServerConfigLeavesNoConfigForADeletedServer(t *testing.T) {
	ctx := context.Background()
	svc, store := newOverlapConfigServer(t)
	onFirstRead(t, store, "servers", func() { require.NoError(t, store.DeleteServer(ctx, "server-1")) })
	_, err := svc.GetServerConfig(ctx, connect.NewRequest(&v1.GetServerConfigRequest{ServerId: "server-1"}))
	require.Error(t, err)
	_, err = store.GetServerConfig(ctx, "server-1")
	require.ErrorIs(t, err, db.ErrServerConfigNotFound)
}
