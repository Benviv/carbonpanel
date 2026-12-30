// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
)

func TestFreshManagedInstallSeedsVerifiedWebapp(t *testing.T) {
	root := t.TempDir()
	fixtureWorld(t, root, "actual_world")
	node := nodestorage.LocalNode()
	server := &storage.Server{ID: "srv-a", DataPath: root}
	stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stager.Close() }()
	if err := stager.Commit(); err != nil {
		t.Fatal(err)
	}
	web := filepath.Join(root, "modules", "bluemap", "web")
	for rel, expected := range map[string]string{
		"index.html":               "4d719298ae16cc8a73b1e992628d1cd63d3d094057c6d05250e994d60f7e64c4",
		"assets/index-BA9KJ4pi.js": "ba940f930de0642acfd2ca8b0eda6aa0914ce02fcf673cee18262b3dd5217da3",
		"lang/en.conf":             "85e6951f16d5211c0f8027e4356e8e62da94904dbaa4e17a03b4ebd54a5f0261",
	} {
		raw, err := os.ReadFile(filepath.Join(web, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("fresh install did not seed %s: %v", rel, err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != expected {
			t.Fatalf("pinned %s digest = %s, want %s", rel, got, expected)
		}
	}
}
func TestManagedWebappPreservesRetainedOperatorAssets(t *testing.T) {
	root := t.TempDir()
	web := filepath.Join(root, "modules", "bluemap", "web")
	index := filepath.Join(web, "index.html")
	writeFixture(t, index, "operator portal")
	server := &storage.Server{ID: "srv-a", DataPath: root}
	stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stager.Close() }()
	if stager.SeedsWebapp() {
		t.Fatal("retained webroot was classified as a fresh managed install")
	}
	if err := stager.Commit(); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(index); err != nil || string(content) != "operator portal" {
		t.Fatalf("operator's webapp changed: %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(web, "assets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed assets were added to the operator's webroot: %v", err)
	}
}

func TestManagedWebappRefusesConcurrentWebrootAndCanRetry(t *testing.T) {
	root := t.TempDir()
	server := &storage.Server{ID: "srv-a", DataPath: root}
	ctx, node, resolver := context.Background(), nodestorage.LocalNode(), nodestorage.NewResolver(nil)
	stager, err := StageManagedConfig(ctx, resolver, node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stager.Close() }()
	web := filepath.Join(root, "modules", "bluemap", "web")
	index := filepath.Join(web, "index.html")
	ManagedConfigPreCommitHook = func() { writeFixture(t, index, "concurrent operator portal") }
	t.Cleanup(func() { ManagedConfigPreCommitHook = nil })
	err = stager.Commit()
	ManagedConfigPreCommitHook = nil
	if !errors.Is(err, ErrManagedConfigExists) {
		t.Fatalf("commit must refuse the new operator webroot: %v", err)
	}
	if content, err := os.ReadFile(index); err != nil || string(content) != "concurrent operator portal" {
		t.Fatalf("concurrent operator webapp was changed: %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(root, "modules", "bluemap", "config", "core.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed install left managed config behind: %v", err)
	}
	// The fixture's operator removes the conflict. Empty config directories
	// left by a prior failure must allow a clean retry.
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(web); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "modules", "bluemap", "config", "maps"), 0o755); err != nil {
		t.Fatal(err)
	}
	retry, err := StageManagedConfig(ctx, resolver, node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retry.Close() }()
	if err := retry.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := VerifyManagedWebapp(root); err != nil {
		t.Fatal(err)
	}
}
