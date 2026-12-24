// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"fmt"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
)

// storageNodeInfo resolves the node-aware storage view of a server's owning
// node (ADR 0005). Legacy single-node aliases name the controller's own
// daemon; any other ID must resolve to a node row so the storage location is
// never guessed.
func storageNodeInfo(ctx context.Context, store *storage.Store, nodeID string) (nodestorage.NodeInfo, error) {
	if nodestorage.IsLegacyLocalNodeID(nodeID) {
		return nodestorage.LocalNode(), nil
	}
	node, err := store.GetNode(ctx, nodeID)
	if err != nil {
		return nodestorage.NodeInfo{}, fmt.Errorf("resolve storage node %q: %w", nodeID, err)
	}
	return node.StorageInfo(), nil
}

// dataRootFor resolves the controller-side data root for direct file
// pipelines (listing, upload, archives, content installs). Write pipelines
// may create the server directory under the node's mounted storage; read
// pipelines only map the path (ADR 0005).
func dataRootFor(ctx context.Context, store *storage.Store, server *storage.Server, write bool, resolvers ...*nodestorage.Resolver) (string, error) {
	info, err := storageNodeInfo(ctx, store, server.NodeID)
	if err != nil {
		return "", err
	}
	if write {
		return nodestorage.EnsureDataRoot(info, server.DataPath, resolvers...)
	}
	return nodestorage.MapDataPath(info, server.DataPath, resolvers...)
}

// refuseContentIO reports when a content operation still reads or writes a
// controller-local path for a server whose storage lives only on its node.
// Mod and datapack reads, installs and deletes build an absolute path through
// dataRootFor and then call os.* directly, so on a transport-only node the path
// names storage the controller cannot see. Those pipelines are not routed
// through the accessor yet (the node-side variants download to a path and
// rename across filesystems), so they fail closed with ErrUnavailable instead
// of touching the controller filesystem. Local and shared-storage nodes keep
// the existing path behavior.
func refuseContentIO(ctx context.Context, store *storage.Store, server *storage.Server, operation string) error {
	info, err := storageNodeInfo(ctx, store, server.NodeID)
	if err != nil {
		return err
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return fmt.Errorf("%w: %s is not available for transport-only node %q", nodestorage.ErrUnavailable, operation, info.Name)
	}
	return nil
}

// refuseLocalPathPipeline reports when a pipeline still walks the controller
// filesystem (zip/extract) and must not run on transport-only nodes.
func refuseLocalPathPipeline(ctx context.Context, store *storage.Store, server *storage.Server) error {
	info, err := storageNodeInfo(ctx, store, server.NodeID)
	if err != nil {
		return err
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return fmt.Errorf("%w: operation is not available for transport-only node %q", nodestorage.ErrUnavailable, info.Name)
	}
	return nil
}
