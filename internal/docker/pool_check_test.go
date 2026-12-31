// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
				if outcome.wantOnline {
					// A result that was dropped is an error, and leaves no client.
					dropped := change.name == "address" || change.name == "deleted"
					require.Equal(t, !dropped, online, "%v", err)
					require.Equal(t, dropped, errors.Is(err, models.ErrNodeCheckSuperseded), "%v", err)
					require.Equal(t, dropped, pool.clients[before.ID] == nil)
					require.Equal(t, dropped, pool.hostMemories[before.ID] == 0)
				} else {
					require.False(t, online)
					require.Error(t, err)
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

// fakeDaemon answers as a daemon with memoryMB of memory. closed counts the
// connections to it that were closed.
func fakeDaemon(t *testing.T, memoryMB int64) (host string, closed *atomic.Int32) {
	t.Helper()
	closed = new(atomic.Int32)
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = fmt.Fprintf(w, `{"ID":"daemon-a","MemTotal":%d}`, memoryMB<<20)
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	api.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	}
	api.Start()
	t.Cleanup(api.Close)
	return fakeDockerHost(t, api), closed
}

func TestClientPoolUsesConfiguredEndpointDuringReenrollment(t *testing.T) {
	ctx := t.Context()
	store := newNodeDB(t)
	host, _ := fakeDaemon(t, 2048)
	node := &models.Node{ID: "existing-node", Name: "Existing node", Host: host, Enabled: true}
	require.NoError(t, store.CreateNode(ctx, node))
	require.NoError(t, store.RecordNodeEnrollmentPending(ctx, node.ID, "initial-enrollment", node.EndpointGeneration, nil))
	_, err := store.ActivateNodeEnrollment(ctx, node.ID, "initial-enrollment", node.EndpointGeneration, 1, "fixture-key")
	require.NoError(t, err)
	pool := NewClientPool(store, nil, logger.New())
	t.Cleanup(func() { _ = pool.Close() })
	previous, err := pool.GetClientStrictContext(ctx, node.ID)
	require.NoError(t, err)
	wasOnline, err := pool.PingNode(ctx, node.ID)
	require.NoError(t, err)
	require.True(t, wasOnline)
	previousHealth, err := store.GetNode(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, previousHealth.LastHeartbeat)

	require.NoError(t, store.RevokeNodeEnrollment(ctx, node.ID))
	require.NoError(t, store.RecordNodeEnrollmentPending(ctx, node.ID, "renewed-enrollment", node.EndpointGeneration, nil))
	pending, err := store.GetNode(ctx, node.ID)
	require.NoError(t, err)
	require.Equal(t, models.NodeTransportManagedAgent, pending.Transport)
	require.Equal(t, models.NodeEnrollmentStatePending, pending.EnrollmentState)
	require.Equal(t, host, pending.Host)
	require.EqualValues(t, 1, pending.CredentialGeneration)
	require.Equal(t, "fixture-key", pending.KeyFingerprint)
	require.NotNil(t, pending.LastHeartbeat)
	require.True(t, previousHealth.LastHeartbeat.Equal(*pending.LastHeartbeat))
	t.Run("blank Docker endpoint", func(t *testing.T) {
		withoutEndpoint := *pending
		withoutEndpoint.Host = ""
		require.True(t, requiresManagedAgent(&withoutEndpoint))
		withoutEndpoint.IsLocal = true
		require.False(t, requiresManagedAgent(&withoutEndpoint))
	})

	cached, err := pool.GetClientStrictContext(ctx, node.ID)
	require.NoError(t, err)
	require.Same(t, previous, cached)
	require.NoError(t, pool.RemoveNode(node.ID))
	online, err := pool.PingNode(ctx, node.ID)
	require.NoError(t, err)
	require.True(t, online)
	saved, err := store.GetNode(ctx, node.ID)
	require.NoError(t, err)
	require.Equal(t, pending.EnrollmentID, saved.EnrollmentID)
	require.Equal(t, pending.EnrollmentState, saved.EnrollmentState)
}

func TestClientPoolRefusesManagedOnlyEndpointAcrossEnrollmentStates(t *testing.T) {
	ctx := t.Context()
	store := newNodeDB(t)
	const id, enrollment = "managed-node", "fresh-enrollment"
	require.NoError(t, store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		if err := store.ReserveManagedEnrollmentNode(txCtx, id, "Managed node"); err != nil {
			return err
		}
		return store.RecordNodeEnrollmentPending(txCtx, id, enrollment, 1, nil)
	}))
	log := logger.New()
	pool := NewClientPool(store, &Client{log: log}, log)
	t.Cleanup(func() { _ = pool.Close() })
	assertRefusal := func(state string) {
		t.Helper()
		cli, err := pool.GetClientStrictContext(ctx, id)
		require.ErrorIs(t, err, errManagedAgentEndpoint)
		require.Nil(t, cli)
		online, err := pool.PingNode(ctx, id)
		require.ErrorIs(t, err, errManagedAgentEndpoint)
		require.False(t, online)
		node, err := store.GetNode(ctx, id)
		require.NoError(t, err)
		require.Equal(t, state, node.EnrollmentState)
		require.Equal(t, models.NodeAgentEndpointPrefix+id, node.Host)
	}
	assertRefusal(models.NodeEnrollmentStatePending)
	_, err := store.ActivateNodeEnrollment(ctx, id, enrollment, 1, 1, "fixture-key")
	require.NoError(t, err)
	assertRefusal(models.NodeEnrollmentStateActive)
	require.NoError(t, store.RevokeNodeEnrollment(ctx, id))
	assertRefusal(models.NodeEnrollmentStateRevoked)
}

