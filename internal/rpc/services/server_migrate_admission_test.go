// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// migrateWhileNodeGateHeld holds one node's gate, starts a migration from
// node-1 to node-2 and returns how it ends. It must run in a synctest bubble.
//
// A migration reads the server and both nodes and records its journal entry
// before it reaches the node gates, so a wall-clock deadline can expire during
// those writes on a slow host and report a different error. The bubble's clock
// moves only when every goroutine is blocked, so here the deadline cannot pass
// before the migration is waiting on the held gate.
func migrateWhileNodeGateHeld(t *testing.T, f *migrationFixture, heldNode string) error {
	t.Helper()
	assertSourceAuthoritative := func(when string) {
		t.Helper()
		if files := f.worldFiles(t, f.worldB); len(files) != 0 {
			t.Fatalf("%s: migration transferred world files: %v", when, files)
		}
		got, err := f.store.GetServer(context.Background(), "server-1")
		if err != nil || got.NodeID != "node-1" || got.ContainerID != "container-old-123" {
			t.Fatalf("%s: migration changed server identity: %+v, %v", when, got, err)
		}
	}

	release, err := f.svc.admission.Acquire(context.Background(), heldNode)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, callErr := f.svc.MigrateServer(ctx, connect.NewRequest(&v1.MigrateServerRequest{
			Id:           "server-1",
			TargetNodeId: "node-2",
			Force:        boolPtr(true),
		}))
		result <- callErr
	}()

	// Wait returns once the migration can go no further without the gate or
	// its deadline. It must still be running, with the source authoritative.
	synctest.Wait()
	select {
	case err := <-result:
		t.Fatalf("MigrateServer returned %v while the %s gate was held, want it to wait", err, heldNode)
	default:
	}
	assertSourceAuthoritative("while the " + heldNode + " gate is held")

	// The node never frees up for this caller: the wait ends as a refusal.
	err = <-result
	assertSourceAuthoritative("after the refusal")
	return err
}

// TestMigrateServerTargetNodeIsGated proves a migration contends on the target
// node's in-process admission gate before it transfers any world (OSS-405). A
// held target-node gate makes the RPC fail closed rather than start an
// unaccounted container there.
func TestMigrateServerTargetNodeIsGated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMigrationFixture(t)
		err := migrateWhileNodeGateHeld(t, f, "node-2")
		if err == nil || connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "node node-2 start admission") {
			t.Fatalf("MigrateServer error = %v, want deadline-exceeded target-node admission refusal", err)
		}
	})
}

// TestMigrateServerSourceNodeIsGated proves the source node is gated too, so a
// rollback that restarts the source container cannot start it ungated (OSS-405).
func TestMigrateServerSourceNodeIsGated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMigrationFixture(t)
		err := migrateWhileNodeGateHeld(t, f, "node-1")
		if err == nil || connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "node node-1 start admission") {
			t.Fatalf("MigrateServer error = %v, want deadline-exceeded source-node admission refusal", err)
		}
	})
}

// TestMigrationNodeGatesDedupeAliases proves two raw IDs that fold to the same
// canonical key are acquired once, not self-deadlocked against their own token.
func TestMigrationNodeGatesDedupeAliases(t *testing.T) {
	f := newMigrationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	release, err := f.svc.acquireMigrationNodeGates(ctx, "", "local")
	if err != nil {
		t.Fatalf("alias-colliding gates deadlocked or failed: %v", err)
	}
	release()
}
