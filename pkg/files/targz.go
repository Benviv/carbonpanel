// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package files

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func validateTarMemberName(name string) error {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return ErrPathEscapes
	}
	if strings.Contains(name, `\`) {
		return ErrPathEscapes
	}
	if strings.HasPrefix(name, "/") {
		return ErrAbsolutePath
	}
	if len(name) >= 2 && name[1] == ':' &&
		((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		return ErrAbsolutePath
	}
	rel := filepath.FromSlash(name)
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return ErrAbsolutePath
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return ErrPathEscapes
		}
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return ErrPathEscapes
	}
	return nil
}

// ExtractTarGz unpacks a gzipped tar into dest.
// Only directories and regular files are written. Symlink, hard-link, and
// device entries are rejected. Every target must pass ResolveInRoot.
func ExtractTarGz(r io.Reader, dest string) error {
	if strings.TrimSpace(dest) == "" {
		return ErrEmptyRoot
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	cleanDest := filepath.Clean(absDest)
	destPrefix := cleanDest
	if !strings.HasSuffix(destPrefix, string(os.PathSeparator)) {
		destPrefix += string(os.PathSeparator)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		kind := hdr.Typeflag
		if kind == 0 {
			kind = tar.TypeReg
		}
		switch kind {
		case tar.TypeDir, tar.TypeReg:
		default:
			return fmt.Errorf("files: rejected tar entry %q", hdr.Name)
		}
		if err := validateTarMemberName(hdr.Name); err != nil {
			return fmt.Errorf("files: %s: %w", hdr.Name, err)
		}
		target, err := ResolveInRoot(cleanDest, filepath.FromSlash(hdr.Name))
		if err != nil {
			return fmt.Errorf("files: %s: %w", hdr.Name, err)
		}
		if kind == tar.TypeDir {
			if target == cleanDest {
				continue
			}
			if !strings.HasPrefix(target, destPrefix) {
				return fmt.Errorf("files: %s: %w", hdr.Name, ErrPathEscapes)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if target == cleanDest || !strings.HasPrefix(target, destPrefix) {
			return fmt.Errorf("files: %s: %w", hdr.Name, ErrPathEscapes)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
}
