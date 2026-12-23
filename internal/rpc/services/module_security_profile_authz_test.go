// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

type profileAuthorizer struct {
	allow bool
	err   error
}

func (a profileAuthorizer) Enforce(_ []string, resource, action, _ string) (bool, error) {
	if resource != rbac.ResourceServers || action != rbac.ActionManageDockerPrivileged {
		return false, nil
	}
	return a.allow, a.err
}

// TestNamedModuleSecurityProfileRequiresElevatedPermission proves the named
// exception is gated at the RPC seam and fails closed on a missing identity,
// missing enforcer, denied decision or enforcer error.
func TestNamedModuleSecurityProfileRequiresElevatedPermission(t *testing.T) {
	user := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-1", Username: "user", Roles: []string{"user"},
	})

	cases := []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
		grant    bool
	}{
		{"no identity", context.Background(), profileAuthorizer{allow: true}, false},
		{"no enforcer", user, nil, false},
		{"denied", user, profileAuthorizer{allow: false}, false},
		{"enforcer error", user, profileAuthorizer{allow: true, err: context.DeadlineExceeded}, false},
		{"granted", user, profileAuthorizer{allow: true}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ModuleService{enforcer: tc.enforcer, log: logger.New()}
			err := svc.requireModuleSecurityException(tc.ctx)
			if tc.grant {
				if err != nil {
					t.Fatalf("expected grant, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected denial, got nil")
			}
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("code = %v, want permission_denied", got)
			}
		})
	}
}

// profileFixture stores a server and a module template requesting the named
// host-extension confinement profile. The returned manager has no Docker client:
// every case below must be decided before any container work is attempted.
func profileFixture(t *testing.T, ctx context.Context, templateMetadata map[string]string) (*storage.Store, *module.Manager, string, string) {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	const serverID = "profile-server"
	const templateID = "profile-template"
	if err := store.CreateServer(ctx, &storage.Server{
		ID: serverID, Name: "Profile host", NodeID: "local", Status: storage.StatusStopped,
		DataPath: t.TempDir(),
	}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	if err := store.CreateModuleTemplate(ctx, &storage.ModuleTemplate{
		ID: templateID, Name: "Host extension", DockerImage: "alpine:latest",
		Metadata: templateMetadata,
	}); err != nil {
		t.Fatalf("CreateModuleTemplate: %v", err)
	}
	manager := module.NewManager(store, nil, nil, &config.Config{}, nil, logger.New())
	return store, manager, serverID, templateID
}

func hostExtensionMetadata() map[string]string {
	return map[string]string{docker.ModuleSecurityProfileMetadataKey: docker.ModuleProfileHostExtension}
}

// A create that names the host-extension profile is refused before the module
// row (and therefore its asynchronous container worker) exists.
func TestCreateModuleHostExtensionRequiresElevatedPermission(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
	user := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-1", Username: "user", Roles: []string{"operator"}})

	cases := []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
	}{
		{"no identity", ctx, nil},
		{"no enforcer", user, nil},
		{"denied", user, profileAuthorizer{allow: false}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			_, err := svc.CreateModule(tc.ctx, connect.NewRequest(&v1.CreateModuleRequest{
				Name: "extension", ServerId: serverID, TemplateId: templateID,
			}))
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("CreateModule code = %v, want permission_denied (%v)", got, err)
			}
			modules, listErr := store.ListServerModules(tc.ctx, serverID)
			if listErr != nil {
				t.Fatalf("ListServerModules: %v", listErr)
			}
			if len(modules) != 0 {
				t.Fatalf("CreateModule persisted %d rows before the profile gate", len(modules))
			}
		})
	}
}

