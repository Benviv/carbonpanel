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
	mutated      bool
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
	current, err := store.GetServer(ctx, server.ID)
	if err != nil {
		return err
	}
	// The caller read the server without the claim. A packwiz bake that held the
	// data path then can have put another version and loader back since.
	*server = *current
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
		configs, err := store.ListBatchConfig(ctx, batch.ID)
		if err != nil {
			return false, err
		}
		dueConfigIDs := make([]string, 0, len(configs))
		dueConfigs := make([]*storage.StagedConfigChange, 0, len(configs))
		var scheduledConfigs []*storage.StagedConfigChange
		for _, cfg := range configs {
			if cfg.ApplyMode == storage.StagedApplyScheduled {
				scheduledConfigs = append(scheduledConfigs, cfg)
			} else {
				dueConfigIDs = append(dueConfigIDs, cfg.ID)
				dueConfigs = append(dueConfigs, cfg)
			}
		}
		if err := store.StagedConfigConflictForIDs(ctx, server.ID, dueConfigIDs); err != nil {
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
		if err := requireReviewedModRuntimeConsistency(ctx, store, server, content); err != nil {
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
		applied := make([]*storage.StagedConfigChange, 0, len(dueConfigs))
		for _, cfg := range dueConfigs {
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
		if len(scheduledConfigs) > 0 {
			// Keep pre-existing cron rows and their batch for their own
			// trigger. Clean up recovery unconditionally before parking the
			// batch as next_restart so a retry after cleanup failure still
			// removes .carbon-panel/undo/<batchID> even once content rows are
			// already marked applied.
			if err := cleanupBatchRecovery(ctx, store, server, batch.ID, resolver); err != nil {
				return false, err
			}
			if _, err := store.SetOpenBatchWindow(ctx, server.ID, storage.UpdateWindowNextRestart, nil, 0); err != nil {
				return false, err
			}
			return false, nil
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
// CommitNextRestartFiles selects and copies the content, runtime, routing and
// config of one next-restart batch onto the live tree. The returned handle owns
// the server's exclusive staged-publication claim until Undo or Finish.
func CommitNextRestartFiles(ctx context.Context, store *storage.Store, server *storage.Server, recreateModule func(context.Context, string) error, preflight ModulePreflight, resolvers ...*nodestorage.Resolver) (*NextRestartCommit, error) {
	resolver := firstResolver(resolvers)
	claim, adopted, err := acquireRecoveryLease(server.ID)
	if err != nil {
		return nil, err
	}
	releasePath := func() {
		claim.Release()
	}
	owned := false
	batchID := ""
	defer func() {
		if owned {
			return
		}
		// Keep the exclusive publication claim when APPLYING recovery may still
		// owe a restore, or when a re-adopted claim could not determine batchID.
		if (adopted && batchID == "") || publicationRecoveryPending(ctx, store, batchID) {
			retainRecoveryLease(server.ID, claim)
		} else {
			claim.Release()
		}
	}()
	current, err := store.GetServer(ctx, server.ID)
	if err != nil {
		return nil, err
	}
	// The caller read the server without the claim. A packwiz bake that held the
	// data path then can have put another version and loader back since.
	server.MCVersion, server.ModLoader, server.LoaderVersion = current.MCVersion, current.ModLoader, current.LoaderVersion
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	if err != nil {
		return nil, err
	}
	published := false
	if batch.WindowMatches(storage.UpdateWindowNextRestart, nil, 0) {
		batchID = batch.ID
		published = batch.PublishedAt != nil
		if !published {
			if _, err := store.ClaimUpdateBatchForPublication(ctx, batch.ID); err != nil {
				return nil, err
			}
		}
	}
	var content []storage.StagedContentChange
	var runtimes []storage.StagedRuntimeChange
	var routings []storage.StagedRoutingChange
	if batchID != "" {
		content, err = store.ListBatchContent(ctx, batchID)
		if err != nil {
			return nil, err
		}
		runtimes, err = store.ListBatchRuntime(ctx, batchID)
		if err != nil {
			return nil, err
		}
		routings, err = store.ListBatchRouting(ctx, batchID)
		if err != nil {
			return nil, err
		}
	}
	configs, err := store.ListNextRestartConfigSnapshot(ctx, server.ID, batchID, server.LastStarted)
	if err != nil {
		return nil, err
	}
	var appliedContent int64
	var pendingRuntime bool
	if batchID != "" {
		appliedContent, err = store.CountBatchContentByStatus(ctx, batchID, storage.StagedStatusApplied)
		if err != nil {
			return nil, err
		}
		pendingRuntime, err = store.HasAppliedRuntimeEngineChange(ctx, server.ID)
		if err != nil {
			return nil, err
		}
	}
	if batchID == "" {
		if len(configs) == 0 {
			return nil, nil
		}
		commit := &NextRestartCommit{release: releasePath, configs: configs}
		owned = true
		return commit, nil
	}

	publicationRecord, err := store.GetUpdatePublication(ctx, batchID)
	if err != nil {
		return nil, err
	}
	if publicationRecord != nil {
		switch publicationRecord.Phase {
		case storage.PublicationDispatched, storage.PublicationIdentityUnresolved, storage.PublicationVerified, storage.PublicationCleaned:
			if len(content) > 0 || len(runtimes) > 0 || len(routings) > 0 || hasStagedConfig(configs) {
				return nil, fmt.Errorf("open batch %s has a retained publication; discard the newly staged rows and retry the lifecycle to resolve the retained publication", batchID)
			}
			if err := requirePublicationCoverage(ctx, store, publicationRecord, batchID, configs); err != nil {
				return nil, err
			}
			commit := &NextRestartCommit{
				store: store, serverID: server.ID, claim: claim, release: releasePath, configs: appliedConfigsOnly(configs),
				published:   publicationRecord.Phase == storage.PublicationVerified || publicationRecord.Phase == storage.PublicationCleaned,
				batchID:     batchID,
				publication: newPublicationAttempt(store, publicationRecord),
			}
			commit.pendingContent = appliedContent > 0
			commit.pendingRuntime = pendingRuntime
			commit.setBatchActions(ctx, store, server, batchID, resolver)
			owned = true
			return commit, nil
		}
	}
	if len(runtimes) > 0 {
		if err := stagedRuntimeConflict(ctx, store, server, runtimes); err != nil {
			return nil, err
		}
	}
	if len(routings) > 0 {
		if err := stagedRoutingConflict(ctx, store, server, routings); err != nil {
			return nil, err
		}
	}
	if !published && (publicationRecord == nil || publicationRecord.Phase == storage.PublicationAbandoned) {
		publicationRecord, err = store.BeginUpdatePublication(ctx, batchID, server.ID, server.ContainerID)
		if err != nil {
			return nil, err
		}
	}
	if appliedContent == 0 && !pendingRuntime && len(content) == 0 && len(configs) == 0 && len(runtimes) == 0 && len(routings) == 0 &&
		(publicationRecord == nil || publicationRecord.Phase == storage.PublicationPreparing || publicationRecord.Phase == storage.PublicationAbandoned) {
		if err := store.ReleaseUpdateBatchSeal(ctx, batchID); err != nil {
			return nil, err
		}
		return nil, nil
	}
	commit := &NextRestartCommit{
		store: store, serverID: server.ID, claim: claim, release: releasePath, configs: configs, published: published,
		batchID: batchID, publication: newPublicationAttempt(store, publicationRecord),
	}
	commit.pendingContent = appliedContent > 0
	commit.pendingRuntime = pendingRuntime
	if commit.publication != nil && commit.publication.phase() == storage.PublicationPreparing && len(content) == 0 {
		body, marshalErr := json.Marshal([]undoEntry{})
		if marshalErr != nil {
			return nil, marshalErr
		}
		if snapErr := store.RecordUpdatePublicationSnapshot(ctx, batchID, commit.publication.attempt(), string(body)); snapErr != nil {
			return nil, snapErr
		}
		commit.publication.record.Phase = storage.PublicationPrepared
	}
	commit.setBatchActions(ctx, store, server, batchID, resolver)

	var (
		contentUndo       func() error
		appliedContentIDs []string
		runtimeApplied    []*storage.StagedRuntimeChange
		routingApplied    []*storage.StagedRoutingChange
		runtimeRecreate   bool
		routingRecreate   bool
	)
	if len(content) > 0 {
		if err := stagedModuleConflict(ctx, store, server, content, resolver); err != nil {
			return nil, err
		}
		if err := requireReviewedModRuntimeConsistency(ctx, store, server, content); err != nil {
			return nil, err
		}
		if err := preflightStagedModules(ctx, store, server, content, preflight, resolver); err != nil {
			return nil, err
		}
		contentUndo, appliedContentIDs, err = commitNextRestartFilesHeld(ctx, store, server, content, recreateModule, commit.publication, resolver)
		if err != nil {
			if errors.Is(err, errModuleRecoveryAmbiguous) {
				_ = store.SealUpdateBatch(ctx, batchID)
			}
			return nil, err
		}
		commit.contentReady = true
	}

	abandonIfCompensated := func(undoErr error) error {
		if undoErr != nil || commit.publication == nil || commit.publication.phase() != storage.PublicationApplying {
			return undoErr
		}
		if err := store.AbandonUpdatePublication(ctx, batchID, commit.publication.attempt()); err != nil {
			return err
		}
		commit.publication.record.Phase = storage.PublicationAbandoned
		return nil
	}
	oldHostname, oldListener := server.ProxyHostname, server.ProxyListenerID
	for _, row := range routings {
		rec, updated, applyErr := store.ApplyStagedRoutingChange(ctx, row.ID)
		if applyErr != nil {
			undoErr := undoApply(ctx, store, contentUndo, nil, runtimeApplied, appliedContentIDs, routingApplied)
			return nil, errors.Join(applyErr, undoErr, abandonIfCompensated(undoErr))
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
			undoErr := undoApply(ctx, store, contentUndo, nil, runtimeApplied, appliedContentIDs, routingApplied)
			return nil, errors.Join(applyErr, undoErr, abandonIfCompensated(undoErr))
		}
		*server = *updated
		runtimeApplied = append(runtimeApplied, rec)
		var patch map[string]any
		_ = json.Unmarshal([]byte(rec.Payload), &patch)
		if storage.RuntimePatchEngineChanged(patch) {
			runtimeRecreate = true
		}
	}
	commit.runtimeRecreate = runtimeRecreate || routingRecreate
	commit.routing = routingApplied
	if len(content) > 0 || len(runtimeApplied) > 0 || len(routingApplied) > 0 {
		commit.undo = func() error {
			return undoApply(ctx, store, contentUndo, nil, runtimeApplied, appliedContentIDs, routingApplied)
		}
	}
	owned = true
	return commit, nil
}

// NextRestartCommit owns the exclusive staged-publication claim and the
// selected next-restart content, config, runtime and routing rows until Undo or
// Finish.
type NextRestartCommit struct {
	mu              sync.Mutex
	store           *storage.Store
	serverID        string
	claim           *module.StagedPublication
	publication     *publicationAttempt
	batchID         string
	undo            func() error
	complete        func() error
	seal            func(context.Context) error
	acknowledge     func(context.Context) error
	unseal          func(context.Context) error
	undoErr         error
	pendingContent  bool
	pendingRuntime  bool
	contentReady    bool
	runtimeRecreate bool
	published       bool
	appliedConfigs  int
	configs         []*storage.StagedConfigChange
	routing         []*storage.StagedRoutingChange
	priorConfigs    map[string]bool
	release         func()
	undone          bool
	released        bool
}

type configApplier interface {
	ApplyStagedConfigChange(context.Context, string) (*storage.StagedConfigChange, error)
}

func (c *NextRestartCommit) ApplyConfigs(ctx context.Context, store configApplier) ([]*storage.StagedConfigChange, error) {
	if c == nil {
		return nil, nil
	}
	if c.publication != nil {
		switch c.publication.phase() {
		case storage.PublicationDispatched, storage.PublicationVerified, storage.PublicationCleaned:
			if hasStagedConfig(c.configs) {
				return nil, fmt.Errorf("batch %s has a retained publication; discard the newly staged config rows and retry", c.batchID)
			}
			applied := appliedConfigsOnly(c.configs)
			for _, cfg := range applied {
				if c.priorConfigs == nil {
					c.priorConfigs = make(map[string]bool)
				}
				c.priorConfigs[cfg.ID] = true
			}
			return applied, nil
		}
	}
	applied := make([]*storage.StagedConfigChange, 0, len(c.configs))
	for _, cfg := range c.configs {
		if cfg.Status == storage.StagedStatusApplied {
			applied = append(applied, cfg)
			if c.priorConfigs == nil {
				c.priorConfigs = make(map[string]bool)
			}
			c.priorConfigs[cfg.ID] = true
			continue
		}
		rec, err := store.ApplyStagedConfigChange(ctx, cfg.ID)
		if err != nil {
			return applied, err
		}
		c.appliedConfigs++
		applied = append(applied, rec)
	}
	return applied, nil
}

func (c *NextRestartCommit) AppliedConfigsThisAttempt() int {
	if c == nil {
		return 0
	}
	return c.appliedConfigs
}

func (c *NextRestartCommit) RuntimeRecreate() bool { return c != nil && c.runtimeRecreate }
func (c *NextRestartCommit) ContentReady() bool {
	return c != nil && (c.contentReady || c.pendingContent)
}
func (c *NextRestartCommit) HasContent() bool {
	return c != nil && (c.contentReady || c.pendingContent)
}

func (c *NextRestartCommit) NeedsIdentityVerification() bool {
	if c == nil || c.publication == nil {
		return false
	}
	switch c.publication.phase() {
	case storage.PublicationDispatched, storage.PublicationIdentityUnresolved:
		return true
	default:
		return false
	}
}

func (c *NextRestartCommit) ExpectedReplacementID() string {
	if c == nil || c.publication == nil || c.publication.record == nil {
		return ""
	}
	return c.publication.record.ExpectedContainerID
}

func (c *NextRestartCommit) PublicationPhase() storage.PublicationPhase {
	if c == nil || c.publication == nil {
		return ""
	}
	return c.publication.phase()
}

func (c *NextRestartCommit) VerifyExpectedReplacement(ctx context.Context, canonicalID string) (bool, error) {
	if !c.NeedsIdentityVerification() {
		return false, nil
	}
	baseline := ""
	if c.publication.record != nil {
		baseline = c.publication.record.BaselineContainerID
	}
	expected := c.ExpectedReplacementID()
	if expected == "" && c.publication.phase() == storage.PublicationIdentityUnresolved {
		if canonicalID == "" || canonicalID == baseline {
			return false, nil
		}
		if err := c.store.AdoptUpdatePublicationIdentity(ctx, c.batchID, c.publication.attempt(), canonicalID); err != nil {
			return false, err
		}
		c.publication.record.Phase = storage.PublicationDispatched
		c.publication.record.ExpectedContainerID = canonicalID
		expected = canonicalID
	}
	if canonicalID == "" || expected == "" || expected == baseline || canonicalID != expected {
		return false, nil
	}
	if err := c.store.MarkUpdatePublicationVerified(ctx, c.batchID, c.publication.attempt(), canonicalID); err != nil {
		return false, err
	}
	c.publication.record.Phase = storage.PublicationVerified
	c.published = true
	return true, nil
}

func (c *NextRestartCommit) BeginDispatch(ctx context.Context, appliedConfigs []*storage.StagedConfigChange) error {
	if c == nil || c.publication == nil || c.published {
		return nil
	}
	if c.publication.phase() == storage.PublicationDispatched {
		return nil
	}
	configIDs := make([]string, 0, len(appliedConfigs))
	for _, cfg := range appliedConfigs {
		if cfg != nil && cfg.ID != "" {
			configIDs = append(configIDs, cfg.ID)
		}
	}
	rows, err := c.store.ListBatchContentAll(ctx, c.batchID)
	if err != nil {
		return err
	}
	contentIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Status == storage.StagedStatusApplied {
			contentIDs = append(contentIDs, row.ID)
		}
	}
	configBody, err := json.Marshal(configIDs)
	if err != nil {
		return err
	}
	contentBody, err := json.Marshal(contentIDs)
	if err != nil {
		return err
	}
	if err := c.store.RecordUpdatePublicationDispatch(ctx, c.batchID, c.publication.attempt(), string(configBody), string(contentBody)); err != nil {
		return err
	}
	c.publication.record.Phase = storage.PublicationDispatched
	c.publication.record.AppliedConfigIDs = string(configBody)
	c.publication.record.AppliedContentIDs = string(contentBody)
	return nil
}

func (c *NextRestartCommit) RecordReplacement(ctx context.Context, containerID string) error {
	if c == nil || c.publication == nil || containerID == "" || c.published {
		return nil
	}
	if c.publication.phase() != storage.PublicationDispatched {
		return nil
	}
	if c.publication.record != nil && containerID == c.publication.record.BaselineContainerID {
		return nil
	}
	if err := c.store.RecordUpdatePublicationReplacement(ctx, c.batchID, c.publication.attempt(), containerID); err != nil {
		return err
	}
	c.publication.record.ExpectedContainerID = containerID
	return nil
}

func (c *NextRestartCommit) markIdentityUnresolved(ctx context.Context) error {
	if c == nil || c.publication == nil || c.publication.phase() != storage.PublicationDispatched {
		return nil
	}
	markerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.store.MarkUpdatePublicationIdentityUnresolved(markerCtx, c.batchID, c.publication.attempt()); err != nil {
		return fmt.Errorf("batch %s could not record its unresolved replacement identity; inspect the runtime before retrying the lifecycle: %w", c.batchID, err)
	}
	c.publication.record.Phase = storage.PublicationIdentityUnresolved
	return nil
}

func (c *NextRestartCommit) IsPriorConfig(id string) bool {
	if c == nil || id == "" {
		return false
	}
	return c.priorConfigs[id]
}

func (c *NextRestartCommit) ConfigSnapshot() int {
	if c == nil {
		return 0
	}
	return len(c.configs)
}

func (c *NextRestartCommit) Undo() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.undone || c.released {
		return c.undoErr
	}
	c.undone = true
	if c.undo != nil {
		c.undoErr = c.undo()
	}
	c.released = true
	if c.release != nil {
		c.release()
	}
	return c.undoErr
}

func (c *NextRestartCommit) Finish() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released {
		return
	}
	c.released = true
	if c.release != nil {
		c.release()
	}
}

func (c *NextRestartCommit) setBatchActions(ctx context.Context, store *storage.Store, server *storage.Server, batchID string, resolver *nodestorage.Resolver) {
	c.complete = func() error {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		return finishNextRestartBatch(finishCtx, store, server, batchID, resolver, c.HasContent())
	}
	c.seal = func(sealCtx context.Context) error {
		return store.SealUpdateBatch(sealCtx, batchID)
	}
	c.acknowledge = func(ackCtx context.Context) error {
		return store.MarkUpdateBatchPublished(ackCtx, batchID)
	}
	c.unseal = func(unsealCtx context.Context) error {
		return store.ReleaseUpdateBatchSeal(unsealCtx, batchID)
	}
}

func (c *NextRestartCommit) NeedsRuntimePublication() bool {
	if c == nil {
		return false
	}
	if c.publication != nil {
		switch c.publication.phase() {
		case storage.PublicationDispatched, storage.PublicationIdentityUnresolved, storage.PublicationVerified, storage.PublicationCleaned:
			return false
		}
	}
	if c.contentReady || c.runtimeRecreate {
		return true
	}
	return c.pendingContent && !c.published
}

func (c *NextRestartCommit) Retain(ctx context.Context) error { return c.sealRetained(ctx) }

func (c *NextRestartCommit) sealRetained(ctx context.Context) error {
	if c == nil || c.seal == nil {
		return nil
	}
	sealCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return c.seal(sealCtx)
}

func (c *NextRestartCommit) markPublished(ctx context.Context) error {
	if c == nil || c.acknowledge == nil || c.published {
		return nil
	}
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if c.publication != nil {
		containerID := c.publication.record.ExpectedContainerID
		if containerID == "" {
			containerID = c.publication.record.BaselineContainerID
		}
		if err := c.store.MarkUpdatePublicationVerified(ackCtx, c.batchID, c.publication.attempt(), containerID); err != nil {
			return err
		}
		c.publication.record.Phase = storage.PublicationVerified
		c.published = true
		return nil
	}
	if err := c.acknowledge(ackCtx); err != nil {
		return err
	}
	c.published = true
	return nil
}

func (c *NextRestartCommit) unsealRetained(ctx context.Context) error {
	if c == nil || c.unseal == nil || c.published {
		return nil
	}
	unsealCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return c.unseal(unsealCtx)
}

func (c *NextRestartCommit) HasPriorRuntimeState() bool {
	if c == nil {
		return false
	}
	if c.pendingContent {
		return true
	}
	for _, cfg := range c.configs {
		if cfg.Status == storage.StagedStatusApplied {
			return true
		}
	}
	return false
}

func (c *NextRestartCommit) abandonPreparation(ctx context.Context) error {
	if c == nil || c.publication == nil {
		return nil
	}
	switch c.publication.phase() {
	case storage.PublicationPreparing, storage.PublicationPrepared, storage.PublicationApplying:
		return c.store.AbandonUpdatePublication(ctx, c.batchID, c.publication.attempt())
	default:
		return nil
	}
}

func (c *NextRestartCommit) abandonPreflightDispatch(ctx context.Context) error {
	if c == nil || c.publication == nil {
		return nil
	}
	switch c.publication.phase() {
	case storage.PublicationDispatched, storage.PublicationIdentityUnresolved:
		return c.store.AbandonPreflightDispatch(ctx, c.batchID, c.publication.attempt())
	default:
		return nil
	}
}

func hasStagedConfig(configs []*storage.StagedConfigChange) bool {
	for _, cfg := range configs {
		if cfg != nil && cfg.Status == storage.StagedStatusStaged {
			return true
		}
	}
	return false
}

func appliedConfigsOnly(configs []*storage.StagedConfigChange) []*storage.StagedConfigChange {
	out := make([]*storage.StagedConfigChange, 0, len(configs))
	for _, cfg := range configs {
		if cfg != nil && cfg.Status == storage.StagedStatusApplied {
			out = append(out, cfg)
		}
	}
	return out
}

func moduleRowIDs(rows []storage.StagedContentChange) []string {
	var ids []string
	for _, row := range rows {
		if row.Kind == storage.StagedKindModule {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

func requirePublicationCoverage(ctx context.Context, store *storage.Store, record *storage.ServerUpdatePublication, batchID string, configs []*storage.StagedConfigChange) error {
	var coveredConfigs, coveredContent []string
	if record.AppliedConfigIDs != "" {
		if err := json.Unmarshal([]byte(record.AppliedConfigIDs), &coveredConfigs); err != nil {
			return fmt.Errorf("batch %s has a corrupt covered config identity: %w", batchID, err)
		}
	}
	if record.AppliedContentIDs != "" {
		if err := json.Unmarshal([]byte(record.AppliedContentIDs), &coveredContent); err != nil {
			return fmt.Errorf("batch %s has a corrupt covered content identity: %w", batchID, err)
		}
	}
	configSet := make(map[string]bool, len(coveredConfigs))
	for _, id := range coveredConfigs {
		configSet[id] = true
	}
	for _, cfg := range configs {
		if cfg == nil || cfg.BatchID != batchID || cfg.Status != storage.StagedStatusApplied {
			continue
		}
		if !configSet[cfg.ID] {
			return fmt.Errorf("batch %s has config row %s applied after its recorded publication; the older runtime does not cover it, so the lifecycle must be resolved by an operator", batchID, cfg.ID)
		}
	}
	contentSet := make(map[string]bool, len(coveredContent))
	for _, id := range coveredContent {
		contentSet[id] = true
	}
	rows, err := store.ListBatchContentAll(ctx, batchID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Status == storage.StagedStatusApplied && !contentSet[row.ID] {
			return fmt.Errorf("batch %s has content row %s applied after its recorded publication; the older runtime does not cover it, so the lifecycle must be resolved by an operator", batchID, row.ID)
		}
	}
	return nil
}

func commitNextRestartFilesHeld(ctx context.Context, store *storage.Store, server *storage.Server, content []storage.StagedContentChange, recreateModule func(context.Context, string) error, publication *publicationAttempt, resolver *nodestorage.Resolver) (func() error, []string, error) {
	if publication != nil && publication.phase() == storage.PublicationApplying && publication.record.ModuleIntent != "" {
		return nil, nil, errModuleRecoveryAmbiguous
	}
	acc, err := openAccessor(ctx, store, server, resolver)
	if err != nil {
		return nil, nil, err
	}
	snaps, err := commitStreamingFiles(ctx, acc, content, publication)
	_ = acc.Close()
	restoreFilesNow := func() error {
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
		return nil, nil, err
	}
	if publication != nil {
		if err := publication.recordModuleIntent(ctx, moduleRowIDs(content)); err != nil {
			return nil, nil, err
		}
	}
	moduleIDs, undoModules, err := applyStagedModules(ctx, store, server, content, resolver)
	if err != nil {
		return nil, nil, err
	}
	abandonAfterRestore := func(restoreErr error) error {
		if restoreErr != nil || publication == nil || publication.phase() != storage.PublicationApplying {
			return restoreErr
		}
		if err := store.AbandonUpdatePublication(ctx, publication.record.BatchID, publication.attempt()); err != nil {
			return err
		}
		publication.record.Phase = storage.PublicationAbandoned
		return nil
	}
	for _, id := range moduleIDs {
		if recreateModule == nil {
			restoreErr := moduleRestore(undoModules, restoreFilesNow)()
			return nil, nil, errors.Join(errors.New("staged module needs a container recreate"), restoreErr, abandonAfterRestore(restoreErr))
		}
		if err := recreateModule(ctx, id); err != nil {
			restoreErr := moduleRestore(undoModules, restoreFilesNow)()
			return nil, nil, errors.Join(err, restoreErr, abandonAfterRestore(restoreErr))
		}
	}
	applied := make([]string, 0, len(content))
	for i := range content {
		if markErr := store.MarkStagedContentApplied(ctx, content[i].ID); markErr != nil {
			return nil, nil, markErr
		}
		applied = append(applied, content[i].ID)
	}
	return moduleRestore(undoModules, restoreFilesNow), applied, nil
}

func finishNextRestartBatch(ctx context.Context, store *storage.Store, server *storage.Server, batchID string, resolver *nodestorage.Resolver, hadContent bool) error {
	content, err := store.ListBatchContent(ctx, batchID)
	if err != nil {
		return err
	}
	configs, err := store.ListBatchConfig(ctx, batchID)
	if err != nil {
		return err
	}
	runtimes, err := store.ListBatchRuntime(ctx, batchID)
	if err != nil {
		return err
	}
	routings, err := store.ListBatchRouting(ctx, batchID)
	if err != nil {
		return err
	}
	if len(content) > 0 || len(configs) > 0 || len(runtimes) > 0 || len(routings) > 0 {
		return nil
	}
	pendingRuntime, err := store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	if err != nil {
		return err
	}
	if pendingRuntime {
		return nil
	}
	if hadContent {
		if err := cleanupBatchRecovery(ctx, store, server, batchID, resolver); err != nil {
			return err
		}
	}
	if err := store.MarkUpdatePublicationCleaned(ctx, batchID); err != nil {
		return err
	}
	return store.CloseUpdateBatch(ctx, batchID, storage.UpdateBatchApplied)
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
	server, err := store.GetServer(ctx, serverID)
	if err != nil {
		return err
	}
	applied, err := store.CountBatchContentByStatus(ctx, batch.ID, storage.StagedStatusApplied)
	if err != nil {
		return err
	}
	return finishNextRestartBatch(ctx, store, server, batch.ID, resolver, applied > 0)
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

func requireReviewedModRuntimeConsistency(ctx context.Context, store *storage.Store, server *storage.Server, rows []storage.StagedContentChange) error {
	var reviewed []storage.StagedContentChange
	for _, row := range rows {
		if row.Kind != storage.StagedKindMod || row.ExpectedLiveSha512 == "" {
			continue
		}
		if err := store.RequireNoPendingReviewedModRuntimeChanges(ctx, server.ID, row.BatchID); err != nil {
			return err
		}
		reviewed = append(reviewed, row)
	}
	if len(reviewed) == 0 {
		return nil
	}
	loader, game, err := store.ReviewedModRuntimeTarget(ctx, server)
	if err != nil {
		if errors.Is(err, storage.ErrReviewedModRuntimeUnknown) {
			return fmt.Errorf("%w: %v; review and stage the mod update again", storage.ErrStagedModRuntimeTargetChanged, err)
		}
		return err
	}
	for _, row := range reviewed {
		if row.ReviewedRuntimeLoader == "" || row.ReviewedRuntimeVersion == "" {
			return fmt.Errorf("%w: staged reviewed mod %s has no durable runtime target; review and stage the update again",
				storage.ErrStagedModRuntimeTargetChanged, row.FileName)
		}
		if row.ReviewedRuntimeLoader != string(loader) || row.ReviewedRuntimeVersion != game {
			return fmt.Errorf("%w: staged reviewed mod %s was reviewed for %s/%s but the effective target is %s/%s; review and stage the update again",
				storage.ErrStagedModRuntimeTargetChanged, row.FileName, row.ReviewedRuntimeLoader, row.ReviewedRuntimeVersion, loader, game)
		}
	}
	return nil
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
	return commitStreamingFiles(ctx, acc, rows, nil)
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
