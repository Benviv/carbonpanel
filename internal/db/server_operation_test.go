// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestServerOperationJournalLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	op, reused, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "start", "digest-1")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	if reused {
		t.Fatal("first begin must not report reuse")
	}
	if op.Phase != ServerOperationPrepared || op.ActiveServer == nil {
		t.Fatalf("new operation = phase %q active %v, want prepared and active", op.Phase, op.ActiveServer)
	}

	// The same request key and payload resolves to the same operation.
	again, reused, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "start", "digest-1")
	if err != nil {
		t.Fatalf("repeated BeginServerOperation: %v", err)
	}
	if !reused || again.ID != op.ID {
		t.Fatalf("repeat = (%s, reused=%v), want (%s, reused=true)", again.ID, reused, op.ID)
	}

	// A reused key with a different payload is a conflict, not a second operation.
	if _, _, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "start", "digest-2"); err == nil {
		t.Fatal("expected a changed payload with the same request key to conflict")
	}

	// One server can only have one active operation.
	if _, _, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-2", "stop", "digest-3"); !errors.Is(err, ErrActiveOperation) {
		t.Fatalf("second active operation = %v, want ErrActiveOperation", err)
	}

	// The active operation blocks the server until it is finalized.
	if err := store.AssertNoServerOperation(ctx, "srv-1"); err == nil {
		t.Fatal("expected an active operation to be reported")
	}
	active, err := store.ListActiveServerOperations(ctx)
	if err != nil {
		t.Fatalf("ListActiveServerOperations: %v", err)
	}
	if len(active) != 1 || active[0].ID != op.ID {
		t.Fatalf("active operations = %+v, want just %s", active, op.ID)
	}

	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationPrepared, ServerOperationExecuting, ""); err != nil {
		t.Fatalf("advance to executing: %v", err)
	}
	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationExecuting, ServerOperationComplete, ""); err != nil {
		t.Fatalf("advance to complete: %v", err)
	}

	if err := store.AssertNoServerOperation(ctx, "srv-1"); err != nil {
		t.Fatalf("completed operation still blocks the server: %v", err)
	}
	active, err = store.ListActiveServerOperations(ctx)
	if err != nil {
		t.Fatalf("ListActiveServerOperations after completion: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("active operations after completion = %+v, want none", active)
	}
}

func TestNoteActiveServerOperationKeepsTheLock(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	op, _, err := store.BeginServerOperation(ctx, "srv-note", "node-1", "", "key-1", "delete", "digest")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	const detail = "delete was interrupted; confirm the container and the world before trying again."
	if err := store.NoteActiveServerOperation(ctx, op.ID, detail); err != nil {
		t.Fatalf("NoteActiveServerOperation: %v", err)
	}
	if err := store.AssertNoServerOperation(ctx, "srv-note"); err == nil {
		t.Fatal("noting the next action released the lock")
	}
	got, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if got.Phase != ServerOperationPrepared || got.LastError != detail || got.ActiveServer == nil {
		t.Fatalf("noted operation = %+v", got)
	}
}

func TestAdvanceServerOperationRejectsStalePhase(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	op, _, err := store.BeginServerOperation(ctx, "srv-2", "node-1", "", "key-1", "start", "digest")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}

	// The caller must advance from the phase it believes the operation is in;
	// a stale from-phase is rejected so two attempts cannot both finalize.
	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationExecuting, ServerOperationComplete, ""); err == nil {
		t.Fatal("expected a stale from-phase to be rejected")
	}
	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationPrepared, ServerOperationExecuting, ""); err != nil {
		t.Fatalf("advance from the current phase: %v", err)
	}
}

func TestOperationRecordsTheEndpointGeneration(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	node := &Node{ID: "node-gen", Name: "Gen", Host: "tcp://10.0.0.2:2375", Enabled: true, Status: NodeStatusOnline, DaemonID: "daemon-a"}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if node.EndpointGeneration != 1 {
		t.Fatalf("create generation = %d, want 1", node.EndpointGeneration)
	}

	op, _, err := store.BeginServerOperation(ctx, "srv-gen", node.ID, "c1", "key-1", "start", "digest")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	if op.EndpointGeneration != 1 || op.DaemonID != "daemon-a" {
		t.Fatalf("operation identity = generation %d daemon %q, want 1 and daemon-a", op.EndpointGeneration, op.DaemonID)
	}

	node.Status = NodeStatusOffline
	if err := store.UpdateNode(ctx, node); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if node.EndpointGeneration != 1 {
		t.Fatalf("status update generation = %d, want 1", node.EndpointGeneration)
	}

	node.Host = "tcp://10.0.0.3:2375"
	if err := store.UpdateNode(ctx, node); err != nil {
		t.Fatalf("host update: %v", err)
	}
	if node.EndpointGeneration != 2 {
		t.Fatalf("host update generation = %d, want 2", node.EndpointGeneration)
	}
	if _, _, err := store.BeginServerOperation(ctx, "srv-gen", node.ID, "c1", "key-1", "start", "digest"); err == nil {
		t.Fatal("same request key must conflict after the endpoint generation changes")
	}

	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationPrepared, ServerOperationExecuting, ""); err != nil {
		t.Fatalf("advance to executing: %v", err)
	}
	if err := store.AdvanceServerOperation(ctx, op.ID, ServerOperationExecuting, ServerOperationComplete, ""); err != nil {
		t.Fatalf("advance to complete: %v", err)
	}
	next, _, err := store.BeginServerOperation(ctx, "srv-gen", node.ID, "c1", "key-2", "start", "digest-2")
	if err != nil {
		t.Fatalf("BeginServerOperation after generation bump: %v", err)
	}
	if next.EndpointGeneration != 2 || next.DaemonID != "daemon-a" {
		t.Fatalf("new operation identity = generation %d daemon %q, want 2 and daemon-a", next.EndpointGeneration, next.DaemonID)
	}

	node.DaemonID = "daemon-b"
	if err := store.UpdateNode(ctx, node); err != nil {
		t.Fatalf("daemon id update: %v", err)
	}
	if node.EndpointGeneration != 2 {
		t.Fatalf("daemon id update generation = %d, want 2", node.EndpointGeneration)
	}
	if _, _, err := store.BeginServerOperation(ctx, "srv-gen", node.ID, "c1", "key-2", "start", "digest-2"); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("repeat after daemon change = %v, want an identity conflict", err)
	}
}

