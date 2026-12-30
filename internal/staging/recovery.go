// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// PublicationRecoverySummary reports how many interrupted staged publications
// were resolved by observing the daemon identity.
type PublicationRecoverySummary struct {
	Scanned     int
	Completed   int
	Retried     int
	NeedsReview int
}

type publicationRecoveryResult int

const (
	publicationRecoveryRetried publicationRecoveryResult = iota
	publicationRecoveryCompleted
)

// RecoverInterruptedPublications resolves a journaled "apply-batch" operation
// whose publisher outcome may be uncertain. It observes the canonical container
// identity before writing anything:
//   - a new identity proves the replacement accepted the batch, so the batch is
//     finalized without touching the container again;
//   - the original identity (or no container when there was none) proves the
//     replacement was not accepted, so the retained files, config, module rows
//     and snapshot are compensated and the batch becomes retryable;
//   - an observation error, absent old container or failed write keeps the
//     journal lock and reports the batch for review;
//   - so does a server that is no longer bound to the daemon the publication was
//     sent to, whenever that is found: before the observation, before a write, or
//     in the release itself.
//
// The caller must run this before a sweep can retry the batch.
func RecoverInterruptedPublications(ctx context.Context, store *storage.Store, observer operation.Observer, log *logger.Logger, resolvers ...*nodestorage.Resolver) (PublicationRecoverySummary, error) {
	var summary PublicationRecoverySummary
	if store == nil {
		return summary, nil
	}
	ops, err := store.ListActiveServerOperations(ctx)
	if err != nil {
		return summary, fmt.Errorf("list interrupted staged publications: %w", err)
	}
	resolver := firstResolver(resolvers)
	for i := range ops {
		op := ops[i]
		if op.Kind != "apply-batch" {
			continue
		}
		summary.Scanned++
		publication, gateErr := module.TryBeginServerStagedPublication(op.ServerID)
		if gateErr != nil {
			// Leave the journal lock held while an archive export, another
			// publication, or a direct data write owns the server path.
			summary.NeedsReview++
			if noteErr := notePublicationReview(ctx, store, log, op, gateErr); noteErr != nil && log != nil {
				log.Error("Interrupted staged publication %s for server %s stays locked: %v", op.ID, op.ServerID, noteErr)
			}
			continue
		}
		result, recoverErr := recoverPublication(ctx, store, observer, op, resolver)
		publication.Release()
		if recoverErr != nil {
			summary.NeedsReview++
			if noteErr := notePublicationReview(ctx, store, log, op, recoverErr); noteErr != nil && log != nil {
				log.Error("Interrupted staged publication %s for server %s stays locked: %v", op.ID, op.ServerID, noteErr)
			}
			continue
		}
		switch result {
		case publicationRecoveryCompleted:
			summary.Completed++
		default:
			summary.Retried++
		}
	}
	return summary, nil
}

