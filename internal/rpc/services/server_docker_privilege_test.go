// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// Bug 2 regression tests: CreateServer/UpdateServer must reject
// host-breakout-capable DockerOverrides (Privileged mode, CapAdd,
// confinement-weakening SecurityOpt) unless the caller holds the elevated
// ResourceServers/ActionManageDockerPrivileged permission, while leaving
// benign overrides and ordinary server create/update flows untouched.

func newDockerPrivilegeTestService(t *testing.T) (*ServerService, *rbac.Enforcer) {
	t.Helper()
	store := setupTestStore(t)
	log := logger.New()

	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("failed to create enforcer: %v", err)
	}
	// "operator" gets ordinary create/update on servers but nothing else.
	if err := enforcer.SetPermissionsForRole("operator", []rbac.Permission{
		{Resource: rbac.ResourceServers, Action: rbac.ActionCreate, ObjectID: "*"},
		{Resource: rbac.ResourceServers, Action: rbac.ActionUpdate, ObjectID: "*"},
	}); err != nil {
		t.Fatalf("failed to seed operator role: %v", err)
	}
	// "docker-admin" additionally has the elevated permission.
	if err := enforcer.SetPermissionsForRole("docker-admin", []rbac.Permission{
		{Resource: rbac.ResourceServers, Action: rbac.ActionCreate, ObjectID: "*"},
		{Resource: rbac.ResourceServers, Action: rbac.ActionUpdate, ObjectID: "*"},
		{Resource: rbac.ResourceServers, Action: rbac.ActionManageDockerPrivileged, ObjectID: "*"},
	}); err != nil {
		t.Fatalf("failed to seed docker-admin role: %v", err)
	}

	cfg := &config.Config{
		Storage: config.StorageConfig{DataDir: t.TempDir()},
	}

	// Keep a real Docker API endpoint available so the port preflight can
	// distinguish an empty allocation set from an unavailable daemon.
	dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		// A tracked container in this fixture is stopped unless a test says
		// otherwise. Runtime admission must be able to confirm that state
		// without turning the unrelated image assertions into refusals.
		if strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"stopped","State":{"Status":"exited","Running":false,"Paused":false}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(dockerAPI.Close)
	dockerHost := "tcp://" + strings.TrimPrefix(dockerAPI.URL, "http://")
	cfg.Docker.Host = dockerHost
	// No phantom default node exists anymore: seed an enabled node so
	// server creation can be placed explicitly in these tests.
	if err := store.CreateNode(context.Background(), &db.Node{
		ID:      "test-node",
		Name:    "Test Node",
		Host:    dockerHost,
		Enabled: true,
		Status:  db.NodeStatusOnline,
		IsLocal: true,
	}); err != nil {
		t.Fatalf("failed to seed test node: %v", err)
	}

	dockerCli, err := docker.NewClient(dockerHost, log)
	if err != nil {
		t.Fatalf("failed to create docker client stub: %v", err)
	}

	svc := NewServerService(store, dockerCli, nil, cfg, nil, nil, nil, nil, nil, log, nil, nil, enforcer)
	svc.hostMemoryMB = func(context.Context, string) (int64, error) { return 16 * 1024, nil }
	// Service tests must not open wildcard listeners. Windows Firewall treats
	// temporary non-loopback listeners in services.test.exe as an inbound app.
	svc.hostPortBound = func(port int) bool {
		return isHostPortBoundWith(port, loopbackOnlyPortListener)
	}
	waitForCreatedServers(t, store)
	return svc, enforcer
}

func ctxWithRole(role string) context.Context {
	return auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "test-user", Username: "test-user", Roles: []string{role}, Provider: "local",
	})
}

func newDockerOverrideAuthorizationTestService(t *testing.T) (*ServerService, *rbac.Enforcer) {
	t.Helper()
	svc, enforcer := newDockerPrivilegeTestService(t)
	// These cases exercise override authorization, persistence and audit events.
	// The instance-owned port seam supplies their prerequisite independently of
	// workstation listeners. Real local-port checks remain in server_port_test.go.
	svc.hostPortBound = func(int) bool { return false }
	return svc, enforcer
}

func dangerousOverrides() *v1.DockerOverrides {
	return &v1.DockerOverrides{
		Privileged:  true,
		CapAdd:      []string{"SYS_ADMIN"},
		SecurityOpt: []string{"apparmor:unconfined"},
	}
}

