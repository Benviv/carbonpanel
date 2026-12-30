// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"errors"

	"github.com/athNdev/carbon-panel/internal/docker"
)

type dockerObserver struct {
	client *docker.Client
}

// NewDockerObserver adapts a Docker client to recovery's observation interface.
func NewDockerObserver(client *docker.Client) Observer {
	return &dockerObserver{client: client}
}

// NodeResolver resolves the Docker client responsible for a server's assigned
// node. It must return an error when the node cannot be reached so recovery
// keeps the lock instead of observing the wrong daemon.
type NodeResolver func(ctx context.Context, serverID string) (*docker.Client, error)

type nodeDockerObserver struct {
	resolve NodeResolver
}

// NewNodeDockerObserver adapts a node-aware client locator to recovery's
// observation interface. A server on a remote node must be observed through
// that node's daemon; the controller's local daemon reports it as absent.
func NewNodeDockerObserver(resolve NodeResolver) Observer {
	return &nodeDockerObserver{resolve: resolve}
}

func (n *nodeDockerObserver) Observe(ctx context.Context, serverID, containerID string) (Observed, error) {
	if n == nil || n.resolve == nil {
		return Observed{}, errors.New("no container observer is configured")
	}
	client, err := n.resolve(ctx, serverID)
	if err != nil {
		return Observed{}, err
	}
	if client == nil {
		return Observed{}, errors.New("docker client is not configured for the server's node")
	}
	return (&dockerObserver{client: client}).Observe(ctx, serverID, containerID)
}

func (d *dockerObserver) Observe(ctx context.Context, serverID, containerID string) (Observed, error) {
	summary, err := d.client.ResolveContainer(ctx, serverID)
	if err != nil && !errors.Is(err, docker.ErrContainerNotResolved) {
		return Observed{}, err
	}
	nodeID, generation := d.client.NodeEndpoint()
	observed := Observed{NodeID: nodeID, EndpointGeneration: generation, Daemon: d.client}
	if err == nil {
		observed.Exists = true
		observed.Running = summary.State == "running"
		observed.Paused = summary.State == "paused"
		observed.ContainerID = summary.ID
	}
	return observed, nil
}
