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
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrStagedRuntimeMoved reports a runtime field whose live value changed after
// the patch was recorded. Publication refuses instead of overwriting it.
var ErrStagedRuntimeMoved = errors.New("staged runtime field changed since it was recorded")

// ErrRuntimeWindowUnsupported reports a runtime patch that asked for a window
// the runtime publisher cannot apply safely yet. Only next-restart is admitted;
// refusing is explicit so a caller never silently retargets a batch.
var ErrRuntimeWindowUnsupported = errors.New("runtime changes only support the next-restart window")

// ErrInvalidRuntimePatch reports a runtime patch that cannot be staged because
// it names an unknown field, carries an unusable value, or has no effect. The
// RPC boundary maps it to invalid_argument.
var ErrInvalidRuntimePatch = errors.New("invalid runtime patch")

// RuntimePatchFromServer renders the runtime-owned fields of a server row as a
// typed patch map. It is the live side of the item-level base comparison.
func RuntimePatchFromServer(server *Server) map[string]any {
	if server == nil {
		return map[string]any{}
	}
	return map[string]any{
		RuntimeFieldName:          server.Name,
		RuntimeFieldMCVersion:     server.MCVersion,
		RuntimeFieldModLoader:     string(server.ModLoader),
		RuntimeFieldLoaderVersion: server.LoaderVersion,
		RuntimeFieldDockerImage:   server.DockerImage,
		RuntimeFieldMemory:        server.Memory,
	}
}

// runtimePatchInteger converts a runtime numeric value from either a Go integer
// (fresh RPC patch) or a JSON number (a stored payload read back as float64)
// into the canonical int the Server row stores.
func runtimePatchInteger(raw any) (int, bool) {
	switch value := raw.(type) {
	case int:
		return value, true
	case int32:
		return int(value), true
	case int64:
		if value < math.MinInt32 || value > math.MaxInt32 {
			return 0, false
		}
		return int(value), true
	case float64:
		if math.Trunc(value) != value || value < math.MinInt32 || value > math.MaxInt32 {
			return 0, false
		}
		return int(value), true
	case json.Number:
		parsed, err := value.Int64()
		if err != nil || parsed < math.MinInt32 || parsed > math.MaxInt32 {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

// runtimePatchValue normalizes a runtime value for comparison so a memory
// number stored as JSON does not look different from the live integer.
func runtimePatchValue(key string, raw any) any {
	if key == RuntimeFieldMemory {
		if value, ok := runtimePatchInteger(raw); ok {
			return value
		}
	}
	return raw
}

func runtimePatchValuesEqual(key string, left, right any) bool {
	return reflect.DeepEqual(runtimePatchValue(key, left), runtimePatchValue(key, right))
}

// ValidateRuntimePatch checks that a patch only names runtime-owned fields and
// carries values the Server row can store. It never reads or writes Docker.
func ValidateRuntimePatch(patch map[string]any) error {
	if len(patch) == 0 {
		return fmt.Errorf("%w: no runtime changes supplied", ErrInvalidRuntimePatch)
	}
	for key, raw := range patch {
		switch key {
		case RuntimeFieldName:
			value, ok := raw.(string)
			if !ok || strings.TrimSpace(value) == "" {
				return fmt.Errorf("%w: server name is required", ErrInvalidRuntimePatch)
			}
		case RuntimeFieldMCVersion, RuntimeFieldModLoader, RuntimeFieldDockerImage:
			value, ok := raw.(string)
			if !ok || strings.TrimSpace(value) == "" {
				return fmt.Errorf("%w: %s is required", ErrInvalidRuntimePatch, key)
			}
		case RuntimeFieldLoaderVersion:
			value, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%w: loader version must be a string", ErrInvalidRuntimePatch)
			}
			_ = value // explicit empty clears the pin
		case RuntimeFieldMemory:
			value, ok := runtimePatchInteger(raw)
			if !ok || value <= 0 {
				return fmt.Errorf("%w: memory must be a positive integer number of megabytes", ErrInvalidRuntimePatch)
			}
		default:
			return fmt.Errorf("%w: unknown runtime field %q", ErrInvalidRuntimePatch, key)
		}
	}
	return nil
}

// RuntimePatchEngineChanged reports whether a patch changes the container
// runtime rather than display metadata. A name-only patch must never request a
// recreation.
func RuntimePatchEngineChanged(patch map[string]any) bool {
	for key := range patch {
		if key != RuntimeFieldName {
			return true
		}
	}
	return false
}

// runtimePatchChangesReviewedModTarget reports whether a patch touches any
// server runtime field that invalidates a staged reviewed mod update.
func runtimePatchChangesReviewedModTarget(patch map[string]any) bool {
	for key := range patch {
		switch key {
		case RuntimeFieldMCVersion, RuntimeFieldModLoader, RuntimeFieldLoaderVersion, RuntimeFieldDockerImage:
			return true
		}
	}
	return false
}

// runtimeTPSCommand mirrors minecraft.GetTPSCommand without importing the
// minecraft package, which already imports this one. Keep the two in step.
func runtimeTPSCommand(loader ModLoader) string {
	switch loader {
	case ModLoaderPaper, ModLoaderFolia, ModLoaderPurpur, ModLoaderSpigot, ModLoaderBukkit, ModLoaderPufferfish:
		return "tps"
	case ModLoaderForge:
		return "forge tps"
	case ModLoaderNeoForge:
		return "neoforge tps"
	case ModLoaderMagma, ModLoaderMagmaMaintained, ModLoaderMohist, ModLoaderArclight:
		return "tps"
	case ModLoaderVanilla:
		return ""
	default:
		return "forge tps ?? neoforge tps ?? tps"
	}
}

// runtimePatchWithLoaderPinSemantics makes an omitted loader pin explicit when
// the live patch changes the loader family. A pin belongs to the loader that
// produced it, so carrying it across a family change would silently select an
// invalid or unintended build at publication. An explicit loader_version,
// including an explicit empty clear, is left untouched. An unchanged loader
// keeps the historical omitted-value behavior and preserves the stored pin.
//
// This is the apply-time backstop for a row recorded before staging resolved
// the batch's effective loader; new staged rows are normalised by
// runtimePatchWithStagedLoaderPinSemantics.
func runtimePatchWithLoaderPinSemantics(current, patch map[string]any) (map[string]any, bool) {
	if _, supplied := patch[RuntimeFieldLoaderVersion]; supplied {
		return patch, false
	}
	rawLoader, changed := patch[RuntimeFieldModLoader]
	if !changed {
		return patch, false
	}
	loader, ok := rawLoader.(string)
	if !ok || strings.TrimSpace(loader) == "" {
		return patch, false
	}
	currentLoader, _ := current[RuntimeFieldModLoader].(string)
	if loader == currentLoader {
		return patch, false
	}
	out := make(map[string]any, len(patch)+1)
	for key, value := range patch {
		out[key] = value
	}
	out[RuntimeFieldLoaderVersion] = ""
	return out, true
}

// runtimeEffectiveLoader returns the loader a batch will apply when the live
// row and every staged payload are overlaid in order. An invalid or empty
// staged value is ignored here so ValidateRuntimePatch can report it.
func runtimeEffectiveLoader(current map[string]any, payloads []map[string]any) string {
	loader, _ := current[RuntimeFieldModLoader].(string)
	for _, payload := range payloads {
		value, ok := payload[RuntimeFieldModLoader].(string)
		if ok && strings.TrimSpace(value) != "" {
			loader = value
		}
	}
	return loader
}

// runtimePatchWithStagedLoaderPinSemantics applies the loader-pin rule to a
// patch being merged into an open batch. The destination loader is the live row
// overlaid with every staged payload and the incoming patch, not the live row
// alone. An explicit pin is validated against that destination; an omitted pin
// clears only when the incoming patch moves the batch to another family, and
// otherwise keeps the pin the batch already carries.
//
// A pin supplied without a loader cannot name the family it belongs to. When
// the batch already stages a different loader, accepting it would pair a pin
// from the live family with the staged family (for example a Fabric build on a
// Forge batch). Refuse that ambiguous patch and require the destination loader
// to accompany the pin.
func runtimePatchWithStagedLoaderPinSemantics(current map[string]any, payloads []map[string]any, patch map[string]any) (map[string]any, error) {
	liveLoader, _ := current[RuntimeFieldModLoader].(string)
	stagedLoader := runtimeEffectiveLoader(current, payloads)
	destinationLoader := stagedLoader
	namesLoader := false
	if raw, ok := patch[RuntimeFieldModLoader]; ok {
		if value, ok := raw.(string); ok && strings.TrimSpace(value) != "" {
			destinationLoader = value
			namesLoader = true
		}
	}

	rawPin, pinned := patch[RuntimeFieldLoaderVersion]
	if pinned {
		pin, ok := rawPin.(string)
		if !ok {
			return patch, nil // ValidateRuntimePatch reports the wrong type.
		}
		normalized, err := ValidateLoaderVersion(ModLoader(destinationLoader), pin)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRuntimePatch, err)
		}
		if normalized != "" && !namesLoader && destinationLoader != liveLoader {
			return nil, fmt.Errorf(
				"%w: loader version %q belongs to the live %s loader; include the destination %s loader with the pin",
				ErrInvalidRuntimePatch, normalized, ModLoader(liveLoader), ModLoader(destinationLoader))
		}
		if normalized == pin {
			return patch, nil
		}
		out := cloneRuntimePatch(patch)
		out[RuntimeFieldLoaderVersion] = normalized
		return out, nil
	}

	if destinationLoader == stagedLoader {
		return patch, nil
	}
	out := cloneRuntimePatch(patch)
	out[RuntimeFieldLoaderVersion] = ""
	return out, nil
}

