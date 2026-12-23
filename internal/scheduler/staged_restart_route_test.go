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
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newStagedRouteScheduler returns a scheduler whose Docker API can restart or
// replace the server's container, and a server with the routing patch staged for
// its next restart. containerGone makes Docker report no container to stop.
func newStagedRouteScheduler(t *testing.T, patch map[string]any, containerGone bool) (*Scheduler, *db.Store, *db.Server) {
	t.Helper()
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateNode(ctx, &db.Node{ID: "node", Name: "Node", IsLocal: true, Enabled: true}))
	for id, port := range map[string]int{"primary": 25565, "secondary": 25566} {
		require.NoError(t, store.CreateProxyListener(ctx, &db.ProxyListener{ID: id, Name: id, Port: port, Enabled: true}))
	}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":4294967296}`))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/json"):
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":false,"Status":"exited"}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"replacement"}`))
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		case containerGone && strings.HasSuffix(r.URL.Path, "/stop"):
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	client, err := docker.NewClient("tcp://"+strings.TrimPrefix(api.URL, "http://"), logger.New())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	server := newLifecycleClaimServer(t, store, "staged-route")
	// Without a proxy hostname the replacement publishes the server's own port.
	server.Port = 25570
	require.NoError(t, store.UpdateServerFields(ctx, server.ID, map[string]any{"port": server.Port}))
	_, err = store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, patch, db.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	return NewScheduler(store, client, nil, nil, nil, logger.New(), Config{Admission: serverruntime.NewAdmissionCoordinator()}), store, server
}

// TestScheduledLifecycleRefreshesRoute proves a scheduled restart or start that
// publishes a staged routing change hands the server to the route refresher after
// the stored row names the new route, container and status, whether or not the
// change replaced the container. A refresh that fails is logged and does not fail
// the task, because the server already runs.
func TestScheduledLifecycleRefreshesRoute(t *testing.T) {
	tasks := []struct {
		name string
		run  func(*Scheduler, context.Context, *db.Server) (string, error)
	}{
		{"restart", func(s *Scheduler, ctx context.Context, server *db.Server) (string, error) {
			return s.executeRestartTask(ctx, server, nil)
		}},
		{"start", func(s *Scheduler, ctx context.Context, server *db.Server) (string, error) {
			return s.executeStartTask(ctx, server, nil)
		}},
	}
	move := map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "secondary"}
	rename := map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "primary"}
	refused := errors.New("listener unavailable")
	for _, tc := range []struct {
		name          string
		patch         map[string]any
		refreshErr    error
		wantHostname  string
		wantListener  string
		wantContainer string
	}{
		{"move", move, nil, "new.example.com", "secondary", "replacement"},
		{"move refused", move, refused, "new.example.com", "secondary", "replacement"},
		{"disable", map[string]any{"proxy_hostname": ""}, nil, "", "", "replacement"},
		{"rename", rename, nil, "new.example.com", "primary", "original"},
		{"rename refused", rename, refused, "new.example.com", "primary", "original"},
	} {
		for _, task := range tasks {
			t.Run(task.name+" "+tc.name, func(t *testing.T) {
				ctx := context.Background()
				s, store, server := newStagedRouteScheduler(t, tc.patch, false)
				var routed []*db.Server
				s.SetRouteRefresher(func(ctx context.Context, serverID string) error {
					row, err := store.GetServer(ctx, serverID)
					require.NoError(t, err)
					routed = append(routed, row)
					return tc.refreshErr
				})

				_, err := task.run(s, ctx, server)
				require.NoError(t, err)

				require.Len(t, routed, 1, "expected one proxy route refresh")
				require.Equal(t, tc.wantHostname, routed[0].ProxyHostname)
				require.Equal(t, tc.wantListener, routed[0].ProxyListenerID)
				require.Equal(t, tc.wantContainer, routed[0].ContainerID)
				require.Equal(t, db.StatusStarting, routed[0].Status)
				warned := strings.Contains(strings.Join(s.log.GetRecentLogs(), "\n"), "Failed to update proxy route after scheduled "+task.name)
				require.Equal(t, tc.refreshErr != nil, warned, "a failed refresh is logged, and only then")
				batch, err := store.OpenUpdateBatch(ctx, server.ID)
				require.NoError(t, err)
				require.Nil(t, batch, "the published batch must be closed")
			})
		}
	}
}

// TestScheduledTaskRefreshesRouteWhenContainerIsGone proves a scheduled restart
// or stop that finds no container still hands the stopped row to the refresher,
// and that nothing is refreshed while the row still says the server runs.
func TestScheduledTaskRefreshesRouteWhenContainerIsGone(t *testing.T) {
	rename := map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "primary"}
	for _, task := range []string{"restart", "stop"} {
		t.Run(task, func(t *testing.T) {
			ctx := context.Background()
			s, store, server := newStagedRouteScheduler(t, rename, true)
			var routed []*db.Server
			s.SetRouteRefresher(func(ctx context.Context, serverID string) error {
				row, err := store.GetServer(ctx, serverID)
				routed = append(routed, row)
				return errors.Join(err, errors.New("listener unavailable"))
			})
			run := s.executeRestartTask
			if task == "stop" {
				run = s.executeStopTask
			}
			message, err := run(ctx, server, nil)
			require.NoError(t, err)
			require.Equal(t, "container not found, marked as stopped", message)
			require.Len(t, routed, 1, "expected one proxy route refresh")
			require.Equal(t, db.StatusStopped, routed[0].Status)
			require.Empty(t, routed[0].ContainerID)

			require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register("test:refuse-update", func(tx *gorm.DB) {
				_ = tx.AddError(errors.New("database is locked"))
			}))
			server.ContainerID = "old"
			_, _ = run(ctx, server, nil)
			require.Len(t, routed, 1, "the stopped status was not saved")
		})
	}
}
