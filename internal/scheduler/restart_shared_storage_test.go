// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestScheduledRestartChecksSharedStorageBeforeStoppingContainer(t *testing.T) {
	ctx := t.Context()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	var stops, starts atomic.Int32
	api := httptest.NewServer((&lifecycleClaimAPI{inspectRunning: true,
		onStop: func() { stops.Add(1) }, onStart: func() { starts.Add(1) }}).handler())
	t.Cleanup(api.Close)
	mount := t.TempDir()
	node := &db.Node{ID: "node", Name: "Shared node", Enabled: true,
		Host: "tcp://" + strings.TrimPrefix(api.URL, "http://"), StorageRoot: "/srv/shared", ControllerStorageRoot: mount}
	require.NoError(t, store.CreateNode(ctx, node))
	server := newLifecycleClaimServer(t, store, "scheduled-shared-restart")
	server.Status = db.StatusRunning
	require.NoError(t, store.UpdateServerStatus(ctx, server.ID, server.Status))
	log := logger.New()
	pool := docker.NewClientPool(store, nil, log)
	t.Cleanup(func() { _ = pool.Close() })
	s := NewScheduler(store, nil, nil, nil, nil, log)
	s.SetClientPool(pool)

	_, err := s.executeRestartTask(ctx, server, nil)
	require.Zero(t, stops.Load(), "a failed preflight must leave the workload running")
	require.Zero(t, starts.Load())
	require.ErrorIs(t, err, nodestorage.ErrUnavailable)
	stored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, db.StatusRunning, stored.Status)
	require.Equal(t, server.ContainerID, stored.ContainerID)
	require.Nil(t, stored.LastStarted)

	testmount.Mark(t, mount, node.ID)
	resp, err := s.executeRestartTask(ctx, server, nil)
	require.NoError(t, err)
	require.Equal(t, "server restarted successfully", resp)
	require.EqualValues(t, 1, stops.Load())
	require.EqualValues(t, 1, starts.Load())
}
