// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/worldview"
	"github.com/athNdev/carbon-panel/third_party/bluemapweb"
)

const (
	ManagedInstallMetadataKey = "bluemap_managed"
	ManagedWebappMetadataKey  = "bluemap_webapp"
	ManagedWebappRelease      = "v5.29-jit"
	// Multiarchitecture v5.29 index for upstream source a61e143fe1e069c536159e0bc79410d5b6da3885.
	ManagedWebappImage = "ghcr.io/bluemap-minecraft/bluemap@sha256:bb49bfdef996c6fd9cf68c8c6a2b79189e6711fa90ae4d43cf22d81a6811301e"

	managedModulePath = "modules/bluemap"
	managedWebPath    = managedModulePath + "/web"
)

func UsesManagedWebapp(module *storage.Module) bool {
	return module.TemplateID == worldview.BuiltinBlueMapTemplateID && module.ServerID != "" &&
		module.Metadata[ManagedInstallMetadataKey] == "true" &&
		module.Metadata[ManagedWebappMetadataKey] == ManagedWebappRelease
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
	web, err := root.OpenRoot(managedWebPath)
	if err != nil {
		return fmt.Errorf("open managed BlueMap webroot: %w", err)
	}
	defer func() { _ = web.Close() }()
	for _, asset := range files {
		if err := verifyManagedAsset(web, asset); err != nil {
			return err
		}
	}
	return nil
}

func verifyManagedAsset(web *os.Root, asset bluemapweb.File) error {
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

// stageManagedWebapp checks freshness in the same server root used for the
// config transaction. An operator's existing config layout or webroot remains
// eligible for the previous install behavior and is never overlaid.
func (s *ManagedConfigStager) stageManagedWebapp(dataRoot string) error {
	fresh, err := managedWebappTargetFresh(dataRoot)
	if err != nil || !fresh {
		return err
	}
	s.webapp, err = bluemapweb.Files()
	return err
}

func managedWebappTargetFresh(dataRoot string) (bool, error) {
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(managedWebPath); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	const config = managedModulePath + "/config"
	info, err := root.Lstat(config)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	entries, err := fs.ReadDir(root.FS(), config)
	if err != nil || len(entries) == 0 {
		return err == nil, err
	}
	// An aborted config commit may have left empty directories behind.
	if len(entries) != 1 || entries[0].Name() != "maps" || !entries[0].IsDir() {
		return false, nil
	}
	maps, err := fs.ReadDir(root.FS(), config+"/maps")
	return len(maps) == 0 && err == nil, err
}

// placeManagedWebapp exclusively creates a fresh webroot. Each output file
// uses exclusive creation as well, so a concurrent writer always keeps its
// file. If an operation fails, remove only files still owned by this attempt.
func placeManagedWebapp(dataRoot string, files []bluemapweb.File) (err error) {
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	module, err := root.OpenRoot(managedModulePath)
	if err != nil {
		return err
	}
	defer func() { _ = module.Close() }()
	if err := module.Mkdir("web", 0o755); err != nil {
		return err
	}
	web, err := module.OpenRoot("web")
	if err != nil {
		return err
	}
	defer func() { _ = web.Close() }()

	made := make([]createdAsset, 0, len(files)+2)
	defer func() {
		if err == nil {
			return
		}
		for _, entry := range slices.Backward(made) {
			removeOwnedAsset(web, entry)
		}
		if info, statErr := web.Stat("."); statErr == nil {
			removeOwnedAsset(module, createdAsset{name: "web", info: info})
		}
	}()
	for _, dir := range []string{"assets", "lang"} {
		if err := web.Mkdir(dir, 0o755); err != nil {
			return err
		}
		info, err := web.Lstat(dir)
		if err != nil {
			return err
		}
		made = append(made, createdAsset{name: dir, info: info})
	}
	for _, asset := range files {
		file, err := web.OpenFile(filepath.FromSlash(asset.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return err
		}
		written, writeErr := file.Write(asset.Data)
		made = append(made, createdAsset{name: asset.Name, info: info, content: asset.Data[:written]})
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

type createdAsset struct {
	name    string
	info    os.FileInfo
	content []byte
}

func removeOwnedAsset(root *os.Root, entry createdAsset) {
	info, err := root.Lstat(entry.name)
	if err != nil || !os.SameFile(info, entry.info) {
		return
	}
	if info.Mode().IsRegular() && verifyManagedAsset(root, bluemapweb.File{Name: entry.name, Data: entry.content}) != nil {
		return
	}
	_ = root.Remove(entry.name)
}