func TestCreateServer_PrivilegedOverrides_RejectedWithoutElevatedPermission(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("operator")

	_, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:            "test-server",
		McVersion:       "1.20.1",
		DockerImage:     "java21",
		Port:            25566,
		DockerOverrides: dangerousOverrides(),
	}))
	if err == nil {
		t.Fatal("expected CreateServer to reject privileged overrides for a caller without elevated permission")
	}
	connErr, ok := err.(*connect.Error)
	if !ok {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if connErr.Code() != connect.CodePermissionDenied {
		t.Errorf("expected CodePermissionDenied, got %v (%v)", connErr.Code(), connErr)
	}
}

func TestCreateServer_PrivilegedOverrides_AllowedWithElevatedPermission(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("docker-admin")
	// Authorization fixtures must not depend on the workstation's socket table.
	// An owned occupied port proves this case uses fixture-controlled availability.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	port := occupied.Addr().(*net.TCPAddr).Port

	resp, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:            "test-server",
		NodeId:          "test-node",
		McVersion:       "1.20.1",
		DockerImage:     "java21",
		Port:            int32(port),
		DockerOverrides: dangerousOverrides(),
	}))
	if err != nil {
		t.Fatalf("expected CreateServer to succeed for a caller with elevated permission, got %v", err)
	}
	if resp.Msg.Server == nil || resp.Msg.Server.DockerOverrides == nil || !resp.Msg.Server.DockerOverrides.Privileged {
		t.Errorf("expected created server to retain Privileged:true override")
	}
}

func TestCreateServer_BenignOverrides_AllowedWithoutElevatedPermission(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("operator")

	resp, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "test-server-benign",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25567,
		DockerOverrides: &v1.DockerOverrides{
			PidsLimit:   1024,
			CpusetCpus:  "0,1",
			ReadOnly:    true,
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
		},
	}))
	if err != nil {
		t.Fatalf("expected CreateServer to succeed with only benign overrides, got %v", err)
	}
	if resp.Msg.Server == nil || resp.Msg.Server.DockerOverrides == nil || resp.Msg.Server.DockerOverrides.CpusetCpus != "0,1" {
		t.Errorf("expected created server to retain benign overrides")
	}
}

func TestCreateServer_NoOverrides_UnaffectedByPrivilegeCheck(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("operator")

	_, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "plain-server",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25568,
	}))
	if err != nil {
		t.Fatalf("expected CreateServer without DockerOverrides to succeed for ordinary operator, got %v", err)
	}
}

func TestUpdateServer_PrivilegedOverrides_RejectedWithoutElevatedPermission(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	adminCtx := ctxWithRole("docker-admin")

	created, err := svc.CreateServer(adminCtx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "update-target",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25569,
	}))
	if err != nil {
		t.Fatalf("failed to create server fixture: %v", err)
	}
	waitForServerTransition(t, created.Msg.Server.Id)

	operatorCtx := ctxWithRole("operator")
	_, err = svc.UpdateServer(operatorCtx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:              created.Msg.Server.Id,
		DockerOverrides: dangerousOverrides(),
	}))
	if err == nil {
		t.Fatal("expected UpdateServer to reject privileged overrides for a caller without elevated permission")
	}
	connErr, ok := err.(*connect.Error)
	if !ok {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if connErr.Code() != connect.CodePermissionDenied {
		t.Errorf("expected CodePermissionDenied, got %v (%v)", connErr.Code(), connErr)
	}
}

func TestUpdateServer_PrivilegedOverrides_AllowedWithElevatedPermission(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	adminCtx := ctxWithRole("docker-admin")

	created, err := svc.CreateServer(adminCtx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "update-target-2",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25570,
	}))
	if err != nil {
		t.Fatalf("failed to create server fixture: %v", err)
	}
	waitForServerTransition(t, created.Msg.Server.Id)

	_, err = svc.UpdateServer(adminCtx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:              created.Msg.Server.Id,
		DockerOverrides: dangerousOverrides(),
	}))
	connErr, ok := err.(*connect.Error)
	if !ok || connErr.Code() != connect.CodeInternal {
		t.Fatalf("expected privileged override to pass authorization and fail only at Docker recreation, got %v", err)
	}
	updated, getErr := svc.store.GetServer(context.Background(), created.Msg.Server.Id)
	if getErr != nil {
		t.Fatalf("failed to reload server after Docker recreation failure: %v", getErr)
	}
	if updated.DockerOverrides == nil || !updated.DockerOverrides.Privileged {
		t.Errorf("expected authorized Privileged:true override to be persisted")
	}
}

