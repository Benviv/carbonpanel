// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

func setupTestStore(t *testing.T) *db.Store {
	// A plain ":memory:" DSN gives every pooled connection its own,
	// separate empty database. MaxConnections must be >1 (and, so every
	// connection sees the same schema, the DSN must use a uniquely-named
	// shared cache) because the casbin gorm-adapter (used by
	// rbac.NewEnforcer, exercised by server_docker_privilege_test.go) can
	// need a second connection while the first is still checked out;
	// MaxConnections:1 deadlocks database/sql's pool wait in that case.
	dbName := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Path:           fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName),
			AutoMigrate:    true,
			MaxConnections: 5,
		},
	}
	store, err := db.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("failed to create sqlite store: %v", err)
	}
	// SQLite keeps a shared-cache in-memory database for as long as a
	// connection to it is open, and this one is named after the test. Close
	// the store when the test ends, or a second run in the same process
	// (-count=2) opens the first run's database and finds its rows. Cleanups
	// run last in, first out, so one a caller registers after this call can
	// still use the store. Closing a store twice is not an error.
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func strPtr(s string) *string { return &s }
func int64Ptr(i int64) *int64 { return &i }
func int32Ptr(i int32) *int32 { return &i }
func boolPtr(b bool) *bool    { return &b }

func TestNodeService_CreateAndGetNode(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	// 1. Test validation on empty fields
	_, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "",
		Host: "tcp://192.168.1.50:2376",
	}))
	if err == nil {
		t.Fatal("expected error on empty name, got nil")
	}

	_, err = svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "node-1",
		Host: "",
	}))
	if err == nil {
		t.Fatal("expected error on empty host, got nil")
	}

	// 2. Successful creation
	createRes, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name:         "worker-1",
		Host:         "tcp://192.168.1.50:2376",
		AdvertisedIp: "192.168.1.50",
		MaxMemoryMb:  16384,
		MaxServers:   10,
		Enabled:      true,
	}))
	if err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	if createRes.Msg.Node == nil {
		t.Fatal("expected Node in response, got nil")
	}
	created := createRes.Msg.Node
	if created.Id == "" {
		t.Error("expected generated ID for node, got empty")
	}
	if created.Name != "worker-1" {
		t.Errorf("expected name worker-1, got %s", created.Name)
	}
	if created.AdvertisedIp != "192.168.1.50" {
		t.Errorf("expected advertised IP 192.168.1.50, got %s", created.AdvertisedIp)
	}
	if created.MaxMemoryMb != 16384 {
		t.Errorf("expected max memory 16384, got %d", created.MaxMemoryMb)
	}

	// 3. GetNode existing
	getRes, err := svc.GetNode(ctx, connect.NewRequest(&v1.GetNodeRequest{
		Id: created.Id,
	}))
	if err != nil {
		t.Fatalf("GetNode failed: %v", err)
	}
	if getRes.Msg.Node.Id != created.Id {
		t.Errorf("expected ID %s, got %s", created.Id, getRes.Msg.Node.Id)
	}
	if getRes.Msg.Node.AvailableMemoryMb != 16384 {
		t.Errorf("expected available memory 16384, got %d", getRes.Msg.Node.AvailableMemoryMb)
	}

	// 4. GetNode non-existing
	_, err = svc.GetNode(ctx, connect.NewRequest(&v1.GetNodeRequest{
		Id: "non-existent-id",
	}))
	if err == nil {
		t.Fatal("expected error for non-existent node ID, got nil")
	}
}

