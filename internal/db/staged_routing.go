// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrRoutingWindowUnsupported reports a staging request for a window that
// cannot change a routing listener. Only the next-restart window owns that
// listener transition; time and idle windows would claim a live change they
// cannot make.
var ErrRoutingWindowUnsupported = errors.New("routing changes only support the next-restart window")

// ErrRoutingNoChanges reports a staged routing patch that matches the live
// row or the row already staged. There is nothing for publication to do.
var ErrRoutingNoChanges = errors.New("routing patch does not change the current routing")

const (
	routingFieldHostname   = "proxy_hostname"
	routingFieldListenerID = "proxy_listener_id"
)

// routingPatchValues decodes a stored routing payload into its two fields. It is
// intentionally stricter than a generic JSON map: unknown keys, non-string
// values and an unpaired hostname/listener are refused.
func routingPatchValues(payload string) (map[string]string, error) {
	if strings.TrimSpace(payload) == "" {
		return nil, errors.New("routing patch is empty")
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil, fmt.Errorf("routing patch is not a JSON object: %w", err)
	}
	if raw == nil {
		return nil, errors.New("routing patch must be a JSON object")
	}
	out := map[string]string{}
	for key, value := range raw {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("routing field %q must be a string", key)
		}
		switch key {
		case routingFieldHostname, routingFieldListenerID:
			out[key] = text
		default:
			return nil, fmt.Errorf("unknown routing field %q", key)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("routing patch is empty")
	}
	if hostname, ok := out[routingFieldHostname]; ok {
		hostname = strings.TrimSpace(hostname)
		listener := strings.TrimSpace(out[routingFieldListenerID])
		if hostname == "" && listener != "" {
			return nil, errors.New("clearing the proxy hostname also clears its listener")
		}
		if hostname != "" && listener == "" {
			return nil, errors.New("a proxy hostname requires a proxy listener")
		}
	}
	return out, nil
}

// routingPatchFromStageMap validates the map form accepted by the staging
// endpoint. The RPC layer validates hostname shape; this layer guarantees the
// stored codec can never receive an unknown key or a non-string value.
func routingPatchFromStageMap(patch map[string]any) (map[string]string, error) {
	if len(patch) == 0 {
		return nil, errors.New("no routing changes supplied")
	}
	out := map[string]string{}
	for key, value := range patch {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("routing field %q must be a string", key)
		}
		switch key {
		case routingFieldHostname, routingFieldListenerID:
			out[key] = text
		default:
			return nil, fmt.Errorf("unknown routing field %q", key)
		}
	}
	return out, nil
}

// routingEffective returns the hostname/listener a patch would leave on the
// server. An explicit empty hostname also clears the listener, matching the
// direct routing path and the routingpatch codec.
func routingEffective(server *Server, patch map[string]string) (string, string) {
	hostname := server.ProxyHostname
	listener := server.ProxyListenerID
	if value, ok := patch[routingFieldHostname]; ok {
		hostname = strings.TrimSpace(value)
		if hostname == "" {
			return "", ""
		}
	}
	if value, ok := patch[routingFieldListenerID]; ok && hostname != "" {
		listener = strings.TrimSpace(value)
	}
	return hostname, listener
}

func routingBaseValues(server *Server) map[string]string {
	return map[string]string{
		routingFieldHostname:   server.ProxyHostname,
		routingFieldListenerID: server.ProxyListenerID,
	}
}

func routingBaseStillMatches(server *Server, basePayload string) error {
	expected, err := routingPatchValues(basePayload)
	if err != nil {
		return fmt.Errorf("staged routing base payload is corrupt: %w", err)
	}
	for _, key := range []string{routingFieldHostname, routingFieldListenerID} {
		if _, ok := expected[key]; !ok {
			return fmt.Errorf("staged routing base is missing %q", key)
		}
	}
	live := routingBaseValues(server)
	for key, want := range expected {
		if live[key] != want {
			return fmt.Errorf("%w: %s", ErrRoutingClaimMoved, key)
		}
	}
	return nil
}

