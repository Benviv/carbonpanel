// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/athNdev/carbon-panel/internal/db"
)

// BindingStore reads the server and node rows that record which daemon an
// interrupted operation was allowed to mutate. *db.Store satisfies it; stores
// used by older callers may not, in which case recovery keeps its previous
// container-only behavior.
type BindingStore interface {
	GetServer(ctx context.Context, id string) (*db.Server, error)
	GetNode(ctx context.Context, id string) (*db.Node, error)
}

// stagedKind reports operation kinds whose recovery is owned by
// internal/staging. Operation recovery may hold their lock, but it must never
// release it: the staged batch and snapshot are reconciled by the staging
// pass, which re-checks the same binding gate.
func stagedKind(kind string) bool {
	return kind == "apply-batch" || kind == KindDiscardBatch
}

// bindingVerdict reports why an operation no longer belongs to the server's
// current node binding. changed means the lock must stay with no observation at
// all: observing the new daemon could release a lock that was taken against a
// different endpoint generation or daemon identity. unreadable marks a row read
// failure rather than a recorded mismatch: the lock still stays, but a later
// recovery pass must be allowed to decide once the store is readable again.
// binding is the current binding that was compared; its endpoint is empty when no
// node row was read.
type bindingVerdict struct {
	binding    db.ServerBinding
	reason     string
	changed    bool
	unreadable bool
}

func bindingReview(ctx context.Context, store any, op db.ServerOperation) bindingVerdict {
	bindings, ok := store.(BindingStore)
	if !ok {
		return bindingVerdict{}
	}

	server, err := bindings.GetServer(ctx, op.ServerID)
	if err != nil {
		if errors.Is(err, db.ErrServerNotFound) {
			return bindingVerdict{reason: fmt.Sprintf("server %s is no longer configured", op.ServerID), changed: true}
		}
		return bindingVerdict{reason: fmt.Sprintf("server binding for %s could not be read: %v", op.ServerID, err), changed: true, unreadable: true}
	}
	if server == nil {
		return bindingVerdict{reason: fmt.Sprintf("server %s is no longer configured", op.ServerID), changed: true}
	}
	binding := db.ServerBinding{NodeID: server.NodeID}
	if server.NodeID == "" {
		// Controller-local servers historically have no node binding at all;
		// their operation journal looks exactly like the pre-binding format.
		// An operation that names a different node is not local, though, and
		// observing the controller daemon says nothing about it.
		if localNodeBinding(op.NodeID) {
			return bindingVerdict{binding: binding}
		}
		return bindingVerdict{reason: fmt.Sprintf("server %s is configured locally but the operation belongs to a different node", op.ServerID), changed: true}
	}
	if op.NodeID == "" && localNodeBinding(server.NodeID) {
		// Legacy controller-local operation, now recorded against a
		// local node id. There is no old endpoint identity to compare.
		return bindingVerdict{binding: binding}
	}

	node, err := bindings.GetNode(ctx, server.NodeID)
	if err != nil {
		if errors.Is(err, db.ErrNodeNotFound) {
			return missingNodeReview(op, server.NodeID)
		}
		return bindingVerdict{reason: fmt.Sprintf("node binding for server %s could not be read: %v", op.ServerID, err), changed: true, unreadable: true}
	}
	if node == nil {
		return missingNodeReview(op, server.NodeID)
	}
	// A legacy local alias, or no recorded node at all, and a canonical
	// controller-local node row address the same daemon, so the alias upgrade
	// alone is not a node change.
	legacyLocal := node.IsLocal && localNodeBinding(op.NodeID)
	if node.ID != op.NodeID && !legacyLocal && (!localNodeBinding(node.ID) || !localNodeBinding(op.NodeID)) {
		return differentNode(op)
	}
	if op.EndpointGeneration != 0 && node.EndpointGeneration != 0 && op.EndpointGeneration != node.EndpointGeneration {
		return bindingVerdict{reason: fmt.Sprintf("the node for server %s is now at endpoint generation %d but the operation belongs to endpoint generation %d", op.ServerID, node.EndpointGeneration, op.EndpointGeneration), changed: true}
	}
	if op.DaemonID != "" && node.DaemonID != "" && op.DaemonID != node.DaemonID {
		return bindingVerdict{reason: fmt.Sprintf("the node for server %s now runs a different daemon identity than the operation recorded", op.ServerID), changed: true}
	}
	binding.EndpointGeneration, binding.DaemonID = node.EndpointGeneration, node.DaemonID
	return bindingVerdict{binding: binding}
}

// answeredElsewhere reports whether an observation came from a different remote
// node or endpoint generation than the operation recorded. As in bindingReview,
// a generation missing on either side is not compared. An observation that
// names no node is accepted.
func answeredElsewhere(op db.ServerOperation, observed Observed) bool {
	if observed.NodeID == "" {
		return false
	}
	if observed.NodeID != op.NodeID && (!localNodeBinding(observed.NodeID) || !localNodeBinding(op.NodeID)) {
		return true
	}
	return op.EndpointGeneration != 0 && observed.EndpointGeneration != 0 && op.EndpointGeneration != observed.EndpointGeneration
}

