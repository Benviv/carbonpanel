// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type nodeControlTxKey struct{}

type nodeControlTxValue struct {
	root *gorm.DB
	tx   *gorm.DB
}

func nodeControlTxFor(ctx context.Context, root *gorm.DB) *gorm.DB {
	if ctx == nil || root == nil {
		return nil
	}
	v, ok := ctx.Value(nodeControlTxKey{}).(nodeControlTxValue)
	if !ok || v.root != root {
		return nil
	}
	return v.tx
}

func connWithNodeControlTx(ctx context.Context, root *gorm.DB) *gorm.DB {
	if tx := nodeControlTxFor(ctx, root); tx != nil {
		return tx.WithContext(ctx)
	}
	return root.WithContext(ctx)
}

func (s *Store) conn(ctx context.Context) *gorm.DB {
	return connWithNodeControlTx(ctx, s.db)
}

// InNodeControlTx executes fn inside a single SQLite transaction shared through
// ctx by NodeEnrollmentStateStore and node control store methods. When ctx
// already carries a transaction for this store, fn reuses it without starting
// a nested transaction.
func (s *Store) InNodeControlTx(ctx context.Context, fn func(txCtx context.Context) error) error {
	if nodeControlTxFor(ctx, s.db) != nil {
		return fn(ctx)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, nodeControlTxKey{}, nodeControlTxValue{root: s.db, tx: tx})
		return fn(txCtx)
	})
}

func isNodeEnrollmentIDUniqueViolation(err error) bool {
	if !isUniqueViolation(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed: nodes.enrollment_id") ||
		strings.Contains(msg, nodeEnrollmentIDUniqueIndexName)
}

const managedNodeTransport = "managed_agent"

var (
	// ErrNodeEnrollmentConflict is returned when a targeted node enrollment
	// column update cannot proceed because the node state moved concurrently or
	// is ineligible (disabled, active, or invalid endpoint generation).
	ErrNodeEnrollmentConflict = errors.New("node enrollment state conflict")

	// ErrNodeDaemonMismatch is returned when a managed node reports or requests
	// a daemon identity that does not match the pinned daemon_id.
	ErrNodeDaemonMismatch = errors.New("node daemon identity mismatch")

	// ErrDuplicateNodeEnrollmentID is returned when more than one node row
	// references the same non-empty enrollment_id.
	ErrDuplicateNodeEnrollmentID = errors.New("duplicate node enrollment id")
)

// NodeAgentEndpointPrefix identifies a logical node-control endpoint with no
// legacy Docker address. Node control discovers the daemon from agent reports.
const NodeAgentEndpointPrefix = "agent://"

// ErrManagedNodeRegistrationConflict means a node already owns the requested
// ID or display label.
var ErrManagedNodeRegistrationConflict = errors.New("managed node ID or label is already registered")

// ErrManagedNodeEndpointReadOnly means an update attempted to replace the
// endpoint of a managed-only node.
var ErrManagedNodeEndpointReadOnly = errors.New("the endpoint is fixed for managed-only nodes")

// ReserveManagedEnrollmentNode inserts the managed-only row inside an active
// node-control transaction. Enrollment proof and pending metadata must commit
// in that same transaction before this row is visible.
func (s *Store) ReserveManagedEnrollmentNode(ctx context.Context, id, label string) error {
	if nodeControlTxFor(ctx, s.db) == nil {
		return errors.New("managed node registration requires a node-control transaction")
	}
	node := Node{
		ID: id, Name: label, Host: NodeAgentEndpointPrefix + id, Enabled: true,
		Status: NodeStatusOffline, EndpointGeneration: 1,
		Transport: NodeTransportManagedAgent, EnrollmentState: NodeEnrollmentStatePending,
	}
	db := s.conn(ctx)
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&node)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrManagedNodeRegistrationConflict
	}
	// Write first to acquire the SQLite writer before looking for differently
	// cased aliases. A discovered conflict rolls back the inserted row.
	var collisions int64
	err := db.Model(&Node{}).
		Where("id <> ? AND (id = ? COLLATE NOCASE OR name = ? COLLATE NOCASE)", id, id, label).
		Count(&collisions).Error
	if err != nil {
		return err
	}
	if collisions != 0 {
		return ErrManagedNodeRegistrationConflict
	}
	return nil
}

// GetNodeByEnrollmentID returns the node record associated with enrollmentID,
// returning ErrNodeNotFound when enrollmentID is blank or no node matches, and
// ErrDuplicateNodeEnrollmentID when multiple rows match.
func (s *Store) GetNodeByEnrollmentID(ctx context.Context, enrollmentID string) (*Node, error) {
	enrollmentID = strings.TrimSpace(enrollmentID)
	if enrollmentID == "" {
		return nil, ErrNodeNotFound
	}
	var nodes []Node
	err := s.db.WithContext(ctx).Limit(2).Find(&nodes, "enrollment_id = ?", enrollmentID).Error
	if err != nil {
		return nil, err
	}
	switch len(nodes) {
	case 0:
		return nil, ErrNodeNotFound
	case 1:
		return &nodes[0], nil
	default:
		return nil, ErrDuplicateNodeEnrollmentID
	}
}