// A start that has no container yet provisions one from the template, so it
// must not bypass the create-time named-profile gate.
func TestStartModuleWithoutContainerRequiresHostExtensionPermission(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
	user := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-1", Username: "user", Roles: []string{"operator"}})

	mod := &storage.Module{
		ID: "profile-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusStopped,
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	cases := []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
	}{
		{"no identity", ctx, nil},
		{"no enforcer", user, nil},
		{"denied", user, profileAuthorizer{allow: false}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			_, err := svc.StartModule(tc.ctx, connect.NewRequest(&v1.StartModuleRequest{Id: mod.ID}))
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("StartModule code = %v, want permission_denied (%v)", got, err)
			}
			persisted, getErr := store.GetModule(tc.ctx, mod.ID)
			if getErr != nil {
				t.Fatalf("GetModule: %v", getErr)
			}
			if persisted.ContainerID != "" {
				t.Fatalf("StartModule provisioned container %q before the profile gate", persisted.ContainerID)
			}
		})
	}
}

// A start whose stored container ID is stale still re-provisions from the
// template: the manager clears the dead ID and recreates the container, so the
// named-profile gate must run before that manager call.
func TestStartModuleStaleContainerRequiresHostExtensionPermission(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
	user := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-1", Username: "user", Roles: []string{"operator"}})

	mod := &storage.Module{
		ID: "stale-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusRunning, ContainerID: "stale-container",
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	cases := []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
	}{
		{"no identity", ctx, nil},
		{"no enforcer", user, nil},
		{"denied", user, profileAuthorizer{allow: false}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			_, err := svc.StartModule(tc.ctx, connect.NewRequest(&v1.StartModuleRequest{Id: mod.ID}))
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("StartModule code = %v, want permission_denied (%v)", got, err)
			}
			persisted, getErr := store.GetModule(tc.ctx, mod.ID)
			if getErr != nil {
				t.Fatalf("GetModule: %v", getErr)
			}
			if persisted.ContainerID != "stale-container" {
				t.Fatalf("StartModule cleared the stale container before the profile gate: %q", persisted.ContainerID)
			}
		})
	}
}

// The stale-container path is gated only for the named exception: a baseline
// module still reaches the manager, which here fails for lack of a Docker
// client without clearing the stored ID.
func TestStartModuleStaleContainerHardenedProfileNeedsNoElevation(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, nil)
	mod := &storage.Module{
		ID: "hardened-stale-module", Name: "baseline", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusRunning, ContainerID: "stale-container",
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	svc := &ModuleService{store: store, moduleManager: manager, log: logger.New()}
	_, err := svc.StartModule(ctx, connect.NewRequest(&v1.StartModuleRequest{Id: mod.ID}))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Fatalf("hardened stale-container start was refused as permission_denied: %v", err)
	}
	persisted, getErr := store.GetModule(ctx, mod.ID)
	if getErr != nil {
		t.Fatalf("GetModule: %v", getErr)
	}
	if persisted.ContainerID != "stale-container" {
		t.Fatalf("hardened stale-container start mutated the stored container ID: %q", persisted.ContainerID)
	}
}

// The baseline profile demands no elevated grant: a start still reaches the
// manager (which here fails for lack of a Docker client), proving the new gate
// only fires for the named exception.
func TestStartModuleWithoutContainerHardenedProfileNeedsNoElevation(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, nil)
	mod := &storage.Module{
		ID: "hardened-module", Name: "baseline", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusStopped,
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	svc := &ModuleService{store: store, moduleManager: manager, log: logger.New()}
	_, err := svc.StartModule(ctx, connect.NewRequest(&v1.StartModuleRequest{Id: mod.ID}))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Fatalf("hardened start was refused as permission_denied: %v", err)
	}
}

// Recreation swaps in a container built from the template, so it must re-check
// the named-profile grant before the manager touches the existing container.
func TestRecreateModuleRequiresHostExtensionPermission(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
	user := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-1", Username: "user", Roles: []string{"operator"}})

	mod := &storage.Module{
		ID: "profile-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusRunning, ContainerID: "existing-container",
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	cases := []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
	}{
		{"no identity", ctx, nil},
		{"no enforcer", user, nil},
		{"denied", user, profileAuthorizer{allow: false}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			_, err := svc.RecreateModule(tc.ctx, connect.NewRequest(&v1.RecreateModuleRequest{Id: mod.ID}))
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("RecreateModule code = %v, want permission_denied (%v)", got, err)
			}
			persisted, getErr := store.GetModule(tc.ctx, mod.ID)
			if getErr != nil {
				t.Fatalf("GetModule: %v", getErr)
			}
			if persisted.ContainerID != "existing-container" {
				t.Fatalf("RecreateModule removed the container before the profile gate: %q", persisted.ContainerID)
			}
		})
	}
}

