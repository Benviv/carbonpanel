// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestZip(t *testing.T, srcDir string, entries map[string]string) string {
	t.Helper()
	var names []string
	for rel, content := range entries {
		p := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, rel)
	}
	zipPath := filepath.Join(t.TempDir(), "archive.zip")
	if _, err := CreateZipArchive(names, srcDir, zipPath, true); err != nil {
		t.Fatal(err)
	}
	return zipPath
}

// TestExtractArchiveAtomicPurgesStaleFiles pins the OSS-235 clean-restore
// rule: a successful restore replaces the tree, so files removed between
// backup and restore never survive.
func TestExtractArchiveAtomicPurgesStaleFiles(t *testing.T) {
	src := t.TempDir()
	zipPath := makeTestZip(t, src, map[string]string{"world/level.dat": "new", "server.properties": "motd=new"})

	target := filepath.Join(t.TempDir(), "server-data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "stale.txt"), []byte("left over"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "world", "level.dat"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	count, err := ExtractArchiveAtomic(context.Background(), zipPath, target)
	if err != nil {
		t.Fatalf("ExtractArchiveAtomic: %v", err)
	}
	if count != 2 {
		t.Fatalf("extracted %d files, want 2", count)
	}
	if _, err := os.Stat(filepath.Join(target, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale file survived a successful restore, stat err = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(target, "world", "level.dat"))
	if err != nil || string(data) != "new" {
		t.Fatalf("restored level.dat = %q, %v", data, err)
	}
}

// TestExtractArchiveAtomicFailedExtractKeepsCurrentWorld: a broken archive
// must leave the live tree exactly as it was.
func TestExtractArchiveAtomicFailedExtractKeepsCurrentWorld(t *testing.T) {
	target := filepath.Join(t.TempDir(), "server-data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "world.txt"), []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	broken := filepath.Join(t.TempDir(), "broken.zip")
	if err := os.WriteFile(broken, []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractArchiveAtomic(context.Background(), broken, target); err == nil {
		t.Fatal("broken archive must fail")
	}

	data, err := os.ReadFile(filepath.Join(target, "world.txt"))
	if err != nil || string(data) != "precious" {
		t.Fatalf("current world must be untouched after failed extract, got %q, %v", data, err)
	}
}

// TestExtractArchiveAtomicFreshTarget restores into a target that does not
// exist yet.
func TestExtractArchiveAtomicFreshTarget(t *testing.T) {
	src := t.TempDir()
	zipPath := makeTestZip(t, src, map[string]string{"level.dat": "fresh"})

	target := filepath.Join(t.TempDir(), "server-data")
	count, err := ExtractArchiveAtomic(context.Background(), zipPath, target)
	if err != nil || count != 1 {
		t.Fatalf("ExtractArchiveAtomic fresh = %d, %v", count, err)
	}
	data, err := os.ReadFile(filepath.Join(target, "level.dat"))
	if err != nil || string(data) != "fresh" {
		t.Fatalf("restored level.dat = %q, %v", data, err)
	}
}

// TestExtractArchiveAtomicLimit: the budget given is the one applied. An
// archive of exactly that many bytes replaces the tree, and one byte less of
// budget refuses it and leaves the current tree as it was.
func TestExtractArchiveAtomicLimit(t *testing.T) {
	src := t.TempDir()
	zipPath := makeTestZip(t, src, map[string]string{"world/level.dat": "level", "server.properties": "motd"})
	const unpacked = int64(len("level") + len("motd"))

	target := filepath.Join(t.TempDir(), "server-data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "world.txt"), []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ExtractArchiveAtomicLimit(context.Background(), zipPath, target, unpacked-1)
	if err == nil || !strings.Contains(err.Error(), "archive exceeds maximum extracted size of 8 bytes") {
		t.Fatalf("one byte over the budget: err = %v", err)
	}
	if !errors.Is(err, ErrTreeInPlace) {
		t.Fatalf("a refused extract leaves the tree in place and must say so, err = %v", err)
	}
	if data, rerr := os.ReadFile(filepath.Join(target, "world.txt")); rerr != nil || string(data) != "precious" {
		t.Fatalf("current tree must be untouched after a refused extract, got %q, %v", data, rerr)
	}

	count, err := ExtractArchiveAtomicLimit(context.Background(), zipPath, target, unpacked)
	if err != nil || count != 2 {
		t.Fatalf("at the budget: %d, %v", count, err)
	}
	if _, serr := os.Stat(filepath.Join(target, "world.txt")); !os.IsNotExist(serr) {
		t.Fatalf("the replaced tree survived, stat err = %v", serr)
	}
}

// failingRename moves trees as os.Rename does, except for the calls whose
// number is given, counted from 1, which fail and move nothing.
func failingRename(fail ...int) func(from, to string) error {
	call := 0
	return func(from, to string) error {
		call++
		for _, n := range fail {
			if n == call {
				return fmt.Errorf("move %d refused", call)
			}
		}
		return os.Rename(from, to)
	}
}

// A failed atomic extraction carries ErrTreeInPlace when the tree that was at
// the target is there afterwards, and only then. Its text is what it was
// without the mark. A caller that stopped a server for the extraction starts it
// again on the mark and on nothing else.
func TestExtractArchiveAtomicMarksAFailureThatLeftTheTreeInPlace(t *testing.T) {
	const unpacked = int64(len("level") + len("motd"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		budget   int64
		hadTree  bool
		fail     []int
		marked   bool
		wantText string
		whole    bool
	}{
		{name: "the archive is over the budget", budget: unpacked - 1, hadTree: true, marked: true,
			wantText: "archive exceeds maximum extracted size of 8 bytes"},
		{name: "the caller has gone", ctx: cancelled, budget: unpacked, hadTree: true, marked: true,
			wantText: context.Canceled.Error()},
		{name: "the archive is over the budget and nothing was at the target", budget: unpacked - 1,
			wantText: "archive exceeds maximum extracted size of 8 bytes"},
		{name: "the tree cannot be moved aside", budget: unpacked, hadTree: true, fail: []int{1}, marked: true,
			wantText: "preserve current data before restore: move 1 refused", whole: true},
		{name: "the new tree cannot take its place", budget: unpacked, hadTree: true, fail: []int{2}, marked: true,
			wantText: "activate restored tree: move 2 refused", whole: true},
		{name: "the new tree cannot take its place and the old one cannot be moved back", budget: unpacked, hadTree: true, fail: []int{2, 3},
			wantText: "activate restored tree: move 2 refused (also failed to move the previous tree back: move 3 refused)", whole: true},
		{name: "the new tree cannot take its place and nothing was at the target", budget: unpacked, fail: []int{1},
			wantText: "activate restored tree: move 1 refused", whole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zipPath := makeTestZip(t, t.TempDir(), map[string]string{"world/level.dat": "level", "server.properties": "motd"})
			parent := t.TempDir()
			target := filepath.Join(parent, "server-data")
			if tc.hadTree {
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(target, "world.txt"), []byte("precious"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}

			_, err := extractArchiveAtomic(ctx, zipPath, target, tc.budget, failingRename(tc.fail...))

			if err == nil || !strings.Contains(err.Error(), tc.wantText) || (tc.whole && err.Error() != tc.wantText) {
				t.Fatalf("err = %v, want %q", err, tc.wantText)
			}
			if tc.ctx != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("the mark hides the cause: errors.Is(%v, context.Canceled) is false", err)
			}
			if got := errors.Is(err, ErrTreeInPlace); got != tc.marked {
				t.Fatalf("errors.Is(err, ErrTreeInPlace) = %v, want %v; err = %v", got, tc.marked, err)
			}
			data, rerr := os.ReadFile(filepath.Join(target, "world.txt"))
			if inPlace := rerr == nil && string(data) == "precious"; inPlace != tc.marked {
				t.Fatalf("the tree that was at the target is there: %v, want %v (%q, %v)", inPlace, tc.marked, data, rerr)
			}
			if _, serr := os.Stat(filepath.Join(target, "server.properties")); !os.IsNotExist(serr) {
				t.Fatalf("a file of the archive is at the target after a failure, stat err = %v", serr)
			}
			if staged, _ := filepath.Glob(filepath.Join(parent, "*.restore-stage-*")); len(staged) != 0 {
				t.Fatalf("staging left behind: %v", staged)
			}
		})
	}
}
