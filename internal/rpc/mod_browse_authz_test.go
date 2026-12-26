// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"connectrpc.com/connect"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

// modBrowseFixtureService records invocation so denial tests can prove the
// interceptor stopped the call before any application behavior ran.
type modBrowseFixtureService struct {
	searchCalls, versionsCalls, installCalls int
}

func (s *modBrowseFixtureService) SearchMods(_ context.Context, _ *connect.Request[v1.SearchModsRequest]) (*connect.Response[v1.SearchModsResponse], error) {
	s.searchCalls++
	return connect.NewResponse(&v1.SearchModsResponse{
		Results: []*v1.BrowseModResult{{Id: "mr-1", Slug: "sodium", Platform: "modrinth"}},
		Count:   1,
	}), nil
}

func (s *modBrowseFixtureService) GetModVersions(_ context.Context, _ *connect.Request[v1.GetModVersionsRequest]) (*connect.Response[v1.GetModVersionsResponse], error) {
	s.versionsCalls++
	return connect.NewResponse(&v1.GetModVersionsResponse{
		Versions: []*v1.ModVersion{{Id: "v1", FileName: "sodium.jar", DownloadUrl: "https://fixture/sodium.jar"}},
		Count:    1,
	}), nil
}

func (s *modBrowseFixtureService) InstallMods(_ context.Context, _ *connect.Request[v1.InstallModsRequest]) (*connect.Response[v1.InstallModsResponse], error) {
	s.installCalls++
	return connect.NewResponse(&v1.InstallModsResponse{Success: true, Installed: []string{"sodium.jar"}}), nil
}

