// SPDX-License-Identifier: MPL-2.0

package services

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func TestRestartServerChecksSharedStorageBeforeChangingRuntime(t *testing.T) {
	for _, status := range []storage.ServerStatus{storage.StatusRunning, storage.StatusPaused} {
		t.Run(string(status), func(t *testing.T) {
			ctx := ctxWithRole("operator")
			svc, _ := newDockerPrivilegeTestService(t)
			t.Cleanup(func() { _ = svc.store.Close() })
			mount := t.TempDir()
			var changes, stops, starts atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
					w.Header().Set("Ostype", "linux")
				case strings.HasSuffix(r.URL.Path, "/info"):
					_, _ = w.Write([]byte(`{"ID":"fixture-daemon","MemTotal":17179869184}`))
				case r.Method == http.MethodPost || r.Method == http.MethodDelete:
					changes.Add(1)
					if strings.HasSuffix(r.URL.Path, "/containers/original/stop") {
						stops.Add(1)
					}
					if strings.HasSuffix(r.URL.Path, "/containers/original/start") {
						starts.Add(1)
					}
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_, _ = w.Write([]byte(`[]`))
				case strings.HasSuffix(r.URL.Path, "/containers/original/json"):
					_, _ = w.Write([]byte(`{"Id":"original","State":{"Running":true,"Status":"running"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(api.Close)
			node := &storage.Node{ID: "shared-node", Name: "Shared node", Enabled: true,
				Host: "tcp://" + strings.TrimPrefix(api.URL, "http://"), StorageRoot: "/srv/shared", ControllerStorageRoot: mount}
			require.NoError(t, svc.store.CreateNode(ctx, node))
			pool := docker.NewClientPool(svc.store, svc.docker, svc.log)
			svc.SetClientPool(pool)
			t.Cleanup(func() { _ = pool.Close() })
			server := &storage.Server{ID: "shared-restart", Name: "Shared restart", NodeID: node.ID,
				ModLoader: storage.ModLoaderVanilla, MCVersion: "latest", Memory: 1024,
				DataPath: filepath.Join("servers", "world"), ContainerID: "original", Status: status}
			require.NoError(t, svc.store.CreateServer(ctx, server))
			cfg := svc.store.CreateDefaultServerConfig(server.ID)
			liveMOTD := "live message"
			cfg.MOTD = &liveMOTD
			require.NoError(t, svc.store.SaveServerConfig(ctx, cfg))
			if status == storage.StatusPaused {
				_, err := svc.store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "staged message"}, storage.UpdateWindowNextRestart, nil, 0)
				require.NoError(t, err)
			}

			_, err := svc.RestartServer(ctx, connect.NewRequest(&v1.RestartServerRequest{Id: server.ID, RequestId: "shared-marker-restart"}))
			require.Zero(t, changes.Load(), "the mount must be checked before Docker receives any mutation")
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			require.ErrorContains(t, err, nodestorage.SharedStorageMarker)
			stored, err := svc.store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, status, stored.Status)
			require.Equal(t, "original", stored.ContainerID)
			require.Nil(t, stored.LastStarted)
			operations, err := svc.store.ListServerOperations(ctx)
			require.NoError(t, err)
			require.Empty(t, operations)
			if status == storage.StatusPaused {
				live, err := svc.store.GetServerConfig(ctx, server.ID)
				require.NoError(t, err)
				require.Equal(t, liveMOTD, *live.MOTD)
				changes, err := svc.store.ListStagedConfigChanges(ctx, server.ID, storage.StagedStatusStaged)
				require.NoError(t, err)
				require.Len(t, changes, 1)
				return
			}

			testmount.Mark(t, mount, node.ID)
			marker := filepath.Join(mount, nodestorage.SharedStorageMarker)
			t.Cleanup(func() { _ = os.Chmod(marker, 0o644) })
			require.NoError(t, os.Chmod(marker, 0o444))
			response, err := svc.RestartServer(ctx, connect.NewRequest(&v1.RestartServerRequest{Id: server.ID, RequestId: "shared-marker-restart"}))
			require.NoError(t, err)
			require.Equal(t, "restarting", response.Msg.Status)
			require.EqualValues(t, 1, stops.Load())
			require.EqualValues(t, 1, starts.Load())
		})
	}
}