func TestNodeService_ListNodes(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	// Fresh installs seed no phantom default node
	listRes, err := svc.ListNodes(ctx, connect.NewRequest(&v1.ListNodesRequest{}))
	if err != nil {
		t.Fatalf("ListNodes failed: %v", err)
	}
	initialCount := len(listRes.Msg.Nodes)
	if initialCount != 0 {
		t.Fatalf("expected zero seeded nodes, got %d", initialCount)
	}

	// Create two nodes
	_, err = svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "node-a",
		Host: "tcp://10.0.0.1:2376",
	}))
	if err != nil {
		t.Fatalf("CreateNode node-a failed: %v", err)
	}

	_, err = svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "node-b",
		Host: "tcp://10.0.0.2:2376",
	}))
	if err != nil {
		t.Fatalf("CreateNode node-b failed: %v", err)
	}

	// List again
	listRes, err = svc.ListNodes(ctx, connect.NewRequest(&v1.ListNodesRequest{}))
	if err != nil {
		t.Fatalf("ListNodes failed: %v", err)
	}
	if len(listRes.Msg.Nodes) != initialCount+2 {
		t.Fatalf("expected %d nodes, got %d", initialCount+2, len(listRes.Msg.Nodes))
	}
}

func TestNodeService_UpdateNode(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	createRes, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name:         "original-node",
		Host:         "tcp://192.168.1.10:2376",
		AdvertisedIp: "192.168.1.10",
		MaxMemoryMb:  8192,
		MaxServers:   5,
		Enabled:      true,
	}))
	if err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	nodeID := createRes.Msg.Node.Id

	// Update node
	updateRes, err := svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{
		Id:           nodeID,
		Name:         strPtr("updated-node"),
		Host:         strPtr("tcp://192.168.1.20:2376"),
		AdvertisedIp: strPtr("192.168.1.20"),
		MaxMemoryMb:  int64Ptr(32768),
		MaxServers:   int32Ptr(20),
		Enabled:      boolPtr(false),
	}))
	if err != nil {
		t.Fatalf("UpdateNode failed: %v", err)
	}
	if updateRes.Msg.Node.Name != "updated-node" {
		t.Errorf("expected updated name, got %s", updateRes.Msg.Node.Name)
	}
	if updateRes.Msg.Node.AdvertisedIp != "192.168.1.20" {
		t.Errorf("expected updated advertised IP, got %s", updateRes.Msg.Node.AdvertisedIp)
	}
	if updateRes.Msg.Node.Enabled != false {
		t.Errorf("expected enabled=false, got true")
	}

	// Update non-existent node
	_, err = svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{
		Id:   "does-not-exist",
		Name: strPtr("test"),
		Host: strPtr("tcp://1.1.1.1:2376"),
	}))
	if err == nil {
		t.Fatal("expected error updating non-existent node, got nil")
	}
}

// TestNodeService_StorageRoots pins the ADR 0005 mapping model: storage roots
// survive create, read and update, including clearing them again.
func TestNodeService_StorageRoots(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	createRes, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name:                  "shared-node",
		Host:                  "tcp://192.168.1.30:2376",
		Enabled:               true,
		StorageRoot:           "/srv/shared/servers",
		ControllerStorageRoot: "/mnt/shared/servers",
	}))
	if err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	created := createRes.Msg.Node
	if created.StorageRoot != "/srv/shared/servers" || created.ControllerStorageRoot != "/mnt/shared/servers" {
		t.Fatalf("storage roots not mapped on create: %+v", created)
	}

	getRes, err := svc.GetNode(ctx, connect.NewRequest(&v1.GetNodeRequest{Id: created.Id}))
	if err != nil {
		t.Fatalf("GetNode failed: %v", err)
	}
	if getRes.Msg.Node.StorageRoot != "/srv/shared/servers" || getRes.Msg.Node.ControllerStorageRoot != "/mnt/shared/servers" {
		t.Fatalf("storage roots not persisted: %+v", getRes.Msg.Node)
	}

	updateRes, err := svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{
		Id:                    created.Id,
		ControllerStorageRoot: strPtr("/mnt/other/servers"),
	}))
	if err != nil {
		t.Fatalf("UpdateNode failed: %v", err)
	}
	if updateRes.Msg.Node.ControllerStorageRoot != "/mnt/other/servers" {
		t.Fatalf("controller storage root not updated: %+v", updateRes.Msg.Node)
	}

	// Clearing the controller root falls back to the node-side root.
	updateRes, err = svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{
		Id:                    created.Id,
		ControllerStorageRoot: strPtr(""),
	}))
	if err != nil {
		t.Fatalf("UpdateNode clearing controller root failed: %v", err)
	}
	if updateRes.Msg.Node.ControllerStorageRoot != "" || updateRes.Msg.Node.StorageRoot != "/srv/shared/servers" {
		t.Fatalf("storage roots wrong after clear: %+v", updateRes.Msg.Node)
	}
}