func TestCreateServer_PrivilegedOverrides_AuditLogRecorded(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("docker-admin")

	resp, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:            "audit-server",
		NodeId:          "test-node",
		McVersion:       "1.20.1",
		DockerImage:     "java21",
		Port:            25571,
		DockerOverrides: dangerousOverrides(),
	}))
	if err != nil {
		t.Fatalf("expected CreateServer to succeed, got %v", err)
	}

	serverID := resp.Msg.Server.Id
	logs, err := activity.List(svc.store.DB(), serverID, "", time.Time{}, 50)
	if err != nil {
		t.Fatalf("failed to query activity logs: %v", err)
	}

	var foundPrivAudit, foundCreateAudit bool
	for _, l := range logs {
		if l.Event == activity.EventServerCreate {
			foundCreateAudit = true
		}
		if l.Event == activity.EventServerPrivilegedOverrides {
			foundPrivAudit = true
			if l.ActorName != "test-user" {
				t.Errorf("expected actor test-user, got %s", l.ActorName)
			}
			if !strings.Contains(l.Properties, "grant_docker_privileged_overrides") {
				t.Errorf("expected properties to contain action grant_docker_privileged_overrides, got %s", l.Properties)
			}
			if !strings.Contains(l.Properties, "SYS_ADMIN") {
				t.Errorf("expected properties to contain SYS_ADMIN, got %s", l.Properties)
			}
		}
	}
	if !foundCreateAudit {
		t.Errorf("expected server.create audit log entry")
	}
	if !foundPrivAudit {
		t.Errorf("expected server.privileged_overrides audit log entry")
	}
}

func TestCreateServer_BenignOverrides_NoPrivilegedAuditLog(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("operator")

	resp, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "benign-audit-server",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25572,
		DockerOverrides: &v1.DockerOverrides{
			PidsLimit: 1024,
		},
	}))
	if err != nil {
		t.Fatalf("expected CreateServer to succeed, got %v", err)
	}

	serverID := resp.Msg.Server.Id
	logs, err := activity.List(svc.store.DB(), serverID, "", time.Time{}, 50)
	if err != nil {
		t.Fatalf("failed to query activity logs: %v", err)
	}

	var foundPrivAudit, foundCreateAudit bool
	for _, l := range logs {
		if l.Event == activity.EventServerCreate {
			foundCreateAudit = true
		}
		if l.Event == activity.EventServerPrivilegedOverrides {
			foundPrivAudit = true
		}
	}
	if !foundCreateAudit {
		t.Errorf("expected server.create audit log entry")
	}
	if foundPrivAudit {
		t.Errorf("did not expect server.privileged_overrides audit log entry for benign overrides")
	}
}

func TestUpdateServer_PrivilegedOverrides_AuditLogRecorded(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	adminCtx := ctxWithRole("docker-admin")

	created, err := svc.CreateServer(adminCtx, connect.NewRequest(&v1.CreateServerRequest{
		Name:        "update-audit-server",
		NodeId:      "test-node",
		McVersion:   "1.20.1",
		DockerImage: "java21",
		Port:        25573,
	}))
	if err != nil {
		t.Fatalf("failed to create server fixture: %v", err)
	}
	waitForServerTransition(t, created.Msg.Server.Id)

	// Clear out earlier logs for a clean count or query after update
	_, _ = svc.UpdateServer(adminCtx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:              created.Msg.Server.Id,
		DockerOverrides: dangerousOverrides(),
	}))
	// Even if Docker recreation fails in test stub, UpdateServer finishes and records audit logs
	logs, err := activity.List(svc.store.DB(), created.Msg.Server.Id, "", time.Time{}, 50)
	if err != nil {
		t.Fatalf("failed to list activity logs: %v", err)
	}
	var foundPrivAudit, foundUpdateAudit bool
	for _, l := range logs {
		if l.Event == activity.EventServerUpdate {
			foundUpdateAudit = true
		}
		if l.Event == activity.EventServerPrivilegedOverrides {
			foundPrivAudit = true
		}
	}
	if !foundUpdateAudit {
		t.Errorf("expected server.update audit log")
	}
	if !foundPrivAudit {
		t.Errorf("expected server.privileged_overrides audit log")
	}
}
