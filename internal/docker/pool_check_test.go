// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

// overlappedStore runs meanwhile once, right after the first read of a node.
type overlappedStore struct {
	*models.Store
	meanwhile func()
}

func (s *overlappedStore) GetNode(ctx context.Context, id string) (*models.Node, error) {
	node, err := s.Store.GetNode(ctx, id)
	if run := s.meanwhile; run != nil {
		s.meanwhile = nil
		run()
	}
	return node, err
}

func newNodeDB(t *testing.T) *models.Store {
	t.Helper()
	db, err := models.NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "nodes.db"), AutoMigrate: true,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestPingNodeSavesOnlyWhatItFound changes a node while a check of it runs. The
// check has read the row before the change, and may not write that row back.
func TestPingNodeSavesOnlyWhatItFound(t *testing.T) {
	unreachable := errors.New("unreachable")
	outcomes := []struct {
		name       string
		noClient   bool
		pingErr    error
		identity   string
		identErr   error
		wantOnline bool
	}{
		{name: "no client", noClient: true},
		{name: "no answer", pingErr: unreachable},
		{name: "no daemon ID", identErr: unreachable},
		{name: "another daemon", identity: "daemon-b"},
		{name: "healthy", identity: "daemon-a", wantOnline: true},
	}
	changes := []struct {
		name  string
		apply func(t *testing.T, store *models.Store, node models.Node)
	}{
		{name: "nothing", apply: func(*testing.T, *models.Store, models.Node) {}},
		{name: "settings", apply: func(t *testing.T, store *models.Store, node models.Node) {
			node.Name, node.StorageRoot, node.MaxServers, node.Enabled = "renamed", "/srv/new", 7, false
			require.NoError(t, store.UpdateNode(context.Background(), &node))
		}},
		{name: "enrollment revoked", apply: func(t *testing.T, store *models.Store, node models.Node) {
			require.NoError(t, store.RevokeNodeEnrollment(context.Background(), node.ID))
		}},
		{name: "address", apply: func(t *testing.T, store *models.Store, node models.Node) {
			node.Host += "0"
			require.NoError(t, store.UpdateNode(context.Background(), &node))
		}},
		{name: "save fails", apply: func(t *testing.T, store *models.Store, _ models.Node) {
			require.NoError(t, store.DB().Exec(`CREATE TRIGGER fail_save BEFORE UPDATE ON nodes
				BEGIN SELECT RAISE(ABORT, 'injected failure'); END`).Error)
		}},
		{name: "deleted", apply: func(t *testing.T, store *models.Store, node models.Node) {
			require.NoError(t, store.DeleteNode(context.Background(), node.ID))
		}},
	}
	for _, outcome := range outcomes {
		for _, change := range changes {
			t.Run(outcome.name+", "+change.name, func(t *testing.T) {
				ctx := context.Background()
				db := newNodeDB(t)
				before := &models.Node{
					ID: "remote", Name: "before", Host: "tcp://10.0.0.2:2375", StorageRoot: "/srv/old", Enabled: true,
					Transport: models.NodeTransportManagedAgent, EnrollmentState: models.NodeEnrollmentStateActive,
					// A result that is dropped leaves this status in place.
					Status: models.NodeStatusError, DaemonID: "daemon-a",
				}
				if outcome.noClient {
					before.Host = "not an address"
				}
				require.NoError(t, db.CreateNode(ctx, before))
				var want *models.Node
				store := &overlappedStore{Store: db, meanwhile: func() {
					change.apply(t, db, *before)
					want, _ = db.GetNode(ctx, before.ID)
				}}

				origPing, origID := pingDocker, readDaemonIdentity
				t.Cleanup(func() { pingDocker, readDaemonIdentity = origPing, origID })
				pingDocker = func(context.Context, *Client) error { return outcome.pingErr }
				readDaemonIdentity = func(context.Context, *Client) (string, error) { return outcome.identity, outcome.identErr }
				log := logger.New()
				pool := NewClientPool(store, nil, log)
				t.Cleanup(func() { _ = pool.Close() })
				if !outcome.noClient {
					pool.RegisterClient(before.ID, &Client{log: log})
				}

				pool.hostMemories[before.ID] = 2048
				online, err := pool.PingNode(ctx, before.ID)
				require.Equal(t, outcome.wantOnline, online, "%v", err)
				if outcome.wantOnline {
					// The memory is part of the result, and is dropped with it.
					dropped := change.name == "address" || change.name == "deleted"
					require.Equal(t, dropped, pool.hostMemories[before.ID] == 0)
				}

				got, err := db.GetNode(ctx, before.ID)
				if change.name == "deleted" {
					require.ErrorIs(t, err, models.ErrNodeNotFound, "the check brought the node back")
					return
				}
				require.NoError(t, err)
				if change.name != "address" && change.name != "save fails" {
					want.Status = models.NodeStatusOffline
					if outcome.wantOnline {
						want.Status = models.NodeStatusOnline
						require.NotNil(t, got.LastHeartbeat)
						want.LastHeartbeat = got.LastHeartbeat
					}
					want.UpdatedAt = got.UpdatedAt
				}
				require.Equal(t, want, got)
			})
		}
	}
}
