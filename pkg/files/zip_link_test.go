// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package files

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A link to a file, met while a listed directory is walked, is archived as the
// file it points to, the way a link listed by its own path is. Extraction
// refuses an entry marked as a link, so one made the whole archive unusable.
// A link that leaves the base path is still left out.
func TestCreateZipArchiveWritesALinkInAWalkedDirectoryAsItsTarget(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"config", "world"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "config", "main.toml"), []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.toml")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "config", "main.toml"), filepath.Join(base, "world", "linked.toml")); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "world", "outside.toml")); err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(t.TempDir(), "archive.zip")
	count, err := CreateZipArchive([]string{"world"}, base, zipPath, true)
	if err != nil {
		t.Fatalf("CreateZipArchive: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zr.Close() }()
	got := make(map[string]string)
	for _, f := range zr.File {
		if f.Mode().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() {
			t.Errorf("%s is archived as %s", f.Name, f.Mode().Type())
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.ToSlash(f.Name)] = string(content)
	}
	if len(got) != 1 || got["world/linked.toml"] != "main" {
		t.Fatalf("archived files = %v, want only world/linked.toml holding its target's bytes", got)
	}

	dest := filepath.Join(t.TempDir(), "out")
	if _, err := ExtractArchive(context.Background(), zipPath, dest, nil); err != nil {
		t.Fatalf("ExtractArchive: %v", err)
	}
	restored := filepath.Join(dest, "world", "linked.toml")
	info, err := os.Lstat(restored)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("%s is extracted as %s", restored, info.Mode().Type())
	}
	if content, err := os.ReadFile(restored); err != nil || string(content) != "main" {
		t.Fatalf("extracted content = %q, %v", content, err)
	}
}

// A link to a directory inside the base path, or to nothing, still stops the
// archive when a walk meets it, as it did before links to files were archived
// as files. Left out, either link would be removed by a restore.
func TestCreateZipArchiveStopsOnALinkItCannotArchive(t *testing.T) {
	for name, target := range map[string]string{
		"a link to a directory": "region",
		"a link to nothing":     "missing",
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			if err := os.MkdirAll(filepath.Join(base, "world", "region"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "world", "level.dat"), []byte("level"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(base, "world", "linked")); err != nil {
				t.Skipf("cannot create a symbolic link here: %v", err)
			}

			zipPath := filepath.Join(t.TempDir(), "archive.zip")
			_, err := CreateZipArchive([]string{"world"}, base, zipPath, true)
			if err == nil {
				t.Fatal("CreateZipArchive made an archive without the link")
			}
			if link := filepath.Join(base, "world", "linked"); !strings.Contains(err.Error(), link) {
				t.Fatalf("error = %q, want one about %s", err, link)
			}
			if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
				t.Fatalf("the unfinished archive was left behind: %v", err)
			}
		})
	}
}