func cloneRuntimePatch(patch map[string]any) map[string]any {
	out := make(map[string]any, len(patch)+1)
	for key, value := range patch {
		out[key] = value
	}
	return out
}

// ApplyRuntimePatchToServer mutates a Server row in memory. Persistence and
// base comparison belong to ApplyStagedRuntimeChange.
func ApplyRuntimePatchToServer(server *Server, patch map[string]any) error {
	if server == nil {
		return errors.New("server is required")
	}
	if err := ValidateRuntimePatch(patch); err != nil {
		return err
	}
	for key, raw := range patch {
		switch key {
		case RuntimeFieldName:
			server.Name = raw.(string)
		case RuntimeFieldMCVersion:
			server.MCVersion = raw.(string)
		case RuntimeFieldModLoader:
			server.ModLoader = ModLoader(raw.(string))
			server.TPSCommand = runtimeTPSCommand(server.ModLoader)
		case RuntimeFieldLoaderVersion:
			server.LoaderVersion = raw.(string)
		case RuntimeFieldDockerImage:
			server.DockerImage = raw.(string)
		case RuntimeFieldMemory:
			value, ok := runtimePatchInteger(raw)
			if !ok {
				return fmt.Errorf("%w: memory must be a positive integer number of megabytes", ErrInvalidRuntimePatch)
			}
			server.Memory = value
		}
	}
	return nil
}

var runtimeFieldLabels = map[string]string{
	RuntimeFieldName:          "Name",
	RuntimeFieldMCVersion:     "Minecraft version",
	RuntimeFieldModLoader:     "Mod loader",
	RuntimeFieldLoaderVersion: "Loader version",
	RuntimeFieldDockerImage:   "Docker image",
	RuntimeFieldMemory:        "Memory",
}

