// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/robfig/cron/v3"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/command"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/events"
	"github.com/athNdev/carbon-panel/internal/metrics"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/internal/webhook"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// ErrTaskAlreadyRunning is returned when a manual trigger races an
// in-flight execution of the same task (MINE-146, surfaced as 409).
var ErrTaskAlreadyRunning = errors.New("task is already running")

// errInvalidTaskSchedule distinguishes an invalid schedule definition from a
// transient failure while persisting a valid schedule. Only the former may
// disable a task.
var errInvalidTaskSchedule = errors.New("invalid task schedule")

// ModUpdateStageReport describes one execution attempt of the shared
// automatic/scheduled mod-update planner.
type ModUpdateStageReport struct {
	Staged  int
	Skipped int
	Refused int
	BatchID string
	Reasons []string
}

// ModUpdatePlanner stages reviewed compatible releases. The concrete owner
// lives in the RPC service layer; the scheduler keeps only this interface so
// manual and scheduled updates use one operation without an import cycle or a
// process-global provider. A nil planner fails closed.
type ModUpdatePlanner interface {
	StageAvailableUpdates(ctx context.Context, serverID string, cfg storage.ModUpdateTaskConfig) (ModUpdateStageReport, error)
}

// maxAutomaticModUpdatesPerRun bounds a single policy run. The value is also
// used as an allocation capacity in the planner, so an oversized persisted
// config must never reach it unchecked.
const maxAutomaticModUpdatesPerRun = 50

// DefaultModUpdatesPerRun is the budget used when a policy omits its limit.
const DefaultModUpdatesPerRun = 10

type modUpdateRunBudget struct {
	staged    int
	exhausted bool
}

// SetModUpdatePlanner supplies the shared manual/scheduled mod update planner.
func (s *Scheduler) SetModUpdatePlanner(planner ModUpdatePlanner) {
	s.modUpdatePlanner = planner
}

// A startup recovery pass that cannot observe the daemon leaves the staged
// publication locked. The tick then retries at most this many times at this
// spacing, so an unreachable node is reconciled without a restart but a
// permanently absent daemon never becomes a busy loop.
const (
	publicationRecoveryMaxRetries = 3
	publicationRecoveryRetryDelay = 30 * time.Second
	stagedConfigSweepTimeout      = 5 * time.Minute
)

// publicationRecoveryFunc is the staged-publication recovery entry point. It is
// a field so the retry schedule can be tested without a Docker daemon.
type publicationRecoveryFunc func(context.Context, *storage.Store, operation.Observer, *logger.Logger, ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error)

// Scheduler manages scheduled tasks for all servers
type Scheduler struct {
	store         *storage.Store
	docker        *docker.Client
	sender        snapshot.CommandSender
	appConfig     *appconfig.Config
	metrics       *metrics.Collector
	log           *logger.Logger
	checkInterval time.Duration

	// State management
	running  bool
	mu       sync.RWMutex
	stopChan chan struct{}
	wg       sync.WaitGroup

	// Closed when the panel begins to shut down, which is before Stop.
	shutDown     chan struct{}
	shutDownOnce sync.Once

	// Execution tracking
	runningExecutions map[string]context.CancelFunc // executionID -> cancel func
	executionMu       sync.RWMutex
	// A claimed execution exists in storage before its worker registers a
	// cancel function. pendingExecutions closes that handoff window;
	// pendingCancellations records a cancel that arrived first so the worker
	// can refuse to start instead of overwriting a cancelled outcome.
	pendingExecutions    map[string]bool
	pendingCancellations map[string]bool

	// In-flight task tracking to prevent double-dispatching
	runningTasks   map[string]bool // taskID -> bool
	runningTasksMu sync.Mutex

	// Held while the commit of a legacy modpack clone is kept.
	legacyModpackLocks sync.Map // clone directory -> *sync.Mutex
	modpackCloneTurns  sync.Map // clone directory -> chan struct{}, full while a run has its turn
	copyRestarts       sync.Map // modpack task ID -> server ID, from the end of a run's copy to the end of the run

	// Cron parser
	cronParser cron.Parser

	// now supplies the scheduler clock. Nil means time.Now; tests replace it so
	// repeated cron advances are deterministic.
	now func() time.Time

	// Stats
	lastCheck time.Time
	nextCheck time.Time

	// Audit-trail retention (MINE-141): last activity-log prune run.
	lastActivityPrune time.Time

	// Snapshot engine for pre-update snapshots and rollback (MINE-23)
	snapshotEngine *snapshot.Engine

	// Instance-owned node storage resolver (W16), shared with backups and
	// staged content. No process-global transport is consulted.
	storageResolver *nodestorage.Resolver

	// Multi-node Docker client pool (optional; falls back to s.docker)
	clientPool *docker.ClientPool

	// playerCount is the same online-player source freeze and deep sleep use.
	// Nil means the provider is not installed, so an idle window does not fire.
	playerCount func(serverID string) int

	// recreateModule replaces a module container after a staged spec change.
	// Nil means that part of a batch cannot be published.
	recreateModule func(ctx context.Context, moduleID string) error

	// refreshRoute republishes a server's routing row to the proxy listener.
	// Nil means a routing-only change cannot be reported as applied.
	refreshRoute func(ctx context.Context, serverID string) error

	// admission is the shared in-process start gate, injected at composition
	// root so scheduled and RPC starts contend on the same node key. Nil fails
	// closed at the acquire helper.
	admission *serverruntime.AdmissionCoordinator

	// modUpdatePlanner is injected at composition root. It is the same planner
	// the manual review-and-apply RPC uses, so a schedule cannot fork policy.
	modUpdatePlanner ModUpdatePlanner

	// recoverPublications is the staged-publication recovery entry point used by
	// the bounded retry. The counters are driven only by Start and the single
	// runLoop goroutine.
	recoverPublications        publicationRecoveryFunc
	publicationRecoveryRetries int
	publicationRecoveryNext    time.Time
}

// Config holds scheduler configuration
type Config struct {
	CheckInterval time.Duration // How often to check for due tasks

	// Admission is the shared in-process start gate. Nil fails closed.
	Admission *serverruntime.AdmissionCoordinator
	// StorageResolver is the instance-owned node storage resolver shared with
	// the snapshot engine and backup archive operations.
	StorageResolver *nodestorage.Resolver
}

// DefaultConfig returns default scheduler configuration
func DefaultConfig() Config {
	return Config{
		CheckInterval: 10 * time.Second,
	}
}

// NewScheduler creates a new task scheduler
func NewScheduler(store *storage.Store, docker *docker.Client, sender *command.Sender, appCfg *appconfig.Config, metricsCollector *metrics.Collector, log *logger.Logger, config ...Config) *Scheduler {
	cfg := DefaultConfig()
	if len(config) > 0 {
		cfg = config[0]
	}

	admission := cfg.Admission
	if admission == nil {
		// A scheduler always owns a gate; the composition root replaces it with
		// the one shared with RPC starts.
		admission = serverruntime.NewAdmissionCoordinator()
	}

	var snapEngine *snapshot.Engine
	if appCfg != nil {
		snapEngine = snapshot.NewEngine(store, docker, sender, log, snapshot.Config{
			BackupDir:       appCfg.Storage.BackupDir,
			MaxSnapshots:    appCfg.Storage.MaxSnapshots,
			RetentionDays:   appCfg.Storage.SnapshotRetentionDays,
			StorageResolver: cfg.StorageResolver,
			Admission:       admission,
		})
	}

	return &Scheduler{
		store:               store,
		docker:              docker,
		sender:              sender,
		appConfig:           appCfg,
		metrics:             metricsCollector,
		log:                 log,
		checkInterval:       cfg.CheckInterval,
		stopChan:            make(chan struct{}),
		shutDown:            make(chan struct{}),
		runningExecutions:    make(map[string]context.CancelFunc),
		pendingExecutions:    make(map[string]bool),
		pendingCancellations: make(map[string]bool),
		runningTasks:         make(map[string]bool),
		cronParser:          cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow),
		now:                 time.Now,
		snapshotEngine:      snapEngine,
		admission:           admission,
		storageResolver:     cfg.StorageResolver,
		recoverPublications: staging.RecoverInterruptedPublications,
	}
}

// SetAdmissionCoordinator supplies the shared in-process start gate after
// construction. The composition root normally passes it through Config.
func (s *Scheduler) SetAdmissionCoordinator(c *serverruntime.AdmissionCoordinator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission = c
}

// SetSnapshotEngine configures custom snapshot engine
func (s *Scheduler) SetSnapshotEngine(e *snapshot.Engine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshotEngine = e
}

// SetClientPool configures the multi-node Docker client pool so scheduled and
// deep-sleep wake tasks operate on the server's assigned node daemon.
func (s *Scheduler) SetClientPool(pool *docker.ClientPool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clientPool = pool
}

// SetPlayerCountProvider installs the online-player source used for idle
// apply windows. It is the same function freeze and deep sleep use.
func (s *Scheduler) SetPlayerCountProvider(provider func(serverID string) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playerCount = provider
}

// SetModuleRecreator installs the module container replace used when a staged
// batch includes a module spec change.
func (s *Scheduler) SetModuleRecreator(recreate func(ctx context.Context, moduleID string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recreateModule = recreate
}

// SetRouteRefresher installs the live proxy-route update run after a staged
// batch that claimed routing, after a scheduled restart or start, and after a
// scheduled restart or stop that finds the container gone. A due batch is not
// reported as applied when this callback fails; the tasks only log the failure.
func (s *Scheduler) SetRouteRefresher(refresh func(ctx context.Context, serverID string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshRoute = refresh
}

func (s *Scheduler) dockerForNode(nodeID string) (*docker.Client, error) {
	s.mu.RLock()
	pool := s.clientPool
	defaultCli := s.docker
	store := s.store
	s.mu.RUnlock()
	return docker.NewLocator(pool, defaultCli, store).For(context.Background(), nodeID)
}

// newNodePublicationObserver resolves each server's assigned node through the
// same client pool and locator the publisher uses. Startup recovery must
// observe that daemon: the controller's local client reports a remote node's
// server as absent and would keep the batch locked forever.
func newNodePublicationObserver(store *storage.Store, pool *docker.ClientPool, local *docker.Client) operation.Observer {
	locator := docker.NewLocator(pool, local, store)
	return operation.NewNodeDockerObserver(func(ctx context.Context, serverID string) (*docker.Client, error) {
		server, err := store.GetServer(ctx, serverID)
		if err != nil {
			return nil, err
		}
		if server == nil {
			return nil, fmt.Errorf("server %s is not configured", serverID)
		}
		return locator.For(ctx, server.NodeID)
	})
}

func (s *Scheduler) publicationObserver() operation.Observer {
	s.mu.RLock()
	store, pool, local := s.store, s.clientPool, s.docker
	s.mu.RUnlock()
	return newNodePublicationObserver(store, pool, local)
}

// recoverStagedPublications runs one observation pass. It never publishes: the
// staging recovery only completes an accepted replacement or compensates the
// original container, and any unproven identity keeps the journal lock.
func (s *Scheduler) recoverStagedPublications(ctx context.Context, observer operation.Observer) (staging.PublicationRecoverySummary, error) {
	recover := s.recoverPublications
	if recover == nil {
		recover = staging.RecoverInterruptedPublications
	}
	return recover(ctx, s.store, observer, s.log, s.storageResolver)
}

// armPublicationRecoveryRetry schedules the bounded post-startup retry only when
// the one-shot pass failed or left an operation for review.
func (s *Scheduler) armPublicationRecoveryRetry(summary staging.PublicationRecoverySummary, err error) {
	if err == nil && summary.NeedsReview == 0 {
		s.publicationRecoveryRetries = 0
		return
	}
	s.schedulePublicationRecoveryRetry()
}

func (s *Scheduler) schedulePublicationRecoveryRetry() {
	s.publicationRecoveryRetries = publicationRecoveryMaxRetries
	s.publicationRecoveryNext = time.Now().Add(publicationRecoveryRetryDelay)
}

// retryStagedPublications performs at most one retry per delay and stops once
// the armed attempts are spent or no operation needs review. It runs before the
// sweep so a compensated batch becomes retryable in the same tick, and it can
// only ever release a lock whose identity recovery proved.
func (s *Scheduler) retryStagedPublications(ctx context.Context, now time.Time) {
	if s.publicationRecoveryRetries <= 0 || now.Before(s.publicationRecoveryNext) {
		return
	}
	s.publicationRecoveryRetries--
	s.publicationRecoveryNext = now.Add(publicationRecoveryRetryDelay)
	summary, err := s.recoverStagedPublications(ctx, s.publicationObserver())
	if err != nil {
		if s.log != nil {
			s.log.Error("Failed to retry interrupted staged publications: %v", err)
		}
		return
	}
	if summary.Scanned > 0 && s.log != nil {
		s.log.Warn("Retried interrupted staged publications: %d scanned, %d completed, %d compensated for retry, %d require review",
			summary.Scanned, summary.Completed, summary.Retried, summary.NeedsReview)
	}
	if summary.NeedsReview == 0 {
		s.publicationRecoveryRetries = 0
	}
}

// Start begins the scheduler loop
func (s *Scheduler) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return fmt.Errorf("scheduler already running")
	}

	// Recover orphaned executions left in running state by a prior abnormal process exit.
	if s.store != nil {
		ctx := context.Background()
		if count, err := s.store.FailOrphanedTaskExecutions(ctx, "interrupted by panel restart; run the task again after the server is idle"); err != nil {
			s.log.Error("Failed to recover orphaned task executions: %v", err)
		} else if count > 0 {
			s.log.Warn("Recovered %d orphaned task execution(s) from prior session", count)
		}
		// Startup recovery leaves an interrupted staged publication locked: a
		// publisher may have been accepted even though its caller saw an error.
		// Observe the canonical container identity before the first sweep can
		// complete the batch or compensate it for a safe retry.
		if s.docker != nil || s.clientPool != nil {
			summary, err := staging.RecoverInterruptedPublications(ctx, s.store, newNodePublicationObserver(s.store, s.clientPool, s.docker), s.log, s.storageResolver)
			if err != nil {
				s.log.Error("Failed to recover interrupted staged publications: %v", err)
			} else if summary.Scanned > 0 {
				s.log.Warn("Interrupted staged publications: %d scanned, %d completed, %d compensated for retry, %d require review",
					summary.Scanned, summary.Completed, summary.Retried, summary.NeedsReview)
			}
			s.armPublicationRecoveryRetry(summary, err)
		}
	}

	s.running = true
	s.stopChan = make(chan struct{})

	s.wg.Add(1)
	go s.runLoop()

	s.log.Info("Task scheduler started (check interval: %v)", s.checkInterval)
	return nil
}

