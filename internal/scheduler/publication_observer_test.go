// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func seedUncertainStagedPublication(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) string {
	t.Helper()
	old := "old"
	require.NoError(t, os.WriteFile(filepath.Join(server.DataPath, "keep.txt"), []byte("old"), 0o644))
	cfg := store.CreateDefaultServerConfig(server.ID)
	cfg.MOTD = &old
	require.NoError(t, store.SaveServerConfig(ctx, cfg))
	when := time.Now().Add(-time.Minute).UTC()
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	id := server.ID + "-keep.txt"
	rel := ".carbon-panel/staged/" + id + "/keep.txt"
	require.NoError(t, os.MkdirAll(filepath.Join(server.DataPath, ".carbon-panel", "staged", id), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(server.DataPath, rel), []byte("new"), 0o644))
	_, err = store.AddStagedContent(ctx, &storage.StagedContentChange{
		ID: id, ServerID: server.ID, Kind: storage.StagedKindFile, Action: storage.StagedActionInstall,
		TargetPath: "keep.txt", StagePath: rel, FileName: "keep.txt",
	})
	require.NoError(t, err)

	err = staging.ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, staging.Plan) error {
		return staging.UncertainPublishError(errors.New("publisher timed out after the replacement may have been accepted"))
	})
	require.Error(t, err)
	return batch.ID
}

// Startup recovery must observe the daemon of the server's assigned node. A
// remote-node server exists only on the remote daemon; the local client sees
// nothing and would keep the batch locked forever.
func TestRecoverInterruptedPublicationsUsesServerNodeObserver(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	server := &storage.Server{
		ID: "srv-remote-recovery", Name: "remote server", NodeID: "",
		ContainerID: "old", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}
	require.NoError(t, store.CreateServer(ctx, server))

	// Shared storage keeps the data tree reachable while the daemon is remote.
	testmount.Mark(t, filepath.Dir(server.DataPath), "remote-node")
	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "remote-node", Name: "remote", IsLocal: false, Enabled: true,
		Host: "tcp://remote.invalid:2375", StorageRoot: filepath.Dir(server.DataPath),
	}))
	// The publication was recorded against the server's assigned remote node,
	// so recovery observes that node.
	server.NodeID = "remote-node"
	require.NoError(t, store.UpdateServer(ctx, server))

	batchID := seedUncertainStagedPublication(t, ctx, store, server)

	// The publisher recorded the replacement before timing out.
	recorded, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	recorded.ContainerID = "replacement"
	require.NoError(t, store.UpdateServer(ctx, recorded))

	localAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		w.Header().Set("Ostype", "linux")
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer localAPI.Close()
	remoteAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		w.Header().Set("Ostype", "linux")
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"replacement","Names":["/carbon-panel-server-srv-remote-recovery"],"State":"running","Labels":{"carbon-panel.server.id":"srv-remote-recovery"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteAPI.Close()

	localDocker, err := docker.NewClient(localAPI.URL, logger.New())
	require.NoError(t, err)
	defer func() { _ = localDocker.Close() }()
	remoteDocker, err := docker.NewClient(remoteAPI.URL, logger.New())
	require.NoError(t, err)
	defer func() { _ = remoteDocker.Close() }()

	scheduler := NewScheduler(store, localDocker, nil, nil, nil, logger.New())
	pool := docker.NewClientPool(store, localDocker, logger.New())
	pool.RegisterClient("remote-node", remoteDocker)
	scheduler.SetClientPool(pool)

	summary, err := staging.RecoverInterruptedPublications(ctx, store, scheduler.publicationObserver(), scheduler.log)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Completed)
	require.Zero(t, summary.NeedsReview)

	reconciled, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement", reconciled.ContainerID)
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open, "the remote daemon proved the recorded replacement was accepted")
	require.NoDirExists(t, filepath.Join(server.DataPath, ".carbon-panel", "undo", batchID))
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active)
}

type countingObserve struct {
	calls int
}

func (c *countingObserve) Observe(context.Context, string, string) (operation.Observed, error) {
	c.calls++
	return operation.Observed{Exists: true, ContainerID: "replacement", Running: true}, nil
}

// TestRecoverInterruptedPublicationsRefusesMovedNode proves startup recovery
// does not observe a staged publication through a node the operation was not
// recorded against. The server was reconciled to a remote node after the
// publish was left uncertain, so the new daemon may report a container that
// happens to match; completing there would release the lock against the wrong
// daemon. Only an operator can confirm the outcome.
func TestRecoverInterruptedPublicationsRefusesMovedNode(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	server := &storage.Server{
		ID: "srv-moved-recovery", Name: "moved server", NodeID: "",
		ContainerID: "old", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}
	require.NoError(t, store.CreateServer(ctx, server))
	batchID := seedUncertainStagedPublication(t, ctx, store, server)

	require.NoError(t, store.CreateNode(ctx, &storage.Node{
		ID: "moved-node", Name: "moved", IsLocal: false, Enabled: true,
		Host: "tcp://moved.invalid:2375", StorageRoot: filepath.Dir(server.DataPath),
	}))

	// The server was reconciled to the new node after the publish was recorded,
	// and that node reports a container matching the recorded replacement.
	recorded, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	recorded.NodeID = "moved-node"
	recorded.ContainerID = "replacement"
	require.NoError(t, store.UpdateServer(ctx, recorded))

	observer := &countingObserve{}
	summary, err := staging.RecoverInterruptedPublications(ctx, store, observer, logger.New())
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Equal(t, 1, summary.NeedsReview)
	require.Zero(t, summary.Completed)
	require.Zero(t, observer.calls, "a moved binding must not be observed through the new node")

	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the staged batch must stay retained")
	rows, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.NotEmpty(t, rows, "the staged rows must stay retained")
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Contains(t, active[0].LastError, "different node")
}
