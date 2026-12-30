// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	"github.com/athNdev/carbon-panel/third_party/bluemapweb"
	"github.com/google/uuid"
)

var ErrManagedWebappPublication = errors.New("fresh managed BlueMap requires a server filesystem that supports exclusive hard links")

// This seam lets a regression test exercise an unsupported filesystem without
// mounting test-owned filesystems in the production process.
var managedWebappLink = (*os.Root).Link
var managedFileRemove = (*os.Root).Remove
var managedFileRename = renameManagedRegularFile

const managedWebappProbeSuffix = ".link-probe"
const managedQuarantineEntry = "entry"
const managedQuarantinePrefix = ".file-quarantine-"
const managedQuarantineTarget = "target"
const managedQuarantinePlaceholder = "placeholder"

var managedWebappProbeName = regexp.MustCompile(`^` + regexp.QuoteMeta(managedStagePrefix) + `[a-f0-9]{32}` + regexp.QuoteMeta(managedWebappProbeSuffix) + `$`)
var managedQuarantineName = regexp.MustCompile(`^` + regexp.QuoteMeta(managedQuarantinePrefix) + `[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

var managedWebappPublicationTargets = []string{
	bluemapsetup.ModulePath + "/config", bluemapsetup.ModulePath + "/config/maps",
	bluemapsetup.WebPath, bluemapsetup.WebPath + "/assets", bluemapsetup.WebPath + "/lang",
}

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
	if err := s.probeManagedWebappPublication(root, files[len(files)-1]); err != nil {
		return err
	}
	s.webapp = files
	return nil
}

func (s *ManagedConfigStager) probeManagedWebappPublication(root *os.Root, index bluemapweb.File) error {
	source := s.stageDir + "/webapp/index.html"
	sourceInfo, err := root.Lstat(source)
	if err != nil {
		return err
	}
	// Existing target directories can be separate mounts. Probe each one in
	// place. A missing directory will be made under the qualified ancestor.
	for _, dir := range append([]string{s.stageDir}, managedWebappPublicationTargets...) {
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
		probe := path.Join(dir, path.Base(s.stageDir)+managedWebappProbeSuffix)
		if err := managedWebappLink(root, source, probe); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrManagedWebappPublication, dir, err)
		}
		// Retain the source inode if reporting failure after publishing a
		// probe. A later retry needs it to distinguish our file from an
		// unrelated file at the same name in a target directory.
		s.keepStage = true
		if current, err := root.Lstat(probe); err != nil || !os.SameFile(sourceInfo, current) {
			return fmt.Errorf("managed link probe changed in %s", dir)
		}
		index.Name = probe
		if err := quarantineManagedFile(root, s.stageDir, sourceInfo, index); err != nil {
			return err
		}
		s.keepStage = false
	}
	return nil
}

// recoverManagedWebappProbes runs before either freshness check. A probe is
// owned only if its generated name references an existing confined staging
// directory, its source index matches the pinned bytes, and it shares that
// exact inode. Operator lookalikes stay where they were found.
func recoverManagedWebappStage(dataRoot string, desired map[string][]byte) error {
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := recoverManagedFileQuarantines(root, desired); err != nil {
		return err
	}
	for _, dir := range managedWebappPublicationTargets {
		parent, err := root.Lstat(path.Dir(dir))
		if errors.Is(err, os.ErrNotExist) || (err == nil && !parent.IsDir()) {
			continue
		}
		if err != nil {
			return err
		}
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		entries, err := fs.ReadDir(root.FS(), dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && managedWebappProbeName.MatchString(entry.Name()) {
				if err := removeOwnedWebappProbe(root, dir, entry.Name()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func removeOwnedWebappProbe(root *os.Root, dir, name string) error {
	stage := path.Join(bluemapsetup.ModulePath, strings.TrimSuffix(name, managedWebappProbeSuffix))
	webapp := stage + "/webapp"
	for _, ancestor := range []string{stage, webapp} {
		info, err := root.Lstat(ancestor)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	probe := path.Join(dir, name)
	linkInfo, err := root.Lstat(probe)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	source := webapp + "/index.html"
	sourceInfo, err := root.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !linkInfo.Mode().IsRegular() || !sourceInfo.Mode().IsRegular() || !os.SameFile(linkInfo, sourceInfo) {
		return nil
	}
	files, err := bluemapweb.Files()
	if err != nil {
		return err
	}
	index := files[len(files)-1]
	index.Name = source
	if bluemapsetup.VerifyFile(root, index) != nil {
		return nil
	}
	if current, err := root.Lstat(probe); err != nil || !os.SameFile(sourceInfo, current) {
		return nil
	}
	index.Name = probe
	return quarantineManagedFile(root, stage, sourceInfo, index)
}

// Quarantine pins the directory entry removed from the live path. Rechecking
// the live name just before unlink cannot establish which entry unlink removes.
// The original stage is on the filesystem already qualified by the hard link.
// The new private quarantine directory sits under the controller's stage.
func quarantineManagedFile(root *os.Root, stage string, sourceInfo os.FileInfo, file bluemapweb.File) error {
	live := file.Name
	quarantine := path.Join(stage, managedQuarantinePrefix+uuid.NewString())
	if err := root.Mkdir(quarantine, 0o700); err != nil {
		return fmt.Errorf("create private managed BlueMap quarantine: %w", err)
	}
	// Publish provenance before any entry can leave its live path. A second
	// link to the placeholder identifies an interrupted move that never ran.
	if err := writeManagedQuarantineTarget(root, quarantine, live); err != nil {
		return fmt.Errorf("record managed BlueMap quarantine target: %w", err)
	}
	entry := path.Join(quarantine, managedQuarantineEntry)
	// Renaming over a private regular file refuses a replacement directory.
	// A concurrent operator can leave a directory at the live name, and no
	// populated tree should move with this file rollback.
	placeholderPath := path.Join(quarantine, managedQuarantinePlaceholder)
	placeholder, err := root.OpenFile(placeholderPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := placeholder.Close(); err != nil {
		return err
	}
	if err := root.Link(placeholderPath, entry); err != nil {
		return err
	}
	if err := managedFileRename(root, live, entry); err != nil {
		if current, statErr := root.Lstat(entry); statErr == nil && isManagedQuarantinePlaceholder(root, quarantine, current) {
			_ = root.Remove(entry)
			_ = removeEmptyManagedQuarantine(root, quarantine)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
		}
		return fmt.Errorf("quarantine managed BlueMap file %s at %s: %w", live, quarantine, err)
	}
	current, err := root.Lstat(entry)
	file.Name = entry
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(sourceInfo, current) || bluemapsetup.VerifyFile(root, file) != nil {
		// The live name may have been reused. Restore with a no-clobber link
		// and retain the quarantined object even when the link succeeds.
		if root.Link(entry, live) == nil {
			return fmt.Errorf("managed BlueMap file %s was replaced. The replacement was restored and retained in %s", live, quarantine)
		}
		return fmt.Errorf("managed BlueMap file %s was replaced. The object was preserved in %s", live, quarantine)
	}
	if err := managedFileRemove(root, entry); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove confirmed managed file from %s: %w", quarantine, err)
	}
	if err := removeEmptyManagedQuarantine(root, quarantine); err != nil {
		return fmt.Errorf("remove empty managed BlueMap quarantine %s: %w", quarantine, err)
	}
	return nil
}

func writeManagedQuarantineTarget(root *os.Root, quarantine, live string) error {
	target, err := root.OpenFile(path.Join(quarantine, managedQuarantineTarget), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := target.WriteString(live); err != nil {
		return errors.Join(err, target.Close())
	}
	return errors.Join(target.Sync(), target.Close())
}

func isManagedQuarantinePlaceholder(root *os.Root, quarantine string, entry os.FileInfo) bool {
	info, err := root.Lstat(path.Join(quarantine, managedQuarantinePlaceholder))
	return err == nil && info.Mode().IsRegular() && info.Size() == 0 && entry.Size() == 0 && os.SameFile(info, entry)
}

func recoverManagedFileQuarantines(root *os.Root, desired map[string][]byte) error {
	stages, err := fs.ReadDir(root.FS(), bluemapsetup.ModulePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, stageEntry := range stages {
		if !stageEntry.IsDir() || !managedWebappProbeName.MatchString(stageEntry.Name()+managedWebappProbeSuffix) {
			continue
		}
		stage := path.Join(bluemapsetup.ModulePath, stageEntry.Name())
		entries, err := fs.ReadDir(root.FS(), stage)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() && managedQuarantineName.MatchString(entry.Name()) {
				if err := recoverManagedFileQuarantine(root, stage, path.Join(stage, entry.Name()), desired); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func recoverManagedFileQuarantine(root *os.Root, stage, quarantine string, desired map[string][]byte) error {
	entry := path.Join(quarantine, managedQuarantineEntry)
	info, err := root.Lstat(entry)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isManagedQuarantinePlaceholder(root, quarantine, info) {
		return nil // The atomic move did not consume its placeholder.
	}
	live, err := readManagedQuarantineTarget(root, quarantine)
	if err != nil {
		return fmt.Errorf("preserved unresolved managed BlueMap object in %s: %w", quarantine, err)
	}
	source, content, err := quarantinedManagedFileSource(stage, live, desired)
	if err != nil {
		return fmt.Errorf("preserved unresolved managed BlueMap file %q in %s: %w", live, quarantine, err)
	}
	original, err := root.Lstat(source)
	if err != nil || !info.Mode().IsRegular() || !original.Mode().IsRegular() || !os.SameFile(original, info) ||
		bluemapsetup.VerifyFile(root, bluemapweb.File{Name: entry, Data: content}) != nil {
		return fmt.Errorf("preserved unresolved managed BlueMap file %q in %s", live, quarantine)
	}
	if err := managedFileRemove(root, entry); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("settle interrupted managed BlueMap quarantine %s: %w", quarantine, err)
	}
	return removeEmptyManagedQuarantine(root, quarantine)
}

func readManagedQuarantineTarget(root *os.Root, quarantine string) (string, error) {
	const maxTargetPath = 4096
	target := path.Join(quarantine, managedQuarantineTarget)
	info, err := root.Lstat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTargetPath {
		return "", errors.New("quarantine target record is missing or invalid")
	}
	file, err := root.Open(target)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	contents, err := io.ReadAll(io.LimitReader(file, maxTargetPath+1))
	if err != nil {
		return "", err
	}
	if len(contents) == 0 || len(contents) > maxTargetPath {
		return "", errors.New("invalid quarantine target length")
	}
	return string(contents), nil
}

func quarantinedManagedFileSource(stage, live string, desired map[string][]byte) (string, []byte, error) {
	if content, ok := desired[live]; ok {
		return path.Join(stage, path.Base(live)), content, nil
	}
	files, err := bluemapweb.Files()
	if err != nil {
		return "", nil, err
	}
	dir := path.Dir(live)
	if path.Base(live) == path.Base(stage)+managedWebappProbeSuffix && path.Clean(live) == live &&
		(dir == stage || slices.Contains(managedWebappPublicationTargets, dir)) {
		return stage + "/webapp/index.html", files[len(files)-1].Data, nil
	}
	for _, file := range files {
		if live == path.Join(bluemapsetup.WebPath, file.Name) {
			return path.Join(stage, "webapp", file.Name), file.Data, nil
		}
	}
	return "", nil, errors.New("quarantine target is outside the managed install paths")
}

func removeEmptyManagedQuarantine(root *os.Root, quarantine string) error {
	for _, name := range []string{managedQuarantineTarget, managedQuarantinePlaceholder} {
		if err := root.Remove(path.Join(quarantine, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := root.Remove(quarantine); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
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
func (s *ManagedConfigStager) placeManagedWebapp(root *os.Root) (err error) {
	if s.resume {
		if err := checkWebappResume(root, s.webapp); err != nil {
			return err
		}
	}
	made := make([]createdAsset, 0, len(s.webapp))
	defer func() {
		if err != nil {
			for _, entry := range slices.Backward(made) {
				if rollbackErr := removeOwnedManagedFile(root, s.stageDir, entry.info, entry.file); rollbackErr != nil {
					s.keepStage = true
					err = errors.Join(err, rollbackErr)
				}
			}
		}
	}()
	for _, dir := range []string{bluemapsetup.WebPath, bluemapsetup.WebPath + "/assets", bluemapsetup.WebPath + "/lang"} {
		if err := root.Mkdir(dir, 0o755); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			if info, statErr := root.Lstat(dir); !s.resume || statErr != nil || !info.IsDir() {
				return fmt.Errorf("%w: %s", ErrManagedConfigExists, dir)
			}
			continue
		}
	}
	for _, asset := range s.webapp {
		source := s.stageDir + "/webapp/" + asset.Name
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
			if !s.resume || bluemapsetup.VerifyFile(root, asset) != nil {
				return fmt.Errorf("%w: %s", ErrManagedConfigExists, target)
			}
			continue
		}
		made = append(made, createdAsset{file: asset, info: info})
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
	file bluemapweb.File
	info os.FileInfo
}

func removeOwnedManagedFile(root *os.Root, stage string, original os.FileInfo, file bluemapweb.File) error {
	info, err := root.Lstat(file.Name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, original) || bluemapsetup.VerifyFile(root, file) != nil {
		return nil
	}
	return quarantineManagedFile(root, stage, original, file)
}