// Stop gracefully stops the scheduler
func (s *Scheduler) Stop() error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	s.running = false
	s.BeginShutdown()
	close(s.stopChan)
	s.mu.Unlock()

	// Wait for scheduler loop to finish
	s.wg.Wait()

	// Cancel all running executions
	s.executionMu.Lock()
	for _, cancel := range s.runningExecutions {
		cancel()
	}
	s.runningExecutions = make(map[string]context.CancelFunc)
	s.executionMu.Unlock()

	s.log.Info("Task scheduler stopped")
	return nil
}

// BeginShutdown tells the scheduler that the panel is about to stop its servers.
// A backup whose caller has left does not start its server after that.
func (s *Scheduler) BeginShutdown() {
	s.shutDownOnce.Do(func() { close(s.shutDown) })
}

// IsRunning returns whether the scheduler is running
func (s *Scheduler) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// GetStatus returns current scheduler status
func (s *Scheduler) GetStatus() SchedulerStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	s.executionMu.RLock()
	runningCount := len(s.runningExecutions)
	s.executionMu.RUnlock()

	// Count active tasks
	ctx := context.Background()
	tasks, _ := s.store.ListAllScheduledTasks(ctx)
	activeCount := 0
	for _, task := range tasks {
		if task.Status == storage.TaskStatusEnabled {
			activeCount++
		}
	}

	return SchedulerStatus{
		Running:           s.running,
		ActiveTasks:       activeCount,
		RunningExecutions: runningCount,
		LastCheck:         s.lastCheck,
		NextCheck:         s.nextCheck,
	}
}

// SchedulerStatus represents the current state of the scheduler
type SchedulerStatus struct {
	Running           bool
	ActiveTasks       int
	RunningExecutions int
	LastCheck         time.Time
	NextCheck         time.Time
}

// runLoop is the main scheduler loop
func (s *Scheduler) runLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.checkInterval)
	defer ticker.Stop()

	// Run initial check
	s.checkAndRunDueTasks()

	for {
		select {
		case <-ticker.C:
			s.checkAndRunDueTasks()
		case <-s.stopChan:
			return
		}
	}
}

