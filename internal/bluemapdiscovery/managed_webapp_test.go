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
	"path"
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
			original := managedFileRename
			var probe string
			managedFileRename = func(root *os.Root, name, destination string) error {
				if filepath.Dir(filepath.FromSlash(name)) == dir {
					probe = name
					return errors.New("injected interruption before moving target hard link")
				}
				return original(root, name, destination)
			}
			defer func() { managedFileRename = original }()
			ctx, node, resolver := context.Background(), nodestorage.LocalNode(), nodestorage.NewResolver(nil)
			server := &storage.Server{ID: "srv-a", DataPath: root}
			stager, err := tc.stage(ctx, resolver, node, server, managedFactsFixture())
			if stager != nil || err == nil || probe == "" {
				t.Fatalf("interrupted target probe was not retained: %v, %v, %q", stager, err, probe)
			}
			stage := strings.TrimSuffix(filepath.Base(probe), managedWebappProbeSuffix)
			source := filepath.Join(root, "modules", "bluemap", stage, "webapp", "index.html")
			originalInfo, sourceErr := os.Lstat(source)
			probeInfo, probeErr := os.Lstat(filepath.Join(root, filepath.FromSlash(probe)))
			if sourceErr != nil || probeErr != nil || !os.SameFile(originalInfo, probeInfo) {
				t.Fatalf("failure discarded the ownership proof: %v, %v", sourceErr, probeErr)
			}
			managedFileRename = original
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
			if err := recoverManagedWebappStage(root, nil); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(target); err != nil || string(raw) != tc.contents {
				t.Fatalf("operator lookalike changed: %v", err)
			}
		})
	}
}