func recoverPublication(ctx context.Context, store *storage.Store, observer operation.Observer, op storage.ServerOperation, resolver *nodestorage.Resolver) (publicationRecoveryResult, error) {
	server, err := store.GetServer(ctx, op.ServerID)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	// This is the identity the publisher durably recorded. Capture it before
	// any update: an out-of-band Docker change must never become the recorded
	// replacement just because it was observed first.
	recorded := server.ContainerID
	// A moved binding, or an answer from another daemon, justifies neither
	// completing nor compensating the batch.
	observed, binding, err := operation.ObserveRecordedBinding(ctx, store, observer, op)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	if observed.Exists && observed.ContainerID == "" {
		return publicationRecoveryRetried, errors.New("the daemon reported a container without an identity")
	}
	recordedReplacement := recorded != "" && recorded != op.ContainerID
	accepted := observed.Exists && ((recordedReplacement && observed.ContainerID == recorded) ||
		(op.ContainerID == "" && recorded == ""))
	baselineRetained := observed.Exists && op.ContainerID != "" && observed.ContainerID == op.ContainerID
	if observed.Exists && !accepted && !baselineRetained {
		// The observed container is neither the journal baseline nor the
		// replacement this publisher recorded. Completing would delete the undo
		// snapshot on the strength of an unrelated manual change.
		if err := notePublicationRetained(ctx, store, op, "observed container identity matches neither the journal baseline nor the recorded replacement; confirm the live container and batch before retrying"); err != nil {
			return publicationRecoveryRetried, err
		}
		return publicationRecoveryRetried, fmt.Errorf("container identity %s matches neither the journal baseline nor the recorded replacement; staged publication retained", shortContainerID(observed.ContainerID))
	}
	batch, err := store.OpenUpdateBatch(ctx, op.ServerID)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	if batch == nil {
		// Publication bookkeeping finished before the journal; only the lock is
		// left. Nothing may be replayed.
		if err := releaseRecoveredPublication(ctx, store, op, binding, "staged publication completed; released the interrupted journal lock"); err != nil {
			return publicationRecoveryRetried, err
		}
		return publicationRecoveryCompleted, nil
	}
	content, err := store.ListBatchContent(ctx, batch.ID)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	if !observed.Exists && (op.ContainerID != "" || recorded != "") {
		// The known container disappeared. That is not proof the replacement was
		// rejected, so keep the lock instead of compensating under an unknown
		// runtime.
		if err := notePublicationRetained(ctx, store, op, "container identity is absent; confirm the live container and batch before retrying"); err != nil {
			return publicationRecoveryRetried, err
		}
		return publicationRecoveryRetried, fmt.Errorf("container %s is absent; staged publication retained", op.ContainerID)
	}
	// The node can have been edited since it was observed.
	if err := store.CheckServerOperationBinding(ctx, op.ID, op.Phase, binding); err != nil {
		return publicationRecoveryRetried, err
	}
	if accepted {
		if observed.ContainerID != recorded {
			if err := recordObservedIdentity(ctx, store, server, observed.ContainerID); err != nil {
				return publicationRecoveryRetried, err
			}
		}
		if err := completeRecoveredPublication(ctx, store, server, batch, resolver); err != nil {
			return publicationRecoveryCompleted, err
		}
		if err := releaseRecoveredPublication(ctx, store, op, binding, fmt.Sprintf("replacement %s accepted the staged batch; completed publication", shortContainerID(observed.ContainerID))); err != nil {
			return publicationRecoveryCompleted, err
		}
		return publicationRecoveryCompleted, nil
	}
	if observed.Exists && observed.ContainerID != recorded {
		// The observed container is the journal baseline again (a rolled-back
		// replacement). Record that canonical identity before compensating.
		if err := recordObservedIdentity(ctx, store, server, observed.ContainerID); err != nil {
			return publicationRecoveryRetried, err
		}
	}
	recreatesModule, err := hasStagedModuleRecreate(ctx, store, server, content, resolver)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	if recreatesModule {
		// The server container stayed put, but a module recreate may already have
		// replaced its own container. That identity is not on the server row, so
		// restoring the module row could land under the replacement. An in-place
		// module change leaves that runtime where it was and is safe to restore.
		if err := notePublicationRetained(ctx, store, op, "staged module runtime may already have been replaced; confirm the module container and batch before retrying"); err != nil {
			return publicationRecoveryRetried, err
		}
		return publicationRecoveryRetried, errors.New("staged module runtime identity is unverified; publication retained")
	}
	acc, err := openAccessor(ctx, store, server, resolver)
	if err != nil {
		return publicationRecoveryRetried, err
	}
	defer func() { _ = acc.Close() }()
	// Storage was opened on the node the server has now. Another node's storage
	// has no undo snapshot, which reads as a batch that wrote nothing.
	if err := store.CheckServerOperationBinding(ctx, op.ID, op.Phase, binding); err != nil {
		return publicationRecoveryRetried, err
	}
	if err := compensateRecoveredPublication(ctx, store, server, batch, acc); err != nil {
		return publicationRecoveryRetried, err
	}
	if err := releaseRecoveredPublication(ctx, store, op, binding, "original container retained; staged publication compensated and left retryable"); err != nil {
		return publicationRecoveryRetried, err
	}
	return publicationRecoveryRetried, nil
}