func (s *Scheduler) stagedConfigSweepContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), stagedConfigSweepTimeout)
	s.mu.RLock()
	shutDown := s.shutDown
	s.mu.RUnlock()
	if shutDown != nil {
		go func() {
			select {
			case <-shutDown:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

// checkAndRunDueTasks checks for due tasks and executes them
func (s *Scheduler) checkAndRunDueTasks() {
	s.mu.Lock()
	s.lastCheck = time.Now()
	s.nextCheck = s.lastCheck.Add(s.checkInterval)
	s.mu.Unlock()

	ctx := context.Background()

	// Bounded recovery retries run before the sweep. A retained lock stays
	// held until recovery observes the identity and reconciles the batch.
	s.retryStagedPublications(ctx, time.Now())

	// Audit-trail retention (MINE-141): prune daily, keep 90 days / min 1000 rows.
	if time.Since(s.lastActivityPrune) > 24*time.Hour {
		if n, err := activity.Prune(s.store.DB().WithContext(ctx), time.Now().AddDate(0, 0, -90), 1000); err != nil {
			s.log.Error("Failed to prune activity logs: %v", err)
		} else {
			if n > 0 {
				s.log.Info("Pruned %d activity log rows", n)
			}
			s.lastActivityPrune = time.Now()
		}
		// Metrics retention (MINE-144): evict snapshots stale over 2h.
		if s.metrics != nil {
			if n := s.metrics.PruneStale(2 * time.Hour); n > 0 {
				s.log.Info("Pruned %d stale metric snapshots", n)
			}
		}
		// Snapshot retention (DEP-3): prune expired snapshots across all servers.
		if s.snapshotEngine != nil {
			if n, err := s.snapshotEngine.PruneAllSnapshots(ctx); err != nil {
				s.log.Error("Failed to prune expired snapshots: %v", err)
			} else if n > 0 {
				s.log.Info("Pruned %d expired server snapshots", n)
			}
		}
	}

	// Apply only staged batches whose window has arrived under a bounded context
	// that also cancels when shutdown begins so Stop() does not wait forever on
	// an in-flight writer or slow Docker operation.
	sweepCtx, cancelSweep := s.stagedConfigSweepContext()
	s.applyDueStagedConfigs(sweepCtx)
	cancelSweep()

	// Get all due tasks
	tasks, err := s.store.ListDueScheduledTasks(ctx, time.Now())
	if err != nil {
		s.log.Error("Failed to list due tasks: %v", err)
		return
	}

	for _, task := range tasks {
		claimed, err := s.tryClaimTask(context.Background(), task.ID)
		if err != nil {
			s.log.Error("Task %s: running check failed, leaving it due: %v", task.Name, err)
			continue
		}
		if !claimed {
			s.log.Debug("Task %s is already running, skipping duplicate dispatch", task.Name)
			continue
		}

		// Advance the schedule before dispatch. If it cannot be advanced the
		// task must not run: a still-due row would otherwise be claimed again
		// on every tick. An invalid schedule definition may disable the task,
		// but a transient persistence failure must leave it enabled and due for
		// a later retry.
		//
		// Every due mod policy, including recurring cron and interval slots,
		// records its execution in the same durable write as the slot claim. An
		// interruption before the async dispatch then leaves a recoverable
		// running record instead of a silently consumed slot, and a failed
		// insert leaves the slot due. An event-driven policy has no due slot.
		var claim *storage.TaskExecution
		if task.TaskType == storage.TaskTypeModUpdate && task.Schedule != storage.ScheduleTypeEvent {
			claim = newScheduledExecution(task, s.currentTime())
			// The row becomes running inside updateNextRun. Register the
			// handoff before that write so CancelExecution can find it even
			// before the asynchronous worker starts.
			s.registerPendingExecution(claim.ID)
		}
		if err := s.updateNextRun(task, claim); err != nil {
			switch {
			case errors.Is(err, storage.ErrModUpdateScheduleChanged):
				s.log.Debug("Task %s: schedule changed while claiming its due slot", task.Name)
			case errors.Is(err, errInvalidTaskSchedule):
				s.log.Error("Task %s: invalid schedule, refusing dispatch: %v", task.Name, err)
				if dbErr := s.disableInvalidSchedule(ctx, task); dbErr != nil {
					s.log.Error("Task %s: failed to disable task after schedule error: %v", task.Name, dbErr)
				}
			default:
				s.log.Error("Task %s: cannot persist schedule, leaving it due: %v", task.Name, err)
			}
			if claim != nil {
				s.forgetPendingExecution(claim.ID)
			}
			s.releaseTask(task.ID)
			continue
		}

		// A policy edit may win immediately after the atomic slot claim. Read
		// the current revision before planning and refuse the stale snapshot.
		if task.TaskType == storage.TaskTypeModUpdate {
			claimedTask, err := s.revalidateModUpdateClaim(ctx, task)
			if err != nil {
				s.log.Error("Task %s: mod update policy changed after claiming its due slot, refusing dispatch: %v", task.Name, err)
				if claim != nil {
					s.failClaimedExecution(ctx, claim, "mod update policy changed after claiming its due slot; the stale policy was not dispatched")
					s.forgetPendingExecution(claim.ID)
				}
				s.releaseTask(task.ID)
				continue
			}
			task = claimedTask
		}

		// Execute task asynchronously
		s.wg.Add(1)
		go func(t *storage.ScheduledTask, claimed *storage.TaskExecution) {
			defer s.wg.Done()
			defer s.releaseTask(t.ID)
			if claimed != nil {
				defer s.forgetPendingExecution(claimed.ID)
			}
			// A scheduled run is owned by the scheduler, not by any caller.
			_, _ = s.executeTaskClaimed(context.Background(), t, "scheduled", v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_UNSPECIFIED, nil, claimed)
		}(task, claim)
	}
}

// tryClaimTask attempts to atomically register taskID as running in memory and checks
// the database for any active running executions (SCH-5). A database error refuses
// the claim and leaves the task unregistered, so a scheduled run stays due.
func (s *Scheduler) tryClaimTask(ctx context.Context, taskID string) (bool, error) {
	s.runningTasksMu.Lock()
	defer s.runningTasksMu.Unlock()

	if s.runningTasks[taskID] {
		return false, nil
	}
	if s.store != nil {
		hasRunning, err := s.store.HasRunningExecution(ctx, taskID)
		if err != nil {
			return false, err
		}
		if hasRunning {
			return false, nil
		}
	}
	s.runningTasks[taskID] = true
	return true, nil
}

// releaseTask unregisters taskID from in-memory running tasks.
func (s *Scheduler) releaseTask(taskID string) {
	s.runningTasksMu.Lock()
	delete(s.runningTasks, taskID)
	s.runningTasksMu.Unlock()
}

// TriggerTask manually triggers a task execution
func (s *Scheduler) TriggerTask(ctx context.Context, taskID string) (*storage.TaskExecution, error) {
	task, err := s.store.GetScheduledTask(ctx, taskID)
	if err != nil {
		return nil, err
	}

	// Conflicting execution guard (MINE-146, SCH-5): never run the same task twice.
	// A failed running check is not proof that the task is idle.
	claimed, err := s.tryClaimTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, ErrTaskAlreadyRunning
	}
	defer s.releaseTask(taskID)

	// Thread the caller context so an RPC cancel (or client disconnect)
	// actually interrupts the task instead of the work outliving the request.
	execution, err := s.executeTask(ctx, task, "manual", v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_UNSPECIFIED, nil)
	return execution, err
}

// IsTaskRunning checks if a task is currently executing
func (s *Scheduler) IsTaskRunning(taskID string) bool {
	s.runningTasksMu.Lock()
	if s.runningTasks[taskID] {
		s.runningTasksMu.Unlock()
		return true
	}
	s.runningTasksMu.Unlock()

	if s.store != nil {
		hasRunning, err := s.store.HasRunningExecution(context.Background(), taskID)
		if err != nil || hasRunning {
			return true
		}
	}
	return false
}

// Schedulers subscription to the central event bus
func (s *Scheduler) HandleServerEvent(ctx context.Context, event events.Event) {
	tasks, err := s.store.ListEventTriggeredTasks(ctx, event.ServerID, event.Type)
	if err != nil {
		s.log.Error("Failed to list event-triggered tasks for %s: %v", event.Type, err)
		return
	}
	for _, task := range tasks {
		claimed, err := s.tryClaimTask(ctx, task.ID)
		if err != nil {
			s.log.Error("Event-triggered task %s: running check failed, not dispatching: %v", task.Name, err)
			continue
		}
		if !claimed {
			s.log.Debug("Event-triggered task %s is already running, skipping duplicate dispatch", task.Name)
			continue
		}

		s.wg.Add(1)
		go func(t *storage.ScheduledTask) {
			defer s.wg.Done()
			defer s.releaseTask(t.ID)
			// WithoutCancel keeps the bus dispatch context's Values (trace ids)
			// but not its cancellation: a task legitimately outlives the dispatch
			// that scheduled it, so inheriting the bus cancel would kill it.
			s.executeTaskForEvent(context.WithoutCancel(ctx), t, event.Type, event.Data)
		}(task)
	}
}

// executeTaskForEvent runs a task as a result of an event firing. The event
// type is threaded through to webhook executors so the rendered payload
// reflects which event triggered the delivery.
func (s *Scheduler) executeTaskForEvent(ctx context.Context, task *storage.ScheduledTask, eventType v1.TriggeredEventType, eventData map[string]any) {
	_, _ = s.executeTask(ctx, task, "event", eventType, eventData)
}

// executeTask runs a single task. eventTrigger names the event that drove an
// event-triggered run (empty for scheduled/manual runs).
func (s *Scheduler) executeTask(ctx context.Context, task *storage.ScheduledTask, trigger string, eventType v1.TriggeredEventType, eventData map[string]any) (*storage.TaskExecution, error) {
	return s.executeTaskAtDepth(ctx, task, trigger, eventType, eventData, 0, nil)
}

// executeTaskClaimed runs a task for an execution row already persisted in
// running state. Callers register or let this method register the handoff
// window so a concurrent cancel cannot be overwritten before worker activation.
func (s *Scheduler) executeTaskClaimed(ctx context.Context, task *storage.ScheduledTask, trigger string, eventType v1.TriggeredEventType, eventData map[string]any, claimed *storage.TaskExecution) (*storage.TaskExecution, error) {
	return s.executeTaskAtDepth(ctx, task, trigger, eventType, eventData, 0, claimed)
}

// maxChainDepth caps reaction-chain nesting (MINE-142).
const maxChainDepth = 4

// recordContext is for recording what a run did after its caller has left. A run
// without a caller, such as a scheduled one, keeps its context, which never ends.
func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Done() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func (s *Scheduler) executeTaskAtDepth(ctx context.Context, task *storage.ScheduledTask, trigger string, eventType v1.TriggeredEventType, eventData map[string]any, depth int, claimed *storage.TaskExecution) (*storage.TaskExecution, error) {
	if claimed != nil {
		// Direct callers and tests may reach executeTaskClaimed without prior
		// dispatch registration; make the handoff visible before the first
		// terminal write can be considered.
		s.registerPendingExecution(claimed.ID)
		defer s.forgetPendingExecution(claimed.ID)
	}

	// Check if server exists
	server, err := s.store.GetServer(ctx, task.ServerID)
	if err != nil {
		s.log.Error("Task %s: server not found: %v", task.Name, err)
		if claimed != nil {
			s.failClaimedExecution(ctx, claimed, "task execution could not start: server lookup failed")
		}
		return claimed, err
	}

	// Check if server is online (if required). Webhook tasks always fire —
	// they notify, they don't operate on the server, and most useful events
	// (server_stop, server_restart) happen while the server is not running.
	if task.RequireOnline && task.TaskType != storage.TaskTypeWebhook && server.Status != storage.StatusRunning {
		s.log.Debug("Task %s: skipped (server offline)", task.Name)

		// Create skipped execution record
		execution := claimed
		if execution == nil {
			now := time.Now()
			execution = &storage.TaskExecution{
				ID:        uuid.New().String(),
				TaskID:    task.ID,
				ServerID:  task.ServerID,
				Status:    storage.ExecutionStatusSkipped,
				StartedAt: now,
				EndedAt:   &now,
				Trigger:   trigger,
				Error:     "server offline",
			}
			recordCtx, recorded := recordContext(ctx)
			if err := s.store.CreateTaskExecution(recordCtx, execution); err != nil {
				s.log.Error("Task %s: failed to record the skipped run: %v", task.Name, err)
			}
			recorded()
		} else {
			// The claim is still running. A cancellation may have won the
			// handoff and storage may be transiently unavailable, so use the
			// guarded, bounded terminal write instead of an unconditional save:
			// it keeps a cancellation and never leaves the claim running.
			if cancelled := s.persistClaimedOutcome(ctx, execution, storage.ExecutionStatusSkipped, "server offline"); cancelled {
				// The cancellation won the handoff. Keep the cancelled outcome
				// and do not start child steps the operator cancelled.
				if trigger != "scheduled" {
					if err := s.updateNextRun(task, nil); err != nil {
						s.log.Error("Task %s: failed to advance schedule after cancelled skip: %v", task.Name, err)
					}
				}
				return execution, nil
			}
		}

		// Skipped steps still fan out to children (each child applies its
		// own online gate), so chains degrade to per-step skip records.
		if depth < maxChainDepth {
			stopped, chainErr := s.runChildChain(ctx, task, trigger, eventType, eventData, depth)
			s.recordChainStop(ctx, execution, stopped, chainErr)
		}

		// Update next run time if not already updated at dispatch
		if trigger != "scheduled" {
			if err := s.updateNextRun(task, nil); err != nil {
				s.log.Error("Task %s: failed to advance schedule after skip: %v", task.Name, err)
			}
		}
		return execution, nil
	}

	// Create execution record
	execution := claimed
	if execution == nil {
		execution = &storage.TaskExecution{
			ID:        uuid.New().String(),
			TaskID:    task.ID,
			ServerID:  task.ServerID,
			Status:    storage.ExecutionStatusRunning,
			StartedAt: time.Now(),
			Trigger:   trigger,
		}
		// Register the handoff before the row becomes visible in storage.
		s.registerPendingExecution(execution.ID)
		if err := s.store.CreateTaskExecution(ctx, execution); err != nil {
			s.forgetPendingExecution(execution.ID)
			s.log.Error("Task %s: failed to create execution record: %v", task.Name, err)
			return nil, err
		}
	}

	// Create cancellable context with timeout
	timeout := time.Duration(task.Timeout) * time.Second
	if timeout == 0 {
		timeout = 5 * time.Minute // Default timeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)

	// Activate the worker exactly once. A cancellation that arrived while the
	// claimed row was visible but no worker was registered wins here: do not
	// invoke the task executor and keep the cancelled outcome.
	if !s.activateExecution(execution.ID, cancel) {
		cancel()
		now := time.Now()
		execution.Status = storage.ExecutionStatusCancelled
		execution.Error = "execution cancelled"
		execution.EndedAt = &now
		execution.Duration = now.Sub(execution.StartedAt).Milliseconds()
		s.persistTerminalExecution(ctx, execution)
		s.log.Info("Task %s: cancelled before execution started", task.Name)
		return execution, context.Canceled
	}

	defer func() {
		cancel()
		s.executionMu.Lock()
		delete(s.runningExecutions, execution.ID)
		s.executionMu.Unlock()
	}()

	s.log.Info("Task %s: executing on server %s (trigger: %s)", task.Name, server.Name, trigger)

	// Execute the task based on type, retrying on failure if configured.
	// A console command is attempted once: a failed send may already have
	// been delivered, and repeating it is not safe.
	var output string
	var execErr error
	retries := task.RetryCount
	if task.TaskType == storage.TaskTypeCommand {
		retries = 0
	}

	var modBudget modUpdateRunBudget
	for attempt := 0; ; attempt++ {
		output, execErr = s.runTaskType(execCtx, server, task, eventType, eventData, execution.ID, &modBudget)
		// A staged-batch conflict is an admission refusal owned by another
		// lifecycle operation, not a transient planner failure; retrying the
		// same slot would only repeat it.
		if errors.Is(execErr, storage.ErrUpdateBatchConflict) {
			break
		}
		if execErr == nil || attempt >= retries || execCtx.Err() != nil || modBudget.exhausted {
			break
		}

		retryDelay := time.Duration(task.RetryDelay) * time.Second
		if retryDelay <= 0 {
			retryDelay = time.Minute
		}
		s.log.Warn("Task %s: attempt %d failed, retrying in %v: %v", task.Name, attempt+1, retryDelay, execErr)

		select {
		case <-execCtx.Done():
		case <-time.After(retryDelay):
		}
		if execCtx.Err() != nil {
			break
		}
		execution.RetryNum = attempt + 1
	}
	if execErr != nil && task.TaskType == storage.TaskTypeCommand && task.RetryCount > 0 && !errors.Is(execErr, operation.ErrDataBeingReplaced) {
		if output != "" {
			output += "\n"
		}
		output += "command was not retried because it may already have been delivered"
	}

	// Update execution record
	endTime := time.Now()
	execution.EndedAt = &endTime
	execution.Duration = endTime.Sub(execution.StartedAt).Milliseconds()
	execution.Output = output

	if execErr != nil {
		if execCtx.Err() == context.DeadlineExceeded && !errors.Is(execErr, operation.ErrDataBeingReplaced) {
			execution.Status = storage.ExecutionStatusTimeout
			execution.Error = "execution timed out"
		} else if execCtx.Err() == context.Canceled {
			execution.Status = storage.ExecutionStatusCancelled
			execution.Error = "execution cancelled"
		} else {
			execution.Status = storage.ExecutionStatusFailed
			execution.Error = execErr.Error()
		}
		s.log.Error("Task %s: failed: %v", task.Name, execErr)
	} else {
		execution.Status = storage.ExecutionStatusCompleted
		s.log.Info("Task %s: completed successfully", task.Name)
	}

	overwrittenByCancel := s.persistTerminalExecution(ctx, execution)

	// Reaction chain (MINE-142): run enabled children in step order when the
	// parent succeeded, or when it failed but allows continuation. A child
	// failure aborts the rest of the chain unless that child allowed it.
	// Each child runs through the normal path, so RequireOnline and retries
	// apply per step. If another writer cancelled the row before our terminal
	// write landed, do not start follow-up steps.
	if !overwrittenByCancel && depth < maxChainDepth && (execErr == nil || task.ContinueOnFailure) {
		stopped, chainErr := s.runChildChain(ctx, task, trigger, eventType, eventData, depth)
		s.recordChainStop(ctx, execution, stopped, chainErr)
	}

	// Update next run time if not already updated at dispatch
	if trigger != "scheduled" {
		if err := s.updateNextRun(task, nil); err != nil {
			s.log.Error("Task %s: failed to advance schedule after execution: %v", task.Name, err)
		}
	}

	return execution, execErr
}

// runChildChain executes a task's children sequentially. The returned step is
// the child where the chain stopped; later children were not started. A
// non-nil error means the child list itself could not be read.
func (s *Scheduler) runChildChain(ctx context.Context, parent *storage.ScheduledTask, trigger string, eventType v1.TriggeredEventType, eventData map[string]any, depth int) (string, error) {
	// Listed even if the caller has left, so that the record names the step.
	listCtx, listed := recordContext(ctx)
	children, err := s.store.ListChildTasks(listCtx, parent.ID)
	listed()
	if err != nil {
		s.log.Error("Task %s: failed to list child tasks: %v", parent.Name, err)
		return "", err
	}
	for _, child := range children {
		if ctx.Err() != nil {
			s.log.Info("Task %s: chain cancelled before step %s", parent.Name, child.Name)
			return child.Name, nil
		}
		if child.TimeOffsetSecs > 0 {
			s.log.Info("Task %s: waiting %ds before child step %s", parent.Name, child.TimeOffsetSecs, child.Name)
			// Cancellable wait: an uninterruptible time.Sleep meant a cancel or
			// shutdown had to sit out the full offset before the chain noticed.
			timer := time.NewTimer(time.Duration(child.TimeOffsetSecs) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				s.log.Info("Task %s: chain cancelled while waiting before step %s", parent.Name, child.Name)
				return child.Name, nil
			case <-timer.C:
			}
		}
		_, childErr := s.executeTaskAtDepth(ctx, child, trigger, eventType, eventData, depth+1, nil)
		if childErr != nil && !child.ContinueOnFailure {
			s.log.Warn("Task %s: chain aborted at step %s: %v", parent.Name, child.Name, childErr)
			return child.Name, nil
		}
	}
	return "", nil
}

func (s *Scheduler) recordChainStop(ctx context.Context, execution *storage.TaskExecution, stopped string, chainErr error) {
	if execution == nil || (chainErr == nil && stopped == "") {
		return
	}
	note := "chain stopped because the next steps could not be listed"
	if chainErr == nil {
		note = fmt.Sprintf("chain stopped at %s; remaining steps were not run", stopped)
	}
	if execution.Output != "" {
		execution.Output += "\n"
	}
	execution.Output += note
	// Chain-stop bookkeeping is not an outcome. Write only the output column so
	// a terminal status, error or end time owned by a cancellation or another
	// writer is never overwritten.
	recordCtx, recorded := recordContext(ctx)
	defer recorded()
	if updated, err := s.store.UpdateTaskExecutionOutput(recordCtx, execution.ID, execution.Output); err != nil {
		s.log.Error("Task execution %s: failed to record chain stop: %v", execution.ID, err)
	} else if !updated {
		s.log.Debug("Task execution %s: chain stop was not recorded on a missing row", execution.ID)
	}
}

// runTaskType dispatches a single execution attempt to the type-specific executor
func (s *Scheduler) runTaskType(ctx context.Context, server *storage.Server, task *storage.ScheduledTask, eventType v1.TriggeredEventType, eventData map[string]any, executionID string, modBudget *modUpdateRunBudget) (string, error) {
	switch task.TaskType {
	case storage.TaskTypeWebhook, storage.TaskTypeStart, storage.TaskTypeStop, storage.TaskTypeRestart, storage.TaskTypeBackup:
		// A webhook does not touch the server, and the others need its lifecycle
		// transition, which a restore holds.
	default:
		end, err := operation.BeginDataWork(server.ID)
		if err != nil {
			return "", err
		}
		defer end()
	}
	switch task.TaskType {
	case storage.TaskTypeCommand:
		return s.executeCommandTask(ctx, server, task)
	case storage.TaskTypeRestart:
		return s.executeRestartTask(ctx, server, task)
	case storage.TaskTypeStart:
		return s.executeStartTask(ctx, server, task)
	case storage.TaskTypeStop:
		return s.executeStopTask(ctx, server, task)
	case storage.TaskTypeBackup:
		return s.executeBackupTask(ctx, server, task)
	case storage.TaskTypeScript:
		return s.executeScriptTask(ctx, server, task)
	case storage.TaskTypeWebhook:
		return s.executeWebhookTask(ctx, server, task, eventType, eventData)
	case storage.TaskTypeModpackUpdate:
		return s.executeModpackUpdateTask(ctx, server, task)
	case storage.TaskTypeModUpdate:
		return s.executeModUpdateTask(ctx, server, task, executionID, modBudget)
	case storage.TaskTypeChunkyPregen:
		return s.executeChunkyPregen(ctx, server, task)
	default:
		return "", fmt.Errorf("unknown task type: %s", task.TaskType)
	}
}

// registerPendingExecution records a claimed execution before its worker owns
// a cancel function. It is idempotent and never clears a cancellation that
// already won the handoff.
func (s *Scheduler) registerPendingExecution(executionID string) {
	if executionID == "" {
		return
	}
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	if s.pendingExecutions == nil {
		s.pendingExecutions = make(map[string]bool)
	}
	if _, active := s.runningExecutions[executionID]; !active {
		s.pendingExecutions[executionID] = true
	}
}

// forgetPendingExecution drops handoff bookkeeping after a worker starts or a
// claim is abandoned. It does not touch an active worker.
func (s *Scheduler) forgetPendingExecution(executionID string) {
	if executionID == "" {
		return
	}
	s.executionMu.Lock()
	delete(s.pendingExecutions, executionID)
	delete(s.pendingCancellations, executionID)
	s.executionMu.Unlock()
}

// activateExecution makes a worker the owner of its execution. It returns
// false when a cancellation won the handoff, in which case the worker must not
// invoke the task executor.
func (s *Scheduler) activateExecution(executionID string, cancel context.CancelFunc) bool {
	if executionID == "" {
		return false
	}
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	delete(s.pendingExecutions, executionID)
	if s.pendingCancellations[executionID] {
		delete(s.pendingCancellations, executionID)
		return false
	}
	if s.runningExecutions == nil {
		s.runningExecutions = make(map[string]context.CancelFunc)
	}
	s.runningExecutions[executionID] = cancel
	return true
}

// CancelExecution cancels a running execution
func (s *Scheduler) CancelExecution(executionID string) error {
	s.executionMu.Lock()
	if cancel, exists := s.runningExecutions[executionID]; exists {
		s.executionMu.Unlock()
		cancel()
		return nil
	}
	if s.pendingExecutions[executionID] {
		// The worker has not activated yet. Record the intent and let it
		// observe the cancellation at the handoff instead of writing a
		// terminal state the worker could later overwrite.
		if s.pendingCancellations == nil {
			s.pendingCancellations = make(map[string]bool)
		}
		s.pendingCancellations[executionID] = true
		s.executionMu.Unlock()
		return nil
	}
	s.executionMu.Unlock()

	// If not running in active memory, check if it was left orphaned in storage
	if s.store != nil {
		ctx := context.Background()
		exec, err := s.store.GetTaskExecution(ctx, executionID)
		if err == nil && exec != nil && exec.Status == storage.ExecutionStatusRunning {
			now := time.Now()
			exec.Status = storage.ExecutionStatusCancelled
			exec.Error = "execution cancelled"
			exec.EndedAt = &now
			if exec.StartedAt.IsZero() {
				exec.Duration = 0
			} else {
				exec.Duration = now.Sub(exec.StartedAt).Milliseconds()
			}
			// The row was running when it was read, but an active worker may
			// have finished it since. Only cancel while it is still running so
			// this orphan path never overwrites someone else's outcome.
			updated, updateErr := s.store.UpdateTaskExecutionIfRunning(ctx, exec)
			if updateErr != nil {
				return fmt.Errorf("failed to cancel orphaned execution: %w", updateErr)
			}
			if !updated {
				current, getErr := s.store.GetTaskExecution(ctx, executionID)
				if s.log != nil {
					if getErr != nil || current == nil {
						s.log.Warn("Task execution %s: cancellation found no running row to update: %v", executionID, getErr)
					} else {
						s.log.Info("Task execution %s: cancellation kept the existing %s outcome", executionID, current.Status)
					}
				}
				return fmt.Errorf("execution not found or already finished")
			}
			return nil
		}
	}

	return fmt.Errorf("execution not found or already finished")
}

// newScheduledExecution builds a running execution record for a scheduled task.
func newScheduledExecution(task *storage.ScheduledTask, now time.Time) *storage.TaskExecution {
	return &storage.TaskExecution{
		ID:        uuid.New().String(),
		TaskID:    task.ID,
		ServerID:  task.ServerID,
		Status:    storage.ExecutionStatusRunning,
		StartedAt: now,
		Trigger:   "scheduled",
	}
}

// persistTerminalExecution writes an outcome only while the durable row is
// still running, retrying briefly on transient storage failures under a bounded
// context detached from caller cancellation. When another writer already moved
// the row out of running, it re-reads and syncs execution to the stored row and
// reports whether that other writer recorded a cancellation.
func (s *Scheduler) persistTerminalExecution(ctx context.Context, execution *storage.TaskExecution) bool {
	if execution == nil {
		return false
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		updated, err := s.store.UpdateTaskExecutionIfRunning(writeCtx, execution)
		if err == nil {
			if !updated {
				stored, getErr := s.store.GetTaskExecution(writeCtx, execution.ID)
				if getErr != nil || stored == nil {
					if s.log != nil {
						s.log.Debug("Task execution %s: kept an outcome written by another writer (re-read failed: %v)", execution.ID, getErr)
					}
					return false
				}
				*execution = *stored
				if s.log != nil {
					s.log.Debug("Task execution %s: kept existing %s outcome", execution.ID, stored.Status)
				}
				return stored.Status == storage.ExecutionStatusCancelled
			}
			return false
		}
		lastErr = err
		if attempt == maxAttempts-1 || writeCtx.Err() != nil {
			break
		}
		if s.log != nil {
			s.log.Warn("Task execution %s: terminal write failed (attempt %d), retrying: %v", execution.ID, attempt+1, lastErr)
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-timer.C:
		case <-writeCtx.Done():
			timer.Stop()
		}
		if writeCtx.Err() != nil {
			break
		}
	}
	if s.log != nil {
		s.log.Error("Task execution %s: failed to record outcome after retries: %v", execution.ID, lastErr)
	}
	return false
}

// failClaimedExecution records a terminal failure for a slot claim that was
// refused or could not start, so the consumed slot is never silent and no
// execution stays stuck in running until the next process start.
func (s *Scheduler) failClaimedExecution(ctx context.Context, execution *storage.TaskExecution, reason string) {
	s.persistClaimedOutcome(ctx, execution, storage.ExecutionStatusFailed, reason)
}

// persistClaimedOutcome writes a terminal outcome for a claimed execution and
// reports whether a cancellation won (either via the pending handoff or by
// another writer before the guarded update ran). The write has its own bounded
// context so caller cancellation cannot abandon the claim, and it retries
// briefly because storage may recover during the retry window. It is guarded on
// the row still running, so a late write cannot overwrite an outcome another
// writer already recorded.
func (s *Scheduler) persistClaimedOutcome(ctx context.Context, execution *storage.TaskExecution, status storage.ExecutionStatus, reason string) bool {
	if execution == nil {
		return false
	}
	s.executionMu.Lock()
	cancelled := s.pendingCancellations[execution.ID]
	delete(s.pendingCancellations, execution.ID)
	delete(s.pendingExecutions, execution.ID)
	s.executionMu.Unlock()

	now := time.Now()
	if cancelled {
		execution.Status = storage.ExecutionStatusCancelled
		execution.Error = "execution cancelled"
	} else {
		execution.Status = status
		execution.Error = reason
	}
	execution.EndedAt = &now
	if execution.StartedAt.IsZero() {
		execution.Duration = 0
	} else {
		execution.Duration = now.Sub(execution.StartedAt).Milliseconds()
	}

	overwrittenByCancel := s.persistTerminalExecution(ctx, execution)
	return cancelled || overwrittenByCancel
}

// updateNextRun calculates and updates the next run time for a task. It uses
// CalculateNextRun so dispatch and explicit recalculation honor the same
// per-task timezone and cannot drift apart.
func (s *Scheduler) updateNextRun(task *storage.ScheduledTask, execution *storage.TaskExecution) error {
	ctx := context.Background()
	now := s.currentTime()
	advance := func(nextRun *time.Time, persistStatus storage.TaskStatus) error {
		if task.TaskType == storage.TaskTypeModUpdate {
			return s.store.AdvanceModUpdateSchedule(ctx, task, nextRun, now, persistStatus, execution)
		}
		return s.store.UpdateTaskNextRun(ctx, task.ID, nextRun, &now)
	}
	if task.Schedule == storage.ScheduleTypeOnce || task.Schedule == storage.ScheduleTypeEvent {
		persistStatus := storage.TaskStatus("")
		if task.Schedule == storage.ScheduleTypeOnce && task.TaskType == storage.TaskTypeModUpdate {
			persistStatus = storage.TaskStatusDisabled
		}
		if err := advance(nil, persistStatus); err != nil {
			return fmt.Errorf("clear next run: %w", err)
		}
		if task.Schedule == storage.ScheduleTypeOnce {
			task.Status = storage.TaskStatusDisabled
		}
		return nil
	}
	nextRun, err := s.CalculateNextRun(task)
	if err != nil {
		return fmt.Errorf("%w: %w", errInvalidTaskSchedule, err)
	}
	if err := advance(nextRun, ""); err != nil {
		return fmt.Errorf("store next run: %w", err)
	}
	return nil
}

// revalidateModUpdateClaim re-reads a claimed policy task and refuses to
// dispatch when a concurrent edit replaced its schedule, status or config.
func (s *Scheduler) revalidateModUpdateClaim(ctx context.Context, claimed *storage.ScheduledTask) (*storage.ScheduledTask, error) {
	current, err := s.store.GetScheduledTask(ctx, claimed.ID)
	if err != nil {
		return nil, err
	}
	if current.TaskType != claimed.TaskType || current.Status != claimed.Status || current.Config != claimed.Config || !sameScheduledTaskTiming(current, claimed) {
		return nil, fmt.Errorf("%w: policy revision changed", storage.ErrModUpdateScheduleChanged)
	}
	return current, nil
}

func sameScheduledTaskTiming(a, b *storage.ScheduledTask) bool {
	if a.Schedule != b.Schedule || a.CronExpr != b.CronExpr || a.Timezone != b.Timezone || a.IntervalSecs != b.IntervalSecs {
		return false
	}
	if a.RunAt == nil || b.RunAt == nil {
		return a.RunAt == nil && b.RunAt == nil
	}
	return a.RunAt.Equal(*b.RunAt)
}

// disableInvalidSchedule disables only the exact schedule state that failed
// calculation. If an operator corrected the task in the meantime, the guarded
// update matches no row and leaves the corrected schedule enabled.
func (s *Scheduler) disableInvalidSchedule(ctx context.Context, task *storage.ScheduledTask) error {
	if task.TaskType == storage.TaskTypeModUpdate {
		return s.store.DisableInvalidModUpdateSchedule(ctx, task)
	}
	return s.store.DB().WithContext(ctx).Model(&storage.ScheduledTask{}).
		Where("id = ? AND task_type = ? AND status = ? AND schedule = ?", task.ID, task.TaskType, task.Status, task.Schedule).
		Where("COALESCE(cron_expr, '') = ? AND COALESCE(timezone, '') = ?", task.CronExpr, task.Timezone).
		Where("COALESCE(interval_secs, 0) = ? AND run_at IS ?", task.IntervalSecs, task.RunAt).
		Where("next_run IS ?", task.NextRun).
		Update("status", storage.TaskStatusDisabled).Error
}

// Task type executors

// CommandTaskConfig represents configuration for command tasks
type CommandTaskConfig struct {
	Command string `json:"command"`
}

func (s *Scheduler) executeCommandTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask) (string, error) {
	var config CommandTaskConfig
	if task.Config != "" {
		if err := json.Unmarshal([]byte(task.Config), &config); err != nil {
			return "", fmt.Errorf("invalid command config: %w", err)
		}
	}

	if config.Command == "" {
		return "", fmt.Errorf("no command specified")
	}

	if server.ContainerID == "" {
		return "", fmt.Errorf("server has no container")
	}

	// A scheduled console command is unattended. If it is the command that
	// turns world saves back on, it must take the same guard the two console
	// entry points take, or a schedule can resume world writes in the middle of
	// a backup whose own resume path is deliberately unguarded (OSS-358).
	var guard *command.SaveCommandGuard
	if s.store != nil {
		held, err := command.HoldSaveCommandGuard(ctx, s.store, server, config.Command)
		if err != nil {
			return "", err
		}
		guard = held
		defer guard.Release()
	}

	output, err := s.sender.SendCommand(ctx, server.ID, config.Command)
	return output, err
}

func (s *Scheduler) refuseActiveOperation(ctx context.Context, serverID string) error {
	if s.store == nil {
		return nil
	}
	if err := s.store.AssertNoServerOperation(ctx, serverID); err != nil {
		return fmt.Errorf("refused while another operation owns the server: %w", err)
	}
	return nil
}

func (s *Scheduler) executeRestartTask(ctx context.Context, server *storage.Server, _ *storage.ScheduledTask) (string, error) {
	return s.restartServer(ctx, server, nil)
}

// restartNotMade is what a restart returns when it left the server as it was.
const restartNotMade = "not made, because the server was stopped or started meanwhile"

// restartedUnsaved starts what a restart returns when it started the container
// and could not save the server's status.
const restartedUnsaved = "server restarted, but its status could not be saved: "

// restartServer stops and starts a server. With asIsNow it asks, once the restart
// holds the server, for the row to go by and whether the restart is still to be
// made, and does nothing when it is not.
func (s *Scheduler) restartServer(ctx context.Context, server *storage.Server, asIsNow func() (*storage.Server, bool, error)) (string, error) {
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return "", err
	}
	defer transition.Release()
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return "", err
	}
	if asIsNow != nil {
		current, wanted, err := asIsNow()
		if err != nil {
			return "", err
		}
		if !wanted {
			return restartNotMade, nil
		}
		server = current
	}

	if server.ContainerID == "" {
		return "", fmt.Errorf("server has no container")
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return "", err
	}
	defer release()
	if err := s.checkNodeMemoryCapacity(ctx, server); err != nil {
		return "", err
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return "", err
	}
	if err := dockerCli.VerifySharedStorage(); err != nil {
		transition.ReleaseQuiet()
		return "", err
	}
	if handled, err := recreateForPendingStagedConfig(ctx, s.store, dockerCli, s.log, server, true, true, s.recreateModule, s.checkNodeMemoryCapacity, s.storageResolver); handled {
		if err != nil {
			return "", err
		}
		s.refreshRouteAfterLifecycle(ctx, server.ID, "restart")
		return "server restarted with staged configuration", nil
	}

	// Stop container
	found, err := dockerCli.StopContainer(ctx, server.ContainerID)
	if err != nil {
		return "", fmt.Errorf("failed to stop: %w", err)
	}
	if !found {
		server.ContainerID = ""
		server.Status = storage.StatusStopped
		// The restart owns only the identity it lost and the stopped status.
		// A whole-row save would roll back a routing claim made while Docker
		// was stopping the container (OSS-508).
		if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
			"container_id": "",
			"status":       storage.StatusStopped,
		}); err == nil {
			s.refreshRouteAfterLifecycle(ctx, server.ID, "restart")
		}
		return "container not found, marked as stopped", nil
	}

	// Wait a moment
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(2 * time.Second):
	}

	// Start container
	if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
		return "", fmt.Errorf("failed to start: %w", err)
	}

	// Update server status. The restart owns only the status it established and
	// the start time; a whole-row save would roll back a routing claim made
	// while Docker was stopping and starting the container (OSS-508).
	server.Status = storage.StatusStarting
	now := time.Now()
	server.LastStarted = &now
	started := map[string]interface{}{
		"status":       storage.StatusStarting,
		"last_started": now,
	}
	err = s.store.UpdateServerFields(ctx, server.ID, started)
	if err != nil {
		// The caller may have left, which ends its context. The server is
		// restarted all the same, so the save is tried once more without it.
		saveCtx, saved := recordContext(ctx)
		err = s.store.UpdateServerFields(saveCtx, server.ID, started)
		saved()
	}
	if err != nil {
		// The restart is made, and is not reported as a failed one: a retry of
		// the task or the rollback of a modpack update would stop the server
		// again. The row keeps the status and start time from before.
		s.log.Error("Server %s was restarted, and its status and start time could not be saved: %v", server.Name, err)
		return restartedUnsaved + err.Error(), nil
	}
	s.refreshRouteAfterLifecycle(ctx, server.ID, "restart")
	if err := s.finishNextRestartBatch(ctx, server.ID); err != nil {
		return "", err
	}

	return "server restarted successfully", nil
}