func TestRecoverServerOperationComparesTheBinding(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		binding ServerBinding
		change  func(t *testing.T, store *Store) // after the binding was accepted
		want    bool
	}{
		{"unchanged", ServerBinding{"node-1", 1, "daemon-1"}, nil, true},
		{"node without a daemon ID when accepted", ServerBinding{"node-1", 1, ""}, nil, true},
		{"no endpoint accepted", ServerBinding{NodeID: "node-1"}, nil, true},
		{"node row lost its daemon ID", ServerBinding{"node-1", 1, "daemon-1"}, editTestNode(func(n *Node) { n.DaemonID = "" }), true},
		{"node renamed", ServerBinding{"node-1", 1, "daemon-1"}, editTestNode(func(n *Node) { n.Name = "renamed" }), true},
		{"node host edited", ServerBinding{"node-1", 1, "daemon-1"}, editTestNode(func(n *Node) { n.Host = "tcp://127.0.0.1:2" }), false},
		{"node certificate edited", ServerBinding{"node-1", 1, "daemon-1"}, editTestNode(func(n *Node) { n.TLSCACert = "ca" }), false},
		{"node daemon replaced", ServerBinding{"node-1", 1, "daemon-1"}, editTestNode(func(n *Node) { n.DaemonID = "daemon-2" }), false},
		{"another node accepted", ServerBinding{"node-2", 1, ""}, nil, false},
		{"another node accepted without an endpoint", ServerBinding{NodeID: "node-2"}, nil, false},
		{"no node accepted", ServerBinding{}, nil, false},
		{"node row deleted", ServerBinding{"node-1", 1, "daemon-1"}, func(t *testing.T, store *Store) {
			if err := store.db.Delete(&Node{}, "id = ?", "node-1").Error; err != nil {
				t.Fatal(err)
			}
		}, false},
		{"server row deleted", ServerBinding{"node-1", 1, "daemon-1"}, func(t *testing.T, store *Store) {
			if err := store.db.Delete(&Server{}, "id = ?", "srv-1").Error; err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			defer func() { _ = store.Close() }()
			for _, id := range []string{"node-1", "node-2"} {
				if err := store.CreateNode(ctx, &Node{ID: id, Name: id, Host: "tcp://127.0.0.1:1", Enabled: true, DaemonID: "daemon-1"}); err != nil {
					t.Fatalf("CreateNode: %v", err)
				}
			}
			for server, node := range map[string]string{"srv-1": "node-1", "srv-2": "node-2"} {
				if err := store.CreateServer(ctx, &Server{ID: server, Name: server, NodeID: node}); err != nil {
					t.Fatalf("CreateServer: %v", err)
				}
			}
			op, _, err := store.BeginServerOperation(ctx, "srv-1", "node-1", "cont-1", "key-1", "start", "digest-1")
			if err != nil {
				t.Fatalf("BeginServerOperation: %v", err)
			}
			if tc.change != nil {
				tc.change(t, store)
			}
			err = store.RecoverServerOperation(ctx, op.ID, ServerOperationPrepared, "observed", tc.binding)
			got, getErr := store.GetServerOperation(ctx, op.ID)
			if getErr != nil {
				t.Fatalf("GetServerOperation: %v", getErr)
			}
			released := got.ActiveServer == nil && got.Phase == ServerOperationRecovered && got.LastError == "observed"
			untouched := got.ActiveServer != nil && got.Phase == ServerOperationPrepared && got.LastError == ""
			if (err == nil) != tc.want || released != tc.want || untouched == tc.want {
				t.Fatalf("err = %v, operation = %+v, want released = %v", err, got, tc.want)
			}
		})
	}
}

func editTestNode(edit func(*Node)) func(*testing.T, *Store) {
	return func(t *testing.T, store *Store) {
		t.Helper()
		node, err := store.GetNode(context.Background(), "node-1")
		if err != nil {
			t.Fatalf("GetNode: %v", err)
		}
		edit(node)
		if err := store.UpdateNode(context.Background(), node); err != nil {
			t.Fatalf("UpdateNode: %v", err)
		}
	}
}

// A release needs the phase it was decided on, and an operation still holding
// its lock.
func TestRecoverServerOperationNeedsTheActivePhase(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	if err := store.CreateServer(ctx, &Server{ID: "srv-1", Name: "srv-1", NodeID: "default"}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	op, _, err := store.BeginServerOperation(ctx, "srv-1", "default", "cont-1", "key-1", "start", "digest-1")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	binding := ServerBinding{NodeID: "default"}
	if err := store.RecoverServerOperation(ctx, op.ID, ServerOperationExecuting, "observed", binding); err == nil {
		t.Fatal("released from a phase the operation is not in")
	}
	if err := store.ResolveServerOperation(ctx, op.ID, "by an operator"); err != nil {
		t.Fatalf("ResolveServerOperation: %v", err)
	}
	if err := store.RecoverServerOperation(ctx, op.ID, ServerOperationRecovered, "observed", binding); err == nil {
		t.Fatal("released an operation that no longer holds its lock")
	}
}
