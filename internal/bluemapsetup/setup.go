// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package bluemapsetup defines the managed renderer's local-node and bundle checks.
package bluemapsetup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/third_party/bluemapweb"
)

const (
	ManagedInstallMetadataKey = "bluemap_managed"
	ManagedWebappMetadataKey  = "bluemap_webapp"
	ManagedWebappRelease      = storage.BlueMapWebappReady
	// Multiarchitecture v5.29 index for upstream source a61e143fe1e069c536159e0bc79410d5b6da3885.
	ManagedWebappImage = "ghcr.io/bluemap-minecraft/bluemap@sha256:bb49bfdef996c6fd9cf68c8c6a2b79189e6711fa90ae4d43cf22d81a6811301e"

	ModulePath = "modules/bluemap"
	WebPath    = ModulePath + "/web"
)

var ErrManagedWebappPending = errors.New("retry the managed BlueMap install to finish preparing its webapp")

// ManagedWebappProvisionError prevents both unfinished and unsupported managed
// state from falling through to the historical template.
func ManagedWebappProvisionError(module *storage.Module) error {
	if module.ManagedBlueMapWebapp == storage.BlueMapWebappPending {
		return ErrManagedWebappPending
	}
	if module.ManagedBlueMapWebapp != "" && !UsesManagedWebapp(module) {
		return errors.New("unsupported managed BlueMap webapp state")
	}
	return nil
}

func UsesManagedWebapp(module *storage.Module) bool {
	return module.TemplateID == "builtin-bluemap" && module.ServerID != "" &&
		module.ManagedBlueMapWebapp == storage.BlueMapWebappReady
}

// VerifyManagedWebapp refuses an incomplete or edited bundle before new
// managed provisioning. Existing unmarked installs keep their own web assets.
func VerifyManagedWebapp(dataRoot string) error {
	files, err := bluemapweb.Files()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	web, err := root.OpenRoot(WebPath)
	if err != nil {
		return fmt.Errorf("open managed BlueMap webroot: %w", err)
	}
	defer func() { _ = web.Close() }()
	for _, asset := range files {
		if err := VerifyFile(web, asset); err != nil {
			return err
		}
	}
	return nil
}

func VerifyFile(web *os.Root, asset bluemapweb.File) error {
	info, err := web.Lstat(asset.Name)
	if err != nil {
		return fmt.Errorf("read managed BlueMap webapp %s: %w", asset.Name, err)
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(asset.Data)) {
		return fmt.Errorf("managed BlueMap webapp file differs from the pinned bundle: %s", asset.Name)
	}
	file, err := web.Open(asset.Name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(len(asset.Data))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, asset.Data) {
		return fmt.Errorf("managed BlueMap webapp file differs from the pinned bundle: %s", asset.Name)
	}
	return nil
}

type NodeStore interface {
	GetNode(ctx context.Context, id string) (*storage.Node, error)
}

// PrivateRendererNode resolves the controller-local storage identity shared by
// managed installation and private discovery. Registered nodes use the same
// persisted locality marker as node-owned storage. A host or IP alone is not
// evidence of ownership.
func PrivateRendererNode(ctx context.Context, store NodeStore, nodeID string) (nodestorage.NodeInfo, error) {
	if nodestorage.IsLegacyLocalNodeID(nodeID) {
		return nodestorage.LocalNode(), nil
	}
	node, err := store.GetNode(ctx, nodeID)
	if err != nil || node == nil {
		return nodestorage.NodeInfo{}, errors.New("the renderer's Docker node ownership could not be verified")
	}
	info := node.StorageInfo()
	if !info.IsLocal {
		return nodestorage.NodeInfo{}, errors.New("private BlueMap discovery is unavailable on a remote node; configure an explicit node-local world_view endpoint instead")
	}
	if !node.Enabled {
		return nodestorage.NodeInfo{}, errors.New("the renderer's local Docker node is disabled")
	}
	return info, nil
}

// SameRendererNode compares recorded renderer owners. The legacy aliases
// designate the same default controller daemon.
func SameRendererNode(a, b string) bool {
	a, b = CanonicalNode(a), CanonicalNode(b)
	return a == b || (nodestorage.IsLegacyLocalNodeID(a) && nodestorage.IsLegacyLocalNodeID(b))
}

func CanonicalNode(nodeID string) string {
	if strings.TrimSpace(nodeID) == "" {
		return "default"
	}
	return nodeID
}
