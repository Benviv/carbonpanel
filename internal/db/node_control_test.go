// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
)

func TestNodeControlGetNodeByEnrollmentID(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	// A legacy node has an empty enrollment_id and must never match blank lookups.
	legacy := &Node{
		ID:                 "legacy-node",
		Name:               "Legacy Node",
		Host:               "tcp://192.0.2.10:2376",
		EndpointGeneration: 1,
		Enabled:            true,
		Status:             NodeStatusOffline,
	}
	if err := store.CreateNode(ctx, legacy); err != nil {
		t.Fatalf("create legacy node: %v", err)
	}
	pending := &Node{
		ID:                 "pending-node",
		Name:               "Pending Node",
		Host:               "agent://pending-node",
		EndpointGeneration: 2,
		Enabled:            true,
		Status:             NodeStatusOffline,
	}
	if err := store.CreateNode(ctx, pending); err != nil {
		t.Fatalf("create pending node: %v", err)
	}
	expiresAt := time.Now().Add(time.Hour).UTC()
	if err := store.RecordNodeEnrollmentPending(ctx, pending.ID, "enr-123", pending.EndpointGeneration, &expiresAt); err != nil {
		t.Fatalf("record pending enrollment: %v", err)
	}

	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := store.GetNodeByEnrollmentID(ctx, blank); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("GetNodeByEnrollmentID(%q) error = %v, want ErrNodeNotFound", blank, err)
		}
	}
	if _, err := store.GetNodeByEnrollmentID(ctx, "enr-missing"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("GetNodeByEnrollmentID(missing) error = %v, want ErrNodeNotFound", err)
	}
	if _, err := store.GetNodeByEnrollmentID(ctx, "ENR-123"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("GetNodeByEnrollmentID(wrong case) error = %v, want ErrNodeNotFound", err)
	}

	got, err := store.GetNodeByEnrollmentID(ctx, "  enr-123  ")
	if err != nil {
		t.Fatalf("GetNodeByEnrollmentID(enr-123) failed: %v", err)
	}
	if got.ID != pending.ID || got.EnrollmentID != "enr-123" || got.EndpointGeneration != 2 {
		t.Fatalf("unexpected node returned: %+v", got)
	}

	// Live partial unique index must reject duplicate non-empty enrollment_id writes.
	dup := &Node{
		ID:                 "dup-node",
		Name:               "Duplicate Node",
		Host:               "agent://dup-node",
		EndpointGeneration: 2,
		Enabled:            true,
		Status:             NodeStatusOffline,
	}
	if err := store.CreateNode(ctx, dup); err != nil {
		t.Fatalf("create duplicate node: %v", err)
	}
	if err := store.RecordNodeEnrollmentPending(ctx, dup.ID, "enr-123", dup.EndpointGeneration, &expiresAt); !errors.Is(err, ErrDuplicateNodeEnrollmentID) {
		t.Fatalf("RecordNodeEnrollmentPending(duplicate) error = %v, want ErrDuplicateNodeEnrollmentID", err)
	}

	// Defense-in-depth: on a pre-index table with duplicate non-empty rows,
	// GetNodeByEnrollmentID must still fail closed with ErrDuplicateNodeEnrollmentID.
	preIndexStore := newTestStoreNoAutoMigrate(t)
	t.Cleanup(func() { _ = preIndexStore.Close() })
	if err := preIndexStore.DB().Exec(`CREATE TABLE nodes (
		id text PRIMARY KEY,
		enrollment_id text NOT NULL DEFAULT ''
	)`).Error; err != nil {
		t.Fatalf("create pre-index nodes table: %v", err)
	}
	if err := preIndexStore.DB().Exec(`INSERT INTO nodes (id, enrollment_id) VALUES ('n1', 'enr-dup'), ('n2', 'enr-dup')`).Error; err != nil {
		t.Fatalf("insert duplicate pre-index rows: %v", err)
	}
	if _, err := preIndexStore.GetNodeByEnrollmentID(ctx, "enr-dup"); !errors.Is(err, ErrDuplicateNodeEnrollmentID) {
		t.Fatalf("GetNodeByEnrollmentID(pre-index duplicate) error = %v, want ErrDuplicateNodeEnrollmentID", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.GetNodeByEnrollmentID(canceledCtx, "enr-123"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetNodeByEnrollmentID(canceled) error = %v, want context.Canceled", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := store.GetNodeByEnrollmentID(ctx, "enr-123"); err == nil || errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("closed store error = %v, want non-ErrNodeNotFound error", err)
	}
}

func TestNodeControlPreconditionPinning(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	node := &Node{
		ID:                 "pin-node",
		Name:               "Pin Node",
		Host:               "agent://pin-node",
		EndpointGeneration: 3,
		Enabled:            true,
		Status:             NodeStatusOffline,
	}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	expiresAt := time.Now().Add(time.Hour).UTC()

	for _, badGen := range []int64{-1, 0, 2, 4} {
		if err := store.RecordNodeEnrollmentPending(ctx, node.ID, "enr-pin", badGen, &expiresAt); !errors.Is(err, ErrNodeEnrollmentConflict) {
			t.Fatalf("RecordNodeEnrollmentPending(gen=%d) error = %v, want ErrNodeEnrollmentConflict", badGen, err)
		}
	}
	if err := store.RecordNodeEnrollmentPending(ctx, node.ID, "enr-pin", 3, &expiresAt); err != nil {
		t.Fatalf("RecordNodeEnrollmentPending(valid) failed: %v", err)
	}

	// Wrong expectedEndpointGen or wrong enrollmentID must fail closed.
	for _, tc := range []struct {
		name string
		gen  int64
		enr  string
	}{
		{"negative gen", -1, "enr-pin"},
		{"zero gen", 0, "enr-pin"},
		{"stale gen", 2, "enr-pin"},
		{"future gen", 4, "enr-pin"},
		{"wrong enrollment id", 3, "enr-other"},
		{"blank enrollment id", 3, ""},
		{"whitespace enrollment id", 3, "   "},
	} {
		if _, err := store.ActivateNodeEnrollment(ctx, node.ID, tc.enr, tc.gen, 1, "fp-1"); !errors.Is(err, ErrNodeEnrollmentConflict) {
			t.Fatalf("ActivateNodeEnrollment(%s) error = %v, want ErrNodeEnrollmentConflict", tc.name, err)
		}
	}

	// Non-pending enrollment states must fail closed.
	for _, state := range []string{"legacy", "revoked", "active"} {
		if err := store.DB().Model(&Node{}).Where("id = ?", node.ID).Update("enrollment_state", state).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := store.ActivateNodeEnrollment(ctx, node.ID, "enr-pin", 3, 1, "fp-1"); !errors.Is(err, ErrNodeEnrollmentConflict) {
			t.Fatalf("ActivateNodeEnrollment(state=%s) error = %v, want ErrNodeEnrollmentConflict", state, err)
		}
	}

	// Disabled node must fail closed even when state and generation match.
	if err := store.DB().Model(&Node{}).Where("id = ?", node.ID).Updates(map[string]any{
		"enrollment_state": "pending",
		"enabled":          false,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateNodeEnrollment(ctx, node.ID, "enr-pin", 3, 1, "fp-1"); !errors.Is(err, ErrNodeEnrollmentConflict) {
		t.Fatalf("ActivateNodeEnrollment(disabled) error = %v, want ErrNodeEnrollmentConflict", err)
	}

	// Matching preconditions succeed and return expectedEndpointGen.
	if err := store.DB().Model(&Node{}).Where("id = ?", node.ID).Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	gotGen, err := store.ActivateNodeEnrollment(ctx, node.ID, "enr-pin", 3, 7, "fp-7")
	if err != nil {
		t.Fatalf("ActivateNodeEnrollment(valid) failed: %v", err)
	}
	if gotGen != 3 {
		t.Fatalf("ActivateNodeEnrollment returned gen %d, want 3", gotGen)
	}
	updated, err := store.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.EnrollmentState != "active" || updated.Transport != managedNodeTransport ||
		updated.CredentialGeneration != 7 || updated.KeyFingerprint != "fp-7" || updated.EnrollmentExpiresAt != nil {
		t.Fatalf("unexpected activated node: %+v", updated)
	}
}

func TestNodeControlInNodeControlTx(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	otherStore := newTestStore(t)
	t.Cleanup(func() { _ = otherStore.Close() })

	node := &Node{
		ID:                 "tx-node",
		Name:               "Tx Node",
		Host:               "agent://tx-node",
		EndpointGeneration: 2,
		Enabled:            true,
		Status:             NodeStatusOffline,
	}
	if err := store.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(time.Hour).UTC()
	if err := store.RecordNodeEnrollmentPending(ctx, node.ID, "enr-tx", 2, &expiresAt); err != nil {
		t.Fatal(err)
	}

	stateStore := store.NodeEnrollmentStateStore()
	otherStateStore := otherStore.NodeEnrollmentStateStore()
	sentinelErr := errors.New("forced rollback")

	// Nested InNodeControlTx reuses the outer tx, shares it with NodeEnrollmentStateStore,
	// rolls back all writes on error, and does not hijack a different Store.
	err := store.InNodeControlTx(ctx, func(txCtx context.Context) error {
		rev, err := stateStore.Commit(txCtx, 0, []byte(`{"v":1}`))
		if err != nil || rev != 1 {
			t.Fatalf("stateStore.Commit in tx = (%d, %v), want (1, nil)", rev, err)
		}
		if err := store.InNodeControlTx(txCtx, func(innerCtx context.Context) error {
			gotRev, snap, err := stateStore.Load(innerCtx)
			if err != nil || gotRev != 1 || string(snap) != `{"v":1}` {
				t.Fatalf("stateStore.Load in nested tx = (%d, %q, %v)", gotRev, snap, err)
			}
			// Cross-store Load must not see store's uncommitted tx row.
			otherRev, otherSnap, err := otherStateStore.Load(innerCtx)
			if err != nil || otherRev != 0 || len(otherSnap) != 0 {
				t.Fatalf("otherStateStore.Load saw foreign tx state: (%d, %q, %v)", otherRev, otherSnap, err)
			}
			if _, err := store.ActivateNodeEnrollment(innerCtx, node.ID, "enr-tx", 2, 1, "fp-tx"); err != nil {
				t.Fatalf("ActivateNodeEnrollment in nested tx failed: %v", err)
			}
			return nil
		}); err != nil {
			return err
		}
		return sentinelErr
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("InNodeControlTx error = %v, want %v", err, sentinelErr)
	}

	rev, snap, err := stateStore.Load(ctx)
	if err != nil || rev != 0 || len(snap) != 0 {
		t.Fatalf("authority state leaked across rollback: rev=%d snap=%q err=%v", rev, snap, err)
	}
	reloaded, err := store.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.EnrollmentState != "pending" || reloaded.CredentialGeneration != 0 {
		t.Fatalf("node activation leaked across rollback: %+v", reloaded)
	}
}

func newTestStoreNoAutoMigrate(t *testing.T) *Store {
	t.Helper()
	store, err := NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:        filepath.Join(t.TempDir(), "pre-index.db"),
			AutoMigrate: false,
		},
	})
	if err != nil {
		t.Fatalf("failed to create non-migrated test store: %v", err)
	}
	return store
}
