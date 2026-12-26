// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"testing"
	"time"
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
	if err := store.RecordNodeEnrollmentPending(ctx, pending.ID, "enr-123", &expiresAt); err != nil {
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

	// Duplicate non-empty enrollment_id rows must fail closed rather than picking one row.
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
	if err := store.RecordNodeEnrollmentPending(ctx, dup.ID, "enr-123", &expiresAt); err != nil {
		t.Fatalf("record duplicate pending enrollment: %v", err)
	}
	if _, err := store.GetNodeByEnrollmentID(ctx, "enr-123"); !errors.Is(err, ErrDuplicateNodeEnrollmentID) {
		t.Fatalf("GetNodeByEnrollmentID(duplicate) error = %v, want ErrDuplicateNodeEnrollmentID", err)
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