// refreshRouteAfterLifecycle applies the stored route after a scheduled restart
// or start, which may have published a staged routing change or replaced the
// container. The task has already done its work, so a failure only warns, as it
// does after an RPC restart. The reconciler applies the route again when it sees
// the status, container or address change, and retries its own update if the
// proxy refuses it. Boot start and deep-sleep wake do not come through here;
// cmd/carbon-panel updates their routes, and boot start does so only for a
// server that still has a hostname. A restart or stop that finds the container
// gone comes through here as well, because nothing makes the reconciler act on
// a stopped server without a container; a failure there has no second attempt.
func (s *Scheduler) refreshRouteAfterLifecycle(ctx context.Context, serverID, operation string) {
	s.mu.RLock()
	refresh := s.refreshRoute
	s.mu.RUnlock()
	if refresh == nil {
		return
	}
	if err := refresh(ctx, serverID); err != nil && s.log != nil {
		s.log.Warn("Failed to update proxy route after scheduled %s for server %s: %v", operation, serverID, err)
	}
}

func (s *Scheduler) executeStartTask(ctx context.Context, server *storage.Server, _ *storage.ScheduledTask) (string, error) {
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return "", err
	}
	defer transition.Release()
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return "", err
	}

	if server.ContainerID == "" {
		return "", fmt.Errorf("server has no container")
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return "", err
	}
	defer release()
	if err := s.checkNodeMemoryCapacity(ctx, server); err != nil {
		return "", err
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return "", err
	}
	if handled, err := recreateForPendingStagedConfig(ctx, s.store, dockerCli, s.log, server, true, true, s.recreateModule, s.checkNodeMemoryCapacity, s.storageResolver); handled {
		if err != nil {
			return "", err
		}
		s.refreshRouteAfterLifecycle(ctx, server.ID, "start")
		return "server started with staged configuration", nil
	}

	if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
		return "", fmt.Errorf("failed to start: %w", err)
	}

	// The start owns only the status it established and the start time; a
	// whole-row save would roll back a routing claim made while Docker was
	// starting the container (OSS-508).
	server.Status = storage.StatusStarting
	now := time.Now()
	server.LastStarted = &now
	if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
		"status":       storage.StatusStarting,
		"last_started": now,
	}); err != nil {
		return "", fmt.Errorf("server started but status could not be saved: %w", err)
	}
	s.refreshRouteAfterLifecycle(ctx, server.ID, "start")
	if err := s.finishNextRestartBatch(ctx, server.ID); err != nil {
		return "", err
	}

	return "server started successfully", nil
}

