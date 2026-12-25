// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/internal/staging"
)

// applyDueStagedConfigs used to merge a due cron diff into the live
// ServerConfig without restarting the container. That applied the database
// row while a running, frozen, or deep-sleeping process kept the old env.
// Rows now wait for an explicit apply window (OSS-283 / OSS-285).
func (s *Scheduler) applyDueStagedConfigs(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	var players func(serverID string) (int, bool)
	s.mu.RLock()
	if s.playerCount != nil {
		count := s.playerCount
		players = func(serverID string) (int, bool) { return count(serverID), true }
	}
	s.mu.RUnlock()
	if err := staging.SweepWithModulePreflight(ctx, s.store, s.log, time.Now(), players, s.publishStagedBatch, func(ctx context.Context, moduleID string) error {
		// The sweep has no user identity. Decide the persisted approval before
		// ApplyBatch writes live files, config rows or module rows, so a denial
		// leaves the batch staged instead of relying on the undo path.
		return module.CheckHostExtensionProvisioning(ctx, s.store, moduleID, s.log)
	}, s.storageResolver); err != nil {
		if errors.Is(err, staging.ErrCompensationIncomplete) && s.publicationRecoveryRetries == 0 {
			s.schedulePublicationRecoveryRetry()
		}
		if s.log != nil {
			s.log.Error("Failed to apply a staged update batch: %v", err)
		}
	}
}

func (s *Scheduler) publishStagedBatch(ctx context.Context, server *storage.Server, plan staging.Plan) error {
	if server == nil {
		return errors.New("server is required")
	}
	var dockerClient *docker.Client
	if server.ContainerID != "" && plan.TouchesContainer() {
		var err error
		dockerClient, err = s.dockerForNode(server.NodeID)
		if err != nil {
			return err
		}
		if dockerClient == nil {
			return errors.New("docker client is not configured")
		}
		if plan.StartAfter {
			// Hold the shared node gate from admission through the eventual
			// Recreate/Start below, so a background staged publication cannot
			// admit against a total another gated start is about to change.
			release, err := s.acquireNodeAdmission(ctx, server)
			if err != nil {
				return err
			}
			defer release()
			if err := serverruntime.CheckStartCapacity(ctx, s.store, server, func(ctx context.Context, _ string) (int64, error) {
				return dockerClient.HostMemoryMB(ctx)
			}); err != nil {
				return err
			}
		}
	}
	recreated := 0
	for _, id := range plan.ModuleIDs {
		if s.recreateModule == nil {
			return errors.New("module recreate is not configured")
		}
		// The sweep has no user identity. A host-extension module may only be
		// recreated with a persisted marker that matches the current
		// template/profile; a denial stops this batch before the callback.
		if err := module.EnforceHostExtensionProvisioning(ctx, s.store, id, s.log); err != nil {
			if recreated > 0 {
				// An earlier module container already runs this batch. A
				// batch-wide undo would restore its row underneath the
				// replacement, so retain the batch for identity recovery.
				return staging.UncertainPublishError(err)
			}
			return err
		}
		if err := s.recreateModule(ctx, id); err != nil {
			if errors.Is(err, module.ErrModuleRecreatePreMutation) && recreated == 0 {
				// The module recreate failed before the existing container was
				// stopped or replaced, so the live files and rows are still ours
				// to compensate exactly as a container pre-acceptance failure.
				return staging.DefinitePublishError(err)
			}
			// The module recreate may already have replaced a container, or an
			// earlier module in this batch definitely did. Retain the staged
			// batch and let identity recovery decide instead of restoring live
			// files or rows under a runtime that may already contain them.
			return staging.UncertainPublishError(err)
		}
		recreated++
	}
	if server.ContainerID == "" || !plan.TouchesContainer() {
		return s.refreshStagedRouting(ctx, server.ID, plan, false)
	}
	if plan.SaveAll && s.sender != nil {
		if _, err := s.sender.SendCommand(ctx, server.ID, "save-all"); err != nil && s.log != nil {
			s.log.Warn("save-all before staged apply failed for %s: %v", server.ID, err)
		}
	}
	if plan.Recreate {
		liveCfg, liveErr := s.store.GetServerConfig(ctx, server.ID)
		cfg, err := stagedPublishConfig(recreated, liveCfg, liveErr)
		if err != nil {
			return err
		}
		serverruntime.PrepareConfig(ctx, s.store, server, cfg)
		baseline := server.ContainerID
		result, err := serverruntime.Recreate(ctx, s.store, dockerClient, server, cfg)
		if err != nil {
			outcome := classifyRecreateFailure(baseline, result, err)
			if recreated > 0 && !staging.IsUncertainPublish(outcome) {
				// A module container was already recreated for this batch, so a
				// definite server failure must not undo module rows underneath it.
				outcome = staging.UncertainPublishError(err)
			}
			return outcome
		}

		if plan.StartAfter && (result == nil || !result.WasRunning) {
			if err := serverruntime.Start(ctx, s.store, dockerClient, server); err != nil {
				// The replacement was already accepted; a failed start must not
				// restore files or config underneath it.
				return staging.UncertainPublishError(err)
			}
		}
		return s.refreshStagedRouting(ctx, server.ID, plan, true)
	}
	if plan.Restart {
		if _, err := dockerClient.StopContainer(ctx, server.ContainerID); err != nil {
			// A stop request may have been accepted before the transport failed.
			return staging.UncertainPublishError(err)
		}
		if plan.StartAfter {
			if err := serverruntime.Start(ctx, s.store, dockerClient, server); err != nil {
				return staging.UncertainPublishError(err)
			}
		}
	}
	return s.refreshStagedRouting(ctx, server.ID, plan, plan.TouchesContainer())
}

