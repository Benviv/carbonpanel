// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package nodestorage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SharedStorageMarker is the operator-managed allowlist of node IDs at the
// root of a shared export, with one ID on each line.
const SharedStorageMarker = ".carbonpanel-shared-storage"

const sharedStorageMarkerLimit = 64 * 1024

// VerifySharedStorage checks a declared shared mount before booting a
// container that may write world data. Local and transport-only nodes do
// not use a controller-side mount.
func VerifySharedStorage(node NodeInfo) error {
	if node.IsLocal || sharedStorageRoot(node) == "" || RequiresRemoteTransport(node) {
		return nil
	}
	root, err := openVerifiedSharedStorage(node)
	if err != nil {
		return err
	}
	_ = root.Close()
	return nil
}

func openVerifiedSharedStorage(node NodeInfo) (*os.Root, error) {
	path := sharedStorageRoot(node)
	if path == "" || node.ID == "" {
		return nil, fmt.Errorf("%w: missing shared storage root or identity for node %q", ErrUnavailable, node.Name)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("%w: controller storage root %q for node %q is not accessible", ErrUnavailable, path, node.Name)
	}
	if err := checkSharedStorageMarker(root, node.ID); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("%w: verify %s on controller storage root %q for node %q: %v",
			ErrUnavailable, SharedStorageMarker, path, node.Name, err)
	}
	return root, nil
}

func checkSharedStorageMarker(root *os.Root, nodeID string) error {
	info, err := root.Lstat(SharedStorageMarker)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > sharedStorageMarkerLimit {
		return fmt.Errorf("marker must be a regular file of at most %d bytes", sharedStorageMarkerLimit)
	}
	file, err := root.Open(SharedStorageMarker)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("marker changed while being opened")
	}
	content, err := io.ReadAll(io.LimitReader(file, sharedStorageMarkerLimit+1))
	if err != nil {
		return err
	}
	if len(content) > sharedStorageMarkerLimit {
		return fmt.Errorf("marker exceeds %d bytes", sharedStorageMarkerLimit)
	}
	for _, id := range strings.Split(string(content), "\n") {
		if strings.TrimSpace(id) == nodeID {
			return nil
		}
	}
	return fmt.Errorf("marker does not contain the configured node ID")
}

func sharedDataDir(node NodeInfo, dataRoot string) (string, error) {
	dir := filepath.Base(dataRoot)
	if !filepath.IsLocal(dir) || dir == "." {
		return "", fmt.Errorf("%w: invalid shared storage data directory for node %q", ErrUnavailable, node.Name)
	}
	return dir, nil
}

func openSharedDataRoot(node NodeInfo, dataRoot string, create bool) (*local, error) {
	dir, err := sharedDataDir(node, dataRoot)
	if err != nil {
		return nil, err
	}
	root, err := openVerifiedSharedStorage(node)
	if err != nil {
		return nil, err
	}
	accessor := &local{root: root, dir: dir}
	if create {
		err = root.MkdirAll(dir, 0o755)
		if err != nil {
			err = fmt.Errorf("create data root for node %q: %w", node.Name, err)
		}
	} else {
		err = accessor.requireDirectory()
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return accessor, nil
}
