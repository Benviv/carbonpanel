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
)

// newStagedRouteScheduler returns a scheduler whose Docker API can replace the
// server's container, and a server with a routing move staged for its next
// restart.
func newStagedRouteScheduler(t *testing.T) (*Scheduler, *db.Store, *db.Server) {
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
	_, err = store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, map[string]any{
		"proxy_hostname": "new.example.com", "proxy_listener_id": "secondary",
	}, db.UpdateWindowNextRestart, nil, 0, "", 0)
	require.NoError(t, err)
	return NewScheduler(store, client, nil, nil, nil, logger.New(), Config{Admission: serverruntime.NewAdmissionCoordinator()}), store, server
}

// TestScheduledReplacementRefreshesRoute proves a scheduled restart or start
// that replaces the container for staged work republishes the route once the
// stored row names the new target and container. A refresh that fails is not a
// failed task: the replacement already runs, and the reconciler retries.
func TestScheduledReplacementRefreshesRoute(t *testing.T) {
	for _, task := range []struct {
		name    string
		run     func(*Scheduler, context.Context, *db.Server) (string, error)
		message string
	}{
		{"restart", func(s *Scheduler, ctx context.Context, server *db.Server) (string, error) {
			return s.executeRestartTask(ctx, server, nil)
		}, "server restarted with staged configuration"},
		{"start", func(s *Scheduler, ctx context.Context, server *db.Server) (string, error) {
			return s.executeStartTask(ctx, server, nil)
		}, "server started with staged configuration"},
	} {
		for _, refreshErr := range []error{nil, errors.New("listener unavailable")} {
			name := task.name
			if refreshErr != nil {
				name += " with a failed refresh"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				s, store, server := newStagedRouteScheduler(t)
				var routed []*db.Server
				s.SetRouteRefresher(func(ctx context.Context, serverID string) error {
					row, err := store.GetServer(ctx, serverID)
					require.NoError(t, err)
					routed = append(routed, row)
					return refreshErr
				})

				message, err := task.run(s, ctx, server)
				require.NoError(t, err)
				require.Equal(t, task.message, message)

				require.Len(t, routed, 1, "expected one proxy route refresh")
				require.Equal(t, "new.example.com", routed[0].ProxyHostname)
				require.Equal(t, "secondary", routed[0].ProxyListenerID)
				require.Equal(t, "replacement", routed[0].ContainerID)
				require.Equal(t, db.StatusStarting, routed[0].Status)
			})
		}
	}
}