// StartServerForBoot applies pending restart-only configuration before the
// startup auto-start path can mark a server as successfully started. Existing
// running containers are left alone; only stopped containers are started.
func (s *Scheduler) StartServerForBoot(ctx context.Context, server *storage.Server) error {
	if server == nil || server.ID == "" {
		return fmt.Errorf("server ID is required")
	}
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return err
	}
	defer transition.Release()
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return err
	}
	if server.ContainerID == "" {
		return fmt.Errorf("server has no container")
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkNodeMemoryCapacity(ctx, server); err != nil {
		return err
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return err
	}
	if handled, err := recreateForPendingStagedConfig(ctx, s.store, dockerCli, s.log, server, true, true, s.recreateModule, s.checkNodeMemoryCapacity, s.storageResolver); handled {
		return err
	}

	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil {
		return fmt.Errorf("failed to inspect server container: %w", err)
	}
	startedContainer := false
	if status == storage.StatusPaused {
		if err := dockerCli.UnpauseContainer(ctx, server.ContainerID); err != nil {
			return fmt.Errorf("failed to unpause server container: %w", err)
		}
		status = storage.StatusStarting
	} else if status != storage.StatusRunning && status != storage.StatusUnhealthy {
		if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
			server.Status = storage.StatusError
			_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
			return fmt.Errorf("failed to start server container: %w", err)
		}
		status = storage.StatusStarting
		now := time.Now()
		server.LastStarted = &now
		startedContainer = true
	}
	// Boot start owns only the status it established and, when it started the
	// container, the start time. A whole-row save would roll back a routing
	// claim made while Docker was starting or unpausing the container
	// (OSS-508). An already running or unhealthy container changes nothing, so
	// skip the write entirely.
	fields := map[string]interface{}{}
	if status != server.Status {
		fields["status"] = status
	}
	if startedContainer && server.LastStarted != nil {
		fields["last_started"] = *server.LastStarted
	}
	if len(fields) > 0 {
		if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
			return fmt.Errorf("container started but server state could not be saved: %w", err)
		}
	}
	server.Status = status
	if err := s.finishNextRestartBatch(ctx, server.ID); err != nil {
		return err
	}
	return nil
}

func (s *Scheduler) finishNextRestartBatch(ctx context.Context, serverID string) error {
	if s == nil || s.store == nil {
		return nil
	}
	return staging.FinishNextRestartBatch(ctx, s.store, serverID, s.storageResolver)
}

// acquireNodeAdmission claims the shared per-node gate before a scheduler start
// capacity check. The caller defers the release at function scope so the gate
// covers container mutation and status persistence. Cancellation and refusal
// are plain errors here; RPC callers map their own transport codes.
func (s *Scheduler) acquireNodeAdmission(ctx context.Context, server *storage.Server) (func(), error) {
	s.mu.RLock()
	admission := s.admission
	s.mu.RUnlock()
	release, err := admission.Acquire(ctx, server.NodeID)
	if err != nil {
		return nil, fmt.Errorf("node %s start admission: %w", server.NodeID, err)
	}
	return release, nil
}

// checkNodeMemoryCapacity protects scheduler-owned starts and restarts (including
// boot and deep-sleep wake) with the same persisted reservation and host limits as RPC
// lifecycle operations.
func (s *Scheduler) checkNodeMemoryCapacity(ctx context.Context, server *storage.Server) error {
	if server == nil {
		return fmt.Errorf("server is nil")
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return err
	}
	if dockerCli == nil {
		return fmt.Errorf("cannot verify node memory capacity without a store and Docker client")
	}
	return serverruntime.CheckStartCapacity(ctx, s.store, server, func(ctx context.Context, _ string) (int64, error) {
		return dockerCli.HostMemoryMB(ctx)
	})
}

type stagedLifecycleDocker interface {
	RecreateContainer(ctx context.Context, oldContainerID string, server *storage.Server, serverConfig *storage.ServerConfig) (*docker.RecreateContainerResult, error)
	StartContainer(ctx context.Context, containerID string) error
	ResolveContainer(ctx context.Context, serverID string) (*container.Summary, error)
}

// recreateForPendingStagedConfig ensures scheduled lifecycle operations cannot
// start an old container and advance LastStarted past an applied on-restart
// change. A replacement ID is persisted even when Docker reports a partial
// recreate failure, allowing the next attempt to recover from the right object.
func recreateForPendingStagedConfig(ctx context.Context, store *storage.Store, dockerClient stagedLifecycleDocker, log *logger.Logger, server *storage.Server, startReplacement, markStarted bool, recreateModule func(context.Context, string) error, checkCapacity func(context.Context, *storage.Server) error, resolvers ...*nodestorage.Resolver) (bool, error) {
	return prepareStagedLifecycle(ctx, store, dockerClient, log, server, startReplacement, markStarted, recreateModule, checkCapacity, nil, resolvers...)
}

func prepareStagedLifecycle(ctx context.Context, store *storage.Store, dockerClient stagedLifecycleDocker, log *logger.Logger, server *storage.Server, startReplacement, markStarted bool, recreateModule func(context.Context, string) error, checkCapacity func(context.Context, *storage.Server) error, transfer func(*staging.RestartPublication), resolvers ...*nodestorage.Resolver) (handled bool, retErr error) {
	var resolver *nodestorage.Resolver
	if len(resolvers) > 0 {
		resolver = resolvers[0]
	}
	publication := &staging.RestartPublication{}
	// Scheduled restart/deep-sleep has no user identity. The commit runs this
	// read-only check on the exact batch content it is about to publish, before
	// live files or module rows change, so a denial never depends on the undo
	// path.
	preflight := func(ctx context.Context, moduleID string) error {
		return module.CheckHostExtensionProvisioning(ctx, store, moduleID, log)
	}
	recreate := recreateModule
	if recreate != nil {
		recreate = func(ctx context.Context, moduleID string) error {
			// Scheduled restart/deep-sleep has no user identity. A host-
			// extension module may only be recreated when its persisted
			// marker still matches the current template/profile.
			if err := module.EnforceHostExtensionProvisioning(ctx, store, moduleID, log); err != nil {
				return err
			}
			return recreateModule(ctx, moduleID)
		}
	}
	commit, err := staging.CommitNextRestartFiles(ctx, store, server, recreate, preflight, resolver)
	if err != nil {
		return true, fmt.Errorf("failed to apply staged content: %w", err)
	}
	publication.Commit = commit
	defer func() {
		if retErr == nil && handled && transfer != nil {
			transfer(publication)
			return
		}
		if retErr == nil && publication.RuntimeAccepted {
			if _, err := store.ConsumeAppliedRuntimeEngineChanges(ctx, server.ID); err != nil {
				retErr = fmt.Errorf("server restarted but the applied runtime marker could not be consumed: %w", err)
			}
		}
		if finishErr := publication.Resolve(ctx, store, retErr); finishErr != nil {
			handled = true
			retErr = errors.Join(retErr, finishErr)
		}
	}()
	needsIdentityVerification := publication.Commit.NeedsIdentityVerification()
	// A staged runtime memory value is now on the live row. Revalidate the
	// owning node before applying configs or mutating the container; a refusal
	// compensates the committed runtime/content and leaves the batch staged.
	if checkCapacity != nil && !needsIdentityVerification {
		if err := checkCapacity(ctx, server); err != nil {
			return true, err
		}
	}
	appliedRecords, err := publication.Commit.ApplyConfigs(ctx, store)
	publication.Configs = appliedRecords
	if err != nil {
		return true, fmt.Errorf("failed to apply staged server configuration: %w", err)
	}
	appliedNow := publication.Commit.AppliedConfigsThisAttempt()
	pending, err := HasPendingRestartStagedConfigRecreate(ctx, store, server.ID, server.LastStarted)
	if err != nil {
		return true, fmt.Errorf("failed to check staged configuration recovery: %w", err)
	}
	pendingRuntime, err := store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	if err != nil {
		return true, fmt.Errorf("failed to check applied runtime recovery: %w", err)
	}
	runtimeRecreate := publication.Commit.RuntimeRecreate()
	// An acknowledged publication only owes cleanup. It must not recreate the
	// container again; the caller's normal start/wake proceeds on the current
	// replacement and the deferred Resolve finishes the batch.
	if phase := publication.Commit.PublicationPhase(); phase == storage.PublicationVerified || phase == storage.PublicationCleaned {
		publication.RuntimeAccepted = true
		return false, nil
	}
	needsPublication := publication.Commit.NeedsRuntimePublication()
	if appliedNow == 0 && !pending && !pendingRuntime && !runtimeRecreate && !needsPublication && !needsIdentityVerification {
		return false, nil
	}
	if needsIdentityVerification {
		// A dispatch intent is durable but its outcome was not verified. Repair
		// the tracked identity if the canonical container differs, then accept
		// only the exact replacement identity captured at creation. Discovery of
		// any other container is identity repair, never publication evidence.
		if _, reconcileErr := serverruntime.ReconcileContainerIdentity(ctx, store, dockerClient, server); reconcileErr != nil {
			return true, errors.Join(publication.Commit.Retain(ctx), reconcileErr)
		}
		verified, verifyErr := publication.Commit.VerifyExpectedReplacement(ctx, server.ContainerID)
		if verifyErr != nil {
			return true, verifyErr
		}
		if !verified {
			return true, errors.Join(publication.Commit.Retain(ctx),
				fmt.Errorf("canonical container %q is not the recorded replacement %q; refusing to acknowledge the publication", server.ContainerID, publication.Commit.ExpectedReplacementID()))
		}
		// The runtime is verified. Let the caller's normal lifecycle operate on
		// that container; this attempt owes cleanup, not another replacement.
		publication.RuntimeAccepted = true
		return false, nil
	}

	serverConfig, err := store.GetServerConfig(ctx, server.ID)
	if err != nil {
		return true, fmt.Errorf("failed to get server configuration: %w", err)
	}
	if serverConfig == nil {
		return true, fmt.Errorf("server configuration is empty")
	}
	serverruntime.PrepareConfig(ctx, store, server, serverConfig)

	if err := publication.BeginDispatch(ctx); err != nil {
		return true, fmt.Errorf("failed to record staged publication dispatch: %w", err)
	}
	publication.RuntimeAttempted = true
	result, recreateErr := serverruntime.Recreate(ctx, store, dockerClient, server, serverConfig)
	if recreateErr != nil {
		var outcomeErr *serverruntime.RecreationError
		if errors.As(recreateErr, &outcomeErr) {
			if outcomeErr.Operation == nil {
				publication.RuntimeIdentityUnresolved = true
			}
			// A typed preflight ended before any container mutation; the old
			// container may still be running and that is not evidence about the
			// failed replacement. Record the flag before any identity write.
			publication.RuntimePreflight = outcomeErr.Preflight
		}
	}
	if result != nil && result.NewContainerID != "" && !publication.RuntimePreflight {
		if recordErr := publication.RecordReplacement(ctx, result.NewContainerID); recordErr != nil {
			return true, errors.Join(recordErr, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
		}
	}
	if recreateErr != nil {
		if publication.RuntimeIdentityUnresolved {
			// Docker already runs the applied spec. Preserve the pending marker
			// for retry/reconciliation rather than roll back only the database.
			return true, fmt.Errorf("replacement container created but ID could not be saved: %w", recreateErr)
		}
		return true, fmt.Errorf("failed to recreate server with staged configuration: %w", recreateErr)
	}
	if startReplacement && !result.WasRunning {
		if err := serverruntime.Start(ctx, store, dockerClient, server); err != nil {
			return true, fmt.Errorf("failed to start recreated server: %w", err)
		}
	}
	// A reached-and-running replacement was positively observed. A stopped
	// replacement created for a deep-sleep wake is acknowledged by the wake
	// completion once its start is observed; a caller with no completion owner
	// accepts the created replacement directly.
	publication.RuntimeAccepted = startReplacement || result.WasRunning || transfer == nil
	if err := store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
		return true, fmt.Errorf("server restarted but temporary config could not be cleared: %w", err)
	}
	if !markStarted {
		return true, nil
	}
	server.Status = storage.StatusStarting
	now := time.Now()
	server.LastStarted = &now
	if err := serverruntime.PersistStarted(ctx, store, server); err != nil {
		return true, fmt.Errorf("server restarted but status could not be saved: %w", err)
	}
	return true, nil
}

// stagedWakeCompletion is the real DeepSleep wake completion callback. A
// successful recreate already mutated the runtime, so a later start failure
// must not erase that fact or the stopped replacement can outlive a config
// rollback.
func stagedWakeCompletion(ctx context.Context, store *storage.Store, serverID string, p *staging.RestartPublication) docker.WakeCompletion {
	return func(startAttempted bool, wakeErr error) error {
		if startAttempted {
			p.RuntimeAttempted = true
		}
		if wakeErr == nil {
			// A nil wake error is a positive runtime observation: the
			// replacement contains the batch and was started (or was already
			// running). It may acknowledge the publication.
			p.RuntimeAccepted = true
			if _, err := store.ConsumeAppliedRuntimeEngineChanges(ctx, serverID); err != nil {
				consumeErr := fmt.Errorf("server woke but the applied runtime marker could not be consumed: %w", err)
				return errors.Join(consumeErr, p.Resolve(ctx, store, consumeErr))
			}
		}
		return p.Resolve(ctx, store, wakeErr)
	}
}