func TestNodeService_DeleteNode(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	createRes, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "to-delete",
		Host: "tcp://10.0.0.99:2376",
	}))
	if err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	nodeID := createRes.Msg.Node.Id

	// Delete existing
	delRes, err := svc.DeleteNode(ctx, connect.NewRequest(&v1.DeleteNodeRequest{
		Id: nodeID,
	}))
	if err != nil {
		t.Fatalf("DeleteNode failed: %v", err)
	}
	if !delRes.Msg.Success {
		t.Errorf("expected success true, got false")
	}

	// Verify it is gone
	_, err = svc.GetNode(ctx, connect.NewRequest(&v1.GetNodeRequest{
		Id: nodeID,
	}))
	if err == nil {
		t.Fatal("expected error getting deleted node, got nil")
	}

	// Delete non-existent node
	_, err = svc.DeleteNode(ctx, connect.NewRequest(&v1.DeleteNodeRequest{
		Id: "already-deleted",
	}))
	if err == nil {
		t.Fatal("expected error deleting non-existent node, got nil")
	}
}

func TestNodeService_PingNode(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	log := logger.New()
	svc := NewNodeService(store, nil, log)
	ctx := context.Background()

	createRes, err := svc.CreateNode(ctx, connect.NewRequest(&v1.CreateNodeRequest{
		Name: "ping-target",
		Host: "tcp://10.0.0.5:2376",
	}))
	if err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	nodeID := createRes.Msg.Node.Id

	// Ping existing node with nil pool returns OFFLINE
	pingRes, err := svc.PingNode(ctx, connect.NewRequest(&v1.PingNodeRequest{
		Id: nodeID,
	}))
	if err != nil {
		t.Fatalf("PingNode failed: %v", err)
	}
	if pingRes.Msg.Status == v1.NodeStatus_NODE_STATUS_ONLINE {
		t.Errorf("expected status offline with nil pool, got online")
	}

	// Ping non-existent node returns not found
	_, err = svc.PingNode(ctx, connect.NewRequest(&v1.PingNodeRequest{
		Id: "invalid-id",
	}))
	if err == nil {
		t.Fatal("expected error pinging non-existent node, got nil")
	}
}