// RuntimePatchSummary renders the touched field names for a batch item. The
// memory value carries its exact requested megabytes so the scheduling dialog
// and Overview review can show a human label instead of a raw payload key.
func RuntimePatchSummary(payload string) string {
	var patch map[string]any
	if err := json.Unmarshal([]byte(payload), &patch); err != nil || len(patch) == 0 {
		return "runtime update"
	}
	keys := make([]string, 0, len(patch))
	for key := range patch {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		label := runtimeFieldLabels[key]
		if label == "" {
			label = key
		}
		switch key {
		case RuntimeFieldLoaderVersion:
			if value, ok := patch[key].(string); ok && strings.TrimSpace(value) == "" {
				parts = append(parts, label+": latest")
				continue
			}
			parts = append(parts, label+": "+fmt.Sprint(patch[key]))
		case RuntimeFieldMemory:
			if value, ok := runtimePatchInteger(patch[key]); ok {
				parts = append(parts, fmt.Sprintf("%s: %d MB", label, value))
				continue
			}
			parts = append(parts, label)
		default:
			if value, ok := patch[key].(string); ok && strings.TrimSpace(value) != "" {
				parts = append(parts, label+": "+value)
				continue
			}
			parts = append(parts, label)
		}
	}
	return strings.Join(parts, ", ")
}

// StageServerRuntimeUpdateExpectingRevision records a typed Server runtime
// patch on the server's one open batch only when that batch is still the one
// the caller reviewed. The batch write, admission check, live-value read and
// row insert/merge share one transaction. Runtime patches are next-restart
// only: timed, idle, cron and legacy cron batches are refused instead of being
// retargeted.
//
// This variant discards the transaction receipt. Production callers that must
// continue a multi-section run use
// StageServerRuntimeUpdateExpectingRevisionReceipt.
func (s *Store) StageServerRuntimeUpdateExpectingRevision(ctx context.Context, serverID string, patch map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedRuntimeChange, error) {
	staged, _, err := s.stageServerRuntimeUpdate(ctx, serverID, patch, window, applyAt, idleMinutes, expectedBatchID, expectedRevision)
	return staged, err
}

// StageServerRuntimeUpdateExpectingRevisionReceipt is the production staging
// entry point for callers that must continue on the exact batch this mutation
// committed. The receipt is captured inside the staging transaction, so it
// cannot name a replacement batch created by another surface afterwards. A
// final runtime revert that closes the batch returns an empty receipt.
func (s *Store) StageServerRuntimeUpdateExpectingRevisionReceipt(ctx context.Context, serverID string, patch map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedRuntimeChange, UpdateBatchReceipt, error) {
	return s.stageServerRuntimeUpdate(ctx, serverID, patch, window, applyAt, idleMinutes, expectedBatchID, expectedRevision)
}