// persistContainerIdentity records only the resolved or created container ID of
// a deep-sleep wake, so a routing claim made in the meantime is not rolled back
// to the caller's pre-wake snapshot.
func (s *Scheduler) persistContainerIdentity(ctx context.Context, server *storage.Server) error {
	return s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"container_id": server.ContainerID})
}

// PrepareDeepSleepWake applies restart-only staged changes and replaces the
// stopped container before DeepSleepManager starts it. The manager records
// LastStarted only after Docker reports the replacement running.
func (s *Scheduler) PrepareDeepSleepWake(ctx context.Context, server *storage.Server) (docker.WakeCompletion, error) {
	if server == nil || server.ID == "" {
		return nil, fmt.Errorf("server ID is required")
	}
	if err := s.checkNodeMemoryCapacity(ctx, server); err != nil {
		return nil, err
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return nil, err
	}
	var complete docker.WakeCompletion
	handled, err := prepareStagedLifecycle(ctx, s.store, dockerCli, s.log, server, false, false, s.recreateModule, s.checkNodeMemoryCapacity, func(p *staging.RestartPublication) {
		complete = stagedWakeCompletion(ctx, s.store, server.ID, p)
	}, s.storageResolver)
	if err != nil {
		return nil, err
	}
	if !handled && dockerCli != nil {
		needsCreate := server.ContainerID == ""
		if !needsCreate {
			if _, statusErr := dockerCli.GetContainerStatus(ctx, server.ContainerID); statusErr != nil {
				needsCreate = true
			}
		}
		if needsCreate {
			if resolved, resolveErr := dockerCli.ResolveContainer(ctx, server.ID); resolveErr == nil && resolved != nil && resolved.ID != "" {
				server.ContainerID = resolved.ID
				if err := s.persistContainerIdentity(ctx, server); err != nil {
					return nil, fmt.Errorf("resolved container for deep-sleep wake but ID could not be saved: %w", err)
				}
			} else {
				serverConfig, cfgErr := s.store.GetServerConfig(ctx, server.ID)
				if cfgErr != nil || serverConfig == nil {
					return nil, fmt.Errorf("failed to get server configuration for deep-sleep wake container creation: %w", cfgErr)
				}
				containerID, createErr := dockerCli.CreateContainer(ctx, server, serverConfig)
				if createErr != nil {
					return nil, fmt.Errorf("failed to create missing container during deep-sleep wake: %w", createErr)
				}
				server.ContainerID = containerID
				if err := s.persistContainerIdentity(ctx, server); err != nil {
					return nil, fmt.Errorf("created container for deep-sleep wake but ID could not be saved: %w", err)
				}
			}
		}
	}
	return complete, nil
}

func (s *Scheduler) executeStopTask(ctx context.Context, server *storage.Server, _ *storage.ScheduledTask) (string, error) {
	if server.ContainerID == "" {
		return "", fmt.Errorf("server has no container")
	}
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return "", fmt.Errorf("stop refused while another lifecycle operation owns the server: %w", err)
	}
	defer transition.Release()
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return "", err
	}

	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return "", err
	}
	// The stop owns only the status it is about to establish. A whole-row save
	// would roll back a routing claim made while the stop was in flight
	// (OSS-508).
	if server.Status != storage.StatusStopping {
		if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
			"status": storage.StatusStopping,
		}); err != nil {
			return "", fmt.Errorf("failed to record stop: %w", err)
		}
		server.Status = storage.StatusStopping
	}
	window := docker.DefaultStopWindow
	if cfg, cfgErr := s.store.GetServerConfig(ctx, server.ID); cfgErr == nil {
		window = docker.StopWindow(cfg)
	}
	found, err := dockerCli.StopContainerWithin(ctx, server.ContainerID, window)
	if err != nil {
		return "", fmt.Errorf("failed to stop: %w", err)
	}
	// The completed stop owns only the outcome it observed: the stopped
	// status, and the identity it lost when the container was already gone.
	// A whole-row save would roll back a routing claim made while Docker was
	// stopping the container (OSS-508).
	fields := map[string]interface{}{
		"status": storage.StatusStopped,
	}
	if !found {
		server.ContainerID = ""
		fields["container_id"] = ""
	}
	server.Status = storage.StatusStopped
	if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
		return "", fmt.Errorf("server stopped but status could not be saved: %w", err)
	}
	if !found {
		s.refreshRouteAfterLifecycle(ctx, server.ID, "stop")
		return "container not found, marked as stopped", nil
	}

	return "server stopped successfully", nil
}

// ScriptTaskConfig represents configuration for script tasks
type ScriptTaskConfig struct {
	ScriptPath string   `json:"script_path"`
	Args       []string `json:"args"`
}

func (s *Scheduler) executeScriptTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask) (string, error) {
	// Script tasks execute inside the container
	var config ScriptTaskConfig
	if task.Config != "" {
		if err := json.Unmarshal([]byte(task.Config), &config); err != nil {
			return "", fmt.Errorf("invalid config: %w", err)
		}
	}

	if config.ScriptPath == "" {
		return "", fmt.Errorf("no script/executable specified")
	}

	execCmd := []string{config.ScriptPath}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return "", err
	}
	if dockerCli == nil {
		return "", fmt.Errorf("docker client unavailable for node %q", server.NodeID)
	}
	return dockerCli.Exec(ctx, server.ContainerID, append(execCmd, config.Args...))
}

func (s *Scheduler) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// CalculateNextRun calculates the next run time for a task based on its schedule
func (s *Scheduler) CalculateNextRun(task *storage.ScheduledTask) (*time.Time, error) {
	now := s.currentTime()

	switch task.Schedule {
	case storage.ScheduleTypeCron:
		if task.CronExpr == "" {
			return nil, fmt.Errorf("cron expression required")
		}
		// Timezone applies only to cron slots. An interval or one-shot task
		// must keep its absolute deadline even if a stale zone is configured.
		// An explicit TZ=/CRON_TZ= prefix is part of the expression and takes
		// precedence over the task-level timezone.
		explicitTimezone := hasExplicitCronTimezone(task.CronExpr)
		var location *time.Location
		if !explicitTimezone {
			if zone := strings.TrimSpace(task.Timezone); zone != "" {
				location = time.UTC
				if !strings.EqualFold(zone, "UTC") {
					loaded, err := time.LoadLocation(zone)
					if err != nil {
						return nil, fmt.Errorf("unknown timezone %q: %w; use an IANA zone name and ensure the runtime image includes tzdata", task.Timezone, err)
					}
					location = loaded
				}
			}
		}
		schedule, err := s.cronParser.Parse(task.CronExpr)
		if err != nil {
			return nil, fmt.Errorf("invalid cron expression: %w", err)
		}
		// The shared parser builds a spec schedule in the host zone. Rebind its
		// location so five-field slots are interpreted in the operator's zone.
		if location != nil {
			if spec, ok := schedule.(*cron.SpecSchedule); ok {
				zoneSpec := *spec
				zoneSpec.Location = location
				schedule = &zoneSpec
			}
		}
		next := schedule.Next(now)
		if next.IsZero() {
			// A parseable but impossible expression (for example 31 February)
			// has no future occurrence. Storing the zero value would make the
			// task look overdue forever, so treat it as a calculation failure.
			return nil, fmt.Errorf("cron expression has no future occurrence")
		}
		return &next, nil

	case storage.ScheduleTypeInterval:
		if task.IntervalSecs <= 0 {
			return nil, fmt.Errorf("interval must be positive")
		}
		next := now.Add(time.Duration(task.IntervalSecs) * time.Second)
		return &next, nil

	case storage.ScheduleTypeOnce:
		if task.RunAt == nil {
			return nil, fmt.Errorf("run_at time required for once schedule")
		}
		if task.RunAt.Before(now) {
			return nil, nil // Already passed
		}
		return task.RunAt, nil

	case storage.ScheduleTypeEvent:
		// No scheduled time; execution is triggered via OnEvent.
		return nil, nil

	default:
		return nil, fmt.Errorf("unknown schedule type: %s", task.Schedule)
	}
}

func hasExplicitCronTimezone(expr string) bool {
	trimmed := strings.TrimSpace(expr)
	return strings.HasPrefix(trimmed, "TZ=") || strings.HasPrefix(trimmed, "CRON_TZ=")
}

// ValidateCronExpr validates a cron expression
func (s *Scheduler) ValidateCronExpr(expr string) error {
	_, err := s.cronParser.Parse(expr)
	return err
}

func (s *Scheduler) executeWebhookTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask, eventType v1.TriggeredEventType, eventData map[string]any) (string, error) {
	var cfg webhook.Config
	if task.Config != "" {
		if err := json.Unmarshal([]byte(task.Config), &cfg); err != nil {
			return "", fmt.Errorf("invalid webhook config: %w", err)
		}
	}
	if cfg.URL == "" {
		return "", fmt.Errorf("webhook URL is required")
	}

	// Determine which event drove this run. Event-triggered runs pass the
	// firing event directly - otherwise fall back to the first subscribed event or "manual"
	var event string
	switch {
	case eventType != v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_UNSPECIFIED:
		event = webhookEventName(eventType)
	case len(task.EventTriggers) > 0:
		event = webhookEventName(task.EventTriggers[0])
	default:
		event = "manual"
	}

	// Pull live count from metrics so payloads report players accurately
	if s.metrics != nil {
		if m := s.metrics.GetMetrics(server.ID); m != nil {
			server.PlayersOnline = m.PlayersOnline
		}
	}

	payload := webhook.BuildPayload(event, server, eventData)

	result := webhook.Deliver(ctx, cfg, payload)
	output := fmt.Sprintf("HTTP %d in %dms (attempt %d)", result.ResponseCode, result.DurationMs, result.Attempts)
	if result.ResponseBody != "" {
		output += "\n" + result.ResponseBody
	}
	if result.Success {
		return output, nil
	}
	return output, fmt.Errorf("%s", result.ErrorMessage)
}

// Maps a server event type to the lowercase event name used in webhook payloads
func webhookEventName(t v1.TriggeredEventType) string {
	switch t {
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START:
		return "server_start"
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_STOP:
		return "server_stop"
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART:
		return "server_restart"
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_HEALTHY:
		return "server_healthy"
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_JOIN:
		return "player_join"
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_LEAVE:
		return "player_leave"
	default:
		return "manual"
	}
}

// ValidateModUpdateConfigJSON rejects a malformed policy before it is stored,
// so a misconfigured schedule fails at create/update time rather than hours
// later when the schedule first fires.
func ValidateModUpdateConfigJSON(raw string) error {
	_, err := ParseModUpdateConfigJSON(raw)
	return err
}

// ParseModUpdateConfigJSON returns the validated policy used to create a task.
// An empty string represents an unset (disabled) policy, matching execution.
// Null and non-object JSON values are rejected.
func ParseModUpdateConfigJSON(raw string) (storage.ModUpdateTaskConfig, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return storage.ModUpdateTaskConfig{}, nil
	}
	if trimmed[0] != '{' {
		return storage.ModUpdateTaskConfig{}, errors.New("invalid mod update policy: expected JSON object")
	}
	var cfg storage.ModUpdateTaskConfig
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		return cfg, fmt.Errorf("invalid mod update policy: %w", err)
	}
	return cfg, ValidateModUpdateConfig(cfg)
}

// ValidateModUpdateConfig checks a decoded policy at the execution boundary.
func ValidateModUpdateConfig(cfg storage.ModUpdateTaskConfig) error {
	if cfg.MaxUpdatesPerRun < 0 || cfg.MaxUpdatesPerRun > maxAutomaticModUpdatesPerRun {
		return fmt.Errorf("max_updates_per_run must be between 0 and %d", maxAutomaticModUpdatesPerRun)
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Window)) {
	case "", "next_restart":
	case "idle":
		if cfg.IdleMinutes <= 0 || cfg.IdleMinutes > 10080 {
			return errors.New("idle_minutes must be between 1 and 10080 for the idle window")
		}
	default:
		return fmt.Errorf("unknown apply window %q", cfg.Window)
	}
	return nil
}

// executeModUpdateTask runs an opt-in mod update policy through the shared
// planner. It never publishes bytes itself: the existing journaled batch apply
// remains the only path that writes the live mods directory.
func (s *Scheduler) executeModUpdateTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask, executionID string, budget *modUpdateRunBudget) (string, error) {
	if budget == nil {
		budget = &modUpdateRunBudget{}
	}
	cfg, err := ParseModUpdateConfigJSON(task.Config)
	if err != nil {
		return "", err
	}
	if !cfg.Enabled {
		return "mod update policy is disabled; nothing staged", nil
	}
	if cfg.SkipWhenRunning && server.Status == storage.StatusRunning {
		report := ModUpdateStageReport{
			Skipped: 1,
			Reasons: []string{"server is running; mod update policy skipped by running-server policy"},
		}
		s.auditModUpdateRun(server.ID, task.ID, executionID, report, nil)
		return report.Reasons[0], nil
	}
	if s.modUpdatePlanner == nil {
		return "", errors.New("mod update planner is not installed")
	}
	limit := cfg.MaxUpdatesPerRun
	if limit == 0 {
		limit = DefaultModUpdatesPerRun
	}
	cfg.MaxUpdatesPerRun = limit - budget.staged
	report, err := s.modUpdatePlanner.StageAvailableUpdates(ctx, server.ID, cfg)
	budget.staged += report.Staged
	budget.exhausted = budget.staged >= limit
	s.auditModUpdateRun(server.ID, task.ID, executionID, report, err)
	output := fmt.Sprintf("staged %d compatible update(s); %d refused and left untouched", budget.staged, report.Refused)
	if len(report.Reasons) > 0 {
		shown := report.Reasons
		if len(shown) > 3 {
			shown = shown[:3]
		}
		output += "; reasons: " + strings.Join(shown, " | ")
	}
	return output, err
}