// Restart stops the module and its start step clears a stale container ID and
// rebuilds the container from the template, so the named-profile grant must be
// decided before the manager can stop, clear or create anything.
func TestRestartModuleRequiresHostExtensionPermission(t *testing.T) {
	for _, tc := range profileUpdateCases(context.Background()) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
			manager, containerCalls := newCountingProfileManager(t, store)
			mod := &storage.Module{
				ID: "restart-profile-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
				NodeID: "local", Status: storage.ModuleStatusRunning, ContainerID: "stale-container",
			}
			if err := store.CreateModule(ctx, mod); err != nil {
				t.Fatalf("CreateModule: %v", err)
			}
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}

			_, err := svc.RestartModule(tc.ctx, connect.NewRequest(&v1.RestartModuleRequest{Id: mod.ID}))
			persisted, getErr := store.GetModule(ctx, mod.ID)
			if getErr != nil {
				t.Fatalf("GetModule: %v", getErr)
			}

			if !tc.grant {
				if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
					t.Fatalf("RestartModule code = %v, want permission_denied (%v)", got, err)
				}
				if persisted.ContainerID != "stale-container" || persisted.Status != storage.ModuleStatusRunning {
					t.Fatalf("denied RestartModule mutated the module before the profile gate: container=%q status=%q",
						persisted.ContainerID, persisted.Status)
				}
				if got := containerCalls.Load(); got != 0 {
					t.Fatalf("denied RestartModule performed %d container API calls", got)
				}
				return
			}

			if connect.CodeOf(err) == connect.CodePermissionDenied {
				t.Fatalf("granted RestartModule was refused as permission_denied: %v", err)
			}
			if persisted.ContainerID != "" {
				t.Fatalf("granted RestartModule did not reach the manager's stale-container recreate: %q", persisted.ContainerID)
			}
			if got := containerCalls.Load(); got == 0 {
				t.Fatal("granted RestartModule never reached the manager")
			}
		})
	}
}

// The baseline profile needs no elevated grant to restart, and the restart still
// reaches the manager, which clears and rebuilds the stale container.
func TestRestartModuleHardenedProfileNeedsNoElevation(t *testing.T) {
	ctx := context.Background()
	store, _, serverID, templateID := profileFixture(t, ctx, nil)
	manager, containerCalls := newCountingProfileManager(t, store)
	mod := &storage.Module{
		ID: "restart-hardened-module", Name: "baseline", ServerID: serverID, TemplateID: templateID,
		NodeID: "local", Status: storage.ModuleStatusRunning, ContainerID: "stale-container",
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}

	svc := &ModuleService{store: store, moduleManager: manager, log: logger.New()}
	_, err := svc.RestartModule(ctx, connect.NewRequest(&v1.RestartModuleRequest{Id: mod.ID}))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Fatalf("hardened restart was refused as permission_denied: %v", err)
	}
	if got := containerCalls.Load(); got == 0 {
		t.Fatal("hardened restart never reached the manager")
	}
	persisted, getErr := store.GetModule(ctx, mod.ID)
	if getErr != nil {
		t.Fatalf("GetModule: %v", getErr)
	}
	if persisted.ContainerID != "" {
		t.Fatalf("hardened restart did not clear the stale container ID: %q", persisted.ContainerID)
	}
}

