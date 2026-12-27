// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

// packwizFixtureService records invocation so denial tests can prove the
// interceptor stopped the call before any pack operation ran.
type packwizFixtureService struct{ calls int }

func (s *packwizFixtureService) ListPacks(_ context.Context, _ *connect.Request[v1.ListPacksRequest]) (*connect.Response[v1.ListPacksResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.ListPacksResponse{Packs: []*v1.PackSummary{{Id: "p1"}}}), nil
}
func (s *packwizFixtureService) GetPack(_ context.Context, _ *connect.Request[v1.GetPackRequest]) (*connect.Response[v1.GetPackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.GetPackResponse{Pack: &v1.Pack{Id: "p1"}}), nil
}
func (s *packwizFixtureService) ClonePack(_ context.Context, _ *connect.Request[v1.ClonePackRequest]) (*connect.Response[v1.ClonePackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.ClonePackResponse{Pack: &v1.Pack{Id: "p2"}}), nil
}
func (s *packwizFixtureService) RefreshPack(_ context.Context, _ *connect.Request[v1.RefreshPackRequest]) (*connect.Response[v1.RefreshPackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.RefreshPackResponse{Success: true}), nil
}
func (s *packwizFixtureService) CheckUpdates(_ context.Context, _ *connect.Request[v1.CheckUpdatesRequest]) (*connect.Response[v1.CheckUpdatesResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.CheckUpdatesResponse{}), nil
}
func (s *packwizFixtureService) DeletePack(_ context.Context, _ *connect.Request[v1.DeletePackRequest]) (*connect.Response[v1.DeletePackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.DeletePackResponse{Success: true}), nil
}
func (s *packwizFixtureService) AddPackMod(_ context.Context, _ *connect.Request[v1.AddPackModRequest]) (*connect.Response[v1.AddPackModResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.AddPackModResponse{Success: true}), nil
}
func (s *packwizFixtureService) AddUrlMod(_ context.Context, _ *connect.Request[v1.AddUrlModRequest]) (*connect.Response[v1.AddUrlModResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.AddUrlModResponse{Mod: &v1.PackMod{Slug: "url-mod"}}), nil
}
func (s *packwizFixtureService) UpdatePackMod(_ context.Context, _ *connect.Request[v1.UpdatePackModRequest]) (*connect.Response[v1.UpdatePackModResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.UpdatePackModResponse{Success: true}), nil
}
func (s *packwizFixtureService) DeletePackMod(_ context.Context, _ *connect.Request[v1.DeletePackModRequest]) (*connect.Response[v1.DeletePackModResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.DeletePackModResponse{Success: true}), nil
}
func (s *packwizFixtureService) BatchPackMods(_ context.Context, _ *connect.Request[v1.BatchPackModsRequest]) (*connect.Response[v1.BatchPackModsResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.BatchPackModsResponse{Success: true, Count: 1}), nil
}
func (s *packwizFixtureService) CreatePack(_ context.Context, _ *connect.Request[v1.CreatePackRequest]) (*connect.Response[v1.CreatePackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.CreatePackResponse{Pack: &v1.Pack{Id: "p3"}}), nil
}
func (s *packwizFixtureService) UpdatePack(_ context.Context, _ *connect.Request[v1.UpdatePackRequest]) (*connect.Response[v1.UpdatePackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.UpdatePackResponse{Success: true}), nil
}
func (s *packwizFixtureService) SetDatapackFolder(_ context.Context, _ *connect.Request[v1.SetDatapackFolderRequest]) (*connect.Response[v1.SetDatapackFolderResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.SetDatapackFolderResponse{Success: true, Folder: "world/datapacks"}), nil
}
func (s *packwizFixtureService) SetMcVersion(_ context.Context, _ *connect.Request[v1.SetMcVersionRequest]) (*connect.Response[v1.SetMcVersionResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.SetMcVersionResponse{Stale: &v1.StaleReport{PackId: "p1"}}), nil
}
func (s *packwizFixtureService) MigratePack(_ context.Context, _ *connect.Request[v1.MigratePackRequest]) (*connect.Response[v1.MigratePackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.MigratePackResponse{Report: &v1.MigrationReport{PackId: "p1"}}), nil
}
func (s *packwizFixtureService) ApplyUpdates(_ context.Context, _ *connect.Request[v1.ApplyUpdatesRequest]) (*connect.Response[v1.ApplyUpdatesResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.ApplyUpdatesResponse{Success: true}), nil
}
func (s *packwizFixtureService) ListPackFiles(_ context.Context, _ *connect.Request[v1.ListPackFilesRequest]) (*connect.Response[v1.ListPackFilesResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.ListPackFilesResponse{}), nil
}
func (s *packwizFixtureService) SavePackFile(_ context.Context, _ *connect.Request[v1.SavePackFileRequest]) (*connect.Response[v1.SavePackFileResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.SavePackFileResponse{Success: true, Path: "config/a.toml"}), nil
}
func (s *packwizFixtureService) DeletePackFile(_ context.Context, _ *connect.Request[v1.DeletePackFileRequest]) (*connect.Response[v1.DeletePackFileResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.DeletePackFileResponse{Success: true}), nil
}
func (s *packwizFixtureService) SearchContent(_ context.Context, _ *connect.Request[v1.SearchContentRequest]) (*connect.Response[v1.SearchContentResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.SearchContentResponse{}), nil
}
func (s *packwizFixtureService) ListContentVersions(_ context.Context, _ *connect.Request[v1.ListContentVersionsRequest]) (*connect.Response[v1.ListContentVersionsResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.ListContentVersionsResponse{}), nil
}
func (s *packwizFixtureService) AddContent(_ context.Context, _ *connect.Request[v1.AddContentRequest]) (*connect.Response[v1.AddContentResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.AddContentResponse{Success: true, Slug: "dp1"}), nil
}
func (s *packwizFixtureService) AddContentUrl(_ context.Context, _ *connect.Request[v1.AddContentUrlRequest]) (*connect.Response[v1.AddContentUrlResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.AddContentUrlResponse{Item: &v1.PackMod{Slug: "dp1"}}), nil
}
func (s *packwizFixtureService) UpdateContent(_ context.Context, _ *connect.Request[v1.UpdateContentRequest]) (*connect.Response[v1.UpdateContentResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.UpdateContentResponse{Success: true}), nil
}
func (s *packwizFixtureService) DeleteContent(_ context.Context, _ *connect.Request[v1.DeleteContentRequest]) (*connect.Response[v1.DeleteContentResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.DeleteContentResponse{Success: true}), nil
}
func (s *packwizFixtureService) UploadContent(_ context.Context, _ *connect.Request[v1.UploadContentRequest]) (*connect.Response[v1.UploadContentResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.UploadContentResponse{Item: &v1.PackMod{Slug: "up1"}}), nil
}
func (s *packwizFixtureService) AddDatapack(_ context.Context, _ *connect.Request[v1.AddDatapackRequest]) (*connect.Response[v1.AddDatapackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.AddDatapackResponse{Success: true, FileName: "dp.zip"}), nil
}
func (s *packwizFixtureService) UploadDatapack(_ context.Context, _ *connect.Request[v1.PackwizServiceUploadDatapackRequest]) (*connect.Response[v1.PackwizServiceUploadDatapackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.PackwizServiceUploadDatapackResponse{Success: true, FileName: "dp.zip"}), nil
}
func (s *packwizFixtureService) DeployPack(_ context.Context, _ *connect.Request[v1.DeployPackRequest]) (*connect.Response[v1.DeployPackResponse], error) {
	s.calls++
	return connect.NewResponse(&v1.DeployPackResponse{Success: true, Mode: "sync"}), nil
}