func completeRecoveredPublication(ctx context.Context, store *storage.Store, server *storage.Server, batch *storage.ServerUpdateBatch, resolver *nodestorage.Resolver) error {
	content, err := store.ListBatchContent(ctx, batch.ID)
	if err != nil {
		return err
	}
	runtimes, err := store.ListBatchRuntime(ctx, batch.ID)
	if err != nil {
		return err
	}
	if len(runtimes) > 0 {
		return fmt.Errorf("staged runtime rows are still waiting in batch %s; retain the batch for review", batch.ID)
	}
	for i := range content {
		if err := store.MarkStagedContentApplied(ctx, content[i].ID); err != nil {
			return fmt.Errorf("mark recovered staged content %s applied: %w", content[i].ID, err)
		}
	}
	if err := cleanupBatchRecovery(ctx, store, server, batch.ID, resolver); err != nil {
		return fmt.Errorf("clean recovered publication snapshot: %w", err)
	}
	return store.CloseUpdateBatch(ctx, batch.ID, storage.UpdateBatchApplied)
}

func compensateRecoveredPublication(ctx context.Context, store *storage.Store, server *storage.Server, batch *storage.ServerUpdateBatch, acc nodestorage.Accessor) error {
	content, err := store.ListBatchContent(ctx, batch.ID)
	if err != nil {
		return err
	}
	if err := restoreStagedModuleRows(ctx, store, server, content, acc); err != nil {
		return err
	}
	if err := restoreBatchRecovery(ctx, acc, batch.ID); err != nil {
		return err
	}
	configs, err := store.ListStagedConfigChanges(ctx, server.ID, storage.StagedStatusApplied)
	if err != nil {
		return err
	}
	for _, cfg := range configs {
		if cfg.BatchID != batch.ID {
			continue
		}
		if _, err := transitionBatchConfig(ctx, store, cfg.ID, activity.EventStagedConfigRevert); err != nil {
			return fmt.Errorf("restage config %s after uncertain publication: %w", cfg.ID, err)
		}
	}
	runtimes, err := store.ListBatchRuntimeStatus(ctx, batch.ID, storage.StagedStatusApplied)
	if err != nil {
		return err
	}
	for _, runtimeRow := range runtimes {
		if _, err := store.RevertStagedRuntimeApplyToStaged(ctx, runtimeRow.ID); err != nil {
			return fmt.Errorf("restage runtime %s after uncertain publication: %w", runtimeRow.ID, err)
		}
	}
	routings, err := store.ListBatchRoutingStatus(ctx, batch.ID, storage.StagedStatusApplied)
	if err != nil {
		return err
	}
	for _, routingRow := range routings {
		if _, err := store.RevertStagedRoutingApplyToStaged(ctx, routingRow.ID); err != nil {
			return fmt.Errorf("restage routing %s after uncertain publication: %w", routingRow.ID, err)
		}
	}
	return nil
}

// restoreStagedModuleRows puts each staged module field back to its recorded
// base value. A field that still holds the staged value is restored. A field
// that already holds its base value was compensated by an earlier attempt and
// is skipped, so a partial compensation can be finished by a bounded retry. Any
// other live value is an unrelated later change and still refuses.
func restoreStagedModuleRows(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedContentChange, acc nodestorage.Accessor) error {
	for _, row := range rows {
		if row.Kind != storage.StagedKindModule {
			continue
		}
		payload, err := readModulePayload(acc, row.StagePath)
		if err != nil {
			return err
		}
		module, err := store.GetModule(ctx, payload.ModuleID)
		if err != nil {
			return err
		}
		if module.ServerID != server.ID {
			return fmt.Errorf("staged module %s is not on this server", payload.ModuleID)
		}
		base := make(map[string]ModuleField, len(payload.Fields))
		for name, field := range payload.Fields {
			current, err := moduleFieldValue(name, currentModuleField(module, name))
			if err != nil {
				return err
			}
			stagedValue, err := moduleFieldValue(name, field.Value)
			if err != nil {
				return err
			}
			baseValue, err := moduleFieldValue(name, field.Base)
			if err != nil {
				return err
			}
			switch current {
			case stagedValue:
				base[name] = ModuleField{Base: field.Base, Value: field.Base}
			case baseValue:
				// Already compensated by an interrupted earlier attempt.
			default:
				return fmt.Errorf("staged module %s field %s changed after the uncertain publication; resolve the batch manually", payload.ModuleID, name)
			}
		}
		if len(base) == 0 {
			continue
		}
		if err := assignModuleFields(module, base); err != nil {
			return err
		}
		if err := store.UpdateModule(ctx, module); err != nil {
			return err
		}
	}
	return nil
}