func routingMapJSON(values map[string]string) (string, error) {
	raw := make(map[string]any, len(values))
	for key, value := range values {
		raw[key] = value
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// validateRoutingListener refuses a listener that no longer exists or has been
// disabled. The route cannot be added to a listener the proxy manager will not
// bind, so the apply is refused instead of recording a success the listener
// never observed.
func validateRoutingListener(tx *gorm.DB, listenerID string) error {
	listenerID = strings.TrimSpace(listenerID)
	if listenerID == "" {
		return nil
	}
	var listener ProxyListener
	if err := tx.First(&listener, "id = ?", listenerID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("proxy listener %q no longer exists", listenerID)
		}
		return err
	}
	if !listener.Enabled {
		return fmt.Errorf("proxy listener %q is disabled", listenerID)
	}
	return nil
}

func routingHostnameConflict(tx *gorm.DB, serverID, hostname string) error {
	if hostname == "" {
		return nil
	}
	var owned int64
	if err := tx.Model(&Server{}).
		Where("id <> ? AND LOWER(proxy_hostname) = ?", serverID, strings.ToLower(hostname)).
		Count(&owned).Error; err != nil {
		return err
	}
	if owned > 0 {
		return fmt.Errorf("%w: %s", ErrRoutingHostnameConflict, hostname)
	}
	return nil
}

// StageServerRoutingUpdateExpectingRevision stages a routing change into the
// server's open next-restart batch. The change is merged field-wise into the
// batch's one routing row, the live routing is captured as the item base, and
// a value that would not actually change anything is refused or removed.
func (s *Store) StageServerRoutingUpdateExpectingRevision(ctx context.Context, serverID string, patch map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedRoutingChange, error) {
	staged, _, err := s.StageServerRoutingUpdateExpectingRevisionReceipt(ctx, serverID, patch, window, applyAt, idleMinutes, expectedBatchID, expectedRevision)
	return staged, err
}

// StageServerRoutingUpdateExpectingRevisionReceipt is the production entry
// point. The receipt is captured in the same transaction so the caller cannot
// name a replacement batch another surface created afterwards.
func (s *Store) StageServerRoutingUpdateExpectingRevisionReceipt(ctx context.Context, serverID string, patch map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedRoutingChange, UpdateBatchReceipt, error) {
	if strings.TrimSpace(serverID) == "" {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: server id is required", ErrRoutingNoChanges)
	}
	incoming, err := routingPatchFromStageMap(patch)
	if err != nil {
		return nil, UpdateBatchReceipt{}, err
	}
	if window == "" {
		window = UpdateWindowNextRestart
	}
	if window != UpdateWindowNextRestart {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: got %q", ErrRoutingWindowUnsupported, window)
	}
	if applyAt != nil || idleMinutes != 0 {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: no apply time or idle minutes are accepted", ErrRoutingWindowUnsupported)
	}

	var staged *StagedRoutingChange
	var receipt UpdateBatchReceipt
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, created, err := ensureOpenBatch(tx, serverID, UpdateWindowNextRestart)
		if err != nil {
			return err
		}
		if err := checkReviewedBatch(batch, created, expectedBatchID, &expectedRevision); err != nil {
			return err
		}
		receipt = UpdateBatchReceipt{BatchID: batch.ID, Revision: batch.Revision}
		if err := requireBatchAdmission(tx, serverID); err != nil {
			return err
		}
		cron, err := hasBatchCronConfig(tx, batch.ID)
		if err != nil {
			return err
		}
		if cron {
			return fmt.Errorf("%w: open batch %s has an independently scheduled config row; apply or discard that config before staging routing changes", ErrUpdateBatchConflict, batch.ID)
		}
		if !batchWindowMatches(batch, UpdateWindowNextRestart, nil, 0) {
			return batchWindowConflict(batch, UpdateWindowNextRestart, nil, 0)
		}

		var server Server
		if err := tx.First(&server, "id = ?", serverID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrServerNotFound
			}
			return err
		}

		rows, err := batchRoutingRows(tx, batch.ID)
		if err != nil {
			return err
		}
		if len(rows) > 1 {
			return fmt.Errorf("open batch %s has %d staged routing items", batch.ID, len(rows))
		}

		// Merge the request into the item already staged, then validate the
		// effective transition against the live row and the listener table.
		effective := incoming
		var existing *StagedRoutingChange
		if len(rows) == 1 {
			existing = &rows[0]
			current, err := routingPatchValues(existing.Payload)
			if err != nil {
				return fmt.Errorf("staged routing payload is corrupt: %w", err)
			}
			effective = map[string]string{}
			for key, value := range current {
				effective[key] = value
			}
			for key, value := range incoming {
				effective[key] = value
			}
			if _, ok := effective[routingFieldHostname]; ok {
				if strings.TrimSpace(effective[routingFieldHostname]) == "" {
					effective[routingFieldListenerID] = ""
				}
			}
		}
		hostname, listener := routingEffective(&server, effective)
		if hostname == "" && listener != "" {
			return errors.New("a proxy listener cannot remain set without a proxy hostname")
		}
		if hostname != "" && listener == "" {
			return errors.New("a proxy hostname requires a proxy listener")
		}
		if err := validateRoutingListener(tx, listener); err != nil {
			return err
		}
		if err := routingHostnameConflict(tx, serverID, hostname); err != nil {
			return err
		}
		if hostname == server.ProxyHostname && listener == server.ProxyListenerID {
			if existing == nil {
				return fmt.Errorf("%w: no differences vs current routing", ErrRoutingNoChanges)
			}
			// The merged item now describes the live values. Remove it rather
			// than publishing an item that can only be a no-op.
			if err := tx.Where("id = ? AND status = ?", existing.ID, StagedStatusStaged).
				Delete(&StagedRoutingChange{}).Error; err != nil {
				return err
			}
			staged = nil
		} else if existing != nil {
			payload, err := routingMapJSON(effective)
			if err != nil {
				return err
			}
			if err := tx.Model(&StagedRoutingChange{}).
				Where("id = ? AND status = ?", existing.ID, StagedStatusStaged).
				Updates(map[string]any{"payload": payload}).Error; err != nil {
				return err
			}
			existing.Payload = payload
			staged = existing
		} else {
			payload, err := routingMapJSON(effective)
			if err != nil {
				return err
			}
			base, err := routingMapJSON(routingBaseValues(&server))
			if err != nil {
				return err
			}
			row := &StagedRoutingChange{
				ID:          uuid.NewString(),
				ServerID:    serverID,
				BatchID:     batch.ID,
				Payload:     payload,
				BasePayload: base,
				Status:      StagedStatusStaged,
			}
			if err := tx.Create(row).Error; err != nil {
				return err
			}
			staged = row
		}
		if err := closeBatchIfNoPendingWork(tx, batch.ID); err != nil {
			return err
		}
		open, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if open == nil || open.ID != batch.ID {
			receipt = UpdateBatchReceipt{}
		} else {
			receipt = UpdateBatchReceipt{BatchID: open.ID, Revision: open.Revision}
		}
		return nil
	})
	if err != nil {
		return nil, UpdateBatchReceipt{}, err
	}
	return staged, receipt, nil
}

