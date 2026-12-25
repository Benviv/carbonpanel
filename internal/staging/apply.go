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
	"strings"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/routingpatch"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// Publisher performs the one container mutation for a due batch.
type Publisher func(ctx context.Context, server *storage.Server, plan Plan) error

type fileSnap struct {
	target       string
	existed      bool
	backup       string
	recoveryRoot string
	size         int64
	sha256       string
}

// Sweep updates idle clocks and publishes batches whose window has arrived.
// A lock held by another lifecycle mutation is left for the next sweep.
// firstResolver allows existing in-package callers to omit the resolver; a nil
// resolver still resolves local/shared storage and fails closed for remote
// transport-only nodes. Production callers always pass their owned resolver.
func firstResolver(resolvers []*nodestorage.Resolver) *nodestorage.Resolver {
	if len(resolvers) > 0 {
		return resolvers[0]
	}
	return nil
}

func Sweep(ctx context.Context, store *storage.Store, log *logger.Logger, now time.Time, players func(serverID string) (int, bool), publish Publisher, resolvers ...*nodestorage.Resolver) error {
	return sweep(ctx, store, log, now, players, publish, nil, firstResolver(resolvers))
}

// SweepWithModulePreflight is Sweep with a read-only check for every staged
// module that will recreate its container. The check runs inside the batch's
// journal before commitFiles or applyStagedModules writes any live file, config
// or module row, so a refusal leaves the batch staged and recoverable instead
// of relying on the undo path.
func SweepWithModulePreflight(ctx context.Context, store *storage.Store, log *logger.Logger, now time.Time, players func(serverID string) (int, bool), publish Publisher, preflight ModulePreflight, resolvers ...*nodestorage.Resolver) error {
	return sweep(ctx, store, log, now, players, publish, preflight, firstResolver(resolvers))
}

