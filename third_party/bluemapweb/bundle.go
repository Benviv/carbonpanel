// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package bluemapweb carries the v5.29 webapp that works under the Panel CSP.
package bluemapweb

import (
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

//go:embed manifest.sha256 index.html assets lang THIRD-PARTY-NOTICES.txt
var bundle embed.FS

type File struct {
	Name string
	Data []byte
}

// Files verifies the shipped manifest and returns index.html last. BlueMap
// uses that file's presence to decide whether to unpack the stock webapp.
func Files() ([]File, error) {
	checksums, err := bundle.ReadFile("manifest.sha256")
	if err != nil {
		return nil, err
	}
	var files []File
	var index File
	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(checksums)), "\n") {
		digest, name, ok := strings.Cut(line, "  ")
		if !ok || !fs.ValidPath(name) || seen[name] {
			return nil, fmt.Errorf("invalid BlueMap webapp manifest entry %q", line)
		}
		data, err := bundle.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
			return nil, fmt.Errorf("BlueMap webapp checksum mismatch: %s", name)
		}
		seen[name] = true
		if name == "index.html" {
			index = File{Name: name, Data: data}
		} else {
			files = append(files, File{Name: name, Data: data})
		}
	}
	if index.Name == "" || !seen["THIRD-PARTY-NOTICES.txt"] {
		return nil, fmt.Errorf("BlueMap webapp manifest is missing index.html or notices")
	}
	err = fs.WalkDir(bundle, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && name != "manifest.sha256" && !seen[name] {
			return fmt.Errorf("unverified BlueMap webapp file: %s", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return append(files, index), nil
}