func (s *Store) stageServerRuntimeUpdate(ctx context.Context, serverID string, patch map[string]any, window UpdateWindow, applyAt *time.Time, idleMinutes int, expectedBatchID string, expectedRevision int64) (*StagedRuntimeChange, UpdateBatchReceipt, error) {
	if serverID == "" {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: server id is required", ErrInvalidRuntimePatch)
	}
	if err := ValidateRuntimePatch(patch); err != nil {
		return nil, UpdateBatchReceipt{}, err
	}
	if window == "" {
		window = UpdateWindowNextRestart
	}
	if window != UpdateWindowNextRestart {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: got %q", ErrRuntimeWindowUnsupported, window)
	}
	if applyAt != nil || idleMinutes != 0 {
		return nil, UpdateBatchReceipt{}, fmt.Errorf("%w: no apply time or idle minutes are accepted", ErrRuntimeWindowUnsupported)
	}

	var staged *StagedRuntimeChange
	var receipt UpdateBatchReceipt
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, created, err := ensureOpenBatch(tx, serverID, UpdateWindowNextRestart)
		if err != nil {
			return err
		}
		if err := checkReviewedBatch(batch, created, expectedBatchID, &expectedRevision); err != nil {
			return err
		}
		// The reviewed batch is the identity this transaction is writing to.
		// Keep it as the provisional receipt so an idempotent add can return
		// without a later read; the close path below clears it when the
		// mutation removes the last pending item.
		receipt = UpdateBatchReceipt{BatchID: batch.ID, Revision: batch.Revision}
		if err := requireBatchAdmission(tx, serverID); err != nil {
			return err
		}
		cron, err := hasBatchCronConfig(tx, batch.ID)
		if err != nil {
			return err
		}
		if cron {
			return fmt.Errorf("%w: open batch %s has an independently scheduled config row; apply or discard that config before staging runtime changes", ErrUpdateBatchConflict, batch.ID)
		}
		if !batchWindowMatches(batch, UpdateWindowNextRestart, nil, 0) {
			return batchWindowConflict(batch, UpdateWindowNextRestart, nil, 0)
		}

		server := &Server{}
		if err := tx.Where("id = ?", serverID).First(server).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrServerNotFound
			}
			return err
		}
		current := RuntimePatchFromServer(server)

		rows, err := batchRuntimeRows(tx, batch.ID)
		if err != nil {
			return err
		}
		payloads := make([]map[string]any, len(rows))
		bases := make([]map[string]any, len(rows))
		latestByKey := map[string]int{}
		for i := range rows {
			if strings.TrimSpace(rows[i].Payload) == "" {
				payloads[i] = map[string]any{}
			} else if err := json.Unmarshal([]byte(rows[i].Payload), &payloads[i]); err != nil {
				return fmt.Errorf("staged runtime payload is corrupt: %w", err)
			}
			if strings.TrimSpace(rows[i].BasePayload) == "" {
				bases[i] = map[string]any{}
			} else if err := json.Unmarshal([]byte(rows[i].BasePayload), &bases[i]); err != nil {
				return fmt.Errorf("staged runtime base payload is corrupt: %w", err)
			}
			for key := range payloads[i] {
				latestByKey[key] = i
			}
		}

		// Resolve the pin against the loader the batch will actually apply,
		// then validate the completed patch (including the clear this rule may
		// add) before any row is written.
		patch, err = runtimePatchWithStagedLoaderPinSemantics(current, payloads, patch)
		if err != nil {
			return err
		}
		if err := validateRuntimePatchFields(current, patch); err != nil {
			return err
		}
		if err := runtimePatchConfigConflict(tx, batch.ID, patch); err != nil {
			return err
		}

		rowUpdates := map[int]map[string]any{}
		baseAdds := map[int]map[string]any{}
		rowRemovals := map[int]map[string]bool{}
		newDiff := map[string]any{}
		for key, value := range patch {
			if index, ok := latestByKey[key]; ok {
				// A value staged back to the base/live value is a no-op, not an
				// engine change. Drop the field from the item instead of leaving
				// a payload that would recreate the container for nothing.
				baseValue, hasBase := bases[index][key]
				if !hasBase {
					baseValue = current[key]
					hasBase = true
				}
				if hasBase && runtimePatchValuesEqual(key, baseValue, value) {
					if rowRemovals[index] == nil {
						rowRemovals[index] = map[string]bool{}
					}
					rowRemovals[index][key] = true
					if update := rowUpdates[index]; update != nil {
						delete(update, key)
					}
					if add := baseAdds[index]; add != nil {
						delete(add, key)
					}
					continue
				}
				currentValue, present := payloads[index][key]
				if !present || !runtimePatchValuesEqual(key, currentValue, value) {
					if rowUpdates[index] == nil {
						rowUpdates[index] = map[string]any{}
					}
					rowUpdates[index][key] = value
				}
				if _, ok := bases[index][key]; !ok {
					if baseAdds[index] == nil {
						baseAdds[index] = map[string]any{}
					}
					baseAdds[index][key] = current[key]
				}
				continue
			}
			if currentValue, ok := current[key]; ok && runtimePatchValuesEqual(key, currentValue, value) {
				continue
			}
			newDiff[key] = value
		}
		for index, keys := range rowRemovals {
			for key := range keys {
				delete(payloads[index], key)
				delete(bases[index], key)
			}
		}
		if len(newDiff) > 0 {
			// Keep one typed runtime item per batch: new fields merge into the
			// newest remaining item and extend its base snapshot instead of
			// growing a second row with its own identity. An item whose fields
			// were all reverted is no longer a merge target.
			mergeIndex := -1
			for i := len(rows) - 1; i >= 0; i-- {
				if len(payloads[i]) > 0 {
					mergeIndex = i
					break
				}
			}
			if mergeIndex >= 0 {
				if rowUpdates[mergeIndex] == nil {
					rowUpdates[mergeIndex] = map[string]any{}
				}
				if baseAdds[mergeIndex] == nil {
					baseAdds[mergeIndex] = map[string]any{}
				}
				for key, value := range newDiff {
					rowUpdates[mergeIndex][key] = value
					baseAdds[mergeIndex][key] = current[key]
				}
				newDiff = nil
			}
		}

		touched := map[int]bool{}
		for index := range rowUpdates {
			touched[index] = true
		}
		for index := range baseAdds {
			touched[index] = true
		}
		for index := range rowRemovals {
			touched[index] = true
		}
		if len(touched) == 0 && len(newDiff) == 0 {
			if len(rows) == 0 {
				return fmt.Errorf("%w: no differences vs current runtime", ErrInvalidRuntimePatch)
			}
			// Every requested value is already staged. This is an idempotent
			// add, not an error, and it must not create a duplicate row.
			staged = &rows[len(rows)-1]
			return nil
		}
		// Refuse introducing or changing a reviewed-mod runtime target field
		// while a reviewed mod candidate is staged, while still permitting
		// reverts back to the live/base value.
		if runtimePatchChangesReviewedModTarget(newDiff) {
			if err := ensureNoStagedReviewedModCandidatesTx(tx, serverID); err != nil {
				return err
			}
		} else {
			for _, update := range rowUpdates {
				if runtimePatchChangesReviewedModTarget(update) {
					if err := ensureNoStagedReviewedModCandidatesTx(tx, serverID); err != nil {
						return err
					}
					break
				}
			}
		}

		for index := range touched {
			if len(payloads[index]) == 0 {
				// The last field in this item was reverted. Drop the item rather
				// than publish an empty patch that can only fail validation.
				if err := tx.Where("id = ? AND status = ?", rows[index].ID, StagedStatusStaged).
					Delete(&StagedRuntimeChange{}).Error; err != nil {
					return err
				}
				continue
			}
			if update := rowUpdates[index]; update != nil {
				payloads[index] = MergeMaps(payloads[index], update)
			}
			if add := baseAdds[index]; add != nil {
				bases[index] = MergeMaps(bases[index], add)
			}
			payload, err := json.Marshal(payloads[index])
			if err != nil {
				return err
			}
			updates := map[string]any{"payload": string(payload)}
			if len(baseAdds[index]) > 0 || len(rowRemovals[index]) > 0 {
				basePayload, err := json.Marshal(bases[index])
				if err != nil {
					return err
				}
				updates["base_payload"] = string(basePayload)
			}
			if err := tx.Model(&StagedRuntimeChange{}).
				Where("id = ? AND status = ?", rows[index].ID, StagedStatusStaged).
				Updates(updates).Error; err != nil {
				return err
			}
			rows[index].Payload = string(payload)
			if base, ok := updates["base_payload"].(string); ok {
				rows[index].BasePayload = base
			}
			staged = &rows[index]
		}
		if len(newDiff) > 0 {
			payload, err := json.Marshal(newDiff)
			if err != nil {
				return err
			}
			baseSnap := make(map[string]any, len(newDiff))
			for key := range newDiff {
				baseSnap[key] = current[key]
			}
			basePayload, err := json.Marshal(baseSnap)
			if err != nil {
				return err
			}
			row := &StagedRuntimeChange{
				ID:          uuid.NewString(),
				ServerID:    serverID,
				BatchID:     batch.ID,
				Payload:     string(payload),
				BasePayload: string(basePayload),
				Status:      StagedStatusStaged,
			}
			if err := tx.Create(row).Error; err != nil {
				return err
			}
			staged = row
		} else {
			// Return the newest item that still carries a field, if any. A
			// revert that removed the only field leaves no runtime item.
			staged = nil
			for i := len(rows) - 1; i >= 0; i-- {
				if len(payloads[i]) > 0 {
					staged = &rows[i]
					break
				}
			}
		}
		// A full revert removes the last item; close the now-empty batch instead
		// of leaving an unpublishable open batch behind. Other staged items and
		// an applied engine marker keep it open normally.
		if err := closeBatchIfNoPendingWork(tx, batch.ID); err != nil {
			return err
		}
		open, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if open == nil || open.ID != batch.ID {
			// This mutation closed the batch. Report no identity instead of the
			// just-closed one so a final full revert stays a normal no-op.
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

func validateRuntimePatchFields(current, patch map[string]any) error {
	for key := range patch {
		if _, ok := current[key]; !ok {
			return fmt.Errorf("%w: unknown runtime field %q", ErrInvalidRuntimePatch, key)
		}
	}
	return ValidateRuntimePatch(patch)
}

// runtimeConfigMirrorKeys maps a runtime field onto every ServerConfig key that
// publication of that field rewrites. A batch must not stage both descriptions
// of the same value: the typed runtime item and a config payload would
// otherwise have an undeclared precedence at publication.
func runtimeConfigMirrorKeys(runtimeKey string) []string {
	switch runtimeKey {
	case RuntimeFieldMCVersion:
		return []string{"version"}
	case RuntimeFieldModLoader:
		return []string{"type"}
	case RuntimeFieldMemory:
		// A memory publish rewrites the memory mirror and the derived heap
		// values together, so all three config descriptions overlap.
		return []string{"memory", "maxMemory", "initMemory"}
	default:
		return nil
	}
}

func batchConfigPayloadKeys(tx *gorm.DB, batchID string) (map[string]bool, error) {
	rows, err := batchConfigRows(tx, batchID)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for i := range rows {
		if strings.TrimSpace(rows[i].Payload) == "" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(rows[i].Payload), &payload); err != nil {
			return nil, fmt.Errorf("staged payload is corrupt: %w", err)
		}
		for key := range payload {
			keys[key] = true
		}
	}
	return keys, nil
}