// The update gate covers every host-extension edit, not just the ones that
// recreate the container. Fields that leave the container alone (name, config,
// AutoStart, FollowServerLifecycle, Detached) still feed the background
// restore/auto-start paths, so a lower-privilege caller must not be able to set
// them on a host-extension module. This is deliberately broader than
// needsRecreate and fails closed.
func TestUpdateModuleNonRecreateHostExtensionRequiresElevatedPermission(t *testing.T) {
	user := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-1", Username: "user", Roles: []string{"operator"},
	})
	cases := []struct {
		name   string
		apply  func(*v1.UpdateModuleRequest)
		verify func(*testing.T, *storage.Store, *storage.Module)
	}{
		{
			name:  "name",
			apply: func(req *v1.UpdateModuleRequest) { req.Name = strPtr("renamed") },
			verify: func(t *testing.T, store *storage.Store, mod *storage.Module) {
				live, err := store.GetModule(context.Background(), mod.ID)
				require.NoError(t, err)
				require.Equal(t, "renamed", live.Name)
			},
		},
		{
			name:  "auto start",
			apply: func(req *v1.UpdateModuleRequest) { req.AutoStart = boolPtr(true) },
			verify: func(t *testing.T, store *storage.Store, mod *storage.Module) {
				live, err := store.GetModule(context.Background(), mod.ID)
				require.NoError(t, err)
				require.True(t, live.AutoStart)
			},
		},
		{
			name:  "staged config",
			apply: func(req *v1.UpdateModuleRequest) { req.Config = strPtr("staged"); req.Stage = true },
			verify: func(t *testing.T, store *storage.Store, mod *storage.Module) {
				rows, err := store.ListStagedContent(context.Background(), mod.ServerID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				live, err := store.GetModule(context.Background(), mod.ID)
				require.NoError(t, err)
				require.NotEqual(t, "staged", live.Config)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/denied", func(t *testing.T) {
			ctx := context.Background()
			store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
			mod := &storage.Module{
				ID: "non-recreate-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
				NodeID: "node", Status: storage.ModuleStatusRunning, Config: "old",
			}
			require.NoError(t, store.CreateModule(ctx, mod))
			before, getErr := store.GetModule(ctx, mod.ID)
			require.NoError(t, getErr)
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: profileAuthorizer{allow: false}, log: logger.New()}
			req := &v1.UpdateModuleRequest{Id: mod.ID}
			tc.apply(req)

			_, err := svc.UpdateModule(user, connect.NewRequest(req))
			require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "UpdateModule must gate non-recreate edits (%v)", err)
			live, getErr := store.GetModule(ctx, mod.ID)
			require.NoError(t, getErr)
			require.Equal(t, moduleSnapshot(before), moduleSnapshot(live), "denied update mutated the live module")
			batch, batchErr := store.OpenUpdateBatch(ctx, serverID)
			require.NoError(t, batchErr)
			require.Nil(t, batch, "denied update staged a batch")
		})

		t.Run(tc.name+"/granted", func(t *testing.T) {
			ctx := context.Background()
			store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
			mod := &storage.Module{
				ID: "non-recreate-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
				NodeID: "node", Status: storage.ModuleStatusRunning, Config: "old",
			}
			require.NoError(t, store.CreateModule(ctx, mod))
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: profileAuthorizer{allow: true}, log: logger.New()}
			req := &v1.UpdateModuleRequest{Id: mod.ID}
			tc.apply(req)

			_, err := svc.UpdateModule(user, connect.NewRequest(req))
			require.NoError(t, err)
			tc.verify(t, store, mod)
		})
	}
}

// moduleSnapshot renders the mutable module fields a denied update must leave
// alone.
func moduleSnapshot(mod *storage.Module) string {
	return strings.Join([]string{
		mod.Name, mod.Config, mod.EnvOverrides, mod.VolumeOverrides,
		string(mod.Status), mod.ContainerID,
		fmt.Sprint(mod.Memory, mod.AutoStart, mod.FollowServerLifecycle, mod.Detached),
	}, "|")
}

func profileUpdateCases(ctx context.Context) []struct {
	name     string
	ctx      context.Context
	enforcer ModuleAuthorizer
	grant    bool
} {
	user := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-1", Username: "user", Roles: []string{"operator"}})
	return []struct {
		name     string
		ctx      context.Context
		enforcer ModuleAuthorizer
		grant    bool
	}{
		{"no identity", ctx, nil, false},
		{"no enforcer", user, nil, false},
		{"denied", user, profileAuthorizer{allow: false}, false},
		{"enforcer error", user, profileAuthorizer{allow: true, err: context.DeadlineExceeded}, false},
		{"granted", user, profileAuthorizer{allow: true}, true},
	}
}

