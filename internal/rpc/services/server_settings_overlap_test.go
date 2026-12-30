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
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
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

func TestUpdateServerKeepsWhatWasSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "server-1", db.StatusStopped, 2048)
	beforeFirstWrite(t, svc.store, func() {
		deployPack(t, svc.store, server.ID)
		require.NoError(t, svc.store.UpdateServerFields(ctx, server.ID, map[string]any{
			"container_id": "adopted", "last_started": nil, "modpack_loader": "quilt",
		}))
	}, "server_configs")
	res, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{
		Id: server.ID, Name: "Renamed", MaxPlayers: 40, Memory: 4096,
		// A client that sends its whole form repeats what it loaded.
		McVersion: "1.21.1", ModLoader: "vanilla", LoaderVersion: strPtr(""), DockerImage: "java21",
	}))
	require.NoError(t, err)

	got, config := requireDeployKept(t, svc.store, server.ID)
	require.Equal(t, "Renamed", got.Name)
	require.Equal(t, 40, got.MaxPlayers)
	require.Equal(t, 40, *config.MaxPlayers)
	require.Equal(t, 4096, got.Memory)
	require.Nil(t, got.LastStarted)
	require.Equal(t, db.ModLoader("quilt"), got.ModpackLoader)
	require.Equal(t, "1.21.4", res.Msg.Server.McVersion)
	require.Equal(t, "adopted", got.PendingRecreationContainerID, "the container of the row is the one to replace")
	require.Equal(t, "replacement-1", got.ContainerID)
	require.Equal(t, 1, fake.createCount())
	require.Contains(t, fake.creates[0]["Env"], "VERSION=1.21.4")
	require.Equal(t, "1.21.4", fake.creates[0]["Labels"].(map[string]any)["carbon-panel.server.version"])
}

func TestUpdateServerKeepsADeployMadeBeforeTheMemorySave(t *testing.T) {
	svc, server, _ := newRecoveryMemoryService(t, "server-1", db.StatusStopped, 2048)
	writes := 0
	require.NoError(t, svc.store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:before_memory", func(tx *gorm.DB) {
		if tx.Statement.Table != "server_configs" {
			return
		}
		// The settings lock and save the config. The memory save comes third.
		if writes++; writes == 3 {
			deployPack(t, svc.store, server.ID)
		}
	}))
	_, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, Memory: 4096}))
	require.NoError(t, err)
	require.Greater(t, writes, 3)
	_, config := requireDeployKept(t, svc.store, server.ID)
	require.NotNil(t, config.MaxMemory)
}

// Fields that are cleared on purpose stay cleared, and a rename does not undo a
// change of the routing, which needs no lifecycle transition.
func TestUpdateServerClearsFieldsAndKeepsRoutingSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	store, server := newWholeFormUpdateServer(t)
	svc := &ServerService{store: store, config: &config.Config{}, log: logger.New()}
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"tps_command": "forge tps"}))
	beforeFirstWrite(t, store, func() {
		_, err := store.ClaimServerRouting(ctx, server.ID, "play.example.com", "listener-1", "", "")
		require.NoError(t, err)
		require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"status": db.StatusStopping}))
	}, "server_configs")
	_, err := svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id: server.ID, Name: "Renamed", ClearDescription: true, TpsCommand: strPtr(""), AutoStart: boolPtr(false), IdleTimeoutMinutes: int32Ptr(0),
	}))
	require.NoError(t, err)
	got, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", got.Name)
	require.Empty(t, got.Description)
	require.Empty(t, got.TPSCommand)
	require.False(t, got.AutoStart)
	require.Zero(t, got.IdleTimeoutMinutes)
	require.Equal(t, "play.example.com", got.ProxyHostname)
	require.Equal(t, "listener-1", got.ProxyListenerID)
	require.Equal(t, db.StatusStopping, got.Status)
	require.Equal(t, "0.16.5", got.LoaderVersion, "a field left out keeps its value")
	require.Len(t, got.AdditionalPorts, 1)
}