// auditModUpdateRun records a scheduled mod-update staging attempt with an
// intentionally empty actor so system-triggered runs are never attributed to
// the operator who last edited the policy.
func (s *Scheduler) auditModUpdateRun(serverID, taskID, executionID string, report ModUpdateStageReport, err error) {
	if s.store == nil || s.store.DB() == nil {
		return
	}
	props := map[string]any{
		"operation":    "scheduled_stage_updates",
		"task_id":      taskID,
		"execution_id": executionID,
		"staged":       report.Staged,
		"skipped":      report.Skipped,
		"refused":      report.Refused,
	}
	if report.BatchID != "" {
		props["batch_id"] = report.BatchID
	}
	if err != nil {
		props["error"] = err.Error()
	}
	raw, marshalErr := json.Marshal(props)
	if marshalErr != nil {
		return
	}
	if auditErr := activity.Log(s.store.DB(), activity.Entry{
		Event:      activity.EventModUpdate,
		SubjectTyp: "server",
		SubjectID:  serverID,
		ServerID:   serverID,
		Properties: string(raw),
	}); auditErr != nil && s.log != nil {
		s.log.Error("Audit log failed for scheduled mod update task %s: %v", taskID, auditErr)
	}
}

// ModpackUpdateTaskConfig matches the configuration for periodic modpack updates
type ModpackUpdateTaskConfig struct {
	GitURL                   string `json:"git_url"`
	Branch                   string `json:"branch"`
	TargetSubfolder          string `json:"target_subfolder"`
	RestartImmediately       bool   `json:"restart_immediately"`
	GracefulRestart          bool   `json:"graceful_restart"`
	GracefulCountdownSeconds int    `json:"graceful_countdown_seconds"`
	MaintenanceWindowCron    string `json:"maintenance_window_cron"`
	StageConfigUpdates       bool   `json:"stage_config_updates"`
	StageIntoBatch           bool   `json:"stage_into_batch"`
	PreUpdateSnapshot        bool   `json:"pre_update_snapshot"`      // Create volume snapshot before applying updates (MINE-23)
	AutoRollbackOnFailure    bool   `json:"auto_rollback_on_failure"` // Automatically rollback snapshot if restart/update fails
	BootGateTimeoutSecs      int    `json:"boot_gate_timeout_secs"`   // SLP boot verification after restart; 0 disables (MINE-145)
	AuthToken                string `json:"auth_token"`
}

// executeModpackUpdateTask handles cloning or fetching updates from Git/source, syncing into the server directory, and restarting if updates are applied
func (s *Scheduler) executeModpackUpdateTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask) (string, error) {
	var cfg ModpackUpdateTaskConfig
	if task.Config != "" {
		if err := json.Unmarshal([]byte(task.Config), &cfg); err != nil {
			return "", fmt.Errorf("invalid modpack update config: %w", err)
		}
	}

	if cfg.GitURL == "" {
		return "", fmt.Errorf("git_url is required for modpack update task")
	}

	branch := cfg.Branch
	if branch == "" {
		branch = "main"
	}

	// Re-validate defensively at execution time, not only at task
	// create/update time: a task row written before this fix, or by any other
	// writer, must not be able to smuggle a hostile branch or URL into exec.
	if err := validateGitBranch(branch); err != nil {
		return "", err
	}
	if err := validateGitURL(cfg.GitURL); err != nil {
		return "", err
	}

	// The clone cache and the synced world live on the node's storage. A remote
	// node with no reachable mount is refused before a controller directory is
	// created or copied into.
	worldRoot, err := s.serverWorldRoot(ctx, server)
	if err != nil {
		return "", err
	}

	cacheDir := filepath.Join(worldRoot, ".carbon-panel_modpack_git")
	// A run whose target_subfolder is wrong ends before it makes or moves the
	// clone. One that went on left the clone at a commit that it did not
	// deliver, and the next run found nothing new.
	_, srcErr := resolveModpackSourceDir(cacheDir, cfg.TargetSubfolder)
	gitURL := cfg.GitURL
	if cfg.AuthToken != "" && strings.HasPrefix(gitURL, "https://") {
		// Embed auth token into clone URL
		gitURL = strings.Replace(gitURL, "https://", fmt.Sprintf("https://oauth2:%s@", cfg.AuthToken), 1)
	}

	// Every modpack task of the server uses this clone. No other run of them uses it
	// from before this run looks for the clone until its files are staged or copied.
	// Only a rollback after a restart, see below, can still take the clone away.
	endTurn, err := s.takeModpackCloneTurn(ctx, cacheDir)
	if err != nil {
		return "This attempt fetched, staged and copied nothing: it ended before its turn on the server's modpack clone", err
	}
	defer endTurn()

	var hasUpdates bool
	var updateSummary string
	var currentHash string
	var remoteHash string
	var changedFiles []string
	var copyOwed bool

	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); os.IsNotExist(err) {
		if srcErr != nil {
			return "", srcErr
		}
		// Initial clone
		_ = os.MkdirAll(cacheDir, 0755)
		s.log.Info("ModpackTask %s: Performing initial clone from %s (branch: %s)", task.Name, cfg.GitURL, branch)
		if out, err := cloneFn(ctx, gitURL, branch, cacheDir); err != nil {
			return string(out), fmt.Errorf("initial git clone failed: %w: %s", err, string(out))
		}
		cmdHead := exec.CommandContext(ctx, "git", "-C", cacheDir, "rev-parse", "HEAD")
		if headOut, err := cmdHead.Output(); err == nil {
			remoteHash = strings.TrimSpace(string(headOut))
		}
		hasUpdates = true
		updateSummary = fmt.Sprintf("Initial modpack clone successful from %s on branch %s", cfg.GitURL, branch)
	} else {
		// Fetch and check if updates are available
		if out, err := fetchFn(ctx, cacheDir, branch); err != nil {
			return string(out), fmt.Errorf("git fetch failed: %w: %s", err, string(out))
		}

		cmdHead := exec.CommandContext(ctx, "git", "-C", cacheDir, "rev-parse", "HEAD")
		headOut, _ := cmdHead.Output()
		currentHash = strings.TrimSpace(string(headOut))
		legacyCommit, err := s.keepLegacyModpackCommit(ctx, cacheDir, currentHash)
		if err != nil {
			return "", err
		}
		if legacyCommit != "" {
			if err := s.countLegacyModpackCommit(ctx, cacheDir, server.ID, legacyCommit); err != nil {
				if cfg.StageIntoBatch {
					return "", err
				}
				// A sync does not read the records, and the next run tries again.
				s.log.Warn("ModpackTask %s: %v", task.Name, err)
			}
		}

		// For an annotated tag FETCH_HEAD names the tag object, and the clone is at
		// the commit that the tag points to. The two are compared as commits.
		cmdRemote := exec.CommandContext(ctx, "git", "-C", cacheDir, "rev-parse", "FETCH_HEAD^{commit}")
		remoteOut, _ := cmdRemote.Output()
		remoteHash = strings.TrimSpace(string(remoteOut))

		if currentHash == remoteHash && currentHash != "" {
			delivered := currentHash
			if cfg.StageIntoBatch {
				var err error
				if delivered, err = deliveredModpackCommit(ctx, cacheDir, task.ID); err != nil {
					return "", err
				}
			} else if refused, readErr := refusedModpackCommit(cacheDir, task.ID); readErr != nil || refused == currentHash {
				// A run of this task moved the clone here and its copy did not happen,
				// or the record cannot be read and may say so. Neither counts when a
				// copy of the commit was recorded since.
				var err error
				if delivered, err = deliveredModpackCommit(ctx, cacheDir, task.ID); err != nil {
					return "", err
				}
				if readErr != nil && delivered != currentHash {
					return "", readErr
				}
				copyOwed = true
			}
			if delivered == currentHash {
				restart, err := s.makeOwedModpackRestart(ctx, server, task, cfg)
				return fmt.Sprintf("Modpack is up to date at commit %s (no updates)%s", currentHash[:min(8, len(currentHash))], restart), err
			}
		}

		if srcErr != nil {
			return "", srcErr
		}

		// Inspect changed files between current commit and new FETCH_HEAD
		if currentHash != "" && remoteHash != "" {
			cmdDiff := exec.CommandContext(ctx, "git", "-C", cacheDir, "diff", "--name-only", currentHash, remoteHash)
			if diffOut, err := cmdDiff.Output(); err == nil {
				for _, f := range strings.Split(string(diffOut), "\n") {
					f = strings.TrimSpace(f)
					if f != "" {
						changedFiles = append(changedFiles, f)
					}
				}
			}
		}

		// Pull latest changes
		cmdReset := exec.CommandContext(ctx, "git", "-C", cacheDir, "reset", "--hard", "FETCH_HEAD")
		if out, err := cmdReset.CombinedOutput(); err != nil {
			return string(out), fmt.Errorf("git reset to FETCH_HEAD failed: %w: %s", err, string(out))
		}

		hasUpdates = true
		updateSummary = fmt.Sprintf("Updated modpack from commit %s to %s",
			currentHash[:min(8, len(currentHash))],
			remoteHash[:min(8, len(remoteHash))])
		if currentHash == remoteHash {
			updateSummary = fmt.Sprintf("Modpack commit %s was fetched earlier, with no record that this task staged it", remoteHash[:min(8, len(remoteHash))])
		}
		if copyOwed {
			updateSummary = fmt.Sprintf("Modpack commit %s was fetched earlier, and its copy did not happen", remoteHash[:min(8, len(remoteHash))])
		}
	}

	if hasUpdates {
		if cfg.StageIntoBatch {
			srcDir, err := resolveModpackSourceDir(cacheDir, cfg.TargetSubfolder)
			if err != nil {
				return updateSummary, err
			}
			label := "modpack"
			if remoteHash != "" {
				label = "modpack " + remoteHash[:min(8, len(remoteHash))]
			}
			// This takes the lock that recording the delivery needs. Failing here
			// stops a clone that cannot be written from staging on every run.
			if err := forgetDeliveredModpack(ctx, cacheDir, task.ID); err != nil {
				return updateSummary, err
			}
			if _, err := staging.StageModpackTree(ctx, s.store, server, srcDir, label, s.storageResolver); err != nil {
				return updateSummary, fmt.Errorf("stage modpack into batch: %w", err)
			}
			if err := recordDeliveredModpack(ctx, cacheDir, task.ID, remoteHash); err != nil {
				s.log.Warn("ModpackTask %s: the next run will stage this commit again: %v", task.Name, err)
			}
			// The commit of an earlier copy that did not happen is in the batch now.
			if err := clearRefusedModpack(cacheDir, task.ID); err != nil {
				s.log.Warn("ModpackTask %s: %v", task.Name, err)
			}
			return updateSummary + "; staged into the open batch", nil
		}

		// The record of a copy that did not happen ends before the next copy starts,
		// and a copy that fails writes it again. One that stayed would have every
		// later run copy the commit again, so a copy that it asks for is not made.
		if err := clearRefusedModpack(cacheDir, task.ID); err != nil {
			if copyOwed {
				return updateSummary, err
			}
			s.log.Warn("ModpackTask %s: %v", task.Name, err)
		}

		var createdSnapshot *storage.ServerSnapshot

		// One-click pre-update volume snapshotting (MINE-23)
		if s.snapshotEngine != nil {
			snap, snapErr := s.snapshotEngine.CreatePreUpdateSnapshot(ctx, server, fmt.Sprintf("pre-update: %s", updateSummary))
			if snapErr != nil {
				s.log.Warn("ModpackTask %s: Failed to create pre-update volume snapshot: %v", task.Name, snapErr)
			} else {
				createdSnapshot = snap
				s.log.Info("ModpackTask %s: Created pre-update snapshot %s (%s)", task.Name, snap.ID, snap.Name)
			}
		}

		// Stage configuration updates if requested. The run that fetched the commit
		// wrote the manifest, and this one has no commit before it to compare with.
		if cfg.StageConfigUpdates && !copyOwed {
			stagedDir := filepath.Join(worldRoot, ".carbon-panel_modpack_staged")
			_ = os.MkdirAll(stagedDir, 0755)
			manifest := map[string]any{
				"from_commit":   currentHash,
				"to_commit":     remoteHash,
				"changed_files": changedFiles,
				"staged_at":     time.Now().Format(time.RFC3339),
				"status":        "staged",
			}
			if manifestData, err := json.MarshalIndent(manifest, "", "  "); err == nil {
				_ = os.WriteFile(filepath.Join(stagedDir, "staged_manifest.json"), manifestData, 0644)
			}
			s.log.Info("ModpackTask %s: Staged %d changed config/pack files in %s", task.Name, len(changedFiles), stagedDir)
		}

		// Source directory to copy from, confined to the clone cache so a
		// subfolder like "../../etc" cannot make the sync below read host
		// files into the server directory or overwrite server data.
		srcDir, err := resolveModpackSourceDir(cacheDir, cfg.TargetSubfolder)
		if err != nil {
			return updateSummary, err
		}

		// A sync that fails may have replaced part of the live pack, so the
		// earlier record no longer holds.
		if err := forgetDeliveredModpack(ctx, cacheDir, task.ID); err != nil {
			s.log.Warn("ModpackTask %s: %v", task.Name, err)
		}

		// Sync files into the world on the node's storage (excluding internal
		// directories). The copy holds the lifecycle transition and releases it
		// before a restart, which claims that transition itself.
		out, copied, syncErr := s.syncModpackFiles(ctx, server, srcDir, worldRoot)
		if syncErr != nil {
			if cfg.AutoRollbackOnFailure && createdSnapshot != nil && s.snapshotEngine != nil {
				syncErr = s.rollBackModpackUpdate(ctx, server, task, createdSnapshot.ID, syncErr)
			}
			// The clone is at the commit that was not copied, which the next run
			// would take for up to date. After a rollback there is no clone.
			if err := writeRefusedModpack(cacheDir, task.ID, remoteHash); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.log.Warn("ModpackTask %s: the commit that was not copied may read as up to date: %v", task.Name, err)
			}
			// The error is in the output as well, here and below, because the record of a
			// run that timed out or was cancelled says only that in place of its error.
			return strings.TrimPrefix(fmt.Sprintf("%s\n%v", out, syncErr), "\n"), syncErr
		}
		// A run that stages reads this, after the task is switched to that, and a
		// run that finds an old record of a copy that did not happen.
		if err := recordDeliveredModpack(ctx, cacheDir, task.ID, remoteHash); err != nil {
			s.log.Warn("ModpackTask %s: this commit will be staged again if the task is switched to staging: %v", task.Name, err)
		}
		// A restart does not use the clone, and its countdown can be long. A rollback
		// after it still replaces the data folder, clone included, outside any turn.
		// A run of another task that owes a restart leaves it to this run from here on.
		s.copyRestarts.Store(task.ID, server.ID)
		defer s.copyRestarts.Delete(task.ID)
		endTurn()

		// Check if maintenance window or immediate restart is triggered
		shouldRestartNow := cfg.RestartImmediately
		if !shouldRestartNow && cfg.MaintenanceWindowCron != "" {
			if s.isWithinMaintenanceWindow(cfg.MaintenanceWindowCron, time.Now()) {
				s.log.Info("ModpackTask %s: Current time is within maintenance window (%s), proceeding with restart",
					task.Name, cfg.MaintenanceWindowCron)
				shouldRestartNow = true
			} else {
				s.log.Info("ModpackTask %s: Outside maintenance window (%s), restart deferred",
					task.Name, cfg.MaintenanceWindowCron)
			}
		}

		if shouldRestartNow {
			countdown := cfg.GracefulCountdownSeconds
			if countdown <= 0 && cfg.GracefulRestart {
				countdown = 10
			}
			// The run read the server's row when it began. The server can be stopped
			// while the run fetches, copies and warns the players, so the restart
			// goes by the row as it is once it holds the server. A row that cannot be
			// read then leaves it with the row from the beginning, as before.
			asIsNow := func() (*storage.Server, bool, error) {
				now, err := s.store.GetServer(ctx, server.ID)
				if err != nil {
					s.log.Warn("ModpackTask %s: the restart goes by the server as it was when the run began, because its row cannot be read now: %v", task.Name, err)
					return server, true, nil
				}
				if stoppedSince(server, now) {
					return now, false, nil
				}
				// The boot check and a rollback after the restart go by the same row.
				*server = *now
				return server, true, nil
			}
			notMade := fmt.Sprintf("%s\nThe restart after the copy was not made, because the server was stopped meanwhile", updateSummary)

			if cfg.GracefulRestart || countdown > 0 {
				s.log.Info("ModpackTask %s: Executing graceful restart (countdown: %ds) for server %s", task.Name, countdown, server.Name)
				restartOut, err := s.executeGracefulRestart(ctx, server, countdown, asIsNow)
				if err != nil {
					if cfg.AutoRollbackOnFailure && createdSnapshot != nil && s.snapshotEngine != nil {
						s.log.Warn("ModpackTask %s: Restart failed, rolling back to pre-update snapshot %s", task.Name, createdSnapshot.ID)
						err = s.rollBackModpackUpdate(ctx, server, task, createdSnapshot.ID, err)
					}
					return fmt.Sprintf("%s\nModpack synced, but graceful restart failed: %v", updateSummary, err), err
				}
				if restartOut == restartNotMade {
					return notMade, nil
				}
				if bootErr := s.verifyBootAfterUpdate(ctx, server, task, cfg, createdSnapshot); bootErr != nil {
					return fmt.Sprintf("%s\n%s\n%v", updateSummary, restartOut, bootErr), bootErr
				}
				return fmt.Sprintf("%s\n%s", updateSummary, restartOut), nil
			}

			s.log.Info("ModpackTask %s: Restarting server %s immediately", task.Name, server.Name)
			restartOut, err := s.restartServer(ctx, server, asIsNow)
			if err != nil {
				if cfg.AutoRollbackOnFailure && createdSnapshot != nil && s.snapshotEngine != nil {
					s.log.Warn("ModpackTask %s: Restart failed, rolling back to pre-update snapshot %s", task.Name, createdSnapshot.ID)
					err = s.rollBackModpackUpdate(ctx, server, task, createdSnapshot.ID, err)
				}
				return fmt.Sprintf("%s\nModpack synced, but server restart failed: %v", updateSummary, err), err
			}
			if restartOut == restartNotMade {
				return notMade, nil
			}
			if bootErr := s.verifyBootAfterUpdate(ctx, server, task, cfg, createdSnapshot); bootErr != nil {
				return fmt.Sprintf("%s\n%s\n%v", updateSummary, restartOut, bootErr), bootErr
			}
			return fmt.Sprintf("%s\n%s", updateSummary, restartOut), nil
		} else {
			// A later run of the task makes this restart, inside its maintenance window.
			if err := s.store.SetTaskRestartOwedSince(ctx, task.ID, copied); err != nil {
				s.log.Warn("ModpackTask %s: no later run will make the restart that was put off: %v", task.Name, err)
			}
			return fmt.Sprintf("%s\nModpack synced successfully (server restart deferred to scheduled maintenance)", updateSummary), nil
		}
	}

	return "No updates found", nil
}

