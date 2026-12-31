// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"errors"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/moby/moby/client"
)

// ContainerLookup resolves a server by the Docker container ID that backs it.
// *db.Store satisfies this via the MINE-103 reverse lookup.
type ContainerLookup interface {
	GetServerByContainerID(ctx context.Context, containerID string) (*models.Server, error)
}

// ContainerLogClientResolver attributes a container to its node and returns that
// node's Docker SDK client, so the log streamer can tail containers on remote
// nodes instead of silently inspecting the local daemon (MINE-108).
//
// A container it cannot attribute (e.g. a module container, which has no server
// record) yields (nil, nil), which the streamer treats as "use the local
// client" — preserving the previous single-node behaviour.
type ContainerLogClientResolver struct {
	store ContainerLookup
	pool  *ClientPool
}

// NewContainerLogClientResolver constructs a resolver over a node-aware
// ClientPool.
func NewContainerLogClientResolver(store ContainerLookup, pool *ClientPool) *ContainerLogClientResolver {
	return &ContainerLogClientResolver{store: store, pool: pool}
}

// ResolveLogClient implements logger.LogClientResolver.
func (r *ContainerLogClientResolver) ResolveLogClient(ctx context.Context, containerID string) (*client.Client, error) {
	if r == nil || r.store == nil || r.pool == nil || containerID == "" {
		return nil, nil
	}

	server, err := r.store.GetServerByContainerID(ctx, containerID)
	if errors.Is(err, models.ErrServerNotFound) {
		return nil, nil
	}
	if err != nil || server == nil {
		return nil, err
	}

	cli, err := NewLocator(r.pool, nil, nil).For(ctx, server.NodeID)
	if err != nil {
		return nil, err
	}
	return cli.GetDockerClient(), nil
}
