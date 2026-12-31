// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/hostmount"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/worldview"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/moby/moby/api/types/container"
)

// These are owned read-only config fixtures behind a confined node accessor.
// No live container, Docker daemon, world folder or panel config is touched.

type rendererLifecycleStore struct {
	Store
	server *storage.Server
	module *storage.Module
}

func (s rendererLifecycleStore) ListModulesByTemplate(context.Context, string) ([]*storage.Module, error) {
	return []*storage.Module{s.module}, nil
}

func (s rendererLifecycleStore) GetServer(context.Context, string) (*storage.Server, error) {
	return s.server, nil
}

func (rendererLifecycleStore) GetServerConfig(context.Context, string) (*storage.ServerConfig, error) {
	return nil, os.ErrNotExist
}

func TestDiscoverInterruptedFirstProvision(t *testing.T) {
	const serverID, moduleID = "interrupt-discovery-server", "interrupt-discovery-module"
	for _, tc := range []struct {
		name, phase      string
		hasDocker, lease bool
		want             worldview.ModuleLifecycle
	}{
		{"seeded row awaiting an absent first container", storage.BlueMapWebappAwaitingContainer, false, false, worldview.ModuleFailed},
		{"seeded row awaiting a start with an idle created container", storage.BlueMapWebappAwaitingStart, true, false, worldview.ModuleStopped},
		{"seeded row with an active first start", storage.BlueMapWebappAwaitingStart, true, true, worldview.ModulePending},
		{"legacy created container", "", true, false, worldview.ModulePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					if tc.hasDocker {
						_, _ = w.Write([]byte(`[{"Id":"fixture-renderer","State":"created"}]`))
					} else {
						_, _ = w.Write([]byte(`[]`))
					}
				case tc.hasDocker && strings.HasSuffix(r.URL.Path, "/containers/fixture-renderer/json"):
					_, _ = w.Write([]byte(`{"Id":"fixture-renderer","State":{"Status":"created"},"Config":{}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			log := logger.New()
			cli, err := docker.NewClient("tcp://"+strings.TrimPrefix(daemon.URL, "http://"), log)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cli.Close() }()
			if tc.lease {
				lease, err := docker.TryBeginServerTransition(serverID)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			fixture := rendererLifecycleStore{
				server: &storage.Server{ID: serverID, DataPath: t.TempDir()},
				module: &storage.Module{ID: moduleID, ServerID: serverID, TemplateID: worldview.BuiltinBlueMapTemplateID,
					Status: storage.ModuleStatusCreating, ManagedBlueMapWebapp: tc.phase},
			}
			discovery := New(fixture, docker.NewClientPool(nil, cli, log), nodestorage.NewResolver(nil), "fixture-net", nil)
			facts, err := discovery.FindRenderer(context.Background(), "default", serverID)
			if err != nil || facts == nil || facts.Lifecycle != tc.want {
				t.Fatalf("discovery lifecycle = %v, %v, want %s", facts, err, tc.want)
			}
		})
	}
}

func fixtureAccessor(t *testing.T, dataRoot string) configAccessor {
	t.Helper()
	accessor, err := nodestorage.NewLocal(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accessor.Close() })
	return accessor
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadAcceptDownloadFixture(t *testing.T) {
	dir := t.TempDir() // stands for one server data root
	accessor := fixtureAccessor(t, dir)
	if readAcceptDownload(accessor) {
		t.Fatal("missing core.conf must not imply consent")
	}
	core := filepath.Join(dir, "modules", "bluemap", "config", "core.conf")
	writeFixture(t, core, "# accept-download: false\naccept-download: true\n")
	if !readAcceptDownload(accessor) {
		t.Fatal("explicit accept-download: true must be observed")
	}
	writeFixture(t, core, "accept-download: false\n")
	if readAcceptDownload(accessor) {
		t.Fatal("accept-download: false must not imply consent")
	}
}

func TestReadMapConfigNonDefaultLevelFixture(t *testing.T) {
	dir := t.TempDir()
	// A non-default host level folder is mounted at /app/world, so the map
	// config is valid without guessing the folder name "world".
	writeFixture(t, filepath.Join(dir, "modules", "bluemap", "config", "maps", "actual_world.conf"), `
id: "actual_world"
name: "Actual World"
world: "/app/world"
dimension: "minecraft:overworld"
`)
	accessor := fixtureAccessor(t, dir)
	id, ok := readMapConfig(accessor)
	if !ok || id != "actual_world" {
		t.Fatalf("readMapConfig = %q/%v, want actual_world/true", id, ok)
	}

	wrongDir := t.TempDir()
	writeFixture(t, filepath.Join(wrongDir, "modules", "bluemap", "config", "maps", "other.conf"), "id: other\nworld: /app/not-the-world\n")
	if _, ok := readMapConfig(fixtureAccessor(t, wrongDir)); ok {
		t.Fatal("a map pointing at a different folder must not match this server's world")
	}
}

func TestReadStockMapConfigUsesFilenameAndOverworld(t *testing.T) {
	dir := t.TempDir()
	mapsDir := filepath.Join(dir, "modules", "bluemap", "config", "maps")
	writeFixture(t, filepath.Join(mapsDir, "end.conf"), "world: \"world\"\ndimension: \"minecraft:the_end\"\n")
	writeFixture(t, filepath.Join(mapsDir, "nether.conf"), "world: \"world\"\ndimension: \"minecraft:the_nether\"\n")
	writeFixture(t, filepath.Join(mapsDir, "overworld.conf"), "world: \"world\"\ndimension: \"minecraft:overworld\"\n")
	id, ok := readMapConfig(fixtureAccessor(t, dir))
	if !ok || id != "overworld" {
		t.Fatalf("stock standalone configs resolved to map %q, present = %v; want overworld", id, ok)
	}
}

func TestIsAppWorldFixture(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"/app/world", true}, {`"/app/world"`, true}, {"world", true}, {"./world", true},
		{"/app/other", false}, {"/world", false}, {"", false}, {"../world", false},
	} {
		if got := isAppWorld(tc.value); got != tc.want {
			t.Errorf("isAppWorld(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestTilesExistFixture(t *testing.T) {
	dir := t.TempDir()
	accessor := fixtureAccessor(t, dir)
	if tilesExist(accessor, "overworld") {
		t.Fatal("an empty map web dir must not claim rendered tiles")
	}
	tilesDir := filepath.Join(dir, "modules", "bluemap", "web", "maps", "overworld", "tiles", "3", "x0")
	writeFixture(t, filepath.Join(tilesDir, "z0.png"), "")
	if tilesExist(accessor, "overworld") {
		t.Fatal("a tile directory or empty placeholder must not qualify")
	}
	writeFixture(t, filepath.Join(tilesDir, "z0.png"), "fixture-tile")
	if !tilesExist(accessor, "overworld") {
		t.Fatal("a present tile must be observed as rendered")
	}
}

// A target appearing between staging and promotion is preserved. The stager
// re-checks at commit and refuses instead of blindly Rename-replacing it.
func TestManagedConfigNoClobberOnConcurrentTargetFixture(t *testing.T) {
	dataRoot := t.TempDir()
	server := &storage.Server{ID: "srv", DataPath: dataRoot}
	facts := ManagedWorldFacts{Level: "actual_world", Dimensions: []ManagedDimension{
		{MapID: "actual_world", Dimension: "minecraft:overworld"},
	}}
	resolver := nodestorage.NewResolver(nil)
	stager, err := StageManagedConfig(context.Background(), resolver, nodestorage.LocalNode(), server, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stager.Close() }()

	target := filepath.Join(dataRoot, "modules", "bluemap", "config", "core.conf")
	writeFixture(t, target, "operator: created while staged")
	ManagedConfigPreCommitHook = func() {
		// The target already exists here; commit must not replace it.
	}
	defer func() { ManagedConfigPreCommitHook = nil }()

	err = stager.Commit()
	if !errors.Is(err, ErrManagedConfigExists) {
		t.Fatalf("commit should refuse to clobber concurrent target, got %v", err)
	}
	raw, readErr := os.ReadFile(target)
	if readErr != nil || string(raw) != "operator: created while staged" {
		t.Fatalf("operator config was clobbered: %q %v", raw, readErr)
	}
}

// The renderer URL comes from the inspected owned-network IP, not a Docker
// DNS alias (which host-network/native deployments cannot resolve).
func TestRendererBaseURLUsesInspectedIPFixture(t *testing.T) {
	cases := []struct{ ip, want string }{
		{"172.20.0.5", "http://172.20.0.5:8100"},
		{"fd00::5", "http://[fd00::5]:8100"},
		{"", ""},
		{"not-an-ip", ""},
	}
	for _, tc := range cases {
		if got := rendererBaseURL(&docker.ModuleRuntimeIdentity{RendererIP: tc.ip}); got != tc.want {
			t.Errorf("rendererBaseURL(%q) = %q, want %q", tc.ip, got, tc.want)
		}
	}
}

// The daemon-host bind source differs from the controller-visible DataPath in
// containerized deployments. Both sides are compared in host coordinates via
// the hostmount mapping; equal-fold fallback is not used on Linux.
func TestWorldMountUsesDaemonHostCoordinatesFixture(t *testing.T) {
	mapping := hostmount.Mapping{
		ContainerDir: "/app/data", HostDir: "/srv/host/carbon-data",
		Translated: true, Origin: "fixture",
	}
	hostmount.Configure(mapping)
	defer hostmount.Configure(hostmount.Mapping{}) // restore global state

	controllerData := "/app/data/servers/srv-a"
	hostLevel := "/srv/host/carbon-data/servers/srv-a/actual_world"
	expected := hostmount.Translate(filepath.Join(controllerData, "actual_world"))
	if expected != hostLevel {
		t.Fatalf("expected host source = %q, want %q", expected, hostLevel)
	}
	identity := &docker.ModuleRuntimeIdentity{
		ContainerPorts: []int{8100},
		Mounts: []docker.ModuleRuntimeMount{
			{Type: "bind", Source: hostLevel, Target: "/app/world", ReadOnly: true},
		},
	}
	if !mountMatches(identity, expected) {
		t.Fatal("translated daemon-host source must match the observed bind")
	}
	for _, wrong := range []string{
		filepath.Join(controllerData, "actual_world"), // controller path, not host path
		"/srv/host/carbon-data/servers/srv-b/actual_world",
		"/srv/HOST/carbon-data/servers/srv-a/actual_world",
	} {
		identity.Mounts[0].Source = wrong
		if runtime.GOOS != "windows" && mountMatches(identity, expected) {
			t.Fatalf("wrong host path %q must be refused", wrong)
		}
	}
}

// Exact shipped legacy tag is adoptable with full provenance; a lookalike is
// not. Adoption never reconfigures or mutates the existing module.
func TestLegacyBlueMapAdoptionProvenanceFixture(t *testing.T) {
	base := func() *docker.ModuleRuntimeIdentity {
		return &docker.ModuleRuntimeIdentity{
			ModuleID: "mod-blue-1", ServerID: "srv-blue", NodeID: "default",
			TemplateID: "builtin-bluemap", Image: bluemapLegacyImageTag,
			State: "running", OnOwnedNetwork: true, RendererIP: "172.20.0.5",
			ContainerPorts: []int{8100},
			Mounts:         []docker.ModuleRuntimeMount{{Type: "bind", Source: `/srv/data/srv-blue/actual_world`, Target: "/app/world", ReadOnly: true}},
		}
	}
	module := &storage.Module{ID: "mod-blue-1", ServerID: "srv-blue", NodeID: "default", TemplateID: "builtin-bluemap"}
	if !identityMatchesRuntime(module, "srv-blue", "default", base()) {
		t.Fatal("exact shipped legacy :latest image must be adoptable")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*docker.ModuleRuntimeIdentity)
	}{
		{"custom lookalike", func(i *docker.ModuleRuntimeIdentity) { i.Image = "evil/bluemap:latest" }},
		{"wrong module identity", func(i *docker.ModuleRuntimeIdentity) { i.ModuleID = "mod-other" }},
		{"privileged", func(i *docker.ModuleRuntimeIdentity) { i.Privileged = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := base()
			tc.mutate(i)
			if identityMatchesRuntime(module, "srv-blue", "default", i) {
				t.Fatalf("%s must be refused", tc.name)
			}
		})
	}

	full := &worldview.InstalledRenderer{
		LegacyTag: true, IdentityVerified: true, NetworkVerified: true, MountVerified: true,
		ReadOnlyWorldMount: true, ModuleID: "mod-blue-1", MapID: "actual_world",
		WorldName: "actual_world", WorldMatchesServer: true, AcceptDownload: true,
		Rendered: true, Lifecycle: worldview.ModuleRunning,
	}
	if !legacyProvenanceOK(full, "mod-blue-1") {
		t.Fatal("full provenance must allow legacy adoption")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*worldview.InstalledRenderer)
	}{
		{"wrong network", func(f *worldview.InstalledRenderer) { f.NetworkVerified = false }},
		{"writable world", func(f *worldview.InstalledRenderer) { f.ReadOnlyWorldMount = false }},
		{"wrong module", func(f *worldview.InstalledRenderer) { f.ModuleID = "other" }},
		{"no scoped map", func(f *worldview.InstalledRenderer) { f.MapID = "" }},
		{"world mismatch", func(f *worldview.InstalledRenderer) { f.WorldMatchesServer = false }},
		{"no consent", func(f *worldview.InstalledRenderer) { f.AcceptDownload = false }},
	} {
		t.Run("provenance/"+tc.name, func(t *testing.T) {
			f := *full
			tc.mutate(&f)
			if legacyProvenanceOK(&f, "mod-blue-1") {
				t.Fatalf("legacy adoption must be refused for %s", tc.name)
			}
		})
	}
}

// Managed config is staged, committed atomically, idempotent on retry and
// rolled back completely on failure. Pre-existing operator config is preserved.
func TestManagedConfigStagingLifecycleFixture(t *testing.T) {
	dataRoot := t.TempDir()
	server := &storage.Server{ID: "srv", DataPath: dataRoot}
	facts := ManagedWorldFacts{Level: "actual_world", Dimensions: []ManagedDimension{
		{MapID: "actual_world", Dimension: "minecraft:overworld"},
	}}
	resolver := nodestorage.NewResolver(nil)

	stager, err := StageManagedConfig(context.Background(), resolver, nodestorage.LocalNode(), server, facts)
	if err != nil {
		t.Fatal(err)
	}
	if err := stager.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	accessor := fixtureAccessor(t, dataRoot)
	core, err := accessor.ReadFile("modules/bluemap/config/core.conf")
	if err != nil || !strings.Contains(string(core), "accept-download: true") {
		t.Fatalf("core.conf missing/not consented: %q %v", core, err)
	}
	if _, err := accessor.ReadFile("modules/bluemap/config/maps/actual_world.conf"); err != nil {
		t.Fatalf("map config missing: %v", err)
	}
	_ = stager.Close()

	// Identical retry is a no-op (no ErrManagedConfigExists).
	retry, err := StageManagedConfig(context.Background(), resolver, nodestorage.LocalNode(), server, facts)
	if err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if err := retry.Commit(); err != nil {
		t.Fatalf("retry commit: %v", err)
	}
	_ = retry.Close()

	// A non-managed pre-existing file at a target path is preserved; staging
	// refuses to overwrite it (an unrelated extra map file is left alone).
	writeFixture(t, filepath.Join(dataRoot, "modules", "bluemap", "config", "core.conf"), "operator: custom consent")
	_, err = StageManagedConfig(context.Background(), resolver, nodestorage.LocalNode(), server, facts)
	if !errors.Is(err, ErrManagedConfigExists) {
		t.Fatalf("operator config must be preserved, got %v", err)
	}
}

// Runtime identity and mount gates reject a wrong module, server, node,
// template, image, privilege, network, mount source, RW mode or web port.
func TestRuntimeGatesFixture(t *testing.T) {
	base := func() *docker.ModuleRuntimeIdentity {
		return &docker.ModuleRuntimeIdentity{
			ModuleID: "mod-blue-1", ServerID: "srv-blue", NodeID: "default",
			TemplateID: "builtin-bluemap", Image: bluemapImageTag, State: "running",
			OnOwnedNetwork: true,
			ContainerPorts: []int{8100},
			Mounts:         []docker.ModuleRuntimeMount{{Type: "bind", Source: `/srv/data/srv-blue/actual_world`, Target: "/app/world", ReadOnly: true}},
		}
	}
	module := &storage.Module{ID: "mod-blue-1", ServerID: "srv-blue", NodeID: "default", TemplateID: "builtin-bluemap"}
	expected := `/srv/data/srv-blue/actual_world`

	if !identityMatchesRuntime(module, "srv-blue", "default", base()) {
		t.Fatal("exact runtime identity must pass")
	}
	seeded := &storage.Module{ID: module.ID, ServerID: module.ServerID, NodeID: module.NodeID, TemplateID: module.TemplateID,
		ManagedBlueMapWebapp: storage.BlueMapWebappReady}
	module.Metadata = map[string]string{"bluemap_managed": "true", "bluemap_webapp": "v5.29-jit"}
	pinned := base()
	pinned.Image = "ghcr.io/bluemap-minecraft/bluemap@sha256:bb49bfdef996c6fd9cf68c8c6a2b79189e6711fa90ae4d43cf22d81a6811301e"
	if !identityMatchesRuntime(seeded, "srv-blue", "default", pinned) ||
		identityMatchesRuntime(seeded, "srv-blue", "default", base()) ||
		identityMatchesRuntime(module, "srv-blue", "default", pinned) {
		t.Fatal("the immutable image is required for seeded installs and cannot substitute for the legacy image")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*docker.ModuleRuntimeIdentity)
	}{
		{"other module", func(i *docker.ModuleRuntimeIdentity) { i.ModuleID = "mod-other" }},
		{"other server", func(i *docker.ModuleRuntimeIdentity) { i.ServerID = "srv-other" }},
		{"other node", func(i *docker.ModuleRuntimeIdentity) { i.NodeID = "node-other" }},
		{"other template", func(i *docker.ModuleRuntimeIdentity) { i.TemplateID = "builtin-geyser" }},
		// New installs pin v5.29, but the exact official legacy :latest image
		// is accepted for read-only ADOPTION with full provenance.
		{"custom lookalike image", func(i *docker.ModuleRuntimeIdentity) { i.Image = "myorg/bluemap:latest" }},
		{"different official tag", func(i *docker.ModuleRuntimeIdentity) { i.Image = "ghcr.io/bluemap-minecraft/bluemap:v5.20" }},
		{"privileged", func(i *docker.ModuleRuntimeIdentity) { i.Privileged = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := base()
			tc.mutate(i)
			if identityMatchesRuntime(module, "srv-blue", "default", i) {
				t.Fatalf("%s must fail the identity gate", tc.name)
			}
		})
	}

	if !mountMatches(base(), expected) {
		t.Fatal("correct read-only mount of the actual level must pass")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*docker.ModuleRuntimeIdentity)
		source string
	}{
		{"wrong source", func(i *docker.ModuleRuntimeIdentity) {}, `/srv/data/srv-blue/world`},
		{"rw world mount", func(i *docker.ModuleRuntimeIdentity) { i.Mounts[0].ReadOnly = false }, expected},
		{"wrong target", func(i *docker.ModuleRuntimeIdentity) { i.Mounts[0].Target = "/app/other" }, expected},
		{"no web port", func(i *docker.ModuleRuntimeIdentity) { i.ContainerPorts = nil }, expected},
		{"off network", func(i *docker.ModuleRuntimeIdentity) { i.OnOwnedNetwork = false }, expected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := base()
			tc.mutate(i)
			if tc.name == "off network" {
				// Network is a separate gate checked by FindRenderer before any
				// HTTP; the mount gate alone does not imply a renderer path.
				if i.OnOwnedNetwork || !mountMatches(i, tc.source) {
					t.Fatal("off-network fixture must keep a valid mount but a failed network gate")
				}
				return
			}
			if mountMatches(i, tc.source) {
				t.Fatalf("%s must fail the mount gate", tc.name)
			}
		})
	}
}

// The confined accessor refuses arbitrary/temporary paths and traversal, so
// discovery can only read inside the authorized server data root.
func TestDiscoveryReadsRefuseTemporaryPathAndTraversalFixture(t *testing.T) {
	dir := t.TempDir()
	accessor := fixtureAccessor(t, dir)
	outside := filepath.Join(t.TempDir(), "secret.conf")
	writeFixture(t, outside, "accept-download: true")

	for _, p := range []string{outside, "../../secret.conf", "/etc/passwd", "modules/../../secret.conf"} {
		if _, err := accessor.ReadFile(p); err == nil {
			t.Errorf("ReadFile(%q) unexpectedly succeeded; path must be refused", p)
		}
	}
	if _, ok := readMapConfig(accessor); ok {
		t.Fatal("no map config exists in the confined root")
	}
	if !plainComponent("actual_world") || plainComponent("../tmp") || plainComponent("a/b") {
		t.Fatal("map id validation must reject path components")
	}
}

// The managed tile stream must fall back to polling after any effective CLI
// override. The installer marker and image alone describe too little.
func TestManagedMapEventsRequireTheObservedStandaloneCLI(t *testing.T) {
	module := &storage.Module{ID: "fixture-module", Name: "Fixture BlueMap"}
	server := &storage.Server{ID: "fixture-server", Name: "Fixture server"}
	defaultRuntime := func() *docker.ModuleRuntimeIdentity {
		return &docker.ModuleRuntimeIdentity{
			WorkingDir: "/app",
			Entrypoint: []string{"java", "-jar", "cli.jar"},
			Command:    []string{"-r", "-u", "-w"},
			Environment: append(slices.Clone(managedCLIEnvironment),
				"CARBONPANEL_SERVER_ID=fixture-server",
				"CARBONPANEL_SERVER_NAME=Fixture server",
				"CARBONPANEL_SERVER_HOST=carbon-panel-server-fixture-server",
				"CARBONPANEL_SERVER_PORT=25565",
				"CARBONPANEL_MODULE_ID=fixture-module",
				"CARBONPANEL_MODULE_NAME=Fixture BlueMap"),
			ReadOnlyRoot: true,
			Mounts: []docker.ModuleRuntimeMount{
				{Type: "bind", Target: "/app/world"}, {Type: "bind", Target: "/app/web"},
				{Type: "tmpfs", Target: "/tmp"},
			},
		}
	}
	if !managedStandaloneCLI(defaultRuntime(), module, server) {
		t.Fatal("expected the pinned default CLI to qualify")
	}
	for _, tc := range []struct {
		name   string
		change func(*docker.ModuleRuntimeIdentity)
	}{
		{"command", func(r *docker.ModuleRuntimeIdentity) { r.Command = []string{"-w"} }},
		{"entrypoint", func(r *docker.ModuleRuntimeIdentity) { r.Entrypoint = []string{"other"} }},
		{"working directory", func(r *docker.ModuleRuntimeIdentity) { r.WorkingDir = "/custom" }},
		{"custom locale", func(r *docker.ModuleRuntimeIdentity) { r.Environment[2] = "LANG=fr_FR.UTF-8" }},
		{"additional timezone", func(r *docker.ModuleRuntimeIdentity) { r.Environment = append(r.Environment, "TZ=UTC") }},
		{"writable root", func(r *docker.ModuleRuntimeIdentity) { r.ReadOnlyRoot = false }},
		{"additional mount", func(r *docker.ModuleRuntimeIdentity) {
			r.Mounts = append(r.Mounts, docker.ModuleRuntimeMount{Type: "bind", Target: "/app/notes"})
		}},
		{"jar bind", func(r *docker.ModuleRuntimeIdentity) {
			r.Mounts = append(r.Mounts, docker.ModuleRuntimeMount{Target: "/app/cli.jar"})
		}},
		{"directory bind", func(r *docker.ModuleRuntimeIdentity) {
			r.Mounts = append(r.Mounts, docker.ModuleRuntimeMount{Target: "/app"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := defaultRuntime()
			tc.change(runtime)
			if managedStandaloneCLI(runtime, module, server) {
				t.Fatal("customized CLI qualified for tile streaming")
			}
		})
	}
}

func TestManagedMapEventsRecognizeTheLaunchedBlueMapEnvironment(t *testing.T) {
	const containerID = "fixture-managed-bluemap"
	for _, tc := range []struct {
		name, token, overrides string
		qualifies              bool
	}{
		{name: "stock module", overrides: "{}", qualifies: true},
		{name: "stock module with API token", token: "synthetic-fixture-token", overrides: "{}", qualifies: true},
		{name: "custom locale", overrides: `{"LANG":"fr_FR.UTF-8"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type createRequest struct {
				container.Config
				HostConfig *container.HostConfig
			}
			var launched atomic.Pointer[createRequest]
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
				case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
					_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					entries := []container.Summary{}
					if launched.Load() != nil {
						entries = append(entries, container.Summary{ID: containerID, State: "created"})
					}
					_ = json.NewEncoder(w).Encode(entries)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
					var req createRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.HostConfig == nil {
						t.Error("invalid Docker create request")
						http.Error(w, "invalid create request", http.StatusBadRequest)
						return
					}
					launched.Store(&req)
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{"Id": containerID})
				case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/json"):
					req := launched.Load()
					if req == nil {
						http.NotFound(w, r)
						return
					}
					inspectConfig := req.Config
					// Docker fills in the pinned image's defaults and merges
					// the launcher environment by key before inspection.
					inspectConfig.WorkingDir = "/app"
					inspectConfig.Entrypoint = []string{"java", "-jar", "cli.jar"}
					inspectConfig.Env = slices.Clone(managedCLIEnvironment)
					for _, entry := range req.Env {
						key, _, _ := strings.Cut(entry, "=")
						inspectConfig.Env = slices.DeleteFunc(inspectConfig.Env, func(old string) bool {
							return strings.HasPrefix(old, key+"=")
						})
						inspectConfig.Env = append(inspectConfig.Env, entry)
					}
					mounts := make([]container.MountPoint, 0, len(req.HostConfig.Mounts))
					for _, mount := range req.HostConfig.Mounts {
						mounts = append(mounts, container.MountPoint{
							Type: mount.Type, Source: mount.Source, Destination: mount.Target, RW: !mount.ReadOnly,
						})
					}
					_ = json.NewEncoder(w).Encode(container.InspectResponse{
						ID: containerID, Config: &inspectConfig, HostConfig: req.HostConfig, Mounts: mounts,
						State: &container.State{Status: "created"},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(daemon.Close)
			cli, err := docker.NewClient("tcp://"+strings.TrimPrefix(daemon.URL, "http://"), logger.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			server := &storage.Server{ID: "fixture-server", Name: "Fixture server", DataPath: t.TempDir()}
			volumes, err := ManagedVolumes(server, "world")
			if err != nil {
				t.Fatal(err)
			}
			module := &storage.Module{
				ID: "fixture-module", Name: "Fixture BlueMap", ServerID: server.ID,
				TemplateID: worldview.BuiltinBlueMapTemplateID, ManagedBlueMapWebapp: storage.BlueMapWebappReady,
				CmdOverride: "-r -u -w", EnvOverrides: tc.overrides, VolumeOverrides: volumes, TokenPlaintext: tc.token,
			}
			template := &storage.ModuleTemplate{DockerImage: bluemapsetup.ManagedWebappImage}
			id, err := cli.CreateModuleContainer(t.Context(), module, template, server, nil, nil)
			if err != nil {
				t.Fatalf("create managed BlueMap module: %v", err)
			}
			identity, err := cli.InspectModuleRuntime(t.Context(), module.ID, id, "carbon-panel-network")
			if err != nil {
				t.Fatalf("inspect managed BlueMap module: %v", err)
			}
			if got := managedStandaloneCLI(identity, module, server); got != tc.qualifies {
				t.Fatalf("effective launch eligible for streaming = %t, want %t", got, tc.qualifies)
			}
		})
	}
}