func recordObservedIdentity(ctx context.Context, store *storage.Store, server *storage.Server, containerID string) error {
	server.ContainerID = containerID
	identityCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Recovery owns only the container identity it observed. A whole-row save
	// would roll back a routing claim made while recovery was inspecting the
	// container (OSS-508).
	if err := store.UpdateServerFields(identityCtx, server.ID, map[string]interface{}{
		"container_id": containerID,
	}); err != nil {
		return fmt.Errorf("record observed container identity: %w", err)
	}
	return nil
}

// releaseRecoveredPublication releases the lock only while the server still has
// the binding the observation was accepted for.
func releaseRecoveredPublication(ctx context.Context, store *storage.Store, op storage.ServerOperation, binding storage.ServerBinding, detail string) error {
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return store.RecoverServerOperation(recoveryCtx, op.ID, op.Phase, detail, binding)
}

func notePublicationReview(ctx context.Context, store *storage.Store, log *logger.Logger, op storage.ServerOperation, cause error) error {
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	detail := fmt.Sprintf("%s; staged publication retained before identity reconciliation: %v", operation.UncertainOutcomeMarker, cause)
	if err := store.NoteActiveServerOperation(noteCtx, op.ID, detail); err != nil {
		return err
	}
	if log != nil {
		log.Error("Interrupted staged publication %s for server %s requires review: %v", op.ID, op.ServerID, cause)
	}
	return nil
}

func notePublicationRetained(ctx context.Context, store *storage.Store, op storage.ServerOperation, detail string) error {
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return store.NoteActiveServerOperation(noteCtx, op.ID, detail)
}

func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// hasStagedModuleRecreate reports whether any staged module in rows will
// recreate its container. Only that case replaces a module runtime whose
// identity is not recorded on the server row; an in-place change leaves the
// runtime where it was and its row can be restored safely.
func hasStagedModuleRecreate(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedContentChange, resolver *nodestorage.Resolver) (bool, error) {
	hasModule := false
	for _, row := range rows {
		if row.Kind == storage.StagedKindModule {
			hasModule = true
			break
		}
	}
	if !hasModule {
		return false, nil
	}
	acc, err := openAccessor(ctx, store, server, resolver)
	if err != nil {
		return false, err
	}
	defer func() { _ = acc.Close() }()
	for _, row := range rows {
		if row.Kind != storage.StagedKindModule {
			continue
		}
		payload, err := readModulePayload(acc, row.StagePath)
		if err != nil {
			// An unreadable payload came from the same uncertain publication.
			// Fail closed by retaining the batch rather than compensating blindly.
			return false, err
		}
		if payload.NeedsRecreate {
			return true, nil
		}
	}
	return false, nil
}

// restoreBatchRecovery restores the recovery snapshot committed by this batch
// before its first live write. A missing manifest means no live write began, so
// any partial preparation directory is discarded and the batch can retry.
func restoreBatchRecovery(ctx context.Context, acc nodestorage.Accessor, batchID string) error {
	recovery := path.Join(undoRoot, batchID)
	data, err := readUndoManifest(ctx, acc, path.Join(recovery, "manifest.json"))
	if err != nil {
		if os.IsNotExist(err) {
			if _, statErr := acc.Stat(recovery); statErr == nil {
				return acc.RemoveAll(recovery)
			}
			return nil
		}
		return err
	}
	var manifest struct {
		Version int         `json:"version"`
		BatchID string      `json:"batch_id"`
		Entries []undoEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("staged recovery manifest for batch %s is corrupt: %w", batchID, err)
	}
	if manifest.BatchID != batchID {
		return fmt.Errorf("staged recovery manifest belongs to batch %s, not %s", manifest.BatchID, batchID)
	}
	snaps := make([]fileSnap, 0, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		if entry.Backup != "" && !pathWithin(recovery, entry.Backup) {
			return fmt.Errorf("staged recovery entry for %s names a backup outside %s", entry.Target, recovery)
		}
		snaps = append(snaps, fileSnap{
			target:       entry.Target,
			existed:      entry.Existed,
			mutated:      true,
			backup:       entry.Backup,
			recoveryRoot: recovery,
			size:         entry.Size,
			sha256:       entry.SHA256,
		})
	}
	return restoreFiles(ctx, acc, snaps)
}

func pathWithin(root, candidate string) bool {
	root = path.Clean(root)
	candidate = path.Clean(candidate)
	return candidate == root || len(candidate) > len(root) && candidate[:len(root)] == root && candidate[len(root)] == '/'
}