// makeOwedModpackRestart makes the restart that an earlier run of the task put
// off: inside the task's maintenance window, for a server that runs and has not
// started since. A server that has an enabled restart task with a run to come is
// left to that task, and so is one that a run of another modpack task is about to
// restart. The run keeps its turn on the clone, so no other modpack task of the
// server copies or makes the same restart meanwhile. It returns what to add to
// the run's output.
func (s *Scheduler) makeOwedModpackRestart(ctx context.Context, server *storage.Server, task *storage.ScheduledTask, cfg ModpackUpdateTaskConfig) (string, error) {
	if task.RestartOwedSince == nil || cfg.StageIntoBatch || cfg.RestartImmediately || cfg.MaintenanceWindowCron == "" ||
		!s.isWithinMaintenanceWindow(cfg.MaintenanceWindowCron, time.Now()) {
		return "", nil
	}
	leave := false
	s.copyRestarts.Range(func(_, serverID any) bool {
		leave = leave || serverID == server.ID
		return true
	})
	current, err := s.store.GetServer(ctx, server.ID)
	if leave || err == nil && !restartOwed(current, *task.RestartOwedSince) {
		return "", nil
	}
	var tasks []*storage.ScheduledTask
	if err == nil {
		tasks, err = s.store.ListScheduledTasks(ctx, server.ID)
	}
	if err != nil {
		s.log.Warn("ModpackTask %s: the restart that was put off is not made in this run: %v", task.Name, err)
		return "", nil
	}
	for _, other := range tasks {
		// A task that runs once stays enabled after it. One that ran before the copy
		// restarts nothing more.
		over := other.Schedule == storage.ScheduleTypeOnce && other.NextRun == nil && other.LastRun != nil && other.LastRun.Before(*task.RestartOwedSince)
		if other.TaskType == storage.TaskTypeRestart && other.Status == storage.TaskStatusEnabled && !over {
			return "", nil
		}
	}
	countdown := cfg.GracefulCountdownSeconds
	if countdown <= 0 && cfg.GracefulRestart {
		countdown = 10
	}
	if countdown > 0 {
		if err := s.warnBeforeRestart(ctx, current, countdown); err != nil {
			return "", fmt.Errorf("the restart that an earlier run put off: %w", err)
		}
	}
	out, err := s.restartServer(ctx, current, func() (*storage.Server, bool, error) {
		now, err := s.store.GetServer(ctx, current.ID)
		return now, err == nil && restartOwed(now, *task.RestartOwedSince), err
	})
	switch {
	case errors.Is(err, docker.ErrTransitionInFlight), errors.Is(err, storage.ErrServerOperationActive):
		return "\nThe restart that was put off stays owed: " + err.Error(), nil
	case err != nil:
		return "", fmt.Errorf("the restart that an earlier run put off: %w", err)
	}
	return "\nThe restart that was put off: " + out, nil
}

// stoppedSince reports whether a server that was not stopped, or had a
// container, when the row before was read is stopped, or has none, in the row
// now. A restart would start it.
func stoppedSince(before, now *storage.Server) bool {
	return before.Status != storage.StatusStopped && now.Status == storage.StatusStopped ||
		before.ContainerID != "" && now.ContainerID == ""
}

// restartOwed reports whether a server runs and has not started since the end of
// a copy whose restart was put off.
func restartOwed(server *storage.Server, since time.Time) bool {
	return server.Status == storage.StatusRunning && (server.LastStarted == nil || !server.LastStarted.After(since))
}

// serverWorldRoot is the controller-side directory for a server's files.
// Local nodes keep DataPath. A remote node uses its shared-storage mount, and
// a remote node with no reachable storage is refused.
func (s *Scheduler) serverWorldRoot(ctx context.Context, server *storage.Server) (string, error) {
	if server == nil || server.DataPath == "" {
		return "", fmt.Errorf("server has no data directory")
	}
	if nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		return server.DataPath, nil
	}
	if s.store == nil {
		return "", fmt.Errorf("store is required to resolve node storage")
	}
	node, err := s.store.GetNode(ctx, server.NodeID)
	if err != nil {
		return "", fmt.Errorf("resolve storage node %q: %w", server.NodeID, err)
	}
	return nodestorage.EnsureDataRoot(node.StorageInfo(), server.DataPath, s.storageResolver)
}

// syncModpackFiles copies a modpack tree into the world root on the node's
// storage. It holds the lifecycle transition for the copy and releases it
// before returning, so a following restart can claim that transition itself.
// It returns when the copy ended, taken while no start of the server can begin.
func (s *Scheduler) syncModpackFiles(ctx context.Context, server *storage.Server, srcDir, destRoot string) (string, time.Time, error) {
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("modpack sync refused while another lifecycle operation owns the server: %w", err)
	}
	defer transition.Release()

	if s.log != nil {
		s.log.Info("Syncing updated modpack files from %s to %s", srcDir, destRoot)
	}
	cmdRsync := exec.CommandContext(ctx, "rsync", "-avc",
		"--exclude=.git",
		"--exclude=.carbon-panel_modpack_git",
		"--exclude=.carbon-panel_modpack_staged",
		"--exclude=.carbon-panel_snapshots",
		srcDir+"/", destRoot+"/")
	if out, err := cmdRsync.CombinedOutput(); err != nil {
		cmdCp := exec.CommandContext(ctx, "cp", "-rf", srcDir+"/.", destRoot+"/")
		if cpOut, cpErr := cmdCp.CombinedOutput(); cpErr != nil {
			excludes := []string{".git", ".carbon-panel_modpack_git", ".carbon-panel_modpack_staged", ".carbon-panel_snapshots"}
			if goErr := copyDirExcluding(srcDir, destRoot, excludes); goErr != nil {
				return string(out) + "\n" + string(cpOut), time.Time{}, fmt.Errorf("failed to copy modpack files: %w", goErr)
			}
		}
	}
	return "", time.Now(), nil
}

// isWithinMaintenanceWindow checks if the given time falls within a 30-minute window of the cron schedule
func (s *Scheduler) isWithinMaintenanceWindow(cronExpr string, now time.Time) bool {
	sched, err := s.cronParser.Parse(cronExpr)
	if err != nil {
		s.log.Warn("Invalid maintenance window cron expression: %s (%v)", cronExpr, err)
		return false
	}
	prev := sched.Next(now.Add(-30 * time.Minute))
	return !prev.After(now)
}

// executeGracefulRestart notifies in-game players, saves world data, and restarts the server
func (s *Scheduler) executeGracefulRestart(ctx context.Context, server *storage.Server, countdownSeconds int, asIsNow func() (*storage.Server, bool, error)) (string, error) {
	if err := s.warnBeforeRestart(ctx, server, countdownSeconds); err != nil {
		return "", err
	}
	return s.restartServer(ctx, server, asIsNow)
}

// warnBeforeRestart counts down to a restart for the players and saves the world.
// It holds nothing, so the server can be stopped or started meanwhile.
func (s *Scheduler) warnBeforeRestart(ctx context.Context, server *storage.Server, countdownSeconds int) error {
	if countdownSeconds < 1 {
		countdownSeconds = 1
	}

	if server.Status == storage.StatusRunning && server.ContainerID != "" && s.sender != nil {
		_, _ = s.sender.SendCommand(ctx, server.ID, fmt.Sprintf("say [Auto-Update] Modpack update installed. Server restarting in %d seconds for maintenance...", countdownSeconds))

		remaining := countdownSeconds
		for remaining > 0 {
			if remaining == 10 || remaining == 5 || remaining == 3 || remaining == 1 {
				_, _ = s.sender.SendCommand(ctx, server.ID, fmt.Sprintf("say [Auto-Update] Restarting in %d seconds...", remaining))
			}
			if remaining == 5 {
				_, _ = s.sender.SendCommand(ctx, server.ID, "save-all")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(1 * time.Second):
				remaining--
			}
		}
	}
	return nil
}

// ChunkyPregenTaskConfig represents configuration for Chunky radius pre-generation tasks
type ChunkyPregenTaskConfig struct {
	World   string `json:"world,omitempty"`
	Radius  int    `json:"radius,omitempty"`
	Shape   string `json:"shape,omitempty"`
	CenterX int    `json:"center_x,omitempty"`
	CenterZ int    `json:"center_z,omitempty"`
}

// executeChunkyPregen runs an automated background Chunky radius pregeneration sequence via RCON
func (s *Scheduler) executeChunkyPregen(ctx context.Context, server *storage.Server, task *storage.ScheduledTask) (string, error) {
	if server.ContainerID == "" {
		return "", fmt.Errorf("server has no container")
	}

	var cfg ChunkyPregenTaskConfig
	if task.Config != "" {
		_ = json.Unmarshal([]byte(task.Config), &cfg)
	}

	world := cfg.World
	if world == "" {
		world = "world"
	}
	radius := cfg.Radius
	if radius <= 0 {
		radius = 2500
	}
	shape := cfg.Shape
	if shape == "" {
		shape = "circle"
	}

	commands := []string{
		fmt.Sprintf("chunky world %s", world),
		fmt.Sprintf("chunky shape %s", shape),
		fmt.Sprintf("chunky center %d %d", cfg.CenterX, cfg.CenterZ),
		fmt.Sprintf("chunky radius %d", radius),
		"chunky start",
	}

	var results []string
	for _, cmd := range commands {
		out, err := s.sender.SendCommand(ctx, server.ID, cmd)
		if err != nil {
			return strings.Join(results, "\n"), fmt.Errorf("chunky command '%s' failed: %w", cmd, err)
		}
		results = append(results, fmt.Sprintf("> %s: %s", cmd, strings.TrimSpace(out)))
	}

	return strings.Join(results, "\n"), nil
}

func copyDirExcluding(src, dst string, excludes []string) error {
	excludeMap := make(map[string]bool, len(excludes))
	for _, e := range excludes {
		excludeMap[e] = true
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) > 0 && excludeMap[parts[0]] {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		targetPath := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(targetPath, info.Mode())
		}
		return copyFileHelper(path, targetPath, info.Mode())
	})
}

func copyFileHelper(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()

	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer df.Close()

	_, err = io.Copy(df, sf)
	return err
}