// TestGeneratedModBrowseAuthorizationMatchesCompatibilityScope exercises the
// real authInterceptor with a generated client for all three migrated methods.
// It pins the OSS-337 scope: mods/read for browse and version lookup and
// mods/create for install against the server_id in the request, with "none"
// meaning the global object. A per-server grant works on its own server,
// remains denied on another server, and a global grant is unchanged.
func TestGeneratedModBrowseAuthorizationMatchesCompatibilityScope(t *testing.T) {
	type invocation struct {
		name   string
		action string
		call   func(carbonpanelv1connect.ModBrowseServiceClient, string) (any, error)
		verify func(*testing.T, any)
		calls  func(*modBrowseFixtureService) int
	}

	invocations := []invocation{
		{
			name:   "SearchMods",
			action: rbac.ActionRead,
			call: func(c carbonpanelv1connect.ModBrowseServiceClient, serverID string) (any, error) {
				return c.SearchMods(context.Background(), connect.NewRequest(&v1.SearchModsRequest{ServerId: serverID, Query: "sodium"}))
			},
			verify: func(t *testing.T, value any) {
				resp := value.(*connect.Response[v1.SearchModsResponse])
				if resp.Msg.Count != 1 || len(resp.Msg.Results) != 1 || resp.Msg.Results[0].Slug != "sodium" {
					t.Fatalf("unexpected SearchMods response: %v", resp.Msg)
				}
			},
			calls: func(s *modBrowseFixtureService) int { return s.searchCalls },
		},
		{
			name:   "GetModVersions",
			action: rbac.ActionRead,
			call: func(c carbonpanelv1connect.ModBrowseServiceClient, serverID string) (any, error) {
				return c.GetModVersions(context.Background(), connect.NewRequest(&v1.GetModVersionsRequest{ServerId: serverID, Project: "sodium"}))
			},
			verify: func(t *testing.T, value any) {
				resp := value.(*connect.Response[v1.GetModVersionsResponse])
				if resp.Msg.Count != 1 || len(resp.Msg.Versions) != 1 || resp.Msg.Versions[0].FileName != "sodium.jar" {
					t.Fatalf("unexpected GetModVersions response: %v", resp.Msg)
				}
			},
			calls: func(s *modBrowseFixtureService) int { return s.versionsCalls },
		},
		{
			name:   "InstallMods",
			action: rbac.ActionCreate,
			call: func(c carbonpanelv1connect.ModBrowseServiceClient, serverID string) (any, error) {
				return c.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
					ServerId: serverID,
					Items:    []*v1.InstallModEntry{{Name: "Sodium", FileName: "sodium.jar", DownloadUrl: "https://fixture/sodium.jar"}},
				}))
			},
			verify: func(t *testing.T, value any) {
				resp := value.(*connect.Response[v1.InstallModsResponse])
				if !resp.Msg.Success || len(resp.Msg.Installed) != 1 || resp.Msg.Installed[0] != "sodium.jar" {
					t.Fatalf("unexpected InstallMods response: %v", resp.Msg)
				}
			},
			calls: func(s *modBrowseFixtureService) int { return s.installCalls },
		},
	}

	for _, inv := range invocations {
		for _, fixture := range []struct {
			name                                                    string
			noAuth, anonymous, global, scoped, subuser, nilEnforcer bool
			serverID                                                string
			code                                                    connect.Code
		}{
			{name: "missing credentials", serverID: "srv-1", code: connect.CodeUnauthenticated},
			{name: "anonymous without permission", serverID: "srv-1", anonymous: true, code: connect.CodePermissionDenied},
			{name: "server-scoped grant reads its own server", serverID: "srv-1", anonymous: true, scoped: true},
			{name: "server-scoped grant denied on another server", serverID: "srv-2", anonymous: true, scoped: true, code: connect.CodePermissionDenied},
			{name: "subuser grant reads its own server", serverID: "srv-1", anonymous: true, subuser: true},
			{name: "subuser grant denied on another server", serverID: "srv-2", anonymous: true, subuser: true, code: connect.CodePermissionDenied},
			{name: "global grant", serverID: "srv-1", anonymous: true, global: true},
			{name: "global grant on none sentinel", serverID: "none", anonymous: true, global: true},
			// A per-server grant must not be widened by the global "none"
			// sentinel: "none" is its own object, so only a "*" policy matches.
			{name: "per-server grant denied on none sentinel", serverID: "none", anonymous: true, scoped: true, code: connect.CodePermissionDenied},
			{name: "explicit no-auth admin", serverID: "srv-1", noAuth: true},
			{name: "missing enforcer", serverID: "srv-1", noAuth: true, nilEnforcer: true, code: connect.CodePermissionDenied},
		} {
			t.Run(inv.name+"/"+fixture.name, func(t *testing.T) {
				store := newTestStore(t)
				enforcer, err := rbac.NewEnforcer(store.DB())
				if err != nil {
					t.Fatal(err)
				}
				if err = enforcer.SeedDefaultPolicies(false); err != nil {
					t.Fatal(err)
				}
				// Replace the anonymous role's defaults so read methods are not
				// accidentally authorized by the seeded mods/read grant.
				object := "*"
				perms := []rbac.Permission{}
				if fixture.global || fixture.scoped {
					if fixture.scoped {
						object = "srv-1"
					}
					perms = []rbac.Permission{{Resource: rbac.ResourceMods, Action: inv.action, ObjectID: object}}
				}
				if err = enforcer.SetPermissionsForRole("anonymous", perms); err != nil {
					t.Fatal(err)
				}
				if fixture.subuser {
					if err = store.CreateServer(context.Background(), &storage.Server{ID: "srv-1", Name: "srv-1", DataPath: t.TempDir()}); err != nil {
						t.Fatal(err)
					}
					if err = store.UpsertSubuser(context.Background(), "srv-1", "anonymous", []string{rbac.ResourceMods + "." + inv.action}); err != nil {
						t.Fatal(err)
					}
				}
				manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
					Local:           config.LocalConfig{Enabled: !fixture.noAuth},
					AnonymousAccess: fixture.anonymous,
					AllowNoAuth:     fixture.noAuth,
				})
				if err != nil {
					t.Fatal(err)
				}
				if fixture.nilEnforcer {
					enforcer = nil
				}
				srv := &Server{store: store, authManager: manager, enforcer: enforcer, log: logger.New()}
				fixtureService := &modBrowseFixtureService{}
				mux := http.NewServeMux()
				path, handler := carbonpanelv1connect.NewModBrowseServiceHandler(fixtureService, connect.WithInterceptors(srv.authInterceptor()))
				mux.Handle(path, handler)
				httpServer := httptest.NewServer(mux)
				defer httpServer.Close()
				client := carbonpanelv1connect.NewModBrowseServiceClient(httpServer.Client(), httpServer.URL)

				value, err := inv.call(client, fixture.serverID)
				if fixture.code != 0 {
					if connect.CodeOf(err) != fixture.code || inv.calls(fixtureService) != 0 {
						t.Fatalf("denial=%v calls=%d want code=%v", err, inv.calls(fixtureService), fixture.code)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected denial: %v", err)
				}
				inv.verify(t, value)
				if inv.calls(fixtureService) != 1 {
					t.Fatalf("service calls=%d want 1", inv.calls(fixtureService))
				}
			})
		}
	}
}
