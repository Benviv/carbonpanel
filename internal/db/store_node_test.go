// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/config"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return newTestStoreWithMaxConnections(t, 0)
}

func newTestStoreWithMaxConnections(t *testing.T, maxConnections int) *Store {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Path:           dbPath,
			AutoMigrate:    true,
			MaxConnections: maxConnections,
		},
		Docker: config.DockerConfig{
			Host: "unix:///var/run/docker.sock",
		},
	}

	store, err := NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	return store
}

func TestStore_NodeCRUD(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer store.Close()

	// 1. Fresh installs seed no phantom default node
	nodes, err := store.ListNodes(ctx)
	if err != nil {
		t.Fatalf("failed to list nodes: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("expected zero nodes on a fresh DB, got %d", len(nodes))
	}
	if _, err := store.GetNode(ctx, "default"); err == nil {
		t.Fatalf("expected error getting phantom default node, got nil")
	}

	// 2. Local nodes are protected from deletion
	localNode := &Node{
		ID:      "node-local-1",
		Name:    "Local Daemon",
		Host:    "unix:///var/run/docker.sock",
		Enabled: true,
		Status:  NodeStatusOnline,
		IsLocal: true,
	}
	if err := store.CreateNode(ctx, localNode); err != nil {
		t.Fatalf("failed to create local node: %v", err)
	}
	if err := store.DeleteNode(ctx, "node-local-1"); err == nil {
		t.Fatalf("expected error deleting local node, got nil")
	}
	// Remove the fixture directly so later counts stay predictable
	if err := store.DB().Delete(&Node{}, "id = ?", "node-local-1").Error; err != nil {
		t.Fatalf("failed to clean up local node fixture: %v", err)
	}

	// 3. Create a custom remote node
	newNode := &Node{
		ID:           "node-remote-1",
		Name:         "Worker 1",
		Host:         "tcp://192.168.1.100:2376",
		AdvertisedIP: "192.168.1.100",
		MaxMemoryMB:  16384,
		MaxServers:   10,
		Enabled:      true,
		Status:       NodeStatusOnline,
		IsLocal:      false,
	}
	if err := store.CreateNode(ctx, newNode); err != nil {
		t.Fatalf("failed to create node: %v", err)
	}

	// 4. Get the node
	fetched, err := store.GetNode(ctx, "node-remote-1")
	if err != nil {
		t.Fatalf("failed to get node: %v", err)
	}
	if fetched.Name != "Worker 1" || fetched.MaxMemoryMB != 16384 {
		t.Fatalf("fetched node mismatch: %+v", fetched)
	}

	// 5. Update the node
	fetched.MaxServers = 20
	fetched.Status = NodeStatusOffline
	if err := store.UpdateNode(ctx, fetched); err != nil {
		t.Fatalf("failed to update node: %v", err)
	}

	updated, err := store.GetNode(ctx, "node-remote-1")
	if err != nil {
		t.Fatalf("failed to get updated node: %v", err)
	}
	if updated.MaxServers != 20 || updated.Status != NodeStatusOffline {
		t.Fatalf("updated node mismatch: %+v", updated)
	}

	// 6. List nodes
	nodes, err = store.ListNodes(ctx)
	if err != nil {
		t.Fatalf("failed to list nodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(nodes))
	}

	// 7. Attach a server to this node and check DeleteNode prevention
	server := &Server{
		ID:        "server-node-1",
		Name:      "Test Server",
		ModLoader: ModLoaderVanilla,
		MCVersion: "1.20.4",
		NodeID:    "node-remote-1",
		Status:    StatusRunning,
		Memory:    4096,
		DataPath:  "/tmp/server-data",
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	if err := store.DeleteNode(ctx, "node-remote-1"); err == nil {
		t.Fatalf("expected error deleting node with attached servers, got nil")
	}

	// Check Node Stats
	mem, count, running, err := store.GetNodeStats(ctx, "node-remote-1")
	if err != nil {
		t.Fatalf("GetNodeStats failed: %v", err)
	}
	if mem != 4096 || count != 1 || running != 1 {
		t.Fatalf("unexpected node stats: mem=%d, count=%d, running=%d", mem, count, running)
	}

	runningMem, err := store.GetNodeRunningMemoryMB(ctx, "node-remote-1")
	if err != nil {
		t.Fatalf("GetNodeRunningMemoryMB failed: %v", err)
	}
	if runningMem != 4096 {
		t.Fatalf("expected running memory 4096, got %d", runningMem)
	}

	stoppedServer := &Server{
		ID:        "server-node-stopped",
		Name:      "Stopped Server",
		ModLoader: ModLoaderVanilla,
		MCVersion: "1.20.4",
		NodeID:    "node-remote-1",
		Status:    StatusStopped,
		Memory:    2048,
		DataPath:  "/tmp/server-stopped",
	}
	if err := store.CreateServer(ctx, stoppedServer); err != nil {
		t.Fatalf("failed to create stopped server: %v", err)
	}
	runningMemAfter, err := store.GetNodeRunningMemoryMB(ctx, "node-remote-1")
	if err != nil {
		t.Fatalf("GetNodeRunningMemoryMB after stopped server failed: %v", err)
	}
	if runningMemAfter != 4096 {
		t.Fatalf("expected running memory to remain 4096, got %d", runningMemAfter)
	}

	// Check ListNodesWithStats
	nodesWithStats, err := store.ListNodesWithStats(ctx)
	if err != nil {
		t.Fatalf("ListNodesWithStats failed: %v", err)
	}
	var foundRemote bool
	for _, n := range nodesWithStats {
		if n.ID == "node-remote-1" {
			foundRemote = true
			if n.AllocatedMemoryMB != 6144 || n.ServerCount != 2 || n.RunningCount != 1 {
				t.Fatalf("node-remote-1 stats mismatch in ListNodesWithStats: %+v", n)
			}
		}
	}
	if !foundRemote {
		t.Fatalf("node-remote-1 not found in ListNodesWithStats")
	}

	// Delete both servers, then deleting node should succeed
	if err := store.DeleteServer(ctx, "server-node-1"); err != nil {
		t.Fatalf("failed to delete server-node-1: %v", err)
	}
	if err := store.DeleteServer(ctx, "server-node-stopped"); err != nil {
		t.Fatalf("failed to delete server-node-stopped: %v", err)
	}

	if err := store.DeleteNode(ctx, "node-remote-1"); err != nil {
		t.Fatalf("failed to delete node after removing server: %v", err)
	}

	// Verify it's gone
	_, err = store.GetNode(ctx, "node-remote-1")
	if err == nil {
		t.Fatalf("expected error getting deleted node, got nil")
	}
}

// TestRecordNodeCheckMatchesTheRowThatWasChecked covers what a check of a node
// may find in the row by the time it saves its result.
func TestRecordNodeCheckMatchesTheRowThatWasChecked(t *testing.T) {
	heartbeat := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		found   Node           // what the check adds to the row it read
		stored  map[string]any // what the row holds before the check
		between map[string]any // what changes while the check runs
		dropped bool
	}{
		{name: "first daemon", found: Node{Status: NodeStatusOnline, DaemonID: "a"}},
		{name: "older row without a generation or daemon", found: Node{Status: NodeStatusOnline, DaemonID: "a"},
			stored: map[string]any{"endpoint_generation": nil, "daemon_id": nil}},
		{name: "same daemon accepted meanwhile", found: Node{Status: NodeStatusOnline, DaemonID: "a"}, between: map[string]any{"daemon_id": "a"}},
		{name: "another daemon accepted meanwhile", found: Node{Status: NodeStatusOnline, DaemonID: "a"}, between: map[string]any{"daemon_id": "b"}, dropped: true},
		{name: "offline, daemon accepted meanwhile", found: Node{Status: NodeStatusOffline}, between: map[string]any{"daemon_id": "b"}},
		{name: "another endpoint", found: Node{Status: NodeStatusOffline}, between: map[string]any{"endpoint_generation": 2}, dropped: true},
		{name: "fresh managed endpoint at the same generation", found: Node{Status: NodeStatusOnline, DaemonID: "a"},
			between: map[string]any{"host": NodeAgentEndpointPrefix + "n", "transport": NodeTransportManagedAgent, "enrollment_state": NodeEnrollmentStatePending}, dropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			defer func() { _ = store.Close() }()
			if err := store.CreateNode(ctx, &Node{ID: "n", Name: "n", Host: "tcp://10.0.0.2:2375", Status: NodeStatusError}); err != nil {
				t.Fatal(err)
			}
			change := func(columns map[string]any) {
				if columns == nil {
					return
				}
				if err := store.DB().Model(&Node{}).Where("id = ?", "n").Updates(columns).Error; err != nil {
					t.Fatal(err)
				}
			}
			change(tc.stored)
			checked, err := store.GetNode(ctx, "n")
			if err != nil {
				t.Fatal(err)
			}
			change(tc.between)
			before, err := store.GetNode(ctx, "n")
			if err != nil {
				t.Fatal(err)
			}
			checked.Status, checked.DaemonID, checked.LastHeartbeat = tc.found.Status, tc.found.DaemonID, &heartbeat
			err = store.RecordNodeCheck(ctx, checked)
			if tc.dropped != errors.Is(err, ErrNodeCheckSuperseded) || !tc.dropped && err != nil {
				t.Fatalf("RecordNodeCheck = %v, want dropped %v", err, tc.dropped)
			}
			want := *before
			if !tc.dropped {
				want.Status = tc.found.Status
				if tc.found.Status == NodeStatusOnline {
					want.DaemonID, want.LastHeartbeat = tc.found.DaemonID, &heartbeat
				}
			}
			got, err := store.GetNode(ctx, "n")
			if err != nil {
				t.Fatal(err)
			}
			want.UpdatedAt = got.UpdatedAt
			if !reflect.DeepEqual(want, *got) {
				t.Fatalf("node = %+v, want %+v", *got, want)
			}
		})
	}
}

// TestPinNodeDaemonAcceptsAnOlderRow: a row from a release without the daemon
// column holds NULL there, and a check that fails does not fill it in.
func TestPinNodeDaemonAcceptsAnOlderRow(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	node := &Node{ID: "n", Name: "n", Host: "tcp://10.0.0.2:2375", Enabled: true,
		Transport: NodeTransportManagedAgent, EnrollmentState: NodeEnrollmentStateActive, Status: NodeStatusOffline}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Model(&Node{}).Where("id = ?", "n").Update("daemon_id", nil).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.RecordNodeCheck(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := store.PinNodeDaemon(ctx, "n", "a"); err != nil {
		t.Fatalf("first daemon: %v", err)
	}
	if err := store.PinNodeDaemon(ctx, "n", "b"); !errors.Is(err, ErrNodeDaemonMismatch) {
		t.Fatalf("another daemon = %v, want ErrNodeDaemonMismatch", err)
	}
}

func TestRecordNodeHealthFencesEnrollment(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	const nodeID, previousID, currentID, daemonID = "managed-node", "previous", "current", "private-engine"
	if err := store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		if err := store.ReserveManagedEnrollmentNode(txCtx, nodeID, "Managed node"); err != nil {
			return err
		}
		return store.RecordNodeEnrollmentPending(txCtx, nodeID, previousID, 1, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateNodeEnrollment(ctx, nodeID, previousID, 1, 1, "previous-key"); err != nil {
		t.Fatal(err)
	}
	if err := store.PinNodeDaemon(ctx, nodeID, daemonID); err != nil {
		t.Fatal(err)
	}
	previous, err := store.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeNodeEnrollment(ctx, nodeID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordNodeEnrollmentPending(ctx, nodeID, currentID, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateNodeEnrollment(ctx, nodeID, currentID, 1, 2, "current-key"); err != nil {
		t.Fatal(err)
	}
	read := func(t *testing.T) *Node {
		t.Helper()
		node, err := store.GetNode(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		return node
	}
	observed := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name         string
		enrollmentID string
		generation   int64
	}{
		{"previous enrollment", previous.EnrollmentID, previous.CredentialGeneration},
		{"different enrollment ID", previous.EnrollmentID, 2},
		{"different credential generation", currentID, previous.CredentialGeneration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := read(t)
			if err := store.RecordNodeHealth(ctx, nodeID, tc.enrollmentID, daemonID, tc.generation, true, observed, 3, "{}", NodeTransportManagedAgent); !errors.Is(err, ErrNodeDaemonMismatch) {
				t.Errorf("stale health write = %v, want ErrNodeDaemonMismatch", err)
			}
			if after := read(t); !reflect.DeepEqual(before, after) {
				t.Error("stale health write changed the renewed node")
			}
		})
	}
	if err := store.RecordNodeHealth(ctx, nodeID, currentID, daemonID, 2, true, observed, 2, "{}", NodeTransportManagedAgent); err != nil {
		t.Fatal(err)
	}
	current := read(t)
	if current.Status != NodeStatusOnline || current.LastHeartbeat == nil || !current.LastHeartbeat.Equal(observed) ||
		current.ProtocolVersion != 2 || current.CapabilityOwner != NodeTransportManagedAgent ||
		current.EnrollmentID != currentID || current.CredentialGeneration != 2 || current.DaemonID != daemonID {
		t.Fatal("current credential did not refresh health and retain the enrolled identity")
	}
}

func TestManagedNodeSettingsKeepCurrentControlState(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	const id, enrollment = "new-managed-node", "pending-enrollment"
	if err := store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		if err := store.ReserveManagedEnrollmentNode(txCtx, id, "Before edit"); err != nil {
			return err
		}
		expires := time.Now().Add(time.Hour)
		return store.RecordNodeEnrollmentPending(txCtx, id, enrollment, 1, &expires)
	}); err != nil {
		t.Fatal(err)
	}

	// The operator reads a pending row. The claim and heartbeat finish before
	// the request saves the proposed settings.
	pending, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateNodeEnrollment(ctx, id, enrollment, 1, 1, "approved-key"); err != nil {
		t.Fatal(err)
	}
	if err := store.PinNodeDaemon(ctx, id, "private-engine"); err != nil {
		t.Fatal(err)
	}
	heartbeat := time.Now().UTC().Truncate(time.Second)
	if err := store.RecordNodeHealth(ctx, id, enrollment, "private-engine", 1, true, heartbeat, 2, "{}", "managed_agent"); err != nil {
		t.Fatal(err)
	}
	pending.Name = "After claim"
	pending.MaxServers = 11
	if err := store.UpdateNode(ctx, pending); err != nil {
		t.Fatal(err)
	}
	active, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if active.Name != "After claim" || active.MaxServers != 11 ||
		active.EnrollmentState != NodeEnrollmentStateActive || active.EnrollmentExpiresAt != nil ||
		active.EnrollmentID != enrollment || active.KeyFingerprint != "approved-key" || active.CredentialGeneration != 1 ||
		active.ProtocolVersion != 2 || active.CapabilityOwner != "managed_agent" || active.DaemonID != "private-engine" ||
		active.Status != NodeStatusOnline || active.LastHeartbeat == nil || !active.LastHeartbeat.Equal(heartbeat) {
		t.Fatalf("settings edit lost claimed identity or heartbeat: %+v", active)
	}
	if pending.EnrollmentState != active.EnrollmentState || pending.Status != active.Status {
		t.Fatal("settings response retained a stale node projection")
	}
	if err := store.RevokeNodeEnrollment(ctx, id); err != nil {
		t.Fatal(err)
	}
	active.Name = "After revocation"
	if err := store.UpdateNode(ctx, active); err != nil {
		t.Fatal(err)
	}
	revoked, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.Name != "After revocation" || revoked.EnrollmentState != NodeEnrollmentStateRevoked || revoked.Status != NodeStatusOffline {
		t.Fatalf("settings edit lost revoked state: %+v", revoked)
	}
}

func TestManagedNodeSettingsRejectReplacementWithSameID(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	const id = "reused-managed-node"
	if err := store.CreateNode(ctx, &Node{
		ID: id, Name: "Original", Host: NodeAgentEndpointPrefix + id, Enabled: true,
		Transport: NodeTransportManagedAgent, EnrollmentState: NodeEnrollmentStatePending,
		CreatedAt: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	stale, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteNode(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		if err := store.ReserveManagedEnrollmentNode(txCtx, id, "Replacement"); err != nil {
			return err
		}
		return store.RecordNodeEnrollmentPending(txCtx, id, "replacement-enrollment", 1, nil)
	}); err != nil {
		t.Fatal(err)
	}
	stale.Name = "Stale settings"
	if err := store.UpdateNode(ctx, stale); !errors.Is(err, ErrNodeUpdateConflict) {
		t.Fatalf("stale settings = %v, want conflict", err)
	}
	replacement, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Name != "Replacement" || replacement.EnrollmentID != "replacement-enrollment" {
		t.Fatalf("stale update changed the replacement: %+v", replacement)
	}
}

// TestUpdateNodeGivesEachEndpointItsOwnGeneration lets a second change of the
// address start after the first one read the row.
func TestUpdateNodeGivesEachEndpointItsOwnGeneration(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	if err := store.CreateNode(ctx, &Node{ID: "n", Name: "n", Host: "tcp://10.0.0.1:2375"}); err != nil {
		t.Fatal(err)
	}
	read := func() *Node {
		node, err := store.GetNode(ctx, "n")
		if err != nil {
			t.Fatal(err)
		}
		return node
	}
	first, second := read(), read()
	first.Host, second.Host = "tcp://10.0.0.2:2375", "tcp://10.0.0.3:2375"

	var started atomic.Bool
	secondDone := make(chan error, 1)
	if err := store.DB().Callback().Query().After("gorm:query").Register("test:overlap", func(tx *gorm.DB) {
		if tx.Statement.Table != "nodes" || !started.CompareAndSwap(false, true) {
			return
		}
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			secondDone <- store.UpdateNode(ctx, second)
		}()
		select {
		case <-finished:
		case <-time.After(300 * time.Millisecond): // it waits for the first one
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateNode(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if first.EndpointGeneration == second.EndpointGeneration {
		t.Fatalf("both endpoints have generation %d", first.EndpointGeneration)
	}
	if got := read(); got.EndpointGeneration != 3 {
		t.Fatalf("generation after two changes = %d, want 3", got.EndpointGeneration)
	}
	if err := store.DeleteNode(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateNode(ctx, first); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("update of a deleted node = %v, want ErrNodeNotFound", err)
	}
	if _, err := store.GetNode(ctx, "n"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("read after the update = %v, want ErrNodeNotFound", err)
	}
}

// TestRecordNodeTimeout: one node timed out, and another is next to it. A row
// from an older version has no generation and no transport.
func TestRecordNodeTimeout(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, meanwhile string
		want            NodeStatus
	}{
		{"same node", "SELECT 1", NodeStatusOffline},
		{"row of an older version", "UPDATE nodes SET endpoint_generation = NULL, transport = NULL", NodeStatusOffline},
		{"deleted", "DELETE FROM nodes WHERE id = 'n'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			defer func() { _ = store.Close() }()
			for _, id := range []string{"m", "n", "o"} {
				if err := store.CreateNode(ctx, &Node{ID: id, Name: id, Host: "tcp://10.0.0.1:2375", Status: NodeStatusOnline}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.DB().Exec(tc.meanwhile).Error; err != nil {
				t.Fatal(err)
			}
			checked, err := store.GetNode(ctx, "n")
			if err != nil {
				checked = &Node{ID: "n", EndpointGeneration: 1}
			}
			if err := store.RecordNodeTimeout(ctx, checked); err != nil {
				t.Fatal(err)
			}
			nodes, err := store.ListNodes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]NodeStatus{}
			for _, node := range nodes {
				got[node.ID] = node.Status
			}
			if got["n"] != tc.want || got["m"] != NodeStatusOnline || got["o"] != NodeStatusOnline {
				t.Fatalf("status after the timeout = %v, want %q for n and online for the others", got, tc.want)
			}
		})
	}
}
