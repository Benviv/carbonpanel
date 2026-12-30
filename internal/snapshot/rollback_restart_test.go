// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// containerDaemon answers the Docker API calls of a rollback for one container
// and counts the stops and the starts it was asked for.
type containerDaemon struct {
	running       atomic.Bool
	stops, starts atomic.Int32
	refuseStart   bool
	// onStop runs while the container is being stopped: after the rollback
	// has checked everything it checks first, and before it unpacks.
	onStop func()
}

func (d *containerDaemon) client(t *testing.T) *docker.Client {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/exec"):
			http.Error(w, `{"message":"no console"}`, http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/stop"):
			d.stops.Add(1)
			d.running.Store(false)
			if d.onStop != nil {
				d.onStop()
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/start"):
			d.starts.Add(1)
			if d.refuseStart {
				http.Error(w, `{"message":"the daemon refused the start"}`, http.StatusInternalServerError)
				return
			}
			d.running.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/json"):
			state := `{"Status":"exited","Running":false}`
			if d.running.Load() {
				state = `{"Status":"running","Running":true}`
			}
			_, _ = w.Write([]byte(`{"Id":"rollback-container","Name":"/rollback-container","State":` + state + `}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(api.Close)
	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// A rollback that fails with the data folder as it found it leaves the server
// as it found it: a server it stopped is started again, and the failure is
// still returned. One that fails with nothing known about the folder leaves the
// server stopped. A rollback that succeeds starts the server as before.
func TestRollback_StartsTheServerAgainOnlyWhenTheDataFolderIsAsItWas(t *testing.T) {
	const refusal = "archive exceeds maximum extracted size of"
	for _, tc := range []struct {
		name string
		// The state before the rollback.
		running bool
		// What the rollback meets.
		fits        bool
		folderGone  bool
		callerGone  bool
		refuseStart bool
		// What must follow.
		wantStops, wantStarts int32
		wantRunning           bool
		wantErr               []string
	}{
		{name: "refused, and the server was running", running: true,
			wantStops: 1, wantStarts: 1, wantRunning: true, wantErr: []string{refusal}},
		{name: "refused, and the server was not running",
			wantErr: []string{refusal}},
		{name: "refused, and nothing is at the data folder's path", running: true, folderGone: true,
			wantStops: 1, wantErr: []string{refusal}},
		{name: "refused, and the caller has gone", running: true, callerGone: true,
			wantStops: 1, wantStarts: 1, wantRunning: true},
		{name: "refused, and the start fails", running: true, refuseStart: true,
			wantStops: 1, wantStarts: 1, wantErr: []string{refusal, "could not be started again", "the daemon refused the start"}},
		{name: "rolled back", running: true, fits: true,
			wantStops: 1, wantStarts: 1, wantRunning: true},
		{name: "rolled back, and the start fails", running: true, fits: true, refuseStart: true,
			wantStops: 1, wantStarts: 1, wantErr: []string{"rollback succeeded but failed to restart container", "the daemon refused the start"}},
		{name: "rolled back, and the server was not running", fits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupTestStore(t)
			defer func() { _ = store.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			serverDir := filepath.Join(t.TempDir(), "server")
			writeSnapshotTree(t, serverDir)
			server := &storage.Server{ID: uuid.New().String(), Name: "rollback-restart", DataPath: serverDir, Status: storage.StatusStopped}
			require.NoError(t, store.CreateServer(ctx, server))

			daemon := &containerDaemon{refuseStart: tc.refuseStart}
			log := logger.New()
			engine := NewEngine(store, daemon.client(t), nil, log, Config{BackupDir: t.TempDir()})
			snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "restart")
			require.NoError(t, err)

			// The update has changed the folder, and the server has a container.
			properties := filepath.Join(serverDir, "server.properties")
			require.NoError(t, os.WriteFile(properties, []byte("changed"), 0o644))
			server.ContainerID = "rollback-container"
			require.NoError(t, store.UpdateServer(ctx, server))
			daemon.running.Store(tc.running)
			if !tc.fits {
				engine.rollbackMaxBytes = 1
			}
			// Another writer changes the row after the caller read it.
			require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"name": "renamed-meanwhile"}))
			daemon.onStop = func() {
				if tc.folderGone {
					assert.NoError(t, os.RemoveAll(serverDir))
				}
				if tc.callerGone {
					cancel()
				}
			}

			err = engine.Rollback(ctx, server, snap.ID)

			assert.Equal(t, tc.wantStops, daemon.stops.Load(), "stops")
			assert.Equal(t, tc.wantStarts, daemon.starts.Load(), "starts")
			assert.Equal(t, tc.wantRunning, daemon.running.Load(), "running afterwards")
			if tc.fits && !tc.refuseStart {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			for _, want := range tc.wantErr {
				assert.ErrorContains(t, err, want)
			}
			row, gerr := store.GetServer(context.Background(), server.ID)
			require.NoError(t, gerr)
			if tc.wantRunning {
				assert.Equal(t, storage.StatusStarting, server.Status)
				assert.Equal(t, storage.StatusStarting, row.Status, "the saved status")
				require.NotNil(t, row.LastStarted, "the saved start time")
				assert.WithinDuration(t, *server.LastStarted, *row.LastStarted, 0)
			} else {
				assert.Equal(t, storage.StatusStopped, row.Status, "the saved status")
			}
			if !tc.fits {
				assert.Equal(t, "renamed-meanwhile", row.Name, "a rollback that changed nothing saves only the start")
			}

			after, rerr := os.ReadFile(properties)
			switch {
			case tc.folderGone:
				assert.True(t, os.IsNotExist(rerr), "the data folder's path holds %q, %v", after, rerr)
			case tc.fits:
				require.NoError(t, rerr)
				assert.Equal(t, snapshotTree.archived["server.properties"], string(after))
			default:
				require.NoError(t, rerr)
				assert.Equal(t, "changed", string(after), "a refused rollback leaves the data folder as it was")
			}

			// The log says what became of the server, after it is known.
			said := strings.Join(warnings(log), "\n")
			const started, notStarted = "so the server was started again", "but the server could not be started again and stays stopped"
			about := "Rollback of server rollback-restart to snapshot " + snap.ID + " failed and left its data folder as it was, "
			switch {
			case tc.fits || tc.wantStarts == 0:
				assert.NotContains(t, said, "left its data folder as it was")
			case tc.refuseStart:
				assert.Contains(t, said, about+notStarted+": ")
				assert.NotContains(t, said, started)
				// Both failures can be found in the error, not only read in it.
				assert.ErrorIs(t, err, files.ErrTreeInPlace)
				var both interface{ Unwrap() []error }
				if assert.ErrorAs(t, err, &both) {
					assert.Len(t, both.Unwrap(), 2)
				}
			default:
				assert.Contains(t, said, about+started+": ")
				assert.NotContains(t, said, notStarted)
			}
		})
	}
}

// refusingTransport opens the node's storage until it is told to refuse.
type refusingTransport struct {
	root   string
	refuse error
}

func (r *refusingTransport) Open(_ context.Context, _ nodestorage.NodeInfo, _ string) (nodestorage.Accessor, error) {
	if r.refuse != nil {
		return nil, r.refuse
	}
	return nodestorage.NewLocal(r.root)
}

// On a transport-only node, a rollback that cannot reach the node's storage has
// stopped the server and touched nothing. It starts the server again.
func TestRollback_StartsTheServerAgainWhenNodeStorageCannotBeOpened(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	workerRoot := filepath.Join(t.TempDir(), "worker-data")
	writeSnapshotTree(t, workerRoot)
	transport := &refusingTransport{root: workerRoot}
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "transport-restart", Name: "transport-restart", Host: "tcp://10.4.0.8:2375", Enabled: true,
		StorageRoot: filepath.Join(t.TempDir(), "phantom-node-root"),
	}))
	server := &storage.Server{
		ID: uuid.New().String(), Name: "restart-transport", NodeID: "transport-restart",
		DataPath: filepath.Join("var", "data", "servers", "restart-transport"), Status: storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	daemon := &containerDaemon{}
	cli := daemon.client(t)
	pool := docker.NewClientPool(store, cli, logger.New())
	pool.RegisterClient("transport-restart", cli)
	t.Cleanup(func() { _ = pool.Close() })
	engine := NewEngineWithPool(store, cli, pool, nil, logger.New(), Config{
		BackupDir: filepath.Join(t.TempDir(), "backups"), StorageResolver: nodestorage.NewResolver(transport),
	})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "restart")
	require.NoError(t, err)

	server.ContainerID = "rollback-container"
	require.NoError(t, store.UpdateServer(ctx, server))
	daemon.running.Store(true)
	unreachable := errors.New("the node's storage cannot be reached")
	daemon.onStop = func() { transport.refuse = unreachable }

	err = engine.Rollback(ctx, server, snap.ID)

	require.ErrorIs(t, err, unreachable)
	assert.Equal(t, int32(1), daemon.stops.Load(), "stops")
	assert.Equal(t, int32(1), daemon.starts.Load(), "starts")
	assert.True(t, daemon.running.Load(), "running afterwards")
}

// On a node with shared storage a rollback makes a missing data folder before
// it stops the server. A rollback that is then refused leaves that empty folder
// in place. The server is not started on it.
func TestRollback_LeavesTheServerStoppedWhenTheDataFolderWasMissing(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	shared := filepath.Join(t.TempDir(), "shared")
	dataFolder := filepath.Join(shared, "restart-shared")
	writeSnapshotTree(t, dataFolder)
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "shared-restart", Name: "shared-restart", Host: "tcp://10.4.0.9:2375", Enabled: true,
		StorageRoot: "/srv/carbon", ControllerStorageRoot: shared,
	}))
	server := &storage.Server{
		ID: uuid.New().String(), Name: "restart-shared", NodeID: "shared-restart",
		DataPath: filepath.Join("var", "data", "servers", "restart-shared"), Status: storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	daemon := &containerDaemon{}
	cli := daemon.client(t)
	pool := docker.NewClientPool(store, cli, logger.New())
	pool.RegisterClient("shared-restart", cli)
	t.Cleanup(func() { _ = pool.Close() })
	engine := NewEngineWithPool(store, cli, pool, nil, logger.New(), Config{BackupDir: filepath.Join(t.TempDir(), "backups")})
	snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "restart")
	require.NoError(t, err)

	server.ContainerID = "rollback-container"
	require.NoError(t, store.UpdateServer(ctx, server))
	daemon.running.Store(true)
	engine.rollbackMaxBytes = 1

	// With the folder there, the refused rollback starts the server again.
	require.ErrorContains(t, engine.Rollback(ctx, server, snap.ID), "archive exceeds maximum extracted size of")
	require.Equal(t, int32(1), daemon.starts.Load(), "starts with the data folder there")

	require.NoError(t, os.RemoveAll(dataFolder))
	err = engine.Rollback(ctx, server, snap.ID)

	require.ErrorContains(t, err, "archive exceeds maximum extracted size of")
	assert.Equal(t, int32(2), daemon.stops.Load(), "stops")
	assert.Equal(t, int32(1), daemon.starts.Load(), "starts")
	assert.False(t, daemon.running.Load(), "running afterwards")
	left, rerr := os.ReadDir(dataFolder)
	require.NoError(t, rerr, "the rollback makes the missing folder, as before")
	assert.Empty(t, left)
}