// waitForModuleLifecycleFree waits for the granted update's asynchronous
// recreate to release the lifecycle reservation, so a test never cleans up
// while its worker is still running.
func waitForModuleLifecycleFree(t *testing.T, manager *module.Manager, serverID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reservation, err := manager.ReserveModuleLifecycle(ctx, serverID)
	if err != nil {
		t.Fatalf("async recreate did not release the module lifecycle: %v", err)
	}
	reservation.Release()
}

// newCountingProfileManager returns a manager whose Docker endpoint counts
// container operations, so a gate refusal can prove it never reached one.
func newCountingProfileManager(t *testing.T, store *storage.Store) (*module.Manager, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/containers") {
			calls.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/containers/stale-container/json") {
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
			return
		}
		http.Error(w, `{"message":"container work was not expected"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(api.Close)
	client, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return module.NewManager(store, client, nil, &config.Config{}, nil, logger.New()), calls
}

// An update that changes the container spec recreates it asynchronously. The
// host-extension profile must be re-authorized before the reservation or the
// worker exists; an archive export makes the ordering observable because a
// post-gate reservation would be refused with failed_precondition.
func TestUpdateModuleDirectRecreateRequiresHostExtensionPermission(t *testing.T) {
	for _, tc := range profileUpdateCases(context.Background()) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
			manager, containerCalls := newCountingProfileManager(t, store)
			mod := &storage.Module{
				ID: "update-profile-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
				NodeID: "local", Status: storage.ModuleStatusRunning, ContainerID: "existing-container", Memory: 512,
			}
			if err := store.CreateModule(ctx, mod); err != nil {
				t.Fatalf("CreateModule: %v", err)
			}
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			memory := int32(2048)

			if tc.grant {
				if _, err := svc.UpdateModule(tc.ctx, connect.NewRequest(&v1.UpdateModuleRequest{Id: mod.ID, Memory: &memory})); err != nil {
					t.Fatalf("granted UpdateModule: %v", err)
				}
				persisted, err := store.GetModule(ctx, mod.ID)
				if err != nil {
					t.Fatalf("GetModule: %v", err)
				}
				if persisted.Memory != int(memory) {
					t.Fatalf("granted UpdateModule did not persist memory=%d: %d", memory, persisted.Memory)
				}
				waitForModuleLifecycleFree(t, manager, serverID)
				if containerCalls.Load() == 0 {
					t.Fatal("granted UpdateModule never reached the asynchronous recreate")
				}
				return
			}

			fence, err := module.TryBeginServerModuleArchive(serverID)
			if err != nil {
				t.Fatalf("archive fence: %v", err)
			}
			defer fence.Release()

			_, err = svc.UpdateModule(tc.ctx, connect.NewRequest(&v1.UpdateModuleRequest{Id: mod.ID, Memory: &memory}))
			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("UpdateModule code = %v, want permission_denied (%v)", got, err)
			}
			persisted, err := store.GetModule(ctx, mod.ID)
			if err != nil {
				t.Fatalf("GetModule: %v", err)
			}
			if persisted.Memory != 512 || persisted.ContainerID != "existing-container" {
				t.Fatalf("denied UpdateModule mutated the live module: memory=%d container=%q", persisted.Memory, persisted.ContainerID)
			}
			if got := containerCalls.Load(); got != 0 {
				t.Fatalf("denied UpdateModule performed %d container API calls", got)
			}
			rows, err := store.ListStagedContent(ctx, serverID)
			if err != nil {
				t.Fatalf("ListStagedContent: %v", err)
			}
			if len(rows) != 0 {
				t.Fatalf("denied direct recreate left %d staged rows", len(rows))
			}
		})
	}
}

// A staged spec change records the new values for the next restart, so it must
// be refused before the stage row and staged file exist for a profile that
// still needs the elevated grant.
func TestUpdateModuleStageRequiresHostExtensionPermission(t *testing.T) {
	for _, tc := range profileUpdateCases(context.Background()) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, manager, serverID, templateID := profileFixture(t, ctx, hostExtensionMetadata())
			mod := &storage.Module{
				ID: "stage-profile-module", Name: "extension", ServerID: serverID, TemplateID: templateID,
				NodeID: "node", Status: storage.ModuleStatusRunning, ContainerID: "existing-container", Memory: 512,
			}
			if err := store.CreateModule(ctx, mod); err != nil {
				t.Fatalf("CreateModule: %v", err)
			}
			svc := &ModuleService{store: store, moduleManager: manager, enforcer: tc.enforcer, log: logger.New()}
			memory := int32(2048)

			_, err := svc.UpdateModule(tc.ctx, connect.NewRequest(&v1.UpdateModuleRequest{Id: mod.ID, Memory: &memory, Stage: true}))
			if tc.grant {
				if err != nil {
					t.Fatalf("granted staged UpdateModule: %v", err)
				}
				batch, err := store.OpenUpdateBatch(ctx, serverID)
				if err != nil {
					t.Fatalf("OpenUpdateBatch: %v", err)
				}
				if batch == nil {
					t.Fatal("granted staged UpdateModule wrote no batch")
				}
				rows, err := store.ListStagedContent(ctx, serverID)
				if err != nil {
					t.Fatalf("ListStagedContent: %v", err)
				}
				if len(rows) != 1 {
					t.Fatalf("granted staged UpdateModule wrote %d rows, want 1", len(rows))
				}
				return
			}

			if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
				t.Fatalf("UpdateModule code = %v, want permission_denied (%v)", got, err)
			}
			batch, err := store.OpenUpdateBatch(ctx, serverID)
			if err != nil {
				t.Fatalf("OpenUpdateBatch: %v", err)
			}
			if batch != nil {
				t.Fatalf("denied staged UpdateModule wrote batch %s", batch.ID)
			}
			persisted, err := store.GetModule(ctx, mod.ID)
			if err != nil {
				t.Fatalf("GetModule: %v", err)
			}
			if persisted.Memory != 512 {
				t.Fatalf("denied staged UpdateModule mutated memory=%d", persisted.Memory)
			}
		})
	}
}

// The named-profile gate applies only to the named exception: a baseline
// template still stages and applies updates without an elevated grant.
func TestUpdateModuleBaselineProfileNeedsNoElevation(t *testing.T) {
	ctx := context.Background()
	store, manager, serverID, templateID := profileFixture(t, ctx, nil)
	mod := &storage.Module{
		ID: "baseline-update-module", Name: "baseline", ServerID: serverID, TemplateID: templateID,
		NodeID: "node", Status: storage.ModuleStatusRunning, Memory: 512,
	}
	if err := store.CreateModule(ctx, mod); err != nil {
		t.Fatalf("CreateModule: %v", err)
	}
	svc := &ModuleService{store: store, moduleManager: manager, log: logger.New()}

	memory := int32(2048)
	if _, err := svc.UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{Id: mod.ID, Memory: &memory})); err != nil {
		t.Fatalf("baseline UpdateModule: %v", err)
	}
	persisted, err := store.GetModule(ctx, mod.ID)
	if err != nil {
		t.Fatalf("GetModule: %v", err)
	}
	if persisted.Memory != int(memory) {
		t.Fatalf("baseline UpdateModule persisted memory=%d, want %d", persisted.Memory, memory)
	}

	if _, err := svc.UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{Id: mod.ID, Config: strPtr("staged"), Stage: true})); err != nil {
		t.Fatalf("baseline staged UpdateModule: %v", err)
	}
	rows, err := store.ListStagedContent(ctx, serverID)
	if err != nil {
		t.Fatalf("ListStagedContent: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("baseline staged UpdateModule wrote %d rows, want 1", len(rows))
	}
}