func TestManagedWebappStageRecoversInterruptedQuarantine(t *testing.T) {
	for _, tc := range []struct {
		name, target                        string
		resume, operatorFile, invalidRecord bool
	}{
		{name: "fresh owned file", target: "config/maps"},
		{name: "pending owned file", target: "web/assets", resume: true},
		{name: "fresh operator replacement", target: "config/maps", operatorFile: true},
		{name: "pending operator replacement", target: "web/assets", resume: true, operatorFile: true},
		{name: "unrecognized target provenance", target: "web/assets", resume: true, invalidRecord: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join("modules", "bluemap", filepath.FromSlash(tc.target))
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			stage := StageManagedConfig
			if tc.resume {
				stage = ResumeManagedConfig
			}
			ctx, node, resolver := context.Background(), nodestorage.LocalNode(), nodestorage.NewResolver(nil)
			server := &storage.Server{ID: "srv-a", DataPath: root}
			var live, moved string
			const replacement = "operator file after the installer checked the inode"
			crashed := errors.New("fixture disconnected after the atomic move")
			original := managedFileRename
			managedFileRename = func(root *os.Root, source, destination string) error {
				if filepath.Dir(filepath.FromSlash(source)) != dir {
					return original(root, source, destination)
				}
				live, moved = source, destination
				if tc.operatorFile {
					if err := root.Remove(live); err != nil {
						return err
					}
					if err := root.WriteFile(live, []byte(replacement), 0o600); err != nil {
						return err
					}
				}
				if err := original(root, live, moved); err != nil {
					return err
				}
				panic(crashed)
			}
			defer func() { managedFileRename = original }()
			func() {
				var stageErr error
				defer func() {
					if got := recover(); got != crashed {
						t.Fatalf("fixture did not interrupt the successful move: %v (staging returned %v)", got, stageErr)
					}
				}()
				_, stageErr = stage(ctx, resolver, node, server, managedFactsFixture())
			}()
			managedFileRename = original
			ledger := filepath.Join(root, filepath.FromSlash(path.Dir(moved)), managedQuarantineTarget)
			if raw, err := os.ReadFile(ledger); err != nil || string(raw) != live {
				t.Fatalf("the live path was not recorded before the move: %q, %v", raw, err)
			}
			if tc.invalidRecord {
				writeFixture(t, ledger, "modules/bluemap/operator.conf")
			}
			stager, err := stage(ctx, resolver, node, server, managedFactsFixture())
			if tc.operatorFile || tc.invalidRecord {
				if stager != nil || err == nil || !strings.Contains(err.Error(), path.Dir(moved)) {
					t.Fatalf("retry did not block on the unresolved quarantine: %v, %v", stager, err)
				}
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(live))); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retry reused the unresolved live path: %v", err)
				}
				if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(moved))); err != nil || (tc.operatorFile && string(raw) != replacement) {
					t.Fatalf("retry removed or changed the unresolved object: %q, %v", raw, err)
				}
				return
			}
			if err != nil || stager == nil || !stager.SeedsWebapp() {
				t.Fatalf("verified interrupted move did not leave setup eligible: %v, %v", stager, err)
			}
			defer func() { _ = stager.Close() }()
			if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(path.Dir(moved)))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("settled quarantine was not removed: %v", err)
			}
			if err := stager.Commit(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedWebappStageSettlesInterruptedSeededConfigRollback(t *testing.T) {
	root := t.TempDir()
	ctx, node, resolver := context.Background(), nodestorage.LocalNode(), nodestorage.NewResolver(nil)
	server := &storage.Server{ID: "srv-a", DataPath: root}
	stager, err := StageManagedConfig(ctx, resolver, node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stager.Close() }()
	if err := os.MkdirAll(filepath.Join(root, "modules", "bluemap", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	const live = "modules/bluemap/config/core.conf"
	stageSource := filepath.Join(root, filepath.FromSlash(stager.staged[live]))
	if err := os.Link(stageSource, filepath.Join(root, filepath.FromSlash(live))); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(stageSource)
	if err != nil {
		t.Fatal(err)
	}
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fsRoot.Close() }()
	crashed := errors.New("fixture disconnected after moving managed core.conf")
	var quarantine string
	original := managedFileRename
	managedFileRename = func(root *os.Root, source, destination string) error {
		if err := original(root, source, destination); err != nil {
			return err
		}
		quarantine = path.Dir(destination)
		panic(crashed)
	}
	defer func() { managedFileRename = original }()
	func() {
		defer func() {
			if got := recover(); got != crashed {
				t.Fatalf("fixture did not interrupt the successful config move: %v", got)
			}
		}()
		_ = quarantineManagedFile(fsRoot, stager.stageDir, info, bluemapweb.File{Name: live, Data: stager.desired[live]})
	}()
	managedFileRename = original
	retry, err := ResumeManagedConfig(ctx, resolver, node, server, managedFactsFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retry.Close() }()
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(quarantine))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned seeded config quarantine was not settled: %v", err)
	}
	if err := retry.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestManagedWebappProbeQuarantinePreservesConcurrentReplacements(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		recoverProbe, replaceLiveAgain bool
	}{
		{name: "normal probe restores replacement"},
		{name: "recovered probe preserves both competing entries", recoverProbe: true, replaceLiveAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join("modules", "bluemap", "config", "maps")
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.recoverProbe {
				files, err := bluemapweb.Files()
				if err != nil {
					t.Fatal(err)
				}
				stage := managedStagePrefix + strings.Repeat("b", 32)
				source := filepath.Join(root, "modules", "bluemap", stage, "webapp", "index.html")
				writeFixture(t, source, string(files[len(files)-1].Data))
				if err := os.Link(source, filepath.Join(root, dir, stage+managedWebappProbeSuffix)); err != nil {
					t.Fatal(err)
				}
			}
			const replacement, later = "operator replacement", "operator reused the live name"
			original := managedFileRename
			var live, quarantined string
			managedFileRename = func(root *os.Root, name, destination string) error {
				if filepath.Dir(filepath.FromSlash(name)) != dir {
					return original(root, name, destination)
				}
				live, quarantined = name, destination
				if err := root.Remove(name); err != nil {
					return err
				}
				if err := root.WriteFile(name, []byte(replacement), 0o600); err != nil {
					return err
				}
				if err := original(root, name, destination); err != nil {
					return err
				}
				if tc.replaceLiveAgain {
					return root.WriteFile(name, []byte(later), 0o600)
				}
				return nil
			}
			defer func() { managedFileRename = original }()
			server := &storage.Server{ID: "srv-a", DataPath: root}
			stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
			if stager != nil || err == nil || !strings.Contains(err.Error(), "was replaced") || quarantined == "" {
				t.Fatalf("replacement between proof and rename was not reported: %v, %v", stager, err)
			}
			wantLive := replacement
			if tc.replaceLiveAgain {
				wantLive = later
			}
			if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(live))); err != nil || string(raw) != wantLive {
				t.Fatalf("live replacement was lost or overwritten: %q, %v", raw, err)
			}
			if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(quarantined))); err != nil || string(raw) != replacement {
				t.Fatalf("moved operator replacement was discarded: %q, %v", raw, err)
			}
		})
	}
}

func TestManagedWebappKeepsStageWhenVerifiedQuarantineUnlinkFails(t *testing.T) {
	root := t.TempDir()
	var kept string
	original := managedFileRemove
	managedFileRemove = func(_ *os.Root, name string) error {
		kept = name
		return errors.New("injected failure removing the verified quarantine entry")
	}
	defer func() { managedFileRemove = original }()
	server := &storage.Server{ID: "srv-a", DataPath: root}
	stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
	if stager != nil || err == nil || kept == "" {
		t.Fatalf("cleanup refusal was not returned: %v, %v", stager, err)
	}
	entry := filepath.Join(root, filepath.FromSlash(kept))
	stage := filepath.Dir(filepath.Dir(entry))
	originalInfo, sourceErr := os.Lstat(filepath.Join(stage, "webapp", "index.html"))
	entryInfo, entryErr := os.Lstat(entry)
	if sourceErr != nil || entryErr != nil || !os.SameFile(originalInfo, entryInfo) {
		t.Fatalf("stage cleanup lost the original or quarantined inode: %v, %v", sourceErr, entryErr)
	}
}