func TestIsLocalDockerHost(t *testing.T) {
	for _, host := range []string{"unix:///var/run/docker.sock", "http://localhost:2375", "tcp://127.0.0.1:2375", "http://[::1]:2375"} {
		if !isLocalDockerHost(host) {
			t.Errorf("isLocalDockerHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"tcp://10.0.0.5:2375", "http://node2.lan:2375", "", "not a host"} {
		if isLocalDockerHost(host) {
			t.Errorf("isLocalDockerHost(%q) = true, want false", host)
		}
	}
}

func TestNodeEditsKeepTheirConfirmedTarget(t *testing.T) {
	afterPreflightRead := func(t *testing.T, store *db.Store, change func() error) {
		t.Helper()
		changed := false
		if err := store.DB().Callback().Query().After("gorm:query").Register("test:change_node_target", func(tx *gorm.DB) {
			if changed || tx.Statement.Table != "nodes" {
				return
			}
			changed = true
			if err := change(); err != nil {
				t.Errorf("change the node after the preflight read: %v", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("managed replacement reuses ID", func(t *testing.T) {
		ctx := t.Context()
		store := newNodeFileStore(t)
		svc := NewNodeService(store, nil, logger.New())
		const id = "managed-edit-target"
		if err := store.CreateNode(ctx, &db.Node{
			ID: id, Name: "Original node", Host: db.NodeAgentEndpointPrefix + id, Enabled: true,
			Transport: db.NodeTransportManagedAgent, EnrollmentState: db.NodeEnrollmentStatePending,
			CreatedAt: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
		afterPreflightRead(t, store, func() error {
			if err := store.DeleteNode(ctx, id); err != nil {
				return err
			}
			return store.InNodeControlTx(ctx, func(txCtx context.Context) error {
				return store.ReserveManagedEnrollmentNode(txCtx, id, "Replacement node")
			})
		})
		_, err := svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{Id: id, MaxServers: int32Ptr(7)}))
		if connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("edit of a replacement node = %v, want aborted", err)
		}
		node, err := store.GetNode(ctx, id)
		if err != nil || node.Name != "Replacement node" || node.MaxServers != 0 {
			t.Fatalf("replacement node settings changed: %v", err)
		}
	})
	t.Run("TLS clear confirmation predates rename", func(t *testing.T) {
		ctx := t.Context()
		store := newNodeFileStore(t)
		svc := NewNodeService(store, nil, logger.New())
		node := createTLSNodeFixture(t, svc)
		before, err := store.GetNode(ctx, node.Id)
		if err != nil {
			t.Fatal(err)
		}
		afterPreflightRead(t, store, func() error {
			_, err := store.EditNode(ctx, node.Id, func(current *db.Node) ([]string, error) {
				current.Name = "Renamed node"
				return []string{"name"}, nil
			})
			return err
		})
		err = svc.ClearNodeTLSCredentials(ctx, node.Id, NodeTLSClearAction{
			OperatorID: "op", OperatorCanUpdateNode: true, TargetNodeName: node.Name,
			ConfirmationPhrase: NodeTLSClearConfirmationPhrase,
		})
		if !errors.Is(err, ErrNodeTLSClearRefused) {
			t.Fatalf("TLS clear of a renamed node = %v, want refusal", err)
		}
		after, err := store.GetNode(ctx, node.Id)
		if err != nil || after.Name != "Renamed node" || after.EndpointGeneration != before.EndpointGeneration ||
			after.TLSCACert != before.TLSCACert || after.TLSCert != before.TLSCert || after.TLSKey != before.TLSKey {
			t.Fatalf("TLS state changed after a refused clear: %v", err)
		}
	})
}

// TestNodeMovedDuringItsCheckIsNotReportedOnline moves a node to another
// address while its daemon answers a check, once for the ping of an operator
// and once for the check of a migration's target.
func TestNodeMovedDuringItsCheckIsNotReportedOnline(t *testing.T) {
	const wantReason = "the node was removed or changed during the check"
	f := newMigrationFixture(t)
	ctx := context.Background()
	target, err := f.store.GetNode(ctx, "node-2")
	if err != nil {
		t.Fatal(err)
	}
	var moves atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/info"):
			if moves.CompareAndSwap(1, 0) {
				if err := f.store.UpdateNode(ctx, target); err != nil {
					t.Errorf("move the node: %v", err)
				}
			}
			_, _ = w.Write([]byte(`{"ID":"daemon-a","MemTotal":2147483648}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(api.Close)
	// Both forms of the address lead to the same daemon.
	address := strings.TrimPrefix(api.URL, "http://")
	target.Host = "tcp://" + address
	if err := f.store.UpdateNode(ctx, target); err != nil {
		t.Fatal(err)
	}
	pool := docker.NewClientPool(f.store, nil, logger.New())
	t.Cleanup(func() { _ = pool.Close() })

	target.Host = address
	moves.Store(1)
	res, err := NewNodeService(f.store, pool, logger.New()).PingNode(ctx, connect.NewRequest(&v1.PingNodeRequest{Id: target.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Success || res.Msg.Status == v1.NodeStatus_NODE_STATUS_ONLINE || !strings.Contains(res.Msg.Message, wantReason) {
		t.Fatalf("ping = %+v, want a failure that says %q", res.Msg, wantReason)
	}

	target.Host = "tcp://" + address
	moves.Store(1)
	f.svc.pool = pool
	_, err = f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{Id: f.server.ID, TargetNodeId: target.ID}))
	if connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), wantReason) {
		t.Fatalf("migration = %v, want unavailable that says %q", err, wantReason)
	}
	if server, err := f.store.GetServer(ctx, f.server.ID); err != nil || server.NodeID != "node-1" {
		t.Fatalf("server after the refusal = %+v, %v", server, err)
	}
}