func sweep(ctx context.Context, store *storage.Store, log *logger.Logger, now time.Time, players func(serverID string) (int, bool), publish Publisher, preflight ModulePreflight, resolver *nodestorage.Resolver) error {
	if store == nil {
		return nil
	}
	batches, err := store.ListOpenUpdateBatches(ctx)
	if err != nil {
		return err
	}
	var failed error
	for i := range batches {
		batch := batches[i]
		sample := PlayerSample{}
		if players != nil {
			count, known := players(batch.ServerID)
			sample = PlayerSample{Known: known, Count: count}
		}
		decision := Decide(now, batch, sample)
		if decision.SetIdle {
			if err := store.SetBatchIdleSince(ctx, batch.ID, decision.IdleSince); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
		}
		if !decision.Due {
			continue
		}
		server, err := store.GetServer(ctx, batch.ServerID)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		err = applyBatch(ctx, store, log, server, batch, publish, preflight, resolver)
		if !errors.Is(err, ErrCompensationIncomplete) && lockHeld(err) {
			if log != nil {
				log.Warn("Staged batch %s for server %s waits because a lifecycle or data-path lock is held", batch.ID, server.ID)
			}
			continue
		}
		if err != nil {
			if log != nil {
				log.Error("Failed to apply staged batch %s for server %s: %v", batch.ID, server.ID, err)
			}
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// ApplyBatch publishes one due batch. Files and config are restored when the
// container mutation fails, and the batch stays open. A live config field that
// moved after staging stops the apply before anything is written.
func ApplyBatch(ctx context.Context, store *storage.Store, log *logger.Logger, server *storage.Server, batch storage.ServerUpdateBatch, publish Publisher, resolvers ...*nodestorage.Resolver) error {
	return applyBatch(ctx, store, log, server, batch, publish, nil, firstResolver(resolvers))
}

func applyBatch(ctx context.Context, store *storage.Store, log *logger.Logger, server *storage.Server, batch storage.ServerUpdateBatch, publish Publisher, preflight ModulePreflight, resolver *nodestorage.Resolver) error {
	publication, err := module.TryBeginServerStagedPublication(server.ID)
	if err != nil {
		return err
	}
	defer publication.Release()
	// The publish outcome may be uncertain: Docker can accept a replacement and
	// then time out before the caller learns it. RunJournaledOutcome keeps the
	// active server lock and records an explicit uncertainty note in that case,
	// so a retry or startup recovery must reconcile the observed container
	// identity before compensating or publishing again.
	_, err = operation.RunJournaledOutcome(ctx, store, log, server, "apply-batch", "", "", func(runCtx context.Context) (bool, error) {
		ctx := runCtx
		if err := reconcileOpenBatchState(ctx, store, batch.ID); err != nil {
			return false, err
		}
		if err := store.StagedConfigConflict(ctx, server.ID, batch.ID); err != nil {
			return false, err
		}
		configs, err := store.ListBatchConfig(ctx, batch.ID)
		if err != nil {
			return false, err
		}
		content, err := store.ListBatchContent(ctx, batch.ID)
		if err != nil {
			return false, err
		}
		runtimes, err := store.ListBatchRuntime(ctx, batch.ID)
		if err != nil {
			return false, err
		}
		routings, err := store.ListBatchRouting(ctx, batch.ID)
		if err != nil {
			return false, err
		}
		if err := stagedRuntimeConflict(ctx, store, server, runtimes); err != nil {
			return false, err
		}
		if err := stagedRoutingConflict(ctx, store, server, routings); err != nil {
			return false, err
		}
		if err := stagedModuleConflict(ctx, store, server, content, resolver); err != nil {
			return false, err
		}
		if err := preflightStagedModules(ctx, store, server, content, preflight, resolver); err != nil {
			return false, err
		}
		var restore func() error
		if len(content) > 0 {
			acc, accErr := openAccessor(ctx, store, server, resolver)
			if accErr != nil {
				return false, accErr
			}
			snaps, commitErr := commitFiles(ctx, acc, content)
			_ = acc.Close()
			restore = func() error {
				recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
				defer cancel()
				again, openErr := openAccessor(recoveryCtx, store, server, resolver)
				if openErr != nil {
					return openErr
				}
				defer func() { _ = again.Close() }()
				return restoreFiles(recoveryCtx, again, snaps)
			}
			if commitErr != nil {
				if restore != nil {
					return compensationOutcome(commitErr, restore())
				}
				return false, commitErr
			}
		}
		applied := make([]*storage.StagedConfigChange, 0, len(configs))
		for _, cfg := range configs {
			rec, applyErr := transitionBatchConfig(ctx, store, cfg.ID, activity.EventStagedConfigApply)
			if applyErr != nil {
				return compensationOutcome(applyErr, undoApply(ctx, store, restore, applied, nil, nil, nil))
			}
			applied = append(applied, rec)
		}
		runtimeApplied := make([]*storage.StagedRuntimeChange, 0, len(runtimes))
		runtimeEngineChanged := false
		for _, runtimeRow := range runtimes {
			rec, updated, applyErr := store.ApplyStagedRuntimeChange(ctx, runtimeRow.ID)
			if applyErr != nil {
				return compensationOutcome(applyErr, undoApply(ctx, store, restore, applied, runtimeApplied, nil, nil))
			}
			*server = *updated
			runtimeApplied = append(runtimeApplied, rec)
			var patch map[string]any
			_ = json.Unmarshal([]byte(rec.Payload), &patch)
			if storage.RuntimePatchEngineChanged(patch) {
				runtimeEngineChanged = true
			}
		}
		oldHostname, oldListener := server.ProxyHostname, server.ProxyListenerID
		routingApplied := make([]*storage.StagedRoutingChange, 0, len(routings))
		routingRecreate := false
		for _, routingRow := range routings {
			rec, updated, applyErr := store.ApplyStagedRoutingChange(ctx, routingRow.ID)
			if applyErr != nil {
				return compensationOutcome(applyErr, undoApply(ctx, store, restore, applied, runtimeApplied, nil, routingApplied))
			}
			*server = *updated
			routingApplied = append(routingApplied, rec)
		}
		if len(routingApplied) > 0 {
			routingRecreate = routingpatch.PlanFor(oldHostname, oldListener, server.ProxyHostname, server.ProxyListenerID).NeedsRecreation
		}
		moduleIDs, undoModules, modErr := applyStagedModules(ctx, store, server, content, resolver)
		if modErr != nil {
			return compensationOutcome(modErr, undoApply(ctx, store, restore, applied, runtimeApplied, nil, routingApplied))
		}
		plan := PlanFor(server.Status, len(applied) > 0 || runtimeEngineChanged || routingRecreate)
		plan.ModuleIDs = moduleIDs
		plan.RoutingChanged = len(routingApplied) > 0
		// A retry after publication succeeded but finalization failed finds no
		// staged rows left to publish. PlanFor still describes a running server
		// as needing a restart, so gate it on work this attempt actually did:
		// otherwise the retry would restart (or recreate) the container again
		// and discard the original publication's plan.
		pendingWork := len(applied) > 0 || len(runtimeApplied) > 0 || len(routingApplied) > 0 || len(content) > 0 || len(moduleIDs) > 0
		if pendingWork && plan.NeedsPublish() {
			if publish == nil {
				return compensationOutcome(errors.New("staged batch needs a container publish"), undoApply(ctx, store, moduleRestore(undoModules, restore), applied, runtimeApplied, nil, routingApplied))
			}
			if pubErr := publish(ctx, server, plan); pubErr != nil {
				if IsUncertainPublish(pubErr) {
					// Docker may already run the replacement with this batch's
					// files and config. Never restore them underneath it. Keep the
					// staged rows, undo snapshot, batch and active journal lock so
					// recovery can observe the container identity first.
					if log != nil {
						log.Warn("Staged publication for batch %s is uncertain; retaining the batch, recovery snapshot and lifecycle lock: %v", batch.ID, pubErr)
					}
					return true, pubErr
				}
				return compensationOutcome(pubErr, undoApply(ctx, store, moduleRestore(undoModules, restore), applied, runtimeApplied, nil, routingApplied))
			}
		}
		for i := range content {
			if err := store.MarkStagedContentApplied(ctx, content[i].ID); err != nil {
				return false, err
			}
		}
		if err := store.CloseUpdateBatch(ctx, batch.ID, storage.UpdateBatchApplied); err != nil {
			return false, err
		}
		return false, cleanupBatchRecovery(ctx, store, server, batch.ID, resolver)
	})
	return err
}

func reconcileOpenBatchState(ctx context.Context, store *storage.Store, batchID string) error {
	if store == nil || batchID == "" {
		return nil
	}
	return store.RestageOpenBatchRolledBackConfigs(ctx, batchID)
}

// CommitNextRestartFiles copies content for a next-restart batch onto the live
// tree. A batch waiting for a time or an idle window is left untouched, so an
// incidental restart does not publish it. recreateModule runs for a staged
// module whose container spec changed. preflight decides those staged recreates
// read-only on the exact content this call commits, after the batch load below,
// so a module staged since an earlier batch read cannot reach commitFiles
// undecided; a nil preflight skips the check. The returned handle puts the
// files and module fields back and returns the rows to staged. The commit holds
// the server's exclusive data-path publication claim throughout, so a direct
// panel write or an archive export already owning the tree refuses it and the
// batch stays staged for a later restart. The claim is released when this call
// returns; Undo re-acquires it, so a caller-side rollback cannot overwrite a
// direct write that started after the commit.
func CommitNextRestartFiles(ctx context.Context, store *storage.Store, server *storage.Server, recreateModule func(context.Context, string) error, preflight ModulePreflight, resolvers ...*nodestorage.Resolver) (*NextRestartUndo, error) {
	resolver := firstResolver(resolvers)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	if err != nil || batch == nil || batch.Window != string(storage.UpdateWindowNextRestart) {
		return nil, err
	}
	content, err := store.ListBatchContent(ctx, batch.ID)
	if err != nil {
		return nil, err
	}
	runtimes, err := store.ListBatchRuntime(ctx, batch.ID)
	if err != nil {
		return nil, err
	}
	routings, err := store.ListBatchRouting(ctx, batch.ID)
	if err != nil {
		return nil, err
	}
	if len(content) == 0 && len(runtimes) == 0 && len(routings) == 0 {
		return nil, nil
	}
	if err := stagedRuntimeConflict(ctx, store, server, runtimes); err != nil {
		return nil, err
	}
	if err := stagedRoutingConflict(ctx, store, server, routings); err != nil {
		return nil, err
	}

	var (
		undoModules      func() error
		restoreFilesNow  func() error
		moduleIDs        []string
		contentReady     bool
		runtimeRecreate  bool
		runtimeApplied   []*storage.StagedRuntimeChange
		publicationErr   error
		publicationClaim bool
	)
	if len(content) > 0 {
		// This commit writes the live tree from a restart, start or scheduled
		// lifecycle operation, outside the sweep. Take the same exclusive data-path
		// claim a due publication uses, so a direct panel write or archive export
		// that already owns the tree refuses it instead of interleaving. Callers do
		// not hold this claim: they hold the server lifecycle transition, which is
		// the documented order for taking this gate. A claim failure leaves the
		// batch staged for a later restart.
		publication, err := module.TryBeginServerStagedPublication(server.ID)
		if err != nil {
			return nil, err
		}
		publicationClaim = true
		defer func() {
			if publicationClaim {
				publication.Release()
			}
		}()
		if err := stagedModuleConflict(ctx, store, server, content, resolver); err != nil {
			return nil, err
		}
		if err := preflightStagedModules(ctx, store, server, content, preflight, resolver); err != nil {
			return nil, err
		}
		acc, err := openAccessor(ctx, store, server, resolver)
		if err != nil {
			return nil, err
		}
		snaps, err := commitFiles(ctx, acc, content)
		_ = acc.Close()
		restoreFilesNow = func() error {
			recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			again, openErr := openAccessor(recoveryCtx, store, server, resolver)
			if openErr != nil {
				return openErr
			}
			defer func() { _ = again.Close() }()
			return restoreFiles(recoveryCtx, again, snaps)
		}
		if err != nil {
			return nil, errors.Join(err, restoreFilesNow())
		}
		moduleIDs, undoModules, err = applyStagedModules(ctx, store, server, content, resolver)
		if err != nil {
			return nil, errors.Join(err, restoreFilesNow())
		}
		for _, id := range moduleIDs {
			if recreateModule == nil {
				return nil, errors.Join(errors.New("staged module needs a container recreate"), moduleRestore(undoModules, restoreFilesNow)())
			}
			if err := recreateModule(ctx, id); err != nil {
				return nil, errors.Join(err, moduleRestore(undoModules, restoreFilesNow)())
			}
		}
		contentReady = true
	}

	oldHostname, oldListener := server.ProxyHostname, server.ProxyListenerID
	routingApplied := make([]*storage.StagedRoutingChange, 0, len(routings))
	routingRecreate := false
	for _, row := range routings {
		rec, updated, applyErr := store.ApplyStagedRoutingChange(ctx, row.ID)
		if applyErr != nil {
			return nil, errors.Join(applyErr, undoApply(ctx, store, moduleRestore(undoModules, restoreFilesNow), nil, runtimeApplied, nil, routingApplied))
		}
		*server = *updated
		routingApplied = append(routingApplied, rec)
	}
	if len(routingApplied) > 0 {
		routingRecreate = routingpatch.PlanFor(oldHostname, oldListener, server.ProxyHostname, server.ProxyListenerID).NeedsRecreation
	}

	for _, row := range runtimes {
		rec, updated, applyErr := store.ApplyStagedRuntimeChange(ctx, row.ID)
		if applyErr != nil {
			publicationErr = errors.Join(applyErr, undoApply(ctx, store, moduleRestore(undoModules, restoreFilesNow), nil, runtimeApplied, nil, routingApplied))
			break
		}
		*server = *updated
		runtimeApplied = append(runtimeApplied, rec)
		var patch map[string]any
		_ = json.Unmarshal([]byte(rec.Payload), &patch)
		if storage.RuntimePatchEngineChanged(patch) {
			runtimeRecreate = true
		}
	}
	if publicationErr != nil {
		return nil, publicationErr
	}

	applied := make([]string, 0, len(content))
	for i := range content {
		if markErr := store.MarkStagedContentApplied(ctx, content[i].ID); markErr != nil {
			return nil, errors.Join(markErr, undoApply(ctx, store, moduleRestore(undoModules, restoreFilesNow), nil, runtimeApplied, applied, routingApplied))
		}
		applied = append(applied, content[i].ID)
	}
	return &NextRestartUndo{
		serverID:        server.ID,
		runtimeRecreate: runtimeRecreate || routingRecreate,
		contentReady:    contentReady,
		routing:         routingApplied,
		undo: func() error {
			return undoApply(ctx, store, moduleRestore(undoModules, restoreFilesNow), nil, runtimeApplied, applied, routingApplied)
		},
	}, nil
}

// NextRestartUndo rolls back one committed next-restart batch. The commit
// releases its data-path publication claim before returning, so Undo takes the
// same exclusive claim again for the whole rollback. A direct panel write or
// archive export that owns the tree refuses the rollback with
// ErrServerDataWrite/ErrModuleArchiveExport; nothing live is rewritten and the
// batch rows stay applied so a later retry can finish. Finish records that the
// caller no longer needs the rollback after a successful lifecycle operation.
type NextRestartUndo struct {
	serverID        string
	runtimeRecreate bool
	contentReady    bool
	routing         []*storage.StagedRoutingChange
	undo            func() error

	mu       sync.Mutex
	finished bool
}

// RuntimeRecreate reports whether the committed batch changed a container
// runtime field (version, loader, loader pin, image). A name-only patch reports
// false so a caller does not recreate the container for display metadata.
func (u *NextRestartUndo) RuntimeRecreate() bool {
	return u != nil && u.runtimeRecreate
}

// ContentReady reports whether the commit wrote staged content or applied a
// module change. It is the existing signal that a restart or replacement is
// still owed for the live tree.
func (u *NextRestartUndo) ContentReady() bool {
	return u != nil && u.contentReady
}

// Undo restores the committed files and module fields and returns the content
// rows to staged. It is a no-op after Finish or a successful Undo. A refusal
// leaves the batch recoverable and can be retried once the path is free.
func (u *NextRestartUndo) Undo() error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.finished {
		return nil
	}
	publication, err := module.TryBeginServerStagedPublication(u.serverID)
	if err != nil {
		return err
	}
	defer publication.Release()
	if err := u.undo(); err != nil {
		return err
	}
	u.finished = true
	return nil
}

// Finish records that the lifecycle operation succeeded and the rollback is no
// longer needed. No data-path claim is held between commit and Finish.
func (u *NextRestartUndo) Finish() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.finished = true
}

// FinishNextRestartBatch closes a next-restart batch once nothing in it is
// still staged and no applied engine row still owes a replacement. Time and
// idle batches are left open.
func FinishNextRestartBatch(ctx context.Context, store *storage.Store, serverID string, resolvers ...*nodestorage.Resolver) error {
	resolver := firstResolver(resolvers)
	batch, err := store.OpenUpdateBatch(ctx, serverID)
	if err != nil || batch == nil || batch.Window != string(storage.UpdateWindowNextRestart) {
		return err
	}
	content, err := store.ListBatchContent(ctx, batch.ID)
	if err != nil {
		return err
	}
	configs, err := store.ListBatchConfig(ctx, batch.ID)
	if err != nil {
		return err
	}
	runtimes, err := store.ListBatchRuntime(ctx, batch.ID)
	if err != nil {
		return err
	}
	routings, err := store.ListBatchRouting(ctx, batch.ID)
	if err != nil {
		return err
	}
	if len(content) > 0 || len(configs) > 0 || len(runtimes) > 0 || len(routings) > 0 {
		return nil
	}
	// An applied engine row is the crash-window marker and must survive until a
	// successful replacement consumes it. Closing the batch here would erase
	// the marker without reconciling the container spec.
	pendingRuntime, err := store.HasAppliedRuntimeEngineChange(ctx, serverID)
	if err != nil {
		return err
	}
	if pendingRuntime {
		return nil
	}
	if err := store.CloseUpdateBatch(ctx, batch.ID, storage.UpdateBatchApplied); err != nil {
		return err
	}
	server, err := store.GetServer(ctx, serverID)
	if err != nil {
		return err
	}
	return cleanupBatchRecovery(ctx, store, server, batch.ID, resolver)
}

// stagedRuntimeConflict checks every staged runtime item against the live
// Server row before publication writes any content, config or module state. A
// field that moved after the operator reviewed the batch refuses the whole
// publish and leaves the batch retryable.
func stagedRuntimeConflict(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedRuntimeChange) error {
	if len(rows) == 0 {
		return nil
	}
	live := storage.RuntimePatchFromServer(server)
	for _, row := range rows {
		if err := storage.RuntimeBaseStillMatches(live, row.BasePayload); err != nil {
			return err
		}
		var patch map[string]any
		if err := json.Unmarshal([]byte(row.Payload), &patch); err != nil {
			return fmt.Errorf("staged runtime payload is corrupt: %w", err)
		}
		if err := storage.ValidateRuntimePatch(patch); err != nil {
			return err
		}
	}
	return nil
}

// stagedRoutingConflict checks every staged routing item against the live
// Server row before publication. A claim that moved after the operator
// reviewed the batch, or a listener that disappeared or was disabled, refuses
// the whole publish and leaves the batch retryable.
func stagedRoutingConflict(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedRoutingChange) error {
	if len(rows) == 0 {
		return nil
	}
	for _, row := range rows {
		if err := routingpatch.BaseStillMatches(server, row.BasePayload); err != nil {
			return err
		}
		patch, err := routingpatch.FromMap(row.Payload)
		if err != nil {
			return fmt.Errorf("staged routing payload is corrupt: %w", err)
		}
		if patch.ListenerID == nil || *patch.ListenerID == "" {
			continue
		}
		listener, err := store.GetProxyListener(ctx, *patch.ListenerID)
		if err != nil {
			return fmt.Errorf("staged routing listener %s is unavailable: %w", *patch.ListenerID, err)
		}
		if !listener.Enabled {
			return fmt.Errorf("staged routing listener %s is disabled", listener.ID)
		}
	}
	return nil
}

func moduleRestore(undoModules func() error, restore func() error) func() error {
	return func() error {
		var failed error
		if undoModules != nil {
			failed = undoModules()
		}
		if restore != nil {
			failed = errors.Join(failed, restore())
		}
		return failed
	}
}

func stagedModuleConflict(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedContentChange, resolver *nodestorage.Resolver) error {
	var moduleRows []storage.StagedContentChange
	for _, row := range rows {
		if row.Kind == storage.StagedKindModule {
			moduleRows = append(moduleRows, row)
		}
	}
	if len(moduleRows) == 0 {
		return nil
	}
	acc, err := openAccessor(ctx, store, server, resolver)
	if err != nil {
		return err
	}
	defer func() { _ = acc.Close() }()
	for _, row := range moduleRows {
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
		if err := checkModuleBase(module, payload.Fields); err != nil {
			return err
		}
	}
	return nil
}

// The audit describes a live database transition even if container publication
// is uncertain. Both writes must commit together, including during recovery.
func transitionBatchConfig(ctx context.Context, store *storage.Store, id, event string) (*storage.StagedConfigChange, error) {
	var cfg *storage.StagedConfigChange
	err := store.Transaction(ctx, func(tx *storage.Store) error {
		var err error
		switch event {
		case activity.EventStagedConfigApply:
			cfg, err = tx.ApplyStagedConfigChange(ctx, id)
		case activity.EventStagedConfigRevert:
			cfg, err = tx.RevertStagedConfigApplyToStaged(ctx, id)
		default:
			return fmt.Errorf("unsupported staged config transition %q", event)
		}
		if err != nil {
			return err
		}
		properties, _ := json.Marshal(map[string]string{"batch_id": cfg.BatchID})
		entry := activity.Entry{Event: event, SubjectTyp: "staged_config", SubjectID: cfg.ID, ServerID: cfg.ServerID, Properties: string(properties)}
		if user := auth.GetUserFromContext(ctx); user != nil {
			entry.ActorID, entry.ActorName = user.ID, user.Username
		}
		return activity.Log(tx.DB(), entry)
	})
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// ErrCompensationIncomplete signals that this attempt retained its journal
// lock after failing to restore the preceding state.
var ErrCompensationIncomplete = errors.New("staged batch compensation incomplete")

func compensationOutcome(cause, undoErr error) (bool, error) {
	if undoErr == nil {
		return false, cause
	}
	return true, errors.Join(cause, fmt.Errorf("%w: %w", ErrCompensationIncomplete, undoErr))
}

func undoApply(ctx context.Context, store *storage.Store, restore func() error, configs []*storage.StagedConfigChange, runtimes []*storage.StagedRuntimeChange, contentIDs []string, routings []*storage.StagedRoutingChange) error {
	var failed error
	if restore != nil {
		failed = restore()
	}
	for _, cfg := range configs {
		if _, err := transitionBatchConfig(ctx, store, cfg.ID, activity.EventStagedConfigRevert); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	for _, runtimeRow := range runtimes {
		if _, err := store.RevertStagedRuntimeApplyToStaged(ctx, runtimeRow.ID); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	for _, routingRow := range routings {
		if _, err := store.RevertStagedRoutingApplyToStaged(ctx, routingRow.ID); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	for _, id := range contentIDs {
		if err := store.MarkStagedContentStaged(ctx, id); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

func commitFiles(ctx context.Context, acc nodestorage.Accessor, rows []storage.StagedContentChange) ([]fileSnap, error) {
	return commitStreamingFiles(ctx, acc, rows)
}

func openAccessor(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver) (nodestorage.Accessor, error) {
	if nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		return nodestorage.NewLocal(server.DataPath)
	}
	node, err := store.GetNode(ctx, server.NodeID)
	if err != nil {
		return nil, err
	}
	return resolver.ForNode(ctx, node.StorageInfo(), server.DataPath)
}

func lockHeld(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, operation.ErrInProgress) ||
		errors.Is(err, storage.ErrActiveOperation) ||
		errors.Is(err, module.ErrModuleArchiveExport) ||
		errors.Is(err, module.ErrStagedPublication) ||
		errors.Is(err, module.ErrServerDataWrite) {
		return true
	}
	return strings.Contains(strings.ToUpper(err.Error()), "UNIQUE")
}