// A version, loader or modpack was chosen for the runtime that was read, and
// port leases for the proxy mode that was read. If those changed, nothing is
// saved.
func TestUpdateServerRefusesASettingChosenForAnotherState(t *testing.T) {
	ctx := context.Background()
	deploy := func(t *testing.T, store *db.Store) { deployPack(t, store, "last-port-clear") }
	pin := func(t *testing.T, store *db.Store) {
		require.NoError(t, store.UpdateServerFields(ctx, "last-port-clear", map[string]any{"loader_version": "0.16.9"}))
	}
	proxy := func(t *testing.T, store *db.Store) {
		_, err := store.ClaimServerRouting(ctx, "last-port-clear", "play.example.com", "listener-1", "", "")
		require.NoError(t, err)
	}
	ports := []*v1.AdditionalPort{{Name: "BlueMap", ContainerPort: 8100, HostPort: 28101, Protocol: "tcp"}}
	for name, tc := range map[string]struct {
		req       *v1.UpdateServerRequest
		meanwhile func(*testing.T, *db.Store)
		loader    db.ModLoader
	}{
		"version and a deploy":        {req: &v1.UpdateServerRequest{McVersion: "1.21.3"}, meanwhile: deploy},
		"loader and a deploy":         {req: &v1.UpdateServerRequest{ModLoader: "neoforge"}, meanwhile: deploy},
		"loader build and a deploy":   {req: &v1.UpdateServerRequest{LoaderVersion: strPtr("0.16.5")}, meanwhile: deploy},
		"version and a loader build":  {req: &v1.UpdateServerRequest{McVersion: "1.21.3"}, meanwhile: pin},
		"modpack and a deploy":        {req: &v1.UpdateServerRequest{ModpackId: "pack-1"}, meanwhile: deploy},
		"modpack again and a deploy":  {req: &v1.UpdateServerRequest{ModpackId: "pack-1"}, meanwhile: deploy, loader: db.ModLoaderModrinth},
		"ports and another proxy":     {req: &v1.UpdateServerRequest{AdditionalPorts: ports}, meanwhile: proxy},
		"max players and another one": {req: &v1.UpdateServerRequest{MaxPlayers: 40}, meanwhile: proxy},
	} {
		t.Run(name, func(t *testing.T) {
			svc, server, calls := newLastPortClearFixture(t, false)
			require.NoError(t, svc.store.DB().Create(&db.IndexedModpack{ID: "pack-1", IndexerID: "pack-1", Indexer: "modrinth", Name: "Pack"}).Error)
			if tc.loader != "" {
				require.NoError(t, svc.store.UpdateServerFields(ctx, server.ID, map[string]any{"mod_loader": tc.loader}))
			}
			leases := additionalPortLeases(t, svc, server.ID)
			var before *db.Server
			beforeFirstWrite(t, svc.store, func() {
				tc.meanwhile(t, svc.store)
				var err error
				before, err = svc.store.GetServer(ctx, server.ID)
				require.NoError(t, err)
			}, "server_configs")
			tc.req.Id, tc.req.Name = server.ID, "Renamed"
			_, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(tc.req))
			require.Equal(t, connect.CodeAborted, connect.CodeOf(err), "%v", err)

			after, err := svc.store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, before, after)
			config, err := svc.store.GetServerConfig(ctx, server.ID)
			require.NoError(t, err)
			require.Nil(t, config.ModrinthModpack)
			removed, created := calls.snapshot()
			require.False(t, removed || created, "no container was touched")
			require.Equal(t, leaseSet(leases), leaseSet(additionalPortLeases(t, svc, server.ID)))
		})
	}
}

func leaseSet(leases []db.BackendPortLease) map[db.HostPort]bool {
	set := map[db.HostPort]bool{}
	for _, lease := range leases {
		set[db.HostPort{Port: lease.Port, Protocol: lease.Protocol, Address: lease.Address}] = true
	}
	return set
}

func TestUpdateServerAttachesAModpackToTheConfigSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ noConfig bool }{"a config was changed": {}, "a config was made": {noConfig: true}} {
		t.Run(name, func(t *testing.T) {
			svc, server, _ := newRecoveryMemoryService(t, "server-1", db.StatusStopped, 2048)
			require.NoError(t, svc.store.DB().Create(&db.IndexedModpack{ID: "pack-1", IndexerID: "pack-1", Indexer: "modrinth", Name: "Pack"}).Error)
			if tc.noConfig {
				require.NoError(t, svc.store.DB().Exec("DELETE FROM server_configs").Error)
			}
			var password string
			beforeFirstWrite(t, svc.store, func() {
				config, err := svc.store.ChangeServerConfig(ctx, server.ID, func(config *db.ServerConfig) error {
					config.MOTD = strPtr("Saved")
					return nil
				})
				require.NoError(t, err)
				password = *config.RCONPassword
			}, "server_configs")
			_, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, ModpackId: "pack-1"}))
			require.NoError(t, err)
			config, err := svc.store.GetServerConfig(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, "pack-1", *config.ModrinthModpack)
			require.Equal(t, "MODRINTH", strings.ToUpper(*config.Type))
			require.NotNil(t, config.MOTD)
			require.Equal(t, "Saved", *config.MOTD)
			require.Equal(t, password, *config.RCONPassword)
		})
	}
}

// Another hostname is no other proxy mode, so an update that needs a new
// container goes on with it.
func TestUpdateServerKeepsAHostnameSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	svc, server, fake := newRecoveryMemoryService(t, "server-1", db.StatusStopped, 2048)
	_, err := svc.store.ClaimServerRouting(ctx, server.ID, "old.example.com", "listener-1", "", "")
	require.NoError(t, err)
	beforeFirstWrite(t, svc.store, func() {
		_, err := svc.store.ClaimServerRouting(ctx, server.ID, "new.example.com", "listener-1", "old.example.com", "listener-1")
		require.NoError(t, err)
	}, "server_configs")
	_, err = svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{Id: server.ID, MaxPlayers: 40}))
	require.NoError(t, err)
	got, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "new.example.com", got.ProxyHostname)
	require.Equal(t, 40, got.MaxPlayers)
	require.Equal(t, 1, fake.createCount())
}

// The port leases go back when the container that was adopted meanwhile stays.
func TestUpdateServerRestoresLeasesForAContainerAdoptedMeanwhile(t *testing.T) {
	ctx := context.Background()
	svc, server, _ := newLastPortClearFixture(t, true)
	before := additionalPortLeases(t, svc, server.ID)
	beforeFirstWrite(t, svc.store, func() {
		require.NoError(t, svc.store.UpdateServerContainerID(ctx, server.ID, "adopted"))
	}, "server_configs")
	_, err := svc.UpdateServer(ctxWithRole("operator"), connect.NewRequest(&v1.UpdateServerRequest{
		Id: server.ID, AdditionalPorts: []*v1.AdditionalPort{{Name: "BlueMap", ContainerPort: 8100, HostPort: 28101, Protocol: "tcp", ExposePublic: true}},
	}))
	require.Error(t, err)
	got, err := svc.store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "adopted", got.ContainerID)
	require.Equal(t, leaseSet(before), leaseSet(additionalPortLeases(t, svc, server.ID)))
}