// ApplyStagedRoutingChange claims the staged routing values onto the live
// Server row. The claim re-checks the recorded base and the global hostname
// claim in one transaction; a moved value or a dead listener refuses the apply
// and leaves the item staged for review.
func (s *Store) ApplyStagedRoutingChange(ctx context.Context, id string) (*StagedRoutingChange, *Server, error) {
	var applied *StagedRoutingChange
	var server *Server
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&StagedRoutingChange{}).
			Where("id = ? AND status = ?", id, StagedStatusStaged).
			Updates(map[string]any{"status": "applying"})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return errors.New("only staged routing changes can be applied")
		}
		var row StagedRoutingChange
		if err := tx.First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		var current Server
		if err := tx.First(&current, "id = ?", row.ServerID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrServerNotFound
			}
			return err
		}
		if err := routingBaseStillMatches(&current, row.BasePayload); err != nil {
			return err
		}
		patch, err := routingPatchValues(row.Payload)
		if err != nil {
			return err
		}
		hostname, listener := routingEffective(&current, patch)
		if err := validateRoutingListener(tx, listener); err != nil {
			return err
		}
		previous, err := routingMapJSON(routingBaseValues(&current))
		if err != nil {
			return err
		}
		claimed, err := claimServerRoutingTx(tx, row.ServerID, hostname, listener, current.ProxyHostname, current.ProxyListenerID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := tx.Model(&StagedRoutingChange{}).
			Where("id = ? AND status = ?", row.ID, "applying").
			Updates(map[string]any{
				"status":           StagedStatusApplied,
				"previous_payload": previous,
				"applied_at":       &now,
			}).Error; err != nil {
			return err
		}
		row.Status = StagedStatusApplied
		row.PreviousPayload = previous
		row.AppliedAt = &now
		applied = &row
		server = claimed
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return applied, server, nil
}

