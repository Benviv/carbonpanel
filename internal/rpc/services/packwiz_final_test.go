// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/rpc/handlers"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/upload"
)

func TestPackwizDeployPackEnforcesServerUpdateOnHTTPAndConnect(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("modpack_only", []rbac.Permission{
		{Resource: rbac.ResourceModpacks, Action: rbac.ActionCreate, ObjectID: "*"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("modpack_deployer", []rbac.Permission{
		{Resource: rbac.ResourceModpacks, Action: rbac.ActionCreate, ObjectID: "*"},
		{Resource: rbac.ResourceServers, Action: rbac.ActionUpdate, ObjectID: "srv-target"},
	}); err != nil {
		t.Fatal(err)
	}

	server := &storage.Server{
		ID: "srv-target", Name: "Target", NodeID: "local",
		Port: 25565, Memory: 2048, MaxPlayers: 20,
		Status: storage.StatusStopped, ModLoader: storage.ModLoaderFabric, MCVersion: "1.21.1",
		DataPath: t.TempDir(),
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}

	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{
		Name: "DeployAuthz", MCVersion: "1.21.1", ModLoader: "fabric",
	})
	if err != nil {
		t.Fatal(err)
	}

	ops := handlers.NewPackwizOperations(mgr)
	ops.SetStore(store)
	ops.SetEnforcer(enforcer)
	ops.SetLogger(logger.New())
	svc := NewPackwizService(ops)

	// Fail closed: no user in context.
	if _, err := svc.DeployPack(ctx, connect.NewRequest(&v1.DeployPackRequest{
		PackId: pack.ID, ServerId: "srv-target", Mode: "sync",
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated DeployPack code=%v, want Unauthenticated", connect.CodeOf(err))
	}

	// Fail closed: nil enforcer.
	nilOps := handlers.NewPackwizOperations(mgr)
	nilOps.SetStore(store)
	nilSvc := NewPackwizService(nilOps)
	adminCtx := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "admin", Username: "admin", Roles: []string{"admin"}})
	if _, err := nilSvc.DeployPack(adminCtx, connect.NewRequest(&v1.DeployPackRequest{
		PackId: pack.ID, ServerId: "srv-target", Mode: "sync",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("nil enforcer DeployPack code=%v, want PermissionDenied", connect.CodeOf(err))
	}

	// Connect: modpacks/create WITHOUT servers/update[srv-target] -> PermissionDenied.
	modpackOnlyCtx := auth.WithUser(ctx, &auth.AuthenticatedUser{
		ID: "u1", Username: "u1", Roles: []string{"modpack_only"},
	})
	if _, err := svc.DeployPack(modpackOnlyCtx, connect.NewRequest(&v1.DeployPackRequest{
		PackId: pack.ID, ServerId: "srv-target", Mode: "sync",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("modpack_only Connect DeployPack code=%v, want PermissionDenied", connect.CodeOf(err))
	}

	// Connect: modpacks/create WITH servers/update[srv-target] -> succeeds with request origin URL.
	deployerCtx := handlers.WithPackwizRequestOrigin(
		auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u2", Username: "u2", Roles: []string{"modpack_deployer"}}),
		handlers.PackwizRequestOrigin{Host: "panel.example.test"},
	)
	resp, err := svc.DeployPack(deployerCtx, connect.NewRequest(&v1.DeployPackRequest{
		PackId: pack.ID, ServerId: "srv-target", Mode: "sync",
	}))
	if err != nil {
		t.Fatalf("modpack_deployer Connect DeployPack unexpected error: %v", err)
	}
	wantURL := "http://panel.example.test/api/v1/packwiz/" + pack.ID + "/pack.toml"
	if !resp.Msg.Success || resp.Msg.Mode != "sync" || resp.Msg.Url != wantURL {
		t.Fatalf("unexpected sync deploy response: %+v (want url=%q)", resp.Msg, wantURL)
	}

	// HTTP adapter shares the same defense-in-depth check.
	authMgr, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		Local: config.LocalConfig{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed matching users so AuthenticateFromHeader resolves their roles.
	u1Email, u2Email := "u1@example.test", "u2@example.test"
	if err := store.CreateUser(ctx, &storage.User{ID: "u1", Username: "u1", Email: &u1Email, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateUser(ctx, &storage.User{ID: "u2", Username: "u2", Email: &u2Email, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, "u1", "modpack_only", "local"); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, "u2", "modpack_deployer", "local"); err != nil {
		t.Fatal(err)
	}

	tokenOnly, _, err := authMgr.GenerateAPIToken(ctx, "u1", "test-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	tokenDeployer, _, err := authMgr.GenerateAPIToken(ctx, "u2", "test-deployer", nil)
	if err != nil {
		t.Fatal(err)
	}

	httpHandler := handlers.NewPackwizHandlerWithOperations(ops, store, nil, logger.New(), authMgr, enforcer, &config.Config{})
	body := []byte(`{"server_id":"srv-target","mode":"sync"}`)

	recDeny := httptest.NewRecorder()
	reqDeny := httptest.NewRequest(http.MethodPost, "/api/v1/packwiz/packs/"+pack.ID+"/deploy", bytes.NewReader(body))
	reqDeny.Header.Set("Authorization", "Bearer "+tokenOnly)
	httpHandler.ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden {
		t.Fatalf("modpack_only HTTP deploy status=%d body=%s, want 403", recDeny.Code, recDeny.Body.String())
	}

	recAllow := httptest.NewRecorder()
	reqAllow := httptest.NewRequest(http.MethodPost, "/api/v1/packwiz/packs/"+pack.ID+"/deploy", bytes.NewReader(body))
	reqAllow.Header.Set("Authorization", "Bearer "+tokenDeployer)
	reqAllow.Host = "panel.example.test"
	httpHandler.ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != http.StatusOK {
		t.Fatalf("modpack_deployer HTTP deploy status=%d body=%s, want 200", recAllow.Code, recAllow.Body.String())
	}

	// A read of the server that fails is not a missing server over Connect.
	// These operations have no logger to give its cause to.
	unlogged := handlers.NewPackwizOperations(mgr)
	unlogged.SetStore(store)
	unlogged.SetEnforcer(enforcer)
	failReadsOf(t, store, "servers", errors.New("database is locked"))
	_, err = NewPackwizService(unlogged).DeployPack(deployerCtx, connect.NewRequest(&v1.DeployPackRequest{
		PackId: pack.ID, ServerId: "srv-target", Mode: "sync",
	}))
	if err == nil || err.Error() != "internal: failed to get server" {
		t.Fatalf("DeployPack after a failed server read: %v, want internal: failed to get server", err)
	}
}

func TestPackwizUploadContentAndDatapackOwnerMismatchAndValidation(t *testing.T) {
	ctx := context.Background()
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{Name: "UploadPack", MCVersion: "1.21.1", ModLoader: "fabric"})
	if err != nil {
		t.Fatal(err)
	}

	um := upload.NewManager(t.TempDir(), time.Hour, 10<<20, logger.New())
	content := []byte("zipdata")
	session, err := um.InitSessionFor("pack.zip", int64(len(content)), int32(len(content)), "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := um.WriteChunkFor(session.ID, "owner-a", 0, content); err != nil {
		t.Fatal(err)
	}
	tmp, _, err := um.GetTempPathFor(session.ID, "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = um.CleanupSessionFor(session.ID, "owner-a")
		_ = os.Remove(tmp)
	})

	ops := handlers.NewPackwizOperations(mgr)
	ops.SetUploadManager(um)
	svc := NewPackwizService(ops)

	otherUser := auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "owner-b", Username: "b"})
	if _, err := svc.UploadContent(otherUser, connect.NewRequest(&v1.UploadContentRequest{
		PackId: pack.ID, Kind: packwiz.ContentKindDatapack, UploadSessionId: session.ID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("UploadContent owner mismatch code=%v, want PermissionDenied", connect.CodeOf(err))
	}
	if _, err := svc.UploadDatapack(otherUser, connect.NewRequest(&v1.PackwizServiceUploadDatapackRequest{
		PackId: pack.ID, UploadSessionId: session.ID, FileName: "test.zip",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("UploadDatapack owner mismatch code=%v, want PermissionDenied", connect.CodeOf(err))
	}
	if _, err := svc.AddDatapack(ctx, connect.NewRequest(&v1.AddDatapackRequest{
		PackId: pack.ID, DatapackId: "",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AddDatapack empty id code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.AddDatapack(ctx, connect.NewRequest(&v1.AddDatapackRequest{
		PackId: "", DatapackId: "dp-1",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AddDatapack empty pack_id code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.UploadDatapack(ctx, connect.NewRequest(&v1.PackwizServiceUploadDatapackRequest{
		PackId: "", UploadSessionId: session.ID, FileName: "test.zip",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UploadDatapack empty pack_id code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.AddDatapack(ctx, connect.NewRequest(&v1.AddDatapackRequest{
		PackId: pack.ID, DatapackId: "dp-1", FileName: "../escape.zip",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AddDatapack traversal filename code=%v, want InvalidArgument", connect.CodeOf(err))
	}
}
