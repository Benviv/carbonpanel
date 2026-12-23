// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"testing"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
)

func TestNodeEndpointNamesOnlyRemoteNodes(t *testing.T) {
	remote := &Client{nodeStorage: nodestorage.NodeInfo{ID: "node-1"}, endpointGeneration: 3}
	if id, generation := remote.NodeEndpoint(); id != "node-1" || generation != 3 {
		t.Errorf("remote client = %q, %d, want node-1, 3", id, generation)
	}
	local := &Client{nodeStorage: nodestorage.NodeInfo{ID: "node-1", IsLocal: true}, endpointGeneration: 3}
	if id, generation := local.NodeEndpoint(); id != "" || generation != 0 {
		t.Errorf("local client = %q, %d, want no endpoint", id, generation)
	}
}