// TestPingNodeDropsOnlyTheClientItUsed: a check whose result is dropped forgets
// the client that it used, and nothing that belongs to another one.
func TestPingNodeDropsOnlyTheClientItUsed(t *testing.T) {
	const oldMemory, newMemory, earlier = 2048, 4096, 1024
	type fixture struct {
		db      *models.Store
		pool    *ClientPool
		node    models.Node
		newHost string
	}
	ctx := context.Background()
	move := func(t *testing.T, f *fixture) {
		f.node.Host = f.newHost
		require.NoError(t, f.db.UpdateNode(ctx, &f.node))
	}
	rebuild := func(t *testing.T, f *fixture) {
		require.NoError(t, f.pool.RemoveNode(f.node.ID))
		_, err := f.pool.GetClientStrict(f.node.ID)
		require.NoError(t, err)
	}
	remember := func(t *testing.T, f *fixture) {
		memory, err := f.pool.GetHostMemoryMB(ctx, f.node.ID)
		require.NoError(t, err)
		require.EqualValues(t, newMemory, memory)
	}
	replace := func(t *testing.T, f *fixture) {
		client, err := NewClient(f.newHost, logger.New())
		require.NoError(t, err)
		f.pool.RegisterClient(f.node.ID, client)
		f.pool.hostMemories[f.node.ID] = newMemory
	}
	otherDaemon := func(t *testing.T, f *fixture) {
		require.NoError(t, f.db.DB().Model(&models.Node{}).Where("id = ?", f.node.ID).Update("daemon_id", "daemon-b").Error)
	}
	for _, tc := range []struct {
		name string
		id   string
		// local marks the node, shared gives it the default client of the pool.
		local, shared bool
		early         func(t *testing.T, f *fixture) // after the check read the row
		during        func(t *testing.T, f *fixture) // after the daemon answered
		online        bool
		wantHost      string // of the client left in the pool: "", "old" or "new"
		wantMemory    int64
	}{
		{name: "nothing changed", online: true, wantHost: "old", wantMemory: oldMemory},
		{name: "another daemon accepted", during: otherDaemon},
		{name: "moved", during: move},
		{name: "moved, a new client in use", during: func(t *testing.T, f *fixture) { move(t, f); rebuild(t, f) }, wantHost: "new"},
		{name: "moved, a new client checked", during: func(t *testing.T, f *fixture) { move(t, f); rebuild(t, f); remember(t, f) }, wantHost: "new", wantMemory: newMemory},
		{name: "moved before the check had a client", early: move, wantHost: "new"},
		{name: "client replaced, node unchanged", online: true, wantHost: "new", wantMemory: newMemory, during: replace},
		{name: "another daemon accepted, client replaced", during: func(t *testing.T, f *fixture) { replace(t, f); otherDaemon(t, f) }, wantHost: "new", wantMemory: newMemory},
		{name: "shared client", shared: true, during: otherDaemon, wantHost: "old", wantMemory: earlier},
		{name: "local node", local: true, during: otherDaemon, wantHost: "old", wantMemory: earlier},
		{name: "default node", id: "default", during: otherDaemon, wantHost: "old", wantMemory: earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldHost, oldClosed := fakeDaemon(t, oldMemory)
			newHost, _ := fakeDaemon(t, newMemory)
			f := &fixture{db: newNodeDB(t), newHost: newHost, node: models.Node{ID: "remote", Name: "n", Host: oldHost, Enabled: true, IsLocal: tc.local}}
			if tc.id != "" {
				f.node.ID = tc.id
			}
			require.NoError(t, f.db.CreateNode(ctx, &f.node))
			store := &overlappedStore{Store: f.db}
			f.pool = NewClientPool(store, nil, logger.New())
			t.Cleanup(func() { _ = f.pool.Close() })
			if tc.early == nil {
				used, err := f.pool.GetClientStrict(f.node.ID)
				require.NoError(t, err)
				if tc.shared {
					f.pool.defaultClient = used
				}
				f.pool.hostMemories[f.node.ID] = earlier
			} else {
				store.meanwhile = func() { tc.early(t, f) }
			}
			origID := readDaemonIdentity
			t.Cleanup(func() { readDaemonIdentity = origID })
			readDaemonIdentity = func(ctx context.Context, cli *Client) (string, error) {
				id, err := cli.DaemonID(ctx)
				if tc.during != nil {
					tc.during(t, f)
				}
				return id, err
			}

			online, err := f.pool.PingNode(ctx, f.node.ID)
			require.Equal(t, tc.online, online, "%v", err)
			require.Equal(t, !tc.online, errors.Is(err, models.ErrNodeCheckSuperseded), "%v", err)

			left := f.pool.clients[f.node.ID]
			switch tc.wantHost {
			case "":
				require.Nil(t, left)
				require.NotContains(t, f.pool.nodeConfigs, f.node.ID)
				require.Eventually(t, func() bool { return oldClosed.Load() > 0 }, 5*time.Second, 10*time.Millisecond, "the client was not closed")
			case "old":
				require.NotNil(t, left)
				require.Equal(t, oldHost, left.docker.DaemonHost())
			case "new":
				require.NotNil(t, left)
				require.Equal(t, newHost, left.docker.DaemonHost())
			}
			require.Equal(t, tc.wantMemory, f.pool.hostMemories[f.node.ID])
		})
	}
}