func runtimePatchConfigConflict(tx *gorm.DB, batchID string, patch map[string]any) error {
	configKeys, err := batchConfigPayloadKeys(tx, batchID)
	if err != nil {
		return err
	}
	for runtimeKey := range patch {
		for _, configKey := range runtimeConfigMirrorKeys(runtimeKey) {
			if configKeys[configKey] {
				return fmt.Errorf("%w: batch %s already carries config field %q; apply or discard it before staging runtime field %q", ErrUpdateBatchConflict, batchID, configKey, runtimeKey)
			}
		}
	}
	return nil
}

func configPatchRuntimeConflict(tx *gorm.DB, batchID string, configKeys []string) error {
	if len(configKeys) == 0 {
		return nil
	}
	rows, err := batchRuntimeRows(tx, batchID)
	if err != nil {
		return err
	}
	staged := map[string]bool{}
	for i := range rows {
		if strings.TrimSpace(rows[i].Payload) == "" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(rows[i].Payload), &payload); err != nil {
			return fmt.Errorf("staged runtime payload is corrupt: %w", err)
		}
		for runtimeKey := range payload {
			staged[runtimeKey] = true
		}
	}
	for _, configKey := range configKeys {
		for runtimeKey := range staged {
			for _, mirror := range runtimeConfigMirrorKeys(runtimeKey) {
				if mirror == configKey {
					return fmt.Errorf("%w: batch %s already carries runtime field %q; apply or discard it before staging config field %q", ErrUpdateBatchConflict, batchID, runtimeKey, configKey)
				}
			}
		}
	}
	return nil
}

func batchRuntimeRows(tx *gorm.DB, batchID string) ([]StagedRuntimeChange, error) {
	var rows []StagedRuntimeChange
	if err := tx.Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Order("created_at asc").Order("rowid asc").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read staged runtime batch: %w", err)
	}
	return rows, nil
}

// ListBatchRuntime returns runtime rows still waiting in one batch.
func (s *Store) ListBatchRuntime(ctx context.Context, batchID string) ([]StagedRuntimeChange, error) {
	var rows []StagedRuntimeChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Order("created_at asc").Order("rowid asc").
		Find(&rows).Error
	return rows, err
}

// ListBatchRuntimeStatus returns runtime rows in one batch with a status.
func (s *Store) ListBatchRuntimeStatus(ctx context.Context, batchID string, status StagedStatus) ([]StagedRuntimeChange, error) {
	var rows []StagedRuntimeChange
	err := s.db.WithContext(ctx).
		Where("batch_id = ? AND status = ?", batchID, status).
		Order("created_at asc").Order("rowid asc").
		Find(&rows).Error
	return rows, err
}

// ListStagedRuntimeChanges returns runtime rows for a server with a status.
func (s *Store) ListStagedRuntimeChanges(ctx context.Context, serverID string, status StagedStatus) ([]StagedRuntimeChange, error) {
	var rows []StagedRuntimeChange
	q := s.db.WithContext(ctx).Where("server_id = ?", serverID).Order("created_at asc")
	if status != "" {
		q = q.Where("status = ?", status)
	}
	err := q.Find(&rows).Error
	return rows, err
}

// HasAppliedRuntimeEngineChange reports whether the server's still-open batch
// contains an applied runtime row that changed an engine field and has not been
// consumed by a successful replacement. Such a row is written just before the
// caller recreates the container; if the process dies in between, the open
// batch and this row are the durable recovery marker that the next
// start/restart must recreate instead of starting the old container.
func (s *Store) HasAppliedRuntimeEngineChange(ctx context.Context, serverID string) (bool, error) {
	if serverID == "" {
		return false, nil
	}
	batch, err := s.OpenUpdateBatch(ctx, serverID)
	if err != nil {
		return false, err
	}
	if batch == nil {
		return false, nil
	}
	return batchHasAppliedRuntimeEngineChange(s.db.WithContext(ctx), batch.ID)
}

