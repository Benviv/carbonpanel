// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrationArchiveWorkspace(t *testing.T) {
	temp := t.TempDir()
	for _, variable := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(variable, temp)
	}
	for _, recoverPartial := range []bool{false, true} {
		name := "cleans published archives"
		if recoverPartial {
			name = "keeps recovery partial"
		}
		t.Run(name, func(t *testing.T) {
			source, verify, cleanup, err := newMigrationArchivePaths()
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			dir := filepath.Dir(source)
			if dir == temp || filepath.Dir(dir) != temp || filepath.Dir(verify) != dir || source == verify {
				t.Fatalf("expected two distinct paths in one fresh scratch directory, got %q and %q", source, verify)
			}
			for _, path := range []string{source, verify} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("archive path %q must be absent before publication, got %v", path, err)
				}
			}
			other := verify
			if recoverPartial {
				other += ".partial"
			}
			const recovery = "archive bytes"
			for _, path := range []string{source, other} {
				if err := os.WriteFile(path, []byte(recovery), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cleanup()
			for _, path := range []string{source, verify} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("final archive %q survived cleanup: %v", path, err)
				}
			}
			if recoverPartial {
				data, err := os.ReadFile(other)
				if err != nil || string(data) != recovery {
					t.Fatalf("recovery archive contents = %q, %v", data, err)
				}
			} else if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("empty workspace %q survived cleanup: %v", dir, err)
			}
		})
	}
}