// TestNodeCheckThatRunsOutOfTime: the daemon does not answer until the time for
// the check is up. The regular check saves that, unless something newer or
// better is known about the node. A health request has less time and an operator
// can leave, so neither says anything about the node.
func TestNodeCheckThatRunsOutOfTime(t *testing.T) {
	regular := func(ctx context.Context, pool *ClientPool) { pool.checkAllNodes(ctx) }
	for _, tc := range []struct {
		name      string
		check     func(ctx context.Context, pool *ClientPool)
		answers   bool // the ping is answered, and the daemon ID is not
		managed   bool
		unseen    bool // no heartbeat yet
		meanwhile func(t *testing.T, db *models.Store, node *models.Node)
		want      models.NodeStatus
	}{
		{name: "regular check", check: regular, want: models.NodeStatusOffline},
		{name: "regular check, no daemon ID", check: regular, answers: true, want: models.NodeStatusOffline},
		{name: "regular check, no heartbeat yet", check: regular, unseen: true, want: models.NodeStatusOffline},
		{name: "regular check, found online meanwhile", check: regular, want: models.NodeStatusOnline,
			meanwhile: func(t *testing.T, db *models.Store, node *models.Node) {
				now := time.Now().UTC()
				node.Status, node.LastHeartbeat = models.NodeStatusOnline, &now
				require.NoError(t, db.RecordNodeCheck(context.Background(), node))
			}},
		{name: "regular check, moved meanwhile", check: regular, want: models.NodeStatusOnline,
			meanwhile: func(t *testing.T, db *models.Store, node *models.Node) {
				node.Host += "0"
				require.NoError(t, db.UpdateNode(context.Background(), node))
			}},
		{name: "regular check, managed node", check: regular, managed: true, want: models.NodeStatusOnline},
		{name: "health request", check: func(ctx context.Context, pool *ClientPool) { _, _ = pool.ProbeNodes(ctx) }, want: models.NodeStatusOnline},
		{name: "operator left", check: func(ctx context.Context, pool *ClientPool) {
			ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			_, _ = pool.PingNode(ctx, "remote")
		}, want: models.NodeStatusOnline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := newNodeDB(t)
			node := &models.Node{ID: "remote", Name: "n", Host: "tcp://10.0.0.2:2375", Enabled: true}
			if tc.managed {
				node.Transport, node.EnrollmentState = models.NodeTransportManagedAgent, models.NodeEnrollmentStateActive
			}
			require.NoError(t, db.CreateNode(ctx, node))
			// An earlier check found the node online.
			earlier := time.Now().UTC().Add(-time.Minute)
			node.Status, node.DaemonID, node.LastHeartbeat = models.NodeStatusOnline, "daemon-a", &earlier
			if tc.unseen {
				node.LastHeartbeat = nil
			}
			require.NoError(t, db.RecordNodeCheck(ctx, node))

			origPing, origID := pingDocker, readDaemonIdentity
			t.Cleanup(func() { pingDocker, readDaemonIdentity = origPing, origID })
			noAnswer := func(ctx context.Context) error {
				if tc.meanwhile != nil {
					tc.meanwhile(t, db, node)
				}
				<-ctx.Done()
				return ctx.Err()
			}
			pingDocker = func(ctx context.Context, _ *Client) error {
				if tc.answers {
					return nil
				}
				return noAnswer(ctx)
			}
			readDaemonIdentity = func(ctx context.Context, _ *Client) (string, error) { return "", noAnswer(ctx) }
			pool := NewClientPool(db, nil, logger.New())
			t.Cleanup(func() { _ = pool.Close() })
			pool.RegisterClient("remote", &Client{log: logger.New()})
			tc.check(ctx, pool)
			got, err := db.GetNode(ctx, "remote")
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Status)
		})
	}
}