// runtimePayloadEngineChanged reports whether a runtime row's payload touches
// an engine field rather than display metadata alone.
func runtimePayloadEngineChanged(payload string) (bool, error) {
	var patch map[string]any
	if err := json.Unmarshal([]byte(payload), &patch); err != nil {
		return false, fmt.Errorf("staged runtime payload is corrupt: %w", err)
	}
	return RuntimePatchEngineChanged(patch), nil
}

// batchHasAppliedRuntimeEngineChange reports whether the batch carries an
// applied engine row whose replacement is still owed. A name-only applied row
// does not request a recreate and must not block discard or window edits.
func batchHasAppliedRuntimeEngineChange(tx *gorm.DB, batchID string) (bool, error) {
	var rows []StagedRuntimeChange
	if err := tx.Where("batch_id = ? AND status = ?", batchID, StagedStatusApplied).Find(&rows).Error; err != nil {
		return false, fmt.Errorf("failed to read applied runtime rows: %w", err)
	}
	for i := range rows {
		engine, err := runtimePayloadEngineChanged(rows[i].Payload)
		if err != nil {
			return false, err
		}
		if engine {
			return true, nil
		}
	}
	return false, nil
}

// hasPendingBatchRuntime reports whether the batch still carries runtime work
// that must keep its next-restart-only admission: a staged row, or an applied
// engine row still waiting for its replacement. Consumed and name-only applied
// rows do not block discard, window edits, or a cron join.
func hasPendingBatchRuntime(tx *gorm.DB, batchID string) (bool, error) {
	var staged int64
	if err := tx.Model(&StagedRuntimeChange{}).
		Where("batch_id = ? AND status = ?", batchID, StagedStatusStaged).
		Count(&staged).Error; err != nil {
		return false, fmt.Errorf("failed to read staged runtime rows: %w", err)
	}
	if staged > 0 {
		return true, nil
	}
	return batchHasAppliedRuntimeEngineChange(tx, batchID)
}

