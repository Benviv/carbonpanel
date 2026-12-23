// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
)

// refusingProxy serves one hostname and refuses the next refusals updates.
type refusingProxy struct {
	refusals int
	calls    int
	serving  string
}

func (p *refusingProxy) UpdateServerRoute(server *db.Server) error {
	p.calls++
	if p.refusals > 0 {
		p.refusals--
		return errors.New("listener unavailable")
	}
	p.serving = server.ProxyHostname
	return nil
}

// TestReconcileRetriesRefusedRouteUntilApplied starts where a restart leaves a
// server when its own route refresh was refused: the row names the new route and
// container, and the proxy still serves the old hostname. The pass that records
// the new container and status is refused too. Nothing about the server changes
// after that, so only the open retry can make a later pass apply the route.
func TestReconcileRetriesRefusedRouteUntilApplied(t *testing.T) {
	ctx := context.Background()
	server := &db.Server{
		ID: "s1", Name: "Survival", NodeID: "default", ContainerID: "replacement",
		ProxyHostname: "new.example.com", ProxyListenerID: "primary", Status: db.StatusStarting,
	}
	store := newFakeStore(server)
	cli := &fakeClient{
		summary: &container.Summary{ID: "replacement"},
		state:   &docker.ContainerState{ContainerID: "replacement", Status: db.StatusRunning},
	}
	proxy := &refusingProxy{serving: "old.example.com", refusals: 2}
	r := newTestReconciler(t, store, cli, proxy, &fakeBus{})

	for pass := 1; pass <= 2; pass++ {
		require.NoError(t, r.ReconcileServer(ctx, server.ID))
		require.Equal(t, pass, proxy.calls, "every pass must try the refused route again")
		require.Equal(t, "old.example.com", proxy.serving)
	}

	require.NoError(t, r.ReconcileServer(ctx, server.ID))
	require.Equal(t, "new.example.com", proxy.serving, "the route must converge once the proxy accepts it")

	require.NoError(t, r.ReconcileServer(ctx, server.ID))
	require.Equal(t, 3, proxy.calls, "an applied route must not be sent again")
}
