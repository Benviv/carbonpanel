// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package nodestorage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeStorageMarker(t *testing.T, root, ids string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, SharedStorageMarker), []byte(ids), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSharedStorageRefusesUnverifiedMount(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(*testing.T, string)
	}{
		{name: "unmounted fallback directory"},
		{name: "marker for another node", mark: func(t *testing.T, root string) {
			writeStorageMarker(t, root, "node-a\nnode-b-old\n")
		}},
		{name: "oversized marker", mark: func(t *testing.T, root string) {
			writeStorageMarker(t, root, "node-b\n"+strings.Repeat("a", sharedStorageMarkerLimit))
		}},
		{name: "marker is a directory", mark: func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, SharedStorageMarker), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controllerMount := t.TempDir()
			if tc.mark != nil {
				tc.mark(t, controllerMount)
			}
			node := NodeInfo{ID: "node-b", Name: "remote", StorageRoot: "/srv/remote", ControllerStorageRoot: controllerMount}
			dataRoot := filepath.Join("servers", "world")
			if path, err := MapDataPath(node, dataRoot); path != "" || !IsUnavailable(err) {
				t.Fatalf("unverified MapDataPath = %q, %v; want unavailable", path, err)
			}
			if path, err := EnsureDataRoot(node, dataRoot); path != "" || !IsUnavailable(err) {
				t.Fatalf("unverified EnsureDataRoot = %q, %v; want unavailable", path, err)
			}
			if acc, err := NewResolver(nil).ForNode(context.Background(), node, dataRoot); acc != nil || !IsUnavailable(err) {
				if acc != nil {
					_ = acc.Close()
				}
				t.Fatalf("unverified ForNode = %v, %v; want unavailable", acc != nil, err)
			}
			if _, err := os.Stat(filepath.Join(controllerMount, "world")); !os.IsNotExist(err) {
				t.Fatalf("unverified mount must not get a world directory, stat error = %v", err)
			}
		})
	}
}

func TestSharedStorageVerifiesArchiveAllocationAndExistingData(t *testing.T) {
	ctx := context.Background()
	resolver := NewResolver(nil)
	mount := t.TempDir()
	node := NodeInfo{ID: "node-b", Name: "remote", StorageRoot: "/srv/remote", ControllerStorageRoot: mount}
	world := filepath.Join(mount, "world")
	if err := os.Mkdir(world, 0o755); err != nil {
		t.Fatal(err)
	}
	if acc, err := resolver.ForAllocation(ctx, node, t.TempDir()); !IsUnavailable(err) {
		if acc != nil {
			_ = acc.Close()
		}
		t.Fatalf("unverified archive allocation error = %v, want unavailable", err)
	}
	if acc, err := resolver.ForExisting(ctx, node, world); !IsUnavailable(err) {
		if acc != nil {
			_ = acc.Close()
		}
		t.Fatalf("unverified existing archive world error = %v, want unavailable", err)
	}

	writeStorageMarker(t, mount, "node-a\nnode-b\n")
	allocation, err := resolver.ForAllocation(ctx, node, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = allocation.Close() }()
	if err := allocation.MkdirExclusive("imported"); err != nil {
		t.Fatal(err)
	}
	accessor, err := resolver.ForExisting(ctx, node, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = accessor.Close() }()
	if want := filepath.Join(mount, "imported"); accessor.Root() != want {
		t.Fatalf("existing archive world = %q, want %q", accessor.Root(), want)
	}
}

func TestSharedStorageRejectsInvalidDataDirectory(t *testing.T) {
	mount := t.TempDir()
	node := NodeInfo{ID: "node-b", Name: "remote", ControllerStorageRoot: mount}
	writeStorageMarker(t, mount, "node-b\n")
	for _, dir := range []string{"", ".", "..", string(os.PathSeparator)} {
		if path, err := MapDataPath(node, dir); path != "" || !IsUnavailable(err) {
			t.Errorf("MapDataPath(%q) = %q, %v; want unavailable", dir, path, err)
		}
		if path, err := EnsureDataRoot(node, dir); path != "" || !IsUnavailable(err) {
			t.Errorf("EnsureDataRoot(%q) = %q, %v; want unavailable", dir, path, err)
		}
	}
}