// ConsumeAppliedRuntimeEngineChanges marks applied engine rows in the server's
// open batch as consumed after exactly one successful container replacement.
// The row stays as an audit record, staged items in the same batch are left
// untouched, and the batch may close normally once no staged work remains.
func (s *Store) ConsumeAppliedRuntimeEngineChanges(ctx context.Context, serverID string) (int64, error) {
	if serverID == "" {
		return 0, nil
	}
	var consumed int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		batch, err := openUpdateBatch(tx, serverID)
		if err != nil {
			return err
		}
		if batch == nil {
			return nil
		}
		var rows []StagedRuntimeChange
		if err := tx.Where("batch_id = ? AND status = ?", batch.ID, StagedStatusApplied).Find(&rows).Error; err != nil {
			return fmt.Errorf("failed to read applied runtime rows: %w", err)
		}
		ids := make([]string, 0, len(rows))
		for i := range rows {
			engine, err := runtimePayloadEngineChanged(rows[i].Payload)
			if err != nil {
				return err
			}
			if engine {
				ids = append(ids, rows[i].ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		res := tx.Model(&StagedRuntimeChange{}).
			Where("id IN ? AND status = ?", ids, StagedStatusApplied).
			Update("status", StagedStatusConsumed)
		if res.Error != nil {
			return res.Error
		}
		consumed = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return consumed, nil
}

// GetStagedRuntimeChange loads one runtime row, including a closed one.
func (s *Store) GetStagedRuntimeChange(ctx context.Context, id string) (*StagedRuntimeChange, error) {
	var row StagedRuntimeChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// DiscardStagedRuntimeChange marks one runtime row discarded. It is
// idempotent for a row already discarded.
func (s *Store) DiscardStagedRuntimeChange(ctx context.Context, id string) error {
	var row StagedRuntimeChange
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return err
	}
	if row.Status == StagedStatusDiscarded {
		return nil
	}
	if row.Status != StagedStatusStaged {
		return fmt.Errorf("staged runtime %s is %s", id, row.Status)
	}
	return s.db.WithContext(ctx).Model(&StagedRuntimeChange{}).
		Where("id = ? AND status = ?", id, StagedStatusStaged).
		Update("status", StagedStatusDiscarded).Error
}

// RuntimeBaseStillMatches reports whether the live runtime fields still hold
// the values a staged item was reviewed against.
func RuntimeBaseStillMatches(live map[string]any, basePayload string) error {
	return runtimeBaseStillMatches(live, basePayload)
}

func runtimeBaseStillMatches(live map[string]any, basePayload string) error {
	if strings.TrimSpace(basePayload) == "" {
		return nil
	}
	var expected map[string]any
	if err := json.Unmarshal([]byte(basePayload), &expected); err != nil {
		return fmt.Errorf("staged runtime base payload is corrupt: %w", err)
	}
	for key, want := range expected {
		have, ok := live[key]
		if !ok {
			have = nil
		}
		if !runtimePatchValuesEqual(key, have, want) {
			return fmt.Errorf("%w: %s", ErrStagedRuntimeMoved, key)
		}
	}
	return nil
}

// ApplyStagedRuntimeChange writes one staged runtime patch to the live Server
// row and marks the item applied. It refuses before writing when a field moved
// after staging. The returned Server is the row as it now stands.
func (s *Store) ApplyStagedRuntimeChange(ctx context.Context, id string) (*StagedRuntimeChange, *Server, error) {
	var applied *StagedRuntimeChange
	var result *Server
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&StagedRuntimeChange{}).
			Where("id = ? AND status = ?", id, StagedStatusStaged).
			UpdateColumn("status", "applying")
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return fmt.Errorf("only staged runtime changes can be applied")
		}
		var staged StagedRuntimeChange
		if err := tx.Where("id = ?", id).First(&staged).Error; err != nil {
			return fmt.Errorf("staged runtime change not found: %w", err)
		}
		var diff map[string]any
		if err := json.Unmarshal([]byte(staged.Payload), &diff); err != nil {
			return fmt.Errorf("staged runtime payload is corrupt: %w", err)
		}
		if diff == nil {
			return fmt.Errorf("staged runtime payload must be a JSON object")
		}
		if runtimePatchChangesReviewedModTarget(diff) {
			if err := ensureNoStagedReviewedModCandidatesTx(tx, staged.ServerID); err != nil {
				return err
			}
		}
		var server Server
		if err := tx.Where("id = ?", staged.ServerID).First(&server).Error; err != nil {
			return fmt.Errorf("server not found")
		}
		live := RuntimePatchFromServer(&server)
		if normalized, changed := runtimePatchWithLoaderPinSemantics(live, diff); changed {
			// A row staged before the family-change rule may carry a loader
			// change without its pin clear. Make the clear explicit before the
			// base compare and persist it so rollback records the same intent.
			diff = normalized
			payload, err := json.Marshal(diff)
			if err != nil {
				return fmt.Errorf("failed to serialize staged runtime payload: %w", err)
			}
			staged.Payload = string(payload)
		}
		if err := runtimeBaseStillMatches(live, staged.BasePayload); err != nil {
			return err
		}
		// Apply only the staged diff. Passing the whole live map would validate
		// unrelated legacy empties and would recompute TPSCommand whenever the
		// loader happens to be in the map, even for a name-only or version-only
		// apply.
		previous := make(map[string]any, len(diff))
		for key := range diff {
			previous[key] = live[key]
		}
		if err := ApplyRuntimePatchToServer(&server, diff); err != nil {
			return err
		}
		// Persist only the staged columns. A whole-row save here would replay
		// every other column as read at :1012, so a routing claim committing in
		// between would be reverted (OSS-508).
		appliedFields := RuntimePatchFromServer(&server)
		updates := make(map[string]interface{}, len(diff)+1)
		for key := range diff {
			value, ok := appliedFields[key]
			if !ok {
				return fmt.Errorf("unsupported runtime field %q", key)
			}
			updates[key] = value
		}
		if _, reloaded := diff[RuntimeFieldModLoader]; reloaded {
			// The loader change derives the TPS command; keep them in step.
			updates["tps_command"] = server.TPSCommand
		}
		if len(updates) > 0 {
			if err := tx.Model(&Server{}).Where("id = ?", server.ID).Updates(updates).Error; err != nil {
				return fmt.Errorf("failed to save runtime server fields: %w", err)
			}
		}
		configMirrorPayload := ""
		if _, ok := diff[RuntimeFieldMemory]; ok {
			captured, err := captureRuntimeConfigMirror(tx, server.ID)
			if err != nil {
				return err
			}
			configMirrorPayload = captured
		}
		if err := mirrorRuntimeConfigFields(tx, &server, diff); err != nil {
			return err
		}
		prevBytes, err := json.Marshal(previous)
		if err != nil {
			return fmt.Errorf("failed to serialize previous runtime state: %w", err)
		}
		now := time.Now()
		staged.PreviousPayload = string(prevBytes)
		staged.ConfigMirrorPayload = configMirrorPayload
		staged.Status = StagedStatusApplied
		staged.AppliedAt = &now
		if err := tx.Save(&staged).Error; err != nil {
			return fmt.Errorf("failed to mark staged runtime as applied: %w", err)
		}
		applied = &staged
		result = &server
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return applied, result, nil
}

// runtimeConfigMirrorSnapshot records the ServerConfig memory mirrors exactly
// as they were before a runtime patch was published. Pointer fields preserve
// NULL so compensation can restore a formerly nil value instead of inventing
// one. Present distinguishes an existing row from a server with no config row.
type runtimeConfigMirrorSnapshot struct {
	Present    bool    `json:"present"`
	Memory     *string `json:"memory"`
	MaxMemory  *string `json:"max_memory"`
	InitMemory *string `json:"init_memory"`
}

func captureRuntimeConfigMirror(tx *gorm.DB, serverID string) (string, error) {
	snapshot := runtimeConfigMirrorSnapshot{}
	var cfg ServerConfig
	err := tx.Where("server_id = ?", serverID).First(&cfg).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		// No row existed at apply time. Compensation must not create one.
	case err != nil:
		return "", fmt.Errorf("failed to read server config mirror: %w", err)
	default:
		snapshot = runtimeConfigMirrorSnapshot{
			Present:    true,
			Memory:     cfg.Memory,
			MaxMemory:  cfg.MaxMemory,
			InitMemory: cfg.InitMemory,
		}
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return "", fmt.Errorf("failed to serialize server config mirror: %w", err)
	}
	return string(payload), nil
}