// refreshStagedRouting publishes a claimed route to the live proxy listener.
// A failure before container mutation lets the batch compensate normally; after
// mutation the batch is retained as uncertain so success is never reported
// while the listener still serves the old route.
func (s *Scheduler) refreshStagedRouting(ctx context.Context, serverID string, plan staging.Plan, postMutation bool) error {
	if !plan.RoutingChanged {
		return nil
	}
	if s.refreshRoute == nil {
		err := fmt.Errorf("routing refresh is not configured for %s", serverID)
		if postMutation {
			return staging.UncertainPublishError(err)
		}
		return err
	}
	if err := s.refreshRoute(ctx, serverID); err != nil {
		refreshErr := fmt.Errorf("refresh routing listener for %s: %w", serverID, err)
		if postMutation {
			return staging.UncertainPublishError(refreshErr)
		}
		return refreshErr
	}
	return nil
}

// stagedPublishConfig applies the post-recreate outcome rule to the live config
// read that precedes a server recreation. Once a module container in this batch
// has been recreated, an unreadable or missing config is uncertain: the
// batch-wide undo would put the earlier module row back under the replacement
// runtime. Without a recreate the failure stays definite and compensates.
func stagedPublishConfig(recreated int, cfg *storage.ServerConfig, err error) (*storage.ServerConfig, error) {
	if err != nil {
		if recreated > 0 {
			return nil, staging.UncertainPublishError(err)
		}
		return nil, err
	}
	if cfg == nil {
		err := errors.New("server configuration is empty")
		if recreated > 0 {
			return nil, staging.UncertainPublishError(err)
		}
		return nil, err
	}
	return cfg, nil
}

// classifyRecreateFailure keeps a proven pre-acceptance failure on the existing
// compensation path. A different canonical id, a failed identity persistence, a
// transport timeout or an unknown result is uncertain: the daemon may already
// run the replacement.
func classifyRecreateFailure(baseline string, result *docker.RecreateContainerResult, err error) error {
	if result != nil && result.NewContainerID == baseline {
		var recreationErr *serverruntime.RecreationError
		if (!errors.As(err, &recreationErr) || recreationErr.Persistence == nil) && !runtimeOutcomeUncertain(err) {
			return staging.DefinitePublishError(err)
		}
	}
	return staging.UncertainPublishError(err)
}

func runtimeOutcomeUncertain(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var transportErr net.Error
	return errors.As(err, &transportErr)
}

// stagedConfigStore is the subset of storage.Store used for staged rollouts,
// kept as an interface so the restart hook is unit-testable without a DB.
type stagedConfigStore interface {
	ListStagedConfigChanges(ctx context.Context, serverID string, status storage.StagedStatus) ([]*storage.StagedConfigChange, error)
	ApplyStagedConfigChange(ctx context.Context, id string) (*storage.StagedConfigChange, error)
	RollbackStagedConfigChange(ctx context.Context, id string) (*storage.StagedConfigChange, error)
}

func applyStagedByMode(ctx context.Context, store stagedConfigStore, serverID string, mode storage.StagedApplyMode) ([]*storage.StagedConfigChange, error) {
	changes, err := store.ListStagedConfigChanges(ctx, serverID, storage.StagedStatusStaged)
	if err != nil {
		return nil, err
	}
	var applied []*storage.StagedConfigChange
	for _, c := range changes {
		if c.ApplyMode != mode {
			continue
		}
		rec, err := store.ApplyStagedConfigChange(ctx, c.ID)
		if err != nil {
			return applied, err
		}
		applied = append(applied, rec)
	}
	return applied, nil
}

// ApplyOnRestartStagedConfigRecords applies all "on_restart" staged changes for a
// server and returns the applied records (SCH-1).
func ApplyOnRestartStagedConfigRecords(ctx context.Context, store stagedConfigStore, serverID string) ([]*storage.StagedConfigChange, error) {
	return applyStagedByMode(ctx, store, serverID, storage.StagedApplyOnRestart)
}

// ApplyOnRestartStagedConfigs applies all "on_restart" staged changes for a
// server. Call this from the server start/restart path BEFORE the container
// is (re)created so the fresh container picks up the merged config, e.g.:
//
//	applied, err := scheduler.ApplyOnRestartStagedConfigs(ctx, store, server.ID)
//
// Container recreation itself stays the caller's responsibility (same split
// as ConfigService.UpdateServerConfig -> recreateContainer).
func ApplyOnRestartStagedConfigs(ctx context.Context, store stagedConfigStore, serverID string) (int, error) {
	records, err := ApplyOnRestartStagedConfigRecords(ctx, store, serverID)
	return len(records), err
}

// HasPendingRestartStagedConfigRecreate reports whether restart-only staged
// changes were committed after the server's last successful start. It closes
// the crash/retry window between applying DB changes and recreating the Docker
// container.
func HasPendingRestartStagedConfigRecreate(ctx context.Context, store stagedConfigStore, serverID string, lastStarted *time.Time) (bool, error) {
	changes, err := store.ListStagedConfigChanges(ctx, serverID, storage.StagedStatusApplied)
	if err != nil {
		return false, err
	}
	for _, c := range changes {
		if c.ApplyMode != storage.StagedApplyOnRestart || c.AppliedAt == nil {
			continue
		}
		if lastStarted == nil || c.AppliedAt.After(*lastStarted) {
			return true, nil
		}
	}
	return false, nil
}
