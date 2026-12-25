// SPDX-License-Identifier: MPL-2.0
package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

// recordingRouter records the server snapshots the lifecycle paths hand to the
// proxy. It proves the route is programmed from the authoritative row rather
// than the pre-operation snapshot.
type recordingRouter struct {
	mu     sync.Mutex
	routes []*storage.Server
	err    error
}

func (r *recordingRouter) UpdateServerRoute(server *storage.Server) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, server)
	return r.err
}

func (r *recordingRouter) RemoveServerRoute(string) error { return nil }

func (r *recordingRouter) StopDirectKnock(string) {}

func (r *recordingRouter) last(t *testing.T) *storage.Server {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.routes, "expected a proxy route update")
	return r.routes[len(r.routes)-1]
}

// TestWorldStartRoutesWithReclaimedHostname covers the world restart path: a
// routing claim lands while the bind is starting the container, so the route
// update must reprogram the claimed hostname, not the pre-restart one.
func TestWorldStartRoutesWithReclaimedHostname(t *testing.T) {
	svc, enforcer := newDockerPrivilegeTestService(t)
	require.NoError(t, enforcer.SeedDefaultPolicies(false))
	server := createRoutingClaimServer(t, svc.store, "world-start-route-claim")

	started := false
	var claimed *storage.Server
	var claimErr error
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/start"):
			claimed, claimErr = svc.store.ClaimServerRouting(r.Context(), server.ID, "later.example.com", "secondary", "old.example.com", "primary")
			started = true
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			status, running := "exited", false
			if started {
				status, running = "running", true
			}
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":` + boolText(running) + `,"Status":"` + status + `"}}`))
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	attachClaimDocker(t, svc, api)

	router := &recordingRouter{}
	svc.proxy = router

	adapter := newWorldLifecycleAdapter(svc, svc.store, enforcer)
	key := "world-start-route-claim"
	_, err := operation.RunJournaledOutcome(ctxWithRole("admin"), svc.store, svc.log, server, "world-bind", key, key,
		func(ctx context.Context) (bool, error) {
			err := adapter.StartServer(ctx, server.ID)
			return err == nil, err
		})
	require.NoError(t, err)
	require.NoError(t, claimErr)
	require.NotNil(t, claimed)

	routed := router.last(t)
	require.Equal(t, claimed.ProxyHostname, routed.ProxyHostname, "world restart reprogrammed the stale hostname")
	require.Equal(t, claimed.ProxyListenerID, routed.ProxyListenerID, "world restart reprogrammed the stale listener")
	require.Equal(t, storage.StatusStarting, routed.Status)
}

// TestUnpauseRoutesWithReclaimedHostname covers the paused-to-running resume:
// a routing claim lands while Docker is unpausing, so the route update must
// reprogram the claimed hostname, not the pre-unpause one.
func TestUnpauseRoutesWithReclaimedHostname(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	server := createRoutingClaimServer(t, svc.store, "unpause-route-claim")
	require.NoError(t, svc.store.UpdateServerFields(context.Background(), server.ID, map[string]interface{}{
		"status": storage.StatusPaused,
	}))

	var claimOnce sync.Once
	var claimed *storage.Server
	var claimErr error
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
		case strings.HasSuffix(r.URL.Path, "/containers/original/unpause"):
			claimOnce.Do(func() {
				claimed, claimErr = svc.store.ClaimServerRouting(context.Background(), server.ID, "later.example.com", "secondary", "old.example.com", "primary")
			})
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":{"Running":false,"Status":"paused"}}`))
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	attachRoutingClaimDocker(t, svc, api)

	router := &recordingRouter{}
	svc.proxy = router

	_, err := svc.StartServer(ctxWithRole("operator"), connect.NewRequest(&v1.StartServerRequest{Id: server.ID}))
	require.NoError(t, err)
	require.NoError(t, claimErr)
	require.NotNil(t, claimed)

	routed := router.last(t)
	require.Equal(t, claimed.ProxyHostname, routed.ProxyHostname, "unpause reprogrammed the stale hostname")
	require.Equal(t, claimed.ProxyListenerID, routed.ProxyListenerID, "unpause reprogrammed the stale listener")
	require.Equal(t, storage.StatusRunning, routed.Status)
}