// mirrorRuntimeConfigFields keeps ServerConfig's synchronized runtime mirrors
// (Version, Type and the derived memory heap values) consistent with the
// Server row after a runtime patch. Only the fields the patch touched change.
func mirrorRuntimeConfigFields(tx *gorm.DB, server *Server, diff map[string]any) error {
	updates := map[string]any{}
	if _, ok := diff[RuntimeFieldMCVersion]; ok {
		updates["version"] = server.MCVersion
	}
	if _, ok := diff[RuntimeFieldModLoader]; ok {
		updates["type"] = NormalizeModLoaderForType(server.ModLoader)
	}
	if _, ok := diff[RuntimeFieldMemory]; ok {
		alloc := utils.CalculateMemoryAllocation(server.Memory)
		updates["max_memory"] = alloc.MaxMemoryStr
		updates["init_memory"] = alloc.InitMemoryStr
		var cfg ServerConfig
		if err := tx.Where("server_id = ?", server.ID).First(&cfg).Error; err == nil {
			if cfg.Memory != nil {
				updates["memory"] = alloc.MaxMemoryStr
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if len(updates) == 0 {
		return nil
	}
	return tx.Model(&ServerConfig{}).Where("server_id = ?", server.ID).Updates(updates).Error
}

func nullableStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// restoreRuntimeConfigMemoryMirror puts the captured pre-publication memory
// mirrors back after compensation. Each column still at its applied value is
// restored; one already at the captured value is skipped, and any other live
// value refuses instead of overwriting a newer change. Only the three memory
// columns are updated, and a server that had no config row stays without one.
func restoreRuntimeConfigMemoryMirror(tx *gorm.DB, serverID string, diff map[string]any, payload string) error {
	if _, ok := diff[RuntimeFieldMemory]; !ok || strings.TrimSpace(payload) == "" {
		return nil
	}
	var snapshot runtimeConfigMirrorSnapshot
	if err := json.Unmarshal([]byte(payload), &snapshot); err != nil {
		return fmt.Errorf("staged runtime config mirror is corrupt: %w", err)
	}
	if !snapshot.Present {
		return nil
	}
	requested, ok := runtimePatchInteger(diff[RuntimeFieldMemory])
	if !ok {
		return fmt.Errorf("%w: memory must be a positive integer number of megabytes", ErrInvalidRuntimePatch)
	}
	alloc := utils.CalculateMemoryAllocation(requested)
	appliedMemory := (*string)(nil)
	if snapshot.Memory != nil {
		appliedMemory = &alloc.MaxMemoryStr
	}
	var cfg ServerConfig
	err := tx.Where("server_id = ?", serverID).First(&cfg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read server config mirror: %w", err)
	}
	updates := map[string]any{}
	restore := func(column string, current, previous, applied *string) error {
		if nullableStringEqual(previous, applied) {
			// Publication left this column unchanged, so there is nothing to
			// compensate and a later unrelated value must survive.
			return nil
		}
		switch {
		case nullableStringEqual(current, applied):
			if previous == nil {
				updates[column] = nil
			} else {
				updates[column] = *previous
			}
		case nullableStringEqual(current, previous):
			return nil
		default:
			return fmt.Errorf("%w: %s", ErrStagedRuntimeMoved, column)
		}
		return nil
	}
	if err := restore("memory", cfg.Memory, snapshot.Memory, appliedMemory); err != nil {
		return err
	}
	if err := restore("max_memory", cfg.MaxMemory, snapshot.MaxMemory, &alloc.MaxMemoryStr); err != nil {
		return err
	}
	if err := restore("init_memory", cfg.InitMemory, snapshot.InitMemory, &alloc.InitMemoryStr); err != nil {
		return err
	}
	if len(updates) == 0 {
		return nil
	}
	return tx.Model(&ServerConfig{}).Where("server_id = ?", serverID).Updates(updates).Error
}

// RevertStagedRuntimeApplyToStaged restores a previously applied runtime row
// and returns it to staged. A field still at the staged value is restored, one
// already at its recorded base is skipped, and any other live value refuses.
// Memory compensation also restores the exact pre-publication ServerConfig
// mirrors instead of recalculating them from the restored Server value.
func (s *Store) RevertStagedRuntimeApplyToStaged(ctx context.Context, id string) (*StagedRuntimeChange, error) {
	var reverted *StagedRuntimeChange
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var staged StagedRuntimeChange
		if err := tx.Where("id = ?", id).First(&staged).Error; err != nil {
			return err
		}
		switch staged.Status {
		case StagedStatusStaged:
			reverted = &staged
			return nil
		case StagedStatusApplied:
		default:
			return fmt.Errorf("staged runtime %s is %s", id, staged.Status)
		}
		claim := tx.Model(&StagedRuntimeChange{}).
			Where("id = ? AND status = ?", id, StagedStatusApplied).
			UpdateColumn("status", "rolling_back")
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return fmt.Errorf("only applied runtime changes can be reverted")
		}
		var diff, previous map[string]any
		if err := json.Unmarshal([]byte(staged.Payload), &diff); err != nil {
			return fmt.Errorf("staged runtime payload is corrupt: %w", err)
		}
		if err := json.Unmarshal([]byte(staged.PreviousPayload), &previous); err != nil {
			return fmt.Errorf("staged runtime previous payload is corrupt: %w", err)
		}
		var server Server
		if err := tx.Where("id = ?", staged.ServerID).First(&server).Error; err != nil {
			return fmt.Errorf("server not found")
		}
		live := RuntimePatchFromServer(&server)
		restore := map[string]any{}
		for key, prev := range previous {
			current := live[key]
			if runtimePatchValuesEqual(key, current, diff[key]) {
				restore[key] = prev
				continue
			}
			if runtimePatchValuesEqual(key, current, prev) {
				continue
			}
			return fmt.Errorf("%w: %s", ErrStagedRuntimeMoved, key)
		}
		mirrorRestore := restore
		hasConfigMirror := strings.TrimSpace(staged.ConfigMirrorPayload) != ""
		if hasConfigMirror {
			mirrorRestore = make(map[string]any, len(restore))
			for key, value := range restore {
				if key != RuntimeFieldMemory {
					mirrorRestore[key] = value
				}
			}
		}
		if len(restore) > 0 {
			if err := ApplyRuntimePatchToServer(&server, restore); err != nil {
				return err
			}
			if err := tx.Save(&server).Error; err != nil {
				return fmt.Errorf("failed to restore runtime server fields: %w", err)
			}
			if err := mirrorRuntimeConfigFields(tx, &server, mirrorRestore); err != nil {
				return err
			}
		}
		if hasConfigMirror {
			if err := restoreRuntimeConfigMemoryMirror(tx, server.ID, diff, staged.ConfigMirrorPayload); err != nil {
				return err
			}
		}
		staged.Status = StagedStatusStaged
		staged.AppliedAt = nil
		staged.ConfigMirrorPayload = ""
		if err := tx.Save(&staged).Error; err != nil {
			return fmt.Errorf("failed to restage runtime change: %w", err)
		}
		reverted = &staged
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reverted, nil
}
