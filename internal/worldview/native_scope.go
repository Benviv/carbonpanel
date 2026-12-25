// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

var (
	errNativeWorldMismatch = errors.New("the requested world is no longer active on this server")
	errNativeSourceAbsent  = errors.New("the active world storage is unavailable for a native map")
	errNativeWorldBusy     = errors.New("the world is changing; retry when the server operation finishes")
)

type nativeScopeStore interface {
	GetServerConfig(context.Context, string) (*storage.ServerConfig, error)
	GetNode(context.Context, string) (*storage.Node, error)
	GetWorldBinding(context.Context, string, string) (*storage.WorldBinding, error)
	WorldViewOperationState(context.Context, string) (restoreID string, busy bool, err error)
}

// nativeScope identifies read-only terrain before any renderer work. Its
// storage fields come from the persisted server and node, never the map URL.
// The effective owner, level, generation, binding and restore ID together
// invalidate work when an operator moves or replaces the saved world.
type nativeScope struct {
	serverID       string
	dataRoot       string
	level          string
	loader         storage.ModLoader
	node           nodestorage.NodeInfo
	nodeGeneration int64
	bindingID      string
	revisionID     string
	bindingStamp   int64
	restoreID      string
	// sibling marks a server-local save folder that is not the configured
	// primary level. A session issued for the primary must not silently
	// follow the same folder after the configured level changes.
	sibling bool
}

func resolveNativeScope(ctx context.Context, store nativeScopeStore, server *storage.Server, requested *v1.WorldRef) (nativeScope, error) {
	if server == nil || server.ID == "" || strings.TrimSpace(server.DataPath) == "" {
		return nativeScope{}, errNativeSourceAbsent
	}
	if requested != nil && requested.GetServerId() != "" && requested.GetServerId() != server.ID {
		return nativeScope{}, errNativeWorldMismatch
	}
	scope, level, err := resolveNativeStorage(ctx, store, server)
	if err != nil {
		return nativeScope{}, err
	}
	if level == "" {
		return nativeScope{}, errNativeSourceAbsent
	}
	if requested.GetLevelName() != "" && requested.GetLevelName() != level {
		return nativeScope{}, errNativeWorldMismatch
	}
	scope.level = level

	binding, err := store.GetWorldBinding(ctx, server.ID, level)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nativeScope{}, errNativeSourceAbsent
	}
	if binding != nil {
		if !binding.MatchesOwner(canonicalNodeID(server.NodeID), scope.nodeGeneration) {
			return nativeScope{}, errNativeWorldMismatch
		}
		scope.bindingID, scope.revisionID = binding.ID, binding.RevisionID
		if !binding.BoundAt.IsZero() {
			scope.bindingStamp = binding.BoundAt.UnixNano()
		}
	}

	switch requested.GetKind() {
	case v1.WorldRef_KIND_UNSPECIFIED, v1.WorldRef_KIND_SERVER_LOCAL:
		if requested.GetBindingId() != "" || requested.GetSnapshotId() != "" {
			return nativeScope{}, errNativeWorldMismatch
		}
	case v1.WorldRef_KIND_LIBRARY_BINDING:
		if scope.bindingID == "" || requested.GetBindingId() != scope.bindingID || requested.GetSnapshotId() != "" {
			return nativeScope{}, errNativeWorldMismatch
		}
	default:
		return nativeScope{}, errNativeWorldMismatch
	}
	return scope, nil
}

// resolveNativeStorage resolves the node-confined storage identity without
// choosing a level. Callers that resolve a sibling save use it directly so a
// missing or invalid primary level does not hide other worlds on disk.
func resolveNativeStorage(ctx context.Context, store nativeScopeStore, server *storage.Server) (nativeScope, string, error) {
	if server == nil || server.ID == "" || strings.TrimSpace(server.DataPath) == "" {
		return nativeScope{}, "", errNativeSourceAbsent
	}
	restoreID, busy, err := store.WorldViewOperationState(ctx, server.ID)
	if err != nil {
		return nativeScope{}, "", errNativeSourceAbsent
	}
	if busy {
		return nativeScope{}, "", errNativeWorldBusy
	}
	cfg, err := store.GetServerConfig(ctx, server.ID)
	if err != nil {
		return nativeScope{}, "", errNativeSourceAbsent
	}
	level := cfg.ActualLevelName()
	scope := nativeScope{
		serverID: server.ID, dataRoot: server.DataPath, level: level, loader: server.ModLoader,
		node: nodestorage.LocalNode(), nodeGeneration: 1, restoreID: restoreID,
	}
	if !nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		node, err := store.GetNode(ctx, server.NodeID)
		if err != nil || node == nil || !node.Enabled || !node.IsLocal || node.EndpointGeneration < 1 {
			return nativeScope{}, "", errNativeSourceAbsent
		}
		scope.node = node.StorageInfo()
		scope.nodeGeneration = node.EndpointGeneration
	}
	return scope, level, nil
}

// resolveNativeScopeAtLevel revalidates a previously issued native scope for
// one known save folder. The primary path keeps its World Library binding; a
// sibling is a server-local folder with no binding, so binding identity is
// cleared and a later binding change cannot silently retarget that map.
func resolveNativeScopeAtLevel(ctx context.Context, store nativeScopeStore, server *storage.Server, level string) (nativeScope, error) {
	scope, primary, err := resolveNativeStorage(ctx, store, server)
	if err != nil {
		return nativeScope{}, err
	}
	if level == "" || level == primary {
		return resolveNativeScope(ctx, store, server, &v1.WorldRef{LevelName: level})
	}
	if storage.PlainLevelName(level) != level {
		return nativeScope{}, errNativeWorldMismatch
	}
	scope.level = level
	scope.bindingID, scope.revisionID, scope.bindingStamp = "", "", 0
	scope.sibling = true
	return scope, nil
}

// requestedSiblingLevel reports the save folder of a server-local sibling
// world request. Binding and snapshot references are never siblings.
func requestedSiblingLevel(server *storage.Server, ref *v1.WorldRef) (string, bool) {
	if ref == nil || server == nil {
		return "", false
	}
	if ref.GetServerId() != "" && ref.GetServerId() != server.ID {
		return "", false
	}
	switch ref.GetKind() {
	case v1.WorldRef_KIND_UNSPECIFIED, v1.WorldRef_KIND_SERVER_LOCAL:
	default:
		return "", false
	}
	if ref.GetBindingId() != "" || ref.GetSnapshotId() != "" {
		return "", false
	}
	level := ref.GetLevelName()
	if level == "" || storage.PlainLevelName(level) != level {
		return "", false
	}
	return level, true
}
