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
)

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
func (s *Store) RecordNodeEnrollmentPending(ctx context.Context, nodeID, enrollmentID string, expiresAt *time.Time) error {
	res := s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND enabled = ? AND endpoint_generation > 0 AND enrollment_state <> ?", nodeID, true, "active").
		Updates(map[string]any{
			"enrollment_state":      "pending",
			"enrollment_id":         enrollmentID,
			"enrollment_expires_at": expiresAt,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeEnrollmentConflict
	}
	return nil
}

// ActivateNodeEnrollment atomically transitions an eligible node to an active
// managed_agent identity and clears any pending enrollment expiry without
// clobbering unrelated columns.
func (s *Store) ActivateNodeEnrollment(ctx context.Context, nodeID, enrollmentID string, credGen int64, keyFingerprint string) (int64, error) {
	var endpointGen int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Node{}).
			Where("id = ? AND enabled = ? AND endpoint_generation > 0", nodeID, true).
			Updates(map[string]any{
				"transport":             managedNodeTransport,
				"enrollment_state":      "active",
				"enrollment_id":         enrollmentID,
				"enrollment_expires_at": nil,
				"credential_generation": credGen,
				"key_fingerprint":       keyFingerprint,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNodeEnrollmentConflict
		}
		var node Node
		if err := tx.Select("endpoint_generation").Where("id = ?", nodeID).First(&node).Error; err != nil {
			return err
		}
		endpointGen = node.EndpointGeneration
		return nil
	})
	if err != nil {
		return 0, err
	}
	return endpointGen, nil
}

// RevokeNodeEnrollment atomically marks a node's enrollment revoked and takes
// it offline without clobbering unrelated columns.
func (s *Store) RevokeNodeEnrollment(ctx context.Context, nodeID string) error {
	res := s.db.WithContext(ctx).Model(&Node{}).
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
		Where("id = ? AND enabled = ? AND transport = ? AND enrollment_state = ? AND (daemon_id = '' OR daemon_id = ?)",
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
// for an active enabled managed node matching the pinned daemon_id.
func (s *Store) RecordNodeHealth(ctx context.Context, nodeID, daemonID string, reachable bool, at time.Time, protocolVersion int32, capabilitiesJSON, owner string) error {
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
		Where("id = ? AND enabled = ? AND transport = ? AND enrollment_state = ? AND daemon_id = ?",
			nodeID, true, managedNodeTransport, "active", daemonID).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeDaemonMismatch
	}
	return nil
}