func TestSeededManagedFileRollbackPreservesConcurrentReplacement(t *testing.T) {
	for _, tc := range []struct {
		name              string
		config, directory bool
	}{
		{name: "config file", config: true},
		{name: "web asset"},
		{name: "populated replacement directory", directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			server := &storage.Server{ID: "srv-a", DataPath: root}
			stager, err := StageManagedConfig(context.Background(), nodestorage.NewResolver(nil), nodestorage.LocalNode(), server, managedFactsFixture())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stager.Close() }()
			live := path.Join(bluemapsetup.WebPath, stager.webapp[0].Name)
			if tc.config {
				live = bluemapsetup.ModulePath + "/config/core.conf"
			}
			failPath := path.Join(bluemapsetup.WebPath, stager.webapp[1].Name)
			previousLink := managedWebappLink
			managedWebappLink = func(root *os.Root, source, target string) error {
				if target == failPath {
					return errors.New("fixture refused downstream webapp publication")
				}
				return previousLink(root, source, target)
			}
			defer func() { managedWebappLink = previousLink }()
			var quarantined string
			const operatorBytes = "operator file saved during failed install"
			previousRename := managedFileRename
			managedFileRename = func(root *os.Root, name, destination string) error {
				if name == live {
					quarantined = destination
					if err := root.Remove(live); err != nil {
						return err
					}
					operatorPath := live
					if tc.directory {
						if err := root.Mkdir(live, 0o755); err != nil {
							return err
						}
						operatorPath = path.Join(live, "nested.conf")
					}
					if err := root.WriteFile(operatorPath, []byte(operatorBytes), 0o600); err != nil {
						return err
					}
				}
				return previousRename(root, name, destination)
			}
			defer func() { managedFileRename = previousRename }()
			if err := stager.Commit(); err == nil || quarantined == "" {
				t.Fatalf("seeded rollback did not exercise the race: %v", err)
			}
			operatorPath := live
			if tc.directory {
				operatorPath = path.Join(live, "nested.conf")
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(quarantined))); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rollback moved the replacement tree: %v", err)
				}
			} else if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(quarantined))); err != nil || string(raw) != operatorBytes {
				t.Fatalf("rollback did not retain the replacement in quarantine: %q, %v", raw, err)
			}
			if raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(operatorPath))); err != nil || string(raw) != operatorBytes {
				t.Fatalf("rollback lost the operator file: %q, %v", raw, err)
			}
			if _, err := os.Lstat(filepath.Join(root, "modules", "bluemap", "web", "index.html")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed seed published an entry page: %v", err)
			}
		})
	}
}

func TestManagedFileQuarantineDoesNotFollowExternalReplacementLink(t *testing.T) {
	dataRoot, outside := t.TempDir(), t.TempDir()
	stage := filepath.Join("modules", "bluemap", managedStagePrefix+strings.Repeat("c", 32))
	stageSource := filepath.Join(dataRoot, stage, "webapp", "index.html")
	const expected, operator = "verified fixture", "operator file outside server data"
	writeFixture(t, stageSource, expected)
	externalFile := filepath.Join(outside, "operator.conf")
	writeFixture(t, externalFile, operator)
	if err := os.Symlink(externalFile, filepath.Join(dataRoot, "fixture-link")); err != nil {
		t.Skipf("creating a fixture symbolic link is unavailable: %v", err)
	}
	const live = "probe.conf"
	if err := os.Link(stageSource, filepath.Join(dataRoot, live)); err != nil {
		t.Fatal(err)
	}
	original, err := os.Lstat(stageSource)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	rename := managedFileRename
	var moved string
	managedFileRename = func(root *os.Root, source, target string) error {
		moved = target
		if err := root.Remove(source); err != nil {
			return err
		}
		if err := root.Symlink(externalFile, source); err != nil {
			return err
		}
		return rename(root, source, target)
	}
	defer func() { managedFileRename = rename }()
	if err := quarantineManagedFile(root, filepath.ToSlash(stage), original, bluemapweb.File{Name: live, Data: []byte(expected)}); err == nil {
		t.Fatal("quarantine should report a replacement link")
	}
	if raw, err := os.ReadFile(externalFile); err != nil || string(raw) != operator {
		t.Fatalf("quarantine touched the external link target: %q, %v", raw, err)
	}
	if target, err := os.Readlink(filepath.Join(dataRoot, filepath.FromSlash(moved))); err != nil || target != externalFile {
		t.Fatalf("the replacement link was not retained as a link: %q, %v", target, err)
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
