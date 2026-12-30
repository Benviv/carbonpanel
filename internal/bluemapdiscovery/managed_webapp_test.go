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
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/third_party/bluemapweb"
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

func TestFreshManagedInstallQualifiesExclusiveLinksBeforeReservation(t *testing.T) {
	root := t.TempDir()
	server := &storage.Server{ID: "srv-a", DataPath: root}
	original := managedWebappLink
	managedWebappLink = func(_ *os.Root, source, target string) error {
		if filepath.Base(source) != "index.html" || filepath.Dir(source) != filepath.Join(filepath.Dir(target), "webapp") {
			t.Fatalf("attempted a publication outside the staged probe: %s -> %s", source, target)
		}
		return errors.New("fixture filesystem rejects hard links")
	}
	t.Cleanup(func() { managedWebappLink = original })
	stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
	if stager != nil || !errors.Is(err, ErrManagedWebappPublication) {
		t.Fatalf("staged an unsupported install: %v, %v", stager, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "modules", "bluemap"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed staging left config, web assets or private files: %v, %v", entries, err)
	}
}

func TestFreshManagedInstallRefusesUnlinkableConfigMountsBeforeReservation(t *testing.T) {
	for _, mount := range []string{"config", "config/maps"} {
		t.Run(mount, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "modules", "bluemap", filepath.FromSlash(mount))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			original := managedWebappLink
			managedWebappLink = func(root *os.Root, source, target string) error {
				if filepath.Dir(filepath.FromSlash(target)) == filepath.Join("modules", "bluemap", filepath.FromSlash(mount)) {
					return errors.New("fixture cross-device link")
				}
				return original(root, source, target)
			}
			defer func() { managedWebappLink = original }()
			server := &storage.Server{ID: "srv-a", DataPath: root}
			stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
			if stager != nil || !errors.Is(err, ErrManagedWebappPublication) {
				t.Fatalf("cross-device config publication was not refused during staging: %v, %v", stager, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("probing the existing mount left files: %v, %v", entries, err)
			}
		})
	}
}

func TestManagedWebappRecoversInterruptedTargetLinkProbes(t *testing.T) {
	for _, tc := range []struct {
		dir   string
		stage func(context.Context, *nodestorage.Resolver, nodestorage.NodeInfo, *storage.Server, ManagedWorldFacts) (*ManagedConfigStager, error)
	}{
		{"config/maps", StageManagedConfig},
		{"web/assets", ResumeManagedConfig},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join("modules", "bluemap", filepath.FromSlash(tc.dir))
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			original := managedWebappProbeRemove
			var probe string
			managedWebappProbeRemove = func(root *os.Root, name string) error {
				if filepath.Dir(filepath.FromSlash(name)) == dir {
					probe = name
					return errors.New("injected unlink failure after creating target hard link")
				}
				return original(root, name)
			}
			defer func() { managedWebappProbeRemove = original }()
			ctx, node, resolver := context.Background(), nodestorage.LocalNode(), nodestorage.NewResolver(nil)
			server := &storage.Server{ID: "srv-a", DataPath: root}
			stager, err := tc.stage(ctx, resolver, node, server, managedFactsFixture())
			if stager != nil || err == nil || probe == "" {
				t.Fatalf("target probe unlink failure was not retained: %v, %v, %q", stager, err, probe)
			}
			stage := strings.TrimSuffix(filepath.Base(probe), managedWebappProbeSuffix)
			source := filepath.Join(root, "modules", "bluemap", stage, "webapp", "index.html")
			originalInfo, sourceErr := os.Lstat(source)
			probeInfo, probeErr := os.Lstat(filepath.Join(root, filepath.FromSlash(probe)))
			if sourceErr != nil || probeErr != nil || !os.SameFile(originalInfo, probeInfo) {
				t.Fatalf("failure discarded the ownership proof: %v, %v", sourceErr, probeErr)
			}
			managedWebappProbeRemove = original
			stager, err = tc.stage(ctx, resolver, node, server, managedFactsFixture())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stager.Close() }()
			if !stager.SeedsWebapp() {
				t.Fatal("the repaired target was mistaken for retained operator configuration")
			}
			if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(probe))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("owned target probe survived retry: %v", err)
			}
			if err := stager.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := bluemapsetup.VerifyManagedWebapp(root); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedWebappProbeRecoveryPreservesOperatorLookalikes(t *testing.T) {
	files, err := bluemapweb.Files()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contents string
		shareInode     bool
	}{
		{"pinned bytes on a different inode", string(files[len(files)-1].Data), false},
		{"same inode with altered source bytes", "operator data", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stage := managedStagePrefix + strings.Repeat("a", 32)
			source := filepath.Join(root, "modules", "bluemap", stage, "webapp", "index.html")
			target := filepath.Join(root, "modules", "bluemap", "config", "maps", stage+managedWebappProbeSuffix)
			writeFixture(t, source, tc.contents)
			if tc.shareInode {
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(source, target); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFixture(t, target, tc.contents)
			}
			if err := recoverManagedWebappProbes(root); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(target); err != nil || string(raw) != tc.contents {
				t.Fatalf("operator lookalike changed: %v", err)
			}
		})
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
	if err := bluemapsetup.VerifyManagedWebapp(root); err != nil {
		t.Fatal(err)
	}
}
func TestInterruptedManagedWebappResumesExactStagedFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	resolver := nodestorage.NewResolver(nil)
	node := nodestorage.LocalNode()
	server := &storage.Server{ID: "srv-a", DataPath: root}
	initial, err := StageManagedConfig(ctx, resolver, node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = initial.Close()

	// Model an interruption after some web assets were published but before
	// the entry page and the last locale reached their destinations.
	web := filepath.Join(root, "modules", "bluemap", "web")
	index := filepath.Join(web, "index.html")
	untouched := filepath.Join(web, "assets", "index-BA9KJ4pi.js")
	before, err := os.Stat(untouched)
	if err != nil {
		t.Fatal(err)
	}
	for _, missing := range []string{index, filepath.Join(web, "lang", "en.conf")} {
		if err := os.Remove(missing); err != nil {
			t.Fatal(err)
		}
	}
	unknown := filepath.Join(web, "custom.html")
	writeFixture(t, unknown, "operator page")
	finish := func() error {
		t.Helper()
		resumed, err := ResumeManagedConfig(ctx, resolver, node, server, managedFactsFixture())
		if err != nil {
			return err
		}
		defer func() { _ = resumed.Close() }()
		return resumed.Commit()
	}
	if err := finish(); !errors.Is(err, ErrManagedConfigExists) {
		t.Fatalf("resume accepted an operator file: %v", err)
	}
	if raw, err := os.ReadFile(unknown); err != nil || string(raw) != "operator page" {
		t.Fatalf("operator file changed: %q, %v", raw, err)
	}
	if _, err := os.Stat(index); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed resume published index.html: %v", err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := bluemapsetup.VerifyManagedWebapp(root); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(untouched); err != nil || !os.SameFile(before, after) {
		t.Fatalf("resume replaced an already-verified asset: %v", err)
	}
}