// RecordNodeEnrollmentPending atomically records pending enrollment metadata
// without overwriting unrelated node columns or an already-active enrollment.
func (s *Store) RecordNodeEnrollmentPending(ctx context.Context, nodeID, enrollmentID string, expectedEndpointGen int64, expiresAt *time.Time) error {
	if expectedEndpointGen <= 0 {
		return ErrNodeEnrollmentConflict
	}
	res := s.conn(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND endpoint_generation = ? AND endpoint_generation > 0 AND enrollment_state <> ?",
			nodeID, true, expectedEndpointGen, "active").
		Updates(map[string]any{
			"enrollment_state":      "pending",
			"enrollment_id":         enrollmentID,
			"enrollment_expires_at": expiresAt,
			// Managed-only reports belong to the previous enrollment. A
			// configured Docker endpoint keeps its existing observation.
			"last_heartbeat": gorm.Expr("CASE WHEN substr(host, 1, ?) = ? THEN NULL ELSE last_heartbeat END",
				len(NodeAgentEndpointPrefix), NodeAgentEndpointPrefix),
		})
	if res.Error != nil {
		if isNodeEnrollmentIDUniqueViolation(res.Error) {
			return ErrDuplicateNodeEnrollmentID
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeEnrollmentConflict
	}
	return nil
}

// ActivateNodeEnrollment atomically transitions an eligible pending node to an
// active managed_agent identity and clears any pending enrollment expiry
// without clobbering unrelated columns.
func (s *Store) ActivateNodeEnrollment(ctx context.Context, nodeID, enrollmentID string, expectedEndpointGen, credGen int64, keyFingerprint string) (int64, error) {
	if expectedEndpointGen <= 0 || strings.TrimSpace(enrollmentID) == "" {
		return 0, ErrNodeEnrollmentConflict
	}
	res := s.conn(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND endpoint_generation = ? AND endpoint_generation > 0 AND enrollment_id = ? AND enrollment_state = ?",
			nodeID, true, expectedEndpointGen, enrollmentID, "pending").
		Updates(map[string]any{
			"transport":             managedNodeTransport,
			"enrollment_state":      "active",
			"enrollment_id":         enrollmentID,
			"enrollment_expires_at": nil,
			"credential_generation": credGen,
			"key_fingerprint":       keyFingerprint,
		})
	if res.Error != nil {
		if isNodeEnrollmentIDUniqueViolation(res.Error) {
			return 0, ErrDuplicateNodeEnrollmentID
		}
		return 0, res.Error
	}
	if res.RowsAffected == 0 {
		return 0, ErrNodeEnrollmentConflict
	}
	return expectedEndpointGen, nil
}

// RevokeNodeEnrollment atomically marks a node's enrollment revoked and takes
// it offline without clobbering unrelated columns.
func (s *Store) RevokeNodeEnrollment(ctx context.Context, nodeID string) error {
	res := s.conn(ctx).Model(&Node{}).
		Where("id = ?", nodeID).
		Updates(map[string]any{
			"enrollment_state":      "revoked",
			"enrollment_expires_at": nil,
			"status":                NodeStatusOffline,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// PinNodeDaemon atomically pins daemon_id for an active enabled managed node,
// refusing any silent rebind when another daemon_id is already pinned.
func (s *Store) PinNodeDaemon(ctx context.Context, nodeID, daemonID string) error {
	res := s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND transport = ? AND enrollment_state = ? AND COALESCE(daemon_id, '') IN ('', ?)",
			nodeID, true, managedNodeTransport, "active", daemonID).
		Update("daemon_id", daemonID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeDaemonMismatch
	}
	return nil
}

// RecordNodePreflight updates only preflight capability metadata for an active
// enabled managed node.
func (s *Store) RecordNodePreflight(ctx context.Context, nodeID string, protocolVersion int32, capabilitiesJSON, owner string) error {
	res := s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND transport = ? AND enrollment_state = ?",
			nodeID, true, managedNodeTransport, "active").
		Updates(map[string]any{
			"protocol_version":  protocolVersion,
			"capabilities_json": capabilitiesJSON,
			"capability_owner":  owner,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeEnrollmentConflict
	}
	return nil
}

// RecordNodeHealth updates only heartbeat, status, and optional capabilities
// for an active enabled managed node matching the authenticated enrollment
// and pinned daemon. A changed binding is refused with ErrNodeDaemonMismatch.
func (s *Store) RecordNodeHealth(ctx context.Context, nodeID, enrollmentID, daemonID string, credentialGeneration int64, reachable bool, at time.Time, protocolVersion int32, capabilitiesJSON, owner string) error {
	if enrollmentID == "" || credentialGeneration <= 0 {
		return ErrNodeDaemonMismatch
	}
	status := NodeStatusOffline
	if reachable {
		status = NodeStatusOnline
	}
	updates := map[string]any{
		"last_heartbeat": &at,
		"status":         status,
	}
	if capabilitiesJSON != "" {
		updates["protocol_version"] = protocolVersion
		updates["capabilities_json"] = capabilitiesJSON
		updates["capability_owner"] = owner
	}
	res := s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND transport = ? AND enrollment_state = ? AND daemon_id = ? AND enrollment_id = ? AND credential_generation = ?",
			nodeID, true, managedNodeTransport, "active", daemonID, enrollmentID, credentialGeneration).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeDaemonMismatch
	}
	return nil
}
