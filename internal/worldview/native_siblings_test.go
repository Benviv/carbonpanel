// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/worldlib"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func writeSiblingWorld(t *testing.T, root, name string, withRegion bool) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	nbt, err := worldlib.WriteFreshLevelData(map[string]string{"level-name": name}, "3953")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "level.dat"), nbt, 0o644); err != nil {
		t.Fatal(err)
	}
	if withRegion {
		if err := os.Mkdir(filepath.Join(dir, "region"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func nativeSiblingsService(t *testing.T, level string) (*Service, *storage.Server, string) {
	t.Helper()
	f := &nativeScopeFixture{fakeStore: newFakeStore()}
	root := t.TempDir()
	server := &storage.Server{ID: "sibling-server", Name: "Paper world", NodeID: "default", DataPath: root}
	f.addServer(server.ID, server.NodeID)
	f.servers[server.ID].Name = server.Name
	f.servers[server.ID].DataPath = root
	f.setLevelName(server.ID, level)
	service := NewService(ServiceDeps{
		Store:      f,
		Authorizer: &fakeEnforcer{allow: func([]string, string, string, string) (bool, error) { return true, nil }},
		Native:     NewNativeMap(f, nodestorage.NewResolver(nil)),
	})
	return service, f.servers[server.ID], root
}

func TestNativeInventoryDiscoversSiblingWorlds(t *testing.T) {
	service, server, root := nativeSiblingsService(t, "world")
	writeSiblingWorld(t, root, "world", true)
	writeSiblingWorld(t, root, "world_nether", true)
	writeSiblingWorld(t, root, "world_the_end", true)
	// A directory with level.dat but no region/ is not a readable world.
	writeSiblingWorld(t, root, "world_backup", false)
	// A plain directory without level.dat is not a world.
	if err := os.Mkdir(filepath.Join(root, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := svcCtx("sibling-viewer", "user")
	list, err := service.ListWorldViewTargets(ctx, connect.NewRequest(&v1.ListWorldViewTargetsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var levels []string
	for _, target := range list.Msg.GetTargets() {
		if target.GetServerId() != server.ID ||
			target.GetWorldRef().GetKind() != v1.WorldRef_KIND_SERVER_LOCAL ||
			target.GetWorldRef().GetServerId() != server.ID {
			t.Fatalf("sibling target lost its server-local reference: %+v", target)
		}
		levels = append(levels, target.GetWorldRef().GetLevelName())
		if target.GetRendererState() != v1.RendererState_RENDERER_STATE_NATIVE_AVAILABLE {
			t.Fatalf("discoverable world was not readable: %+v", target)
		}
		if name := target.GetWorldRef().GetLevelName(); name != "world" {
			if want := "Paper world (" + name + ")"; target.GetName() != want {
				t.Fatalf("sibling name = %q, want %q", target.GetName(), want)
			}
		}
	}
	if want := []string{"world", "world_nether", "world_the_end"}; !slices.Equal(levels, want) {
		t.Fatalf("discovered worlds = %v, want %v", levels, want)
	}
}

func TestNativeSiblingRefsResolveAndRefuseUnsafeNames(t *testing.T) {
	service, server, root := nativeSiblingsService(t, "world")
	writeSiblingWorld(t, root, "world", true)
	writeSiblingWorld(t, root, "world_nether", true)
	writeSiblingWorld(t, root, "world_backup", false)

	ctx := svcCtx("sibling-viewer", "user")
	siblingRef := &v1.WorldRef{
		Kind: v1.WorldRef_KIND_SERVER_LOCAL, ServerId: server.ID, LevelName: "world_nether",
	}
	status, err := service.GetWorldViewStatus(ctx, connect.NewRequest(&v1.GetWorldViewStatusRequest{
		ServerId: server.ID, WorldRef: siblingRef,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := status.Msg.GetTarget(); got.GetRendererState() != v1.RendererState_RENDERER_STATE_NATIVE_AVAILABLE ||
		got.GetWorldRef().GetLevelName() != "world_nether" {
		t.Fatalf("sibling status did not resolve the sibling save: %+v", got)
	}
	session, err := service.GetWorldViewSession(ctx, connect.NewRequest(&v1.GetWorldViewSessionRequest{
		ServerId: server.ID, WorldRef: siblingRef,
	}))
	if err != nil || session.Msg.GetProxyPath() == "" {
		t.Fatalf("sibling world got no native session: %+v (%v)", session, err)
	}
	scope, err := service.deps.Native.inspect(ctx, server, siblingRef, nil)
	if err != nil || !scope.sibling {
		t.Fatalf("sibling scope did not survive inspection: %+v (%v)", scope, err)
	}
	recorder := httptest.NewRecorder()
	service.deps.Native.serveAsset(recorder, httptest.NewRequest(http.MethodGet, ProxyPrefix+"key/"+nativeManifestPath, nil),
		server, scope, nativeManifestPath, &Resolver{})
	if recorder.Code != http.StatusOK {
		t.Fatalf("sibling manifest was not served through the proxy check: %d %s", recorder.Code, recorder.Body)
	}

	native := service.deps.Native
	for _, tc := range []struct {
		name  string
		level string
		want  error
	}{
		{"traversal", "../../outside", errNativeWorldMismatch},
		{"absolute", "/etc", errNativeWorldMismatch},
		{"level without region", "world_backup", errNativeSourceAbsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := &v1.WorldRef{Kind: v1.WorldRef_KIND_SERVER_LOCAL, ServerId: server.ID, LevelName: tc.level}
			if _, err := native.inspect(ctx, server, ref, nil); !errors.Is(err, tc.want) {
				t.Fatalf("inspect(%q) error = %v, want %v", tc.level, err, tc.want)
			}
		})
	}
}

func TestNativeInventoryKeepsSiblingsWhenPrimaryIsMissing(t *testing.T) {
	service, server, root := nativeSiblingsService(t, "world")
	writeSiblingWorld(t, root, "world_nether", true)
	writeSiblingWorld(t, root, "world_the_end", true)

	ctx := svcCtx("sibling-viewer", "user")
	list, err := service.ListWorldViewTargets(ctx, connect.NewRequest(&v1.ListWorldViewTargetsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	targets := list.Msg.GetTargets()
	if len(targets) != 3 {
		t.Fatalf("missing primary world hid siblings: %+v", targets)
	}
	if primary := targets[0]; primary.GetWorldRef().GetLevelName() != "world" ||
		primary.GetRendererState() == v1.RendererState_RENDERER_STATE_NATIVE_AVAILABLE {
		t.Fatalf("missing primary was advertised as readable: %+v", primary)
	}
	for _, target := range targets[1:] {
		if target.GetRendererState() != v1.RendererState_RENDERER_STATE_NATIVE_AVAILABLE {
			t.Fatalf("readable sibling was hidden by the missing primary: %+v", target)
		}
	}

	siblingRef := &v1.WorldRef{
		Kind: v1.WorldRef_KIND_SERVER_LOCAL, ServerId: server.ID, LevelName: "world_nether",
	}
	status, err := service.GetWorldViewStatus(ctx, connect.NewRequest(&v1.GetWorldViewStatusRequest{
		ServerId: server.ID, WorldRef: siblingRef,
	}))
	if err != nil || status.Msg.GetTarget().GetRendererState() != v1.RendererState_RENDERER_STATE_NATIVE_AVAILABLE {
		t.Fatalf("sibling stayed unreadable without a primary save: %+v (%v)", status, err)
	}
}

func TestNativeSiblingSessionRejectsPrimaryLevelChange(t *testing.T) {
	service, server, root := nativeSiblingsService(t, "world")
	writeSiblingWorld(t, root, "world", true)
	writeSiblingWorld(t, root, "world_nether", true)

	ctx := context.Background()
	f := service.deps.Store.(*nativeScopeFixture)
	scope, err := resolveNativeScopeAtLevel(ctx, f, server, "world_nether")
	if err != nil || !scope.sibling || scope.level != "world_nether" {
		t.Fatalf("sibling scope = %+v (%v)", scope, err)
	}
	f.setLevelName(server.ID, "world_nether")
	// A session issued for a sibling cannot become valid as the newly
	// configured primary: its issued scope carries sibling=true.
	resolved, err := resolveNativeScopeAtLevel(ctx, f, server, "world_nether")
	if err != nil || resolved == scope {
		t.Fatalf("sibling session survived promotion to the primary level: %+v (%v)", resolved, err)
	}
}
