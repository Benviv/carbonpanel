// SPDX-License-Identifier: MPL-2.0
package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// TestRestartServerRefreshesStagedRouting covers the restart that publishes a
// staged routing change: it replaces the container, so the live proxy has to be
// given the stored route before the restart reports success. A staged disable
// needs the same call, because that is what removes the previous route. A proxy
// that refuses the route does not fail a restart whose replacement already runs.
func TestRestartServerRefreshesStagedRouting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		patch        map[string]any
		claim        bool
		routeErr     error
		wantHostname string
		wantListener string
	}{
		{
			name:         "move",
			patch:        map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "secondary"},
			wantHostname: "new.example.com",
			wantListener: "secondary",
		},
		{
			name:  "disable",
			patch: map[string]any{"proxy_hostname": ""},
		},
		{
			name:         "renamed again while the replacement starts",
			patch:        map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "secondary"},
			claim:        true,
			wantHostname: "later.example.com",
			wantListener: "secondary",
		},
		{
			name:         "refused",
			patch:        map[string]any{"proxy_hostname": "new.example.com", "proxy_listener_id": "secondary"},
			routeErr:     errors.New("listener unavailable"),
			wantHostname: "new.example.com",
			wantListener: "secondary",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, _ := newDockerPrivilegeTestService(t)
			for id, port := range map[string]int{"primary": 25565, "secondary": 25566} {
				require.NoError(t, svc.store.CreateProxyListener(ctx, &storage.ProxyListener{ID: id, Name: id, Port: port, Enabled: true}))
			}
			server := createRoutingClaimServer(t, svc.store, "restart-staged-route")
			_, err := svc.store.StageServerRoutingUpdateExpectingRevision(ctx, server.ID, tc.patch, storage.UpdateWindowNextRestart, nil, 0, "", 0)
			require.NoError(t, err)

			var claimErr error
			claim := func(ctx context.Context) (*storage.Server, error) {
				if tc.claim {
					_, claimErr = svc.store.ClaimServerRouting(ctx, server.ID, "later.example.com", "secondary", "new.example.com", "secondary")
				}
				return nil, claimErr
			}
			attachRoutingClaimDocker(t, svc, newRoutingClaimDockerAPI(t, claim, false, false))
			router := &recordingRouter{err: tc.routeErr}
			svc.proxy = router

			_, err = svc.RestartServer(ctxWithRole("operator"), connect.NewRequest(&v1.RestartServerRequest{Id: server.ID}))
			require.NoError(t, err)
			require.NoError(t, claimErr)

			routed := router.last(t)
			require.Equal(t, server.ID, routed.ID)
			require.Equal(t, tc.wantHostname, routed.ProxyHostname)
			require.Equal(t, tc.wantListener, routed.ProxyListenerID)
			require.Equal(t, "replacement", routed.ContainerID, "the route must be resolved against the replacement container")
			require.Equal(t, storage.StatusStarting, routed.Status)
			warned := strings.Contains(strings.Join(svc.log.GetRecentLogs(), "\n"), "Failed to update proxy route after restart")
			require.Equal(t, tc.routeErr != nil, warned, "a refused route is logged, and only then")
		})
	}
}