// TestGeneratedPackwizAuthorizationMatchesCompatibilityScope exercises the real
// authInterceptor with a generated client for every migrated method. The legacy
// adapter checks modpacks/read for GET and modpacks/create otherwise, against
// the global "*" object; these cases prove the same scope and fail-closed
// behavior on every denial.
func TestGeneratedPackwizAuthorizationMatchesCompatibilityScope(t *testing.T) {
	type invocation struct {
		name   string
		action string
		call   func(carbonpanelv1connect.PackwizServiceClient) error
	}
	invocations := []invocation{
		{"ListPacks", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.ListPacks(context.Background(), connect.NewRequest(&v1.ListPacksRequest{})); return err }},
		{"GetPack", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.GetPack(context.Background(), connect.NewRequest(&v1.GetPackRequest{PackId: "p1"})); return err }},
		{"CheckUpdates", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.CheckUpdates(context.Background(), connect.NewRequest(&v1.CheckUpdatesRequest{PackId: "p1"})); return err }},
		{"ClonePack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.ClonePack(context.Background(), connect.NewRequest(&v1.ClonePackRequest{PackId: "p1"})); return err }},
		{"RefreshPack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.RefreshPack(context.Background(), connect.NewRequest(&v1.RefreshPackRequest{PackId: "p1"})); return err }},
		{"DeletePack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.DeletePack(context.Background(), connect.NewRequest(&v1.DeletePackRequest{PackId: "p1"})); return err }},
		{"AddPackMod", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.AddPackMod(context.Background(), connect.NewRequest(&v1.AddPackModRequest{PackId: "p1", Mod: &v1.PackMod{Slug: "m"}})); return err }},
		{"AddUrlMod", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.AddUrlMod(context.Background(), connect.NewRequest(&v1.AddUrlModRequest{PackId: "p1"})); return err }},
		{"UpdatePackMod", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.UpdatePackMod(context.Background(), connect.NewRequest(&v1.UpdatePackModRequest{PackId: "p1", Slug: "m"})); return err }},
		{"DeletePackMod", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.DeletePackMod(context.Background(), connect.NewRequest(&v1.DeletePackModRequest{PackId: "p1", Slug: "m"})); return err }},
		{"BatchPackMods", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.BatchPackMods(context.Background(), connect.NewRequest(&v1.BatchPackModsRequest{PackId: "p1", Action: "pin", Slugs: []string{"m"}})); return err }},
		{"CreatePack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.CreatePack(context.Background(), connect.NewRequest(&v1.CreatePackRequest{Pack: &v1.Pack{Name: "p3"}})); return err }},
		{"UpdatePack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.UpdatePack(context.Background(), connect.NewRequest(&v1.UpdatePackRequest{PackId: "p1", Pack: &v1.Pack{Name: "p1"}})); return err }},
		{"SetDatapackFolder", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.SetDatapackFolder(context.Background(), connect.NewRequest(&v1.SetDatapackFolderRequest{PackId: "p1", Folder: "datapacks"})); return err }},
		{"SetMcVersion", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.SetMcVersion(context.Background(), connect.NewRequest(&v1.SetMcVersionRequest{PackId: "p1", TargetMc: "1.21.1"})); return err }},
		{"MigratePack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.MigratePack(context.Background(), connect.NewRequest(&v1.MigratePackRequest{PackId: "p1", TargetMc: "1.21.1"})); return err }},
		{"ApplyUpdates", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.ApplyUpdates(context.Background(), connect.NewRequest(&v1.ApplyUpdatesRequest{PackId: "p1", ApplyAll: true})); return err }},
		{"ListPackFiles", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.ListPackFiles(context.Background(), connect.NewRequest(&v1.ListPackFilesRequest{PackId: "p1"})); return err }},
		{"SavePackFile", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.SavePackFile(context.Background(), connect.NewRequest(&v1.SavePackFileRequest{PackId: "p1", Path: "config/a.toml", Content: "x = 1"})); return err }},
		{"DeletePackFile", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.DeletePackFile(context.Background(), connect.NewRequest(&v1.DeletePackFileRequest{PackId: "p1", Path: "config/a.toml"})); return err }},
		{"SearchContent", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.SearchContent(context.Background(), connect.NewRequest(&v1.SearchContentRequest{PackId: "p1", Kind: "datapack"})); return err }},
		{"ListContentVersions", rbac.ActionRead, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.ListContentVersions(context.Background(), connect.NewRequest(&v1.ListContentVersionsRequest{PackId: "p1", ProjectId: "proj-1"})); return err }},
		{"AddContent", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.AddContent(context.Background(), connect.NewRequest(&v1.AddContentRequest{PackId: "p1", Item: &v1.PackMod{Kind: "datapack", Name: "DP"}})); return err }},
		{"AddContentUrl", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.AddContentUrl(context.Background(), connect.NewRequest(&v1.AddContentUrlRequest{PackId: "p1", Kind: "datapack", Name: "DP"})); return err }},
		{"UpdateContent", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.UpdateContent(context.Background(), connect.NewRequest(&v1.UpdateContentRequest{PackId: "p1", Kind: "datapack", Slug: "dp1"})); return err }},
		{"DeleteContent", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.DeleteContent(context.Background(), connect.NewRequest(&v1.DeleteContentRequest{PackId: "p1", Kind: "datapack", Slug: "dp1"})); return err }},
		{"UploadContent", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.UploadContent(context.Background(), connect.NewRequest(&v1.UploadContentRequest{PackId: "p1", Kind: "datapack", UploadSessionId: "s1"})); return err }},
		{"AddDatapack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.AddDatapack(context.Background(), connect.NewRequest(&v1.AddDatapackRequest{PackId: "p1", DatapackId: "dp1"})); return err }},
		{"UploadDatapack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.UploadDatapack(context.Background(), connect.NewRequest(&v1.PackwizServiceUploadDatapackRequest{PackId: "p1", UploadSessionId: "s1"})); return err }},
		{"DeployPack", rbac.ActionCreate, func(c carbonpanelv1connect.PackwizServiceClient) error { _, err := c.DeployPack(context.Background(), connect.NewRequest(&v1.DeployPackRequest{PackId: "p1", ServerId: "srv-1", Mode: "sync"})); return err }},
	}
	type fixtureCase struct {
		name        string
		global      bool
		scoped      bool
		anonymous   bool
		noAuth      bool
		nilEnforcer bool
		wantCode    connect.Code
	}
	fixtures := []fixtureCase{
		{name: "missing credentials", wantCode: connect.CodeUnauthenticated},
		{name: "anonymous without grant", anonymous: true, wantCode: connect.CodePermissionDenied},
		{name: "server-scoped grant only", scoped: true, anonymous: true, wantCode: connect.CodePermissionDenied},
		{name: "nil enforcer", anonymous: true, nilEnforcer: true, wantCode: connect.CodePermissionDenied},
		{name: "global grant", global: true, anonymous: true},
		{name: "explicit no-auth admin", noAuth: true},
	}
	for _, inv := range invocations {
		for _, fixture := range fixtures {
			t.Run(inv.name+"/"+fixture.name, func(t *testing.T) {
				store := newTestStore(t)
				enforcer, err := rbac.NewEnforcer(store.DB())
				if err != nil {
					t.Fatal(err)
				}
				if err = enforcer.SeedDefaultPolicies(false); err != nil {
					t.Fatal(err)
				}
				perms := []rbac.Permission{}
				if fixture.global || fixture.scoped {
					object := "*"
					if fixture.scoped {
						object = "srv-1"
					}
					perms = []rbac.Permission{{Resource: rbac.ResourceModpacks, Action: inv.action, ObjectID: object}}
				}
				if err = enforcer.SetPermissionsForRole("anonymous", perms); err != nil {
					t.Fatal(err)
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
				fixtureService := &packwizFixtureService{}
				mux := http.NewServeMux()
				path, handler := carbonpanelv1connect.NewPackwizServiceHandler(fixtureService, connect.WithInterceptors(srv.authInterceptor()))
				mux.Handle(path, handler)
				httpServer := httptest.NewServer(mux)
				defer httpServer.Close()
				client := carbonpanelv1connect.NewPackwizServiceClient(httpServer.Client(), httpServer.URL)

				err = inv.call(client)
				if fixture.wantCode != 0 {
					if connect.CodeOf(err) != fixture.wantCode || fixtureService.calls != 0 {
						t.Fatalf("denial=%v calls=%d want code=%v", err, fixtureService.calls, fixture.wantCode)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected denial: %v", err)
				}
				if fixtureService.calls != 1 {
					t.Fatalf("service calls=%d want 1", fixtureService.calls)
				}
			})
		}
	}
}