// RevertStagedRoutingApplyToStaged puts back the routing values captured before
// an applied routing item and returns the item to staged. A value that moved
// after the apply is refused, so the revert never overwrites a later edit.
func (s *Store) RevertStagedRoutingApplyToStaged(ctx context.Context, id string) (*StagedRoutingChange, error) {
	var reverted *StagedRoutingChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row StagedRoutingChange
		if err := tx.First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		if row.Status != StagedStatusApplied {
			return fmt.Errorf("staged routing change is %s, not applied", row.Status)
		}
		patch, err := routingPatchValues(row.Payload)
		if err != nil {
			return err
		}
		previous, err := routingPatchValues(row.PreviousPayload)
		if err != nil {
			return fmt.Errorf("staged routing previous payload is corrupt: %w", err)
		}
		var current Server
		if err := tx.First(&current, "id = ?", row.ServerID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrServerNotFound
			}
			return err
		}
		hostname, listener := routingEffective(&current, patch)
		if _, err := claimServerRoutingTx(tx, row.ServerID, previous[routingFieldHostname], previous[routingFieldListenerID], hostname, listener); err != nil {
			return err
		}
		if err := tx.Model(&StagedRoutingChange{}).
			Where("id = ? AND status = ?", row.ID, StagedStatusApplied).
			Updates(map[string]any{
				"status":           StagedStatusStaged,
				"previous_payload": "",
				"applied_at":       nil,
			}).Error; err != nil {
			return err
		}
		row.Status = StagedStatusStaged
		row.PreviousPayload = ""
		row.AppliedAt = nil
		reverted = &row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reverted, nil
}

func batchRoutingRows(tx *gorm.DB, batchID string) ([]StagedRoutingChange, error) {
	var rows []StagedRoutingChange
	err := tx.Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Order("created_at asc").Find(&rows).Error
	return rows, err
}

// ListBatchRouting returns the batch's staged routing items.
func (s *Store) ListBatchRouting(ctx context.Context, batchID string) ([]StagedRoutingChange, error) {
	return s.ListBatchRoutingStatus(ctx, batchID, StagedStatusStaged)
}

// ListBatchRoutingStatus returns routing rows in one batch with a status.
func (s *Store) ListBatchRoutingStatus(ctx context.Context, batchID string, status StagedStatus) ([]StagedRoutingChange, error) {
	var rows []StagedRoutingChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ?", batchID, status).
		Order("created_at asc").Order("rowid asc").
		Find(&rows).Error
	return rows, err
}

// GetStagedRoutingChange loads one routing item by id.
func (s *Store) GetStagedRoutingChange(ctx context.Context, id string) (*StagedRoutingChange, error) {
	var row StagedRoutingChange
	if err := s.db.WithContext(ctx).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrStagedItemNotFound
		}
		return nil, err
	}
	return &row, nil
}

// DiscardStagedRoutingChange marks one routing item discarded. An applied row
// is discardable after a successful restart; the live row already holds it.
func (s *Store) DiscardStagedRoutingChange(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row StagedRoutingChange
		if err := tx.First(&row, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrStagedItemNotFound
			}
			return err
		}
		if row.Status != StagedStatusStaged && row.Status != StagedStatusApplied {
			return fmt.Errorf("staged routing change is %s", row.Status)
		}
		if err := tx.Model(&StagedRoutingChange{}).Where("id = ?", row.ID).
			Update("status", StagedStatusDiscarded).Error; err != nil {
			return err
		}
		return closeBatchIfNoPendingWork(tx, row.BatchID)
	})
}

// hasPendingBatchRouting reports whether a routing item still waits for the
// next restart. An applied row is live truth, not pending container work.
func hasPendingBatchRouting(tx *gorm.DB, batchID string) (bool, error) {
	var count int64
	err := tx.Model(&StagedRoutingChange{}).
		Where("batch_id = ? AND status IN ?", batchID, []StagedStatus{StagedStatusStaged, "applying"}).
		Count(&count).Error
	return count > 0, err
}
