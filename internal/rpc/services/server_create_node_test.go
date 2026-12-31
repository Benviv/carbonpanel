// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"os"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// requireNothingCreated checks that a refused create left no server, config,
// port lease, request claim or archive claim.
func requireNothingCreated(t *testing.T, store *db.Store) {
	t.Helper()
	for _, model := range []any{&db.Server{}, &db.BackendPortLease{}, &db.IdempotencyKey{}, &db.ArchiveImport{}} {
		var rows int64
		require.NoError(t, store.DB().Model(model).Count(&rows).Error)
		require.Zero(t, rows, "%T", model)
	}
	var configs int64
	require.NoError(t, store.DB().Model(&db.ServerConfig{}).Where("server_id <> ?", db.GlobalSettingsID).Count(&configs).Error)
	require.Zero(t, configs)
}

func TestCreateServerRefusesANodeDeletedMeanwhile(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	mount := t.TempDir()
	testmount.Mark(t, mount, "node-2")
	registerRemoteCreateNode(t, svc, "node-2", mount)
	beforeFirstWrite(t, svc.store, func() { deleteNode(t, svc.store, "node-2") }, "nodes", "servers")
	req := &v1.CreateServerRequest{
		Name: "New", McVersion: "1.20.1", DockerImage: "java21", NodeId: "node-2", Port: 25581, Memory: 1024, RequestId: "create-1",
		AdditionalPorts: []*v1.AdditionalPort{{Name: "map", ContainerPort: 8100, HostPort: 28100, Protocol: "tcp"}},
	}
	_, err := svc.CreateServer(ctxWithRole("operator"), connect.NewRequest(req))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%v", err)
	requireNothingCreated(t, svc.store)

	// The same request can be sent again for a node that is there.
	req.NodeId = "test-node"
	res, err := svc.CreateServer(ctxWithRole("operator"), connect.NewRequest(req))
	require.NoError(t, err)
	server, err := svc.store.GetServer(context.Background(), res.Msg.Server.Id)
	require.NoError(t, err)
	require.Equal(t, "test-node", server.NodeID)
	require.Len(t, additionalPortLeases(t, svc, server.ID), 1)
}

func TestCreateServerFromAnArchiveRefusesANodeDeletedMeanwhile(t *testing.T) {
	env := newArchiveRecoveryEnv(t, true)
	store := openArchiveRecoveryStore(t, env.dbPath)
	svc := newArchiveRecoveryService(t, store, &env, t.TempDir())
	deleted := false
	// The capacity check comes after the archive was placed.
	svc.hostMemoryMB = func(context.Context, string) (int64, error) {
		if !deleted {
			deleted = true
			placed, err := os.ReadDir(env.fixtureRoot)
			require.NoError(t, err)
			require.Len(t, placed, 1)
			deleteNode(t, store, env.node.ID)
		}
		return 16 * 1024, nil
	}
	_, err := svc.CreateServer(ctxWithRole("operator"), connect.NewRequest(env.request(t, svc, buildArchiveFixtureBytes(t))))
	require.True(t, deleted)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%v", err)
	requireNothingCreated(t, store)
	placed, err := os.ReadDir(env.fixtureRoot)
	require.NoError(t, err)
	require.Empty(t, placed, "the placed files are removed")
}