// checkDaemon asks the daemon that answered for its ID and returns an error
// unless it is the ID recorded for op or, if op has none, the one checked reads
// at op's own generation. A node's generation also changes when only its address
// or credentials do, so a new generation alone does not mean another daemon.
// With no ID in either there is nothing to compare, and the answer is accepted.
func checkDaemon(ctx context.Context, op db.ServerOperation, checked db.ServerBinding, observed Observed) error {
	want := op.DaemonID
	if want == "" && op.EndpointGeneration != 0 && op.EndpointGeneration == checked.EndpointGeneration {
		want = checked.DaemonID
	}
	if want == "" {
		return nil
	}
	if observed.Daemon == nil {
		return errors.New("the daemon that answered cannot be asked for its ID")
	}
	id, err := observed.Daemon.DaemonID(ctx)
	if err != nil {
		return fmt.Errorf("the daemon that answered did not give its ID: %w", err)
	}
	if id != want {
		return errors.New("another daemon answered")
	}
	return nil
}

// acceptAnswer returns the binding an observation counts for. checked is the
// binding that was compared before the daemon was asked. When the binding changed
// after that comparison, the answer is refused unless the same daemon gave it.
func acceptAnswer(ctx context.Context, op db.ServerOperation, checked db.ServerBinding, observed Observed) (db.ServerBinding, error) {
	if !answeredElsewhere(op, observed) {
		return checked, nil
	}
	if err := checkDaemon(ctx, op, checked, observed); err != nil {
		return db.ServerBinding{}, fmt.Errorf("its node changed while it was being checked: %w", err)
	}
	// The answer counts for the endpoint that gave it.
	checked.NodeID, checked.EndpointGeneration = observed.NodeID, observed.EndpointGeneration
	return checked, nil
}

// ObserveRecordedBinding observes the container of an interrupted operation and
// returns the binding the answer counts for. It fails when the server's binding
// is no longer the recorded one, and when another daemon answered. The caller
// must release the operation only while that binding still holds.
func ObserveRecordedBinding(ctx context.Context, store any, observer Observer, op db.ServerOperation) (Observed, db.ServerBinding, error) {
	verdict := bindingReview(ctx, store, op)
	if verdict.changed {
		return Observed{}, db.ServerBinding{}, fmt.Errorf("server %s no longer matches the recorded node binding: %s", op.ServerID, verdict.reason)
	}
	if observer == nil {
		return Observed{}, db.ServerBinding{}, errors.New("no container observer is configured")
	}
	observed, err := observer.Observe(ctx, op.ServerID, op.ContainerID)
	if err != nil {
		return Observed{}, db.ServerBinding{}, fmt.Errorf("observe container identity: %w", err)
	}
	binding, err := acceptAnswer(ctx, op, verdict.binding, observed)
	return observed, binding, err
}

// missingNodeReview preserves the controller-local path when no node row
// exists. A remote node id without a row is still left to the observer, whose
// locator fails closed instead of falling back to the local daemon.
func missingNodeReview(op db.ServerOperation, serverNodeID string) bindingVerdict {
	if serverNodeID == op.NodeID || (localNodeBinding(serverNodeID) && localNodeBinding(op.NodeID)) {
		return bindingVerdict{binding: db.ServerBinding{NodeID: serverNodeID}}
	}
	return differentNode(op)
}

func differentNode(op db.ServerOperation) bindingVerdict {
	if op.NodeID == "" {
		return bindingVerdict{reason: fmt.Sprintf("server %s now uses a different node and the operation has no recorded binding", op.ServerID), changed: true}
	}
	return bindingVerdict{reason: fmt.Sprintf("server %s now uses a different node than the operation recorded", op.ServerID), changed: true}
}

func localNodeBinding(nodeID string) bool {
	switch strings.ToLower(strings.TrimSpace(nodeID)) {
	case "", "local", "default":
		return true
	default:
		return false
	}
}

// ErrBindingMoved marks a server that is no longer bound to the node its
// operation recorded. Trying again does not change that.
var ErrBindingMoved = errors.New("server no longer matches the recorded node binding")

// CheckRecordedBinding returns an error when a staged operation recorded a node
// binding that is not the server's configured one, and wraps ErrBindingMoved
// unless a row could not be read. Staged discard recovery runs after operation
// recovery at startup and opens the server's current node, so it must apply this
// gate before touching a batch. A journal with no recorded binding can only
// belong to the controller-local daemon, so it passes while the server's node is
// local; once the server is assigned to a remote node the journal cannot be
// placed, and operation recovery already holds it.
func CheckRecordedBinding(ctx context.Context, store any, op db.ServerOperation) error {
	verdict := bindingReview(ctx, store, op)
	if !verdict.changed {
		return nil
	}
	if verdict.unreadable {
		return errors.New(verdict.reason)
	}
	return fmt.Errorf("%w: %s", ErrBindingMoved, verdict.reason)
}

func bindingHeldDetail(op db.ServerOperation, reason string) string {
	detail := "Operation no longer matches the server's node binding: " + reason + ". Review the operation before releasing the lock."
	if action := nextAction(op.Kind); action != "" {
		return action + " " + detail
	}
	return detail
}
