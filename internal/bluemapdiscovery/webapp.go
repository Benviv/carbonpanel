// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	"github.com/athNdev/carbon-panel/third_party/bluemapweb"
)

var ErrManagedWebappPublication = errors.New("fresh managed BlueMap requires a server filesystem that supports exclusive hard links")

// This seam lets a regression test exercise an unsupported filesystem without
// mounting test-owned filesystems in the production process.
var managedWebappLink = (*os.Root).Link

// stageManagedWebapp checks freshness in the same server root used for the
// config transaction. An operator's existing config layout or webroot remains
// eligible for the previous install behavior and is never overlaid.
func (s *ManagedConfigStager) stageManagedWebapp(dataRoot string) error {
	if !s.resume {
		fresh, err := managedWebappTargetFresh(dataRoot)
		if err != nil || !fresh {
			return err
		}
	}
	files, err := bluemapweb.Files()
	if err != nil {
		return err
	}
	for _, asset := range files {
		if err := s.accessor.WriteFile(s.stageDir+"/webapp/"+asset.Name, asset.Data); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// Try the exact operation on the private staging filesystem before the
	// installer reserves a row or publishes configuration or web assets.
	if err := probeManagedWebappPublication(root, s.stageDir); err != nil {
		return err
	}
	s.webapp = files
	return nil
}

func probeManagedWebappPublication(root *os.Root, stageDir string) error {
	source := stageDir + "/webapp/index.html"
	sourceInfo, err := root.Lstat(source)
	if err != nil {
		return err
	}
	// Existing target directories can be separate mounts. Probe each one in
	// place. A missing directory will be made under the qualified ancestor.
	for _, dir := range []string{stageDir, bluemapsetup.ModulePath + "/config", bluemapsetup.ModulePath + "/config/maps",
		bluemapsetup.WebPath, bluemapsetup.WebPath + "/assets", bluemapsetup.WebPath + "/lang"} {
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: invalid publication directory %s", ErrManagedWebappPublication, dir)
		}
		probe := path.Join(dir, path.Base(stageDir)+".link-probe")
		if err := managedWebappLink(root, source, probe); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrManagedWebappPublication, dir, err)
		}
		if current, err := root.Lstat(probe); err != nil || !os.SameFile(sourceInfo, current) {
			return fmt.Errorf("managed link probe changed in %s", dir)
		}
		if err := root.Remove(probe); err != nil {
			return fmt.Errorf("remove managed link probe from %s: %w", dir, err)
		}
	}
	return nil
}

func managedWebappTargetFresh(dataRoot string) (bool, error) {
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(bluemapsetup.WebPath); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	const config = bluemapsetup.ModulePath + "/config"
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

// placeManagedWebapp publishes staged files as exclusive links. A process
// interruption can leave complete files, never a partially written final
// asset. The pending install may reuse verified files and add missing ones.
func placeManagedWebapp(root *os.Root, staged string, files []bluemapweb.File, resume bool) (err error) {
	if resume {
		if err := checkWebappResume(root, files); err != nil {
			return err
		}
	}
	made := make([]createdAsset, 0, len(files)+3)
	defer func() {
		if err != nil {
			for _, entry := range slices.Backward(made) {
				removeOwnedAsset(root, entry)
			}
		}
	}()
	for _, dir := range []string{bluemapsetup.WebPath, bluemapsetup.WebPath + "/assets", bluemapsetup.WebPath + "/lang"} {
		if err := root.Mkdir(dir, 0o755); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			if info, statErr := root.Lstat(dir); !resume || statErr != nil || !info.IsDir() {
				return fmt.Errorf("%w: %s", ErrManagedConfigExists, dir)
			}
			continue
		}
		info, err := root.Lstat(dir)
		if err != nil {
			return err
		}
		made = append(made, createdAsset{name: dir, info: info})
	}
	for _, asset := range files {
		source := staged + "/" + asset.Name
		target := bluemapsetup.WebPath + "/" + asset.Name
		info, err := root.Lstat(source)
		if err != nil {
			return err
		}
		asset.Name = target
		if err := managedWebappLink(root, source, target); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			if !resume || bluemapsetup.VerifyFile(root, asset) != nil {
				return fmt.Errorf("%w: %s", ErrManagedConfigExists, target)
			}
			continue
		}
		made = append(made, createdAsset{name: target, info: info, content: asset.Data})
		if err := bluemapsetup.VerifyFile(root, asset); err != nil {
			return err
		}
	}
	return nil
}

// Before changing a pending webroot, verify every path left by its prior
// attempt. An operator file or changed asset is a conflict, never seed input.
func checkWebappResume(root *os.Root, files []bluemapweb.File) error {
	if _, err := root.Lstat(bluemapsetup.WebPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	expected := make(map[string]bluemapweb.File, len(files))
	for _, asset := range files {
		asset.Name = bluemapsetup.WebPath + "/" + asset.Name
		expected[asset.Name] = asset
	}
	return fs.WalkDir(root.FS(), bluemapsetup.WebPath, func(rel string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (rel == bluemapsetup.WebPath || rel == bluemapsetup.WebPath+"/assets" || rel == bluemapsetup.WebPath+"/lang") {
			return nil
		}
		if asset, ok := expected[rel]; ok && bluemapsetup.VerifyFile(root, asset) == nil {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrManagedConfigExists, rel)
	})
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
	if info.Mode().IsRegular() && bluemapsetup.VerifyFile(root, bluemapweb.File{Name: entry.name, Data: entry.content}) != nil {
		return
	}
	_ = root.Remove(entry.name)
}
