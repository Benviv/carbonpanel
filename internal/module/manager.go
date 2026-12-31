// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	"github.com/athNdev/carbon-panel/internal/command"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/containerd/errdefs"
)

// Manager handles the lifecycle of modules
type Manager struct {
	store        *storage.Store
	docker       *docker.Client
	pool         *docker.ClientPool
	sender       *command.Sender
	config       *config.Config
	proxyManager *proxy.Manager
	logger       *logger.Logger
	logStreamer  *logger.LogStreamer
	mu           sync.Mutex
	running      bool

	// hookSem bounds how many module lifecycle actions run concurrently. Hook
	// dispatch fans out one goroutine per matching hook, each of which performs
	// Docker operations (start/stop/restart). Without a cap, a burst of events
	// across many modules could launch an unbounded number of concurrent
	// Docker calls. Actions above the cap wait rather than being dropped, so
	// no configured hook is silently skipped.
	hookSem chan struct{}

	// initRuns maps a module ID to the *initRun of the last start that scheduled
	// an init command in this process. Whatever clears the pending ID drops it.
	initRuns sync.Map
}

// initRun is the init command one start owes. module is the row that start
// saved, and is not changed after the run is scheduled.
type initRun struct {
	module *storage.Module
	// overtaken is set once a later start has marked the module pending. The
	// marker is then that start's, so this run must not clear it, and a START
	// hook must not wait for this run.
	overtaken atomic.Bool
}

// maxConcurrentHookActions caps concurrent module lifecycle actions.
const maxConcurrentHookActions = 16

// NewManager creates a new module manager
func NewManager(store *storage.Store, dockerCli *docker.Client, sender *command.Sender, cfg *config.Config, proxyManager *proxy.Manager, log *logger.Logger) *Manager {
	return NewManagerWithPool(store, dockerCli, nil, sender, cfg, proxyManager, log)
}

// NewManagerWithPool creates a new module manager with a multi-node ClientPool.
// If pool is nil and dockerCli is non-nil, a single-node pool wrapping dockerCli is created.
func NewManagerWithPool(store *storage.Store, dockerCli *docker.Client, pool *docker.ClientPool, sender *command.Sender, cfg *config.Config, proxyManager *proxy.Manager, log *logger.Logger) *Manager {
	if pool == nil && dockerCli != nil {
		pool = docker.NewClientPool(store, dockerCli, log)
	}
	return &Manager{
		store:        store,
		docker:       dockerCli,
		pool:         pool,
		sender:       sender,
		config:       cfg,
		proxyManager: proxyManager,
		logger:       log,
		hookSem:      make(chan struct{}, maxConcurrentHookActions),
	}
}

// acquireHookSlot blocks until a module lifecycle action slot is free, or until
// ctx is done. Callers run this inside their fan-out goroutine so the event bus
// is never stalled.
func (m *Manager) acquireHookSlot(ctx context.Context) bool {
	if m.hookSem == nil {
		return true // manager built without the semaphore (defensive)
	}
	select {
	case m.hookSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *Manager) releaseHookSlot() {
	if m.hookSem == nil {
		return
	}
	select {
	case <-m.hookSem:
	default:
	}
}

// recordHostExtensionProvisioningDenied leaves the module out of a running
// state instead of retrying the same unapproved create. It only writes the
// status column; existing containers and volumes are never stopped, removed or
// purged by a denial.
func (m *Manager) recordHostExtensionProvisioningDenied(ctx context.Context, module *storage.Module) {
	markHostExtensionProvisioningDenied(ctx, m.store, module, m.logger)
}

// sleepCtx waits for d, returning false if ctx is cancelled first. Used instead
// of time.Sleep so a shutdown or cancellation is not blocked for the full delay.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// resolveDocker returns the Docker client for the given nodeID, preferring a
// strict node-specific client from the pool over the single default client so
// module lifecycle operations for a module assigned to a remote node are not
// silently applied to the local Docker daemon (the "dead Module.NodeID field"
// problem: module containers used to always land on the local daemon).
//
// An unresolvable remote node is an error: silently using the local daemon would
// start, stop, or delete containers on the wrong host.
func (m *Manager) resolveDocker(nodeID string) (*docker.Client, error) {
	return m.resolveDockerContext(context.Background(), nodeID)
}

func (m *Manager) resolveDockerContext(ctx context.Context, nodeID string) (*docker.Client, error) {
	return docker.NewLocator(m.pool, m.docker, m.store).For(ctx, nodeID)
}

// isLocalNode reports whether nodeID addresses the local Docker daemon for this
// manager's pool.
func (m *Manager) isLocalNode(nodeID string) bool {
	ok, err := docker.NewLocator(m.pool, m.docker, m.store).IsLocal(context.Background(), nodeID)
	return err == nil && ok
}

// SetLogStreamer sets the log streamer for module containers
func (m *Manager) SetLogStreamer(streamer *logger.LogStreamer) {
	m.logStreamer = streamer
}

// Start initializes the module manager
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	if !m.config.Module.Enabled {
		m.logger.Info("Module system is disabled in configuration")
		return nil
	}

	// Initialize built-in templates
	if err := InitBuiltinTemplates(m.store); err != nil {
		m.logger.Error("Failed to initialize built-in module templates: %v", err)
	}

	// Restore proxy routes for running modules
	m.restoreProxyRoutes()

	m.running = true
	m.logger.Info("Module manager started")
	return nil
}

// restoreProxyRoutes restores proxy routes for running modules upon startup
func (m *Manager) restoreProxyRoutes() {
	if m.proxyManager == nil {
		return
	}

	ctx := context.Background()
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		m.logger.Error("Failed to list modules for proxy route restoration: %v", err)
		return
	}

	for _, module := range modules {
		if module.ContainerID == "" {
			continue
		}

		// Check if module has proxy-enabled ports
		if !hasProxyPort(module) {
			continue
		}

		// Verify whether the module is currently running
		isRunning := module.Status == storage.ModuleStatusRunning
		if dockerCli, err := m.resolveDocker(module.NodeID); err != nil {
			if !m.isLocalNode(module.NodeID) {
				m.logger.Warn("Skipping proxy route restoration for module %s: %v", module.Name, err)
				continue
			}
			// No local Docker client is configured; trust the persisted status
			// rather than falling back to another daemon.
			m.logger.Debug("Cannot verify status of module %s: %v", module.Name, err)
		} else if status, statusErr := dockerCli.GetContainerStatus(ctx, module.ContainerID); statusErr == nil {
			isRunning = (status == storage.StatusRunning)
		}

		if !isRunning {
			continue
		}

		// Get parent server to retrieve ProxyHostname
		server, err := m.store.GetServer(ctx, module.ServerID)
		if err != nil {
			m.logger.Warn("Failed to get server %s for module %s proxy route restoration: %v", module.ServerID, module.Name, err)
			continue
		}

		if server.ProxyHostname == "" {
			continue
		}

		if err := m.proxyManager.AddModuleRoute(module, server); err != nil {
			m.logger.Error("Failed to restore proxy route for module %s: %v", module.Name, err)
		} else {
			m.logger.Info("Restored proxy route for module %s on server %s (%s)", module.Name, server.Name, server.ProxyHostname)
		}
	}
}

// Stop gracefully stops all managed modules
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.running {
		return nil
	}

	ctx := context.Background()
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		m.logger.Error("Failed to list modules for shutdown: %v", err)
	} else {
		for _, module := range modules {
			if module.Detached {
				m.logger.Info("Skipping shutdown of detached module: %s", module.Name)
				continue
			}

			if module.Status == storage.ModuleStatusRunning {
				m.logger.Info("Stopping module: %s", module.Name)
				if err := m.StopModule(ctx, module.ID); err != nil {
					m.logger.Error("Failed to stop module %s: %v", module.Name, err)
				}
			}
		}
	}

	m.running = false
	m.logger.Info("Module manager stopped")
	return nil
}

// CreateAndStartModule creates a container and optionally starts the module.
// It serializes against every other module mutation for the owning server and
// refuses while a stopped archive export owns that server.
func (m *Manager) CreateAndStartModule(ctx context.Context, moduleID string, startImmediately bool) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	return m.createAndStartModule(ctx, moduleID, startImmediately)
}

// ReserveModuleLifecycle claims the server's module lifecycle gate for an RPC
// that will hand it to its asynchronous worker, so an export cannot start
// between the successful acknowledgement and the container mutation.
func (m *Manager) ReserveModuleLifecycle(ctx context.Context, serverID string) (*ModuleTransition, error) {
	return ReserveServerModuleMutation(ctx, serverID)
}

// CreateAndStartModuleReserved runs a create under a gate the RPC reserved
// before acknowledging the request. The reservation must belong to the
// module's server; a mismatched handle is refused rather than silently
// releasing the wrong server's gate.
func (m *Manager) CreateAndStartModuleReserved(ctx context.Context, moduleID string, startImmediately bool, reservation *ModuleTransition) error {
	if reservation == nil {
		return m.CreateAndStartModule(ctx, moduleID, startImmediately)
	}
	// The caller handed us its admission handle. Own and release it even when
	// the early module lookup or ownership check fails, or the server's gate
	// stays held after a rejected request.
	defer reservation.Release()
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	if owner := reservation.ServerID(); owner != "" && owner != module.ServerID {
		return fmt.Errorf("module lifecycle reservation belongs to another server")
	}
	return m.createAndStartModule(ctx, moduleID, startImmediately)
}

func (m *Manager) createAndStartModule(ctx context.Context, moduleID string, startImmediately bool) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	if err := bluemapsetup.ManagedWebappProvisionError(module); err != nil {
		return err
	}

	template, err := m.store.GetModuleTemplate(ctx, module.TemplateID)
	if err != nil {
		return fmt.Errorf("failed to get module template: %w", err)
	}

	if denial := checkHostExtensionProvisioning(module, template, hasHostExtensionProvisioningGrant(ctx)); denial != nil {
		auditHostExtensionDenial(m.store, denial, m.logger)
		m.recordHostExtensionProvisioningDenied(ctx, module)
		return denial
	}

	server, err := m.store.GetServer(ctx, module.ServerID)
	if err != nil {
		return fmt.Errorf("failed to get server: %w", err)
	}

	if bluemapsetup.UsesManagedWebapp(module) {
		if err := m.verifyManagedBlueMapWebapp(ctx, module, server); err != nil {
			module.Status = storage.ModuleStatusError
			return errors.Join(err, m.store.UpdateModuleStartState(ctx, module))
		}
		effectiveTemplate := *template
		effectiveTemplate.DockerImage = bluemapsetup.ManagedWebappImage
		template = &effectiveTemplate
	}

	// Update status to creating
	module.Status = storage.ModuleStatusCreating
	if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Fetch server config for alias resolution
	serverConfig, _ := m.store.GetServerConfig(ctx, server.ID)

	// Fetch sibling modules for inter-module alias resolution
	siblingModules := make(map[string]*storage.Module)
	serverModules, err := m.store.ListServerModules(ctx, module.ServerID)
	if err == nil {
		for _, sibling := range serverModules {
			if sibling.ID != module.ID {
				siblingModules[sibling.Name] = sibling
			}
		}
	}

	dockerCli, err := m.resolveDockerContext(ctx, module.NodeID)
	if err != nil {
		module.Status = storage.ModuleStatusError
		if updateErr := m.store.UpdateModuleStartState(ctx, module); updateErr != nil {
			m.logger.Error("Failed to mark module %s as errored: %v", module.Name, updateErr)
		}
		return fmt.Errorf("failed to create module %s: %w", module.Name, err)
	}

	// Create the container
	containerID, err := dockerCli.CreateModuleContainer(ctx, module, template, server, serverConfig, m.config, siblingModules)
	if err != nil {
		module.Status = storage.ModuleStatusError
		if updateErr := m.store.UpdateModuleStartState(ctx, module); updateErr != nil {
			m.logger.Error("Failed to mark module %s as errored: %v", module.Name, updateErr)
		}
		return fmt.Errorf("failed to create module container: %w", err)
	}

	// Update module with container ID
	module.ContainerID = containerID
	module.Status = storage.ModuleStatusStopped
	if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
		if ctx.Err() != nil {
			// Preserve the created container and its stopped state together
			// when cancellation interrupted the initial write.
			stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if updateErr := m.store.RecordCreatedModuleContainer(stateCtx, module.ID, containerID); updateErr != nil {
				m.logger.Error("Failed to record created module %s container: %v", module.ID, updateErr)
			}
		}
		return fmt.Errorf("failed to update module with container ID: %w", err)
	}

	m.logger.Info("Created module container %s for module %s", containerID[:12], module.Name)

	if startImmediately {
		return m.startModule(ctx, moduleID)
	}

	return nil
}

// StartModule starts an existing module container. It holds the server's
// module lifecycle gate for its whole duration.
func (m *Manager) StartModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	return m.startModule(ctx, moduleID)
}

func (m *Manager) startModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	if module.ContainerID == "" {
		return m.createAndStartModule(ctx, moduleID, true)
	}
	var seededServer *storage.Server
	if bluemapsetup.UsesManagedWebapp(module) {
		seededServer, err = m.store.GetServer(ctx, module.ServerID)
		if err != nil {
			return fmt.Errorf("failed to get the managed BlueMap server: %w", err)
		}
	}
	if err := m.verifyManagedBlueMapWebapp(ctx, module, seededServer); err != nil {
		return err
	}

	// Resolve before inspecting: an unresolvable node must not be mistaken for a
	// missing container and recreated against the local daemon.
	dockerCli, err := m.resolveDockerContext(ctx, module.NodeID)
	if err != nil {
		return fmt.Errorf("failed to start module %s: %w", module.Name, err)
	}

	// Check if container still exists in Docker
	if seededServer != nil {
		err = dockerCli.VerifyManagedBlueMapContainer(ctx, module.ContainerID, bluemapsetup.ManagedWebappImage, seededServer.DataPath)
	} else {
		_, err = dockerCli.GetContainerStatus(ctx, module.ContainerID)
	}
	if err != nil {
		// Any other error says nothing about whether the container exists.
		if ctx.Err() != nil || !errdefs.IsNotFound(err) {
			return fmt.Errorf("failed to inspect module container: %w", err)
		}
		// Container doesn't exist, recreate it
		m.logger.Info("Container for module %s no longer exists, recreating", module.Name)
		forgetContainer(module)
		if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
			return fmt.Errorf("failed to clear module container ID: %w", err)
		}
		return m.createAndStartModule(ctx, moduleID, true)
	}

	// Start dependencies first
	if err := m.startDependencies(ctx, module); err != nil {
		return fmt.Errorf("failed to start dependencies: %w", err)
	}

	// Read what the setup needs before the container can run.
	server, err := m.routeServer(ctx, module)
	if err != nil {
		return err
	}

	// Record the outstanding setup before the container can run, so a failure
	// after the start leaves something for the next attempt to finish.
	module.Status = storage.ModuleStatusStarting
	module.PendingStartContainerID = module.ContainerID
	if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}
	if run, ok := m.initRuns.Load(module.ID); ok {
		run.(*initRun).overtaken.Store(true)
	}

	// Start the container
	if err := dockerCli.StartContainer(ctx, module.ContainerID); err != nil {
		module.Status = storage.ModuleStatusError
		if updateErr := m.store.UpdateModuleStartState(ctx, module); updateErr != nil {
			m.logger.Error("Failed to mark module %s as errored: %v", module.Name, updateErr)
		}
		return fmt.Errorf("failed to start module container: %w", err)
	}

	// Start log streaming
	if m.logStreamer != nil {
		if err := m.logStreamer.StartStreaming(module.ContainerID); err != nil {
			m.logger.Warn("Failed to start log streaming for module %s: %v", module.Name, err)
		}
	}

	return m.finishModuleStart(ctx, module, server)
}

func (m *Manager) verifyManagedBlueMapWebapp(ctx context.Context, module *storage.Module, server *storage.Server) error {
	if err := bluemapsetup.ManagedWebappProvisionError(module); err != nil {
		return err
	}
	if !bluemapsetup.UsesManagedWebapp(module) {
		return nil
	}
	if server == nil {
		var err error
		server, err = m.store.GetServer(ctx, module.ServerID)
		if err != nil {
			return fmt.Errorf("failed to get the managed BlueMap server: %w", err)
		}
	}
	if !bluemapsetup.SameRendererNode(module.NodeID, server.NodeID) {
		return errors.New("the managed renderer belongs to a previous node assignment")
	}
	if _, err := bluemapsetup.PrivateRendererNode(ctx, m.store, server.NodeID); err != nil {
		return err
	}
	if err := docker.ValidateManagedBlueMapWebOverride(module.VolumeOverrides, server.DataPath); err != nil {
		return err
	}
	return bluemapsetup.VerifyManagedWebapp(server.DataPath)
}

// routeServer returns the server whose hostname the module's proxy route uses,
// or nil when the module needs no route.
func (m *Manager) routeServer(ctx context.Context, module *storage.Module) (*storage.Server, error) {
	if m.proxyManager == nil || !m.config.Proxy.Enabled || !hasProxyPort(module) {
		return nil, nil
	}
	server, err := m.store.GetServer(ctx, module.ServerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get server: %w", err)
	}
	return server, nil
}

// hasProxyPort reports whether the module has a port the proxy can route.
func hasProxyPort(module *storage.Module) bool {
	return slices.ContainsFunc(module.Ports, func(port *v1.ModulePort) bool {
		return port != nil && port.ProxyEnabled && port.HostPort > 0
	})
}

// finishModuleStart does what a start owes once the container is up. The start
// stays pending until the route and the init command have each been tried, so a
// panel that exits before then leaves the rest to the next START hook. The
// caller holds the server's module lifecycle gate.
func (m *Manager) finishModuleStart(ctx context.Context, module *storage.Module, server *storage.Server) error {
	// Update status and timestamps
	now := time.Now()
	module.Status = storage.ModuleStatusRunning
	module.LastStarted = &now
	if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Update proxy route if enabled (handles primary and additional ports)
	if server != nil && server.ProxyHostname != "" {
		if err := m.proxyManager.AddModuleRoute(module, server); err != nil {
			m.logger.Error("Failed to add proxy route for module %s: %v", module.Name, err)
		}
	}

	m.logger.Info("Started module: %s", module.Name)

	// Run init command in background if configured
	if module.InitCommand != "" {
		run := &initRun{module: module}
		m.initRuns.Store(module.ID, run)
		go m.runInitCommand(run)
	} else {
		m.initRuns.Delete(module.ID)
		m.settleModuleStart(ctx, module)
	}

	return nil
}

// settleModuleStart records that a start owes nothing more, even if the caller
// has gone away. If the write fails the start stays pending, and the next START
// hook repeats its setup.
func (m *Manager) settleModuleStart(ctx context.Context, module *storage.Module) {
	if err := m.store.ClearModulePendingStart(context.WithoutCancel(ctx), module.ID, module.ContainerID); err != nil {
		m.logger.Error("Failed to record the finished start of module %s: %v", module.Name, err)
	}
}

// resumeModuleStart finishes a start that left the live container without the
// rest of its setup. It does nothing when no setup is outstanding, or when this
// process is still due to run the init command itself.
func (m *Manager) resumeModuleStart(ctx context.Context, cli *docker.Client, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	if !m.moduleStartInterrupted(module) {
		return nil
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()

	// A start or stop that held the gate may have settled this meanwhile.
	module, err = m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	if !m.moduleStartInterrupted(module) {
		return nil
	}
	status, err := cli.GetContainerStatus(ctx, module.ContainerID)
	if err != nil {
		return fmt.Errorf("failed to inspect module container: %w", err)
	}
	if !moduleContainerStatusAlive(status) {
		return m.startModule(ctx, moduleID)
	}
	server, err := m.routeServer(ctx, module)
	if err != nil {
		return err
	}
	return m.finishModuleStart(ctx, module, server)
}

// moduleStartPending reports whether the module's current container is still
// owed setup.
func moduleStartPending(module *storage.Module) bool {
	return module.ContainerID != "" && module.PendingStartContainerID == module.ContainerID
}

// moduleStartInterrupted reports whether a start is pending with nothing in
// this process due to finish it.
func (m *Manager) moduleStartInterrupted(module *storage.Module) bool {
	run, scheduled := m.initRuns.Load(module.ID)
	return moduleStartPending(module) && (!scheduled || run.(*initRun).overtaken.Load())
}

// runInitCommand executes the init command of one start after an optional
// delay. Unless a later start overtook it, it clears the pending ID once the
// command, and the restart that may follow it, have been tried. If the ID is not
// cleared, the next START hook runs the command, for a second time if it had
// already begun.
func (m *Manager) runInitCommand(run *initRun) {
	ctx := context.Background()
	module := run.module

	if module.InitCommandDelay > 0 {
		m.logger.Info("Init command: waiting %ds before executing for module %s", module.InitCommandDelay, module.Name)
		time.Sleep(time.Duration(module.InitCommandDelay) * time.Second)
	}

	// The delayed init command and its optional restart mutate the container
	// after the start call returned. Take the server's module lifecycle gate so
	// they cannot run during a stopped archive read, and hold it through the
	// restart so the fence covers the whole writer action.
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		m.initRuns.CompareAndDelete(module.ID, run)
		m.logger.Warn("Init command: module %s lifecycle gate unavailable: %v", module.Name, err)
		return
	}
	defer transition.Release()
	defer m.initRuns.CompareAndDelete(module.ID, run)

	// During the wait a stop may have cancelled this run, a later start may have
	// taken it over, or the container may have been replaced.
	current, err := m.store.GetModule(ctx, module.ID)
	if err != nil {
		m.logger.Error("Init command: failed to get module %s: %v", module.ID, err)
		return
	}
	if last, _ := m.initRuns.Load(module.ID); last != run || current.ContainerID != module.ContainerID {
		m.logger.Info("Init command: the start of module %s was stopped or superseded, skipping", module.Name)
		return
	}

	// Verify container is still running
	status, err := m.GetModuleStatus(ctx, module.ID)
	if err != nil || status != storage.ModuleStatusRunning {
		m.logger.Warn("Init command: module %s is not running, leaving it to the next start hook", module.Name)
		return
	}

	m.logger.Info("Init command: executing for module %s: %s", module.Name, module.InitCommand)
	dockerCli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		m.logger.Error("Init command: %v", err)
		return
	}
	if !run.overtaken.Load() {
		defer m.settleModuleStart(ctx, module)
	}
	output, err := dockerCli.Exec(ctx, module.ContainerID, []string{"sh", "-c", module.InitCommand})
	if err != nil {
		m.logger.Error("Init command: failed for module %s: %v", module.Name, err)
		return
	}
	if output != "" {
		m.logger.Info("Init command: output for module %s: %s", module.Name, output)
	}

	if module.RestartAfterInit {
		m.logger.Info("Init command: restarting module %s after init", module.Name)
		if err := dockerCli.RestartContainer(ctx, module.ContainerID, 5*time.Second); err != nil {
			m.logger.Error("Init command: failed to restart module %s: %v", module.Name, err)
		}
	}
}

// startDependencies starts and waits for module dependencies
func (m *Manager) startDependencies(ctx context.Context, module *storage.Module) error {
	if len(module.Dependencies) == 0 {
		return nil
	}

	for _, dep := range module.Dependencies {
		if dep == nil || dep.ModuleId == "" {
			continue
		}

		depModule, err := m.store.GetModule(ctx, dep.ModuleId)
		if err != nil {
			return fmt.Errorf("dependency module %s not found: %w", dep.ModuleId, err)
		}

		// Start dependency if not running. The caller already owns this
		// module's server gate. A dependency on the same server runs under that
		// gate; one that belongs to another server takes its own gate so an
		// export of that server cannot race the container change.
		if depModule.Status != storage.ModuleStatusRunning {
			m.logger.Info("Starting dependency %s for module %s", depModule.Name, module.Name)
			if depModule.ServerID == module.ServerID {
				if depModule.ContainerID == "" {
					if err := m.createAndStartModule(ctx, dep.ModuleId, true); err != nil {
						return fmt.Errorf("failed to create and start dependency %s: %w", depModule.Name, err)
					}
				} else if err := m.startModule(ctx, dep.ModuleId); err != nil {
					return fmt.Errorf("failed to start dependency %s: %w", depModule.Name, err)
				}
			} else if err := m.startCrossServerDependency(ctx, depModule); err != nil {
				return fmt.Errorf("failed to start dependency %s: %w", depModule.Name, err)
			}
		}

		// Wait for dependency to be healthy if configured
		if dep.WaitForHealthy {
			timeout := int(dep.TimeoutSeconds)
			if timeout == 0 {
				timeout = 60 // Default 60 seconds
			}
			if err := m.waitForHealthy(ctx, dep.ModuleId, timeout); err != nil {
				return fmt.Errorf("dependency %s not healthy: %w", depModule.Name, err)
			}
		}
	}

	return nil
}

// startCrossServerDependency takes the dependency server's gate without
// waiting. Two servers whose modules depend on each other would otherwise each
// hold their own gate and wait forever for the other. A busy dependency is a
// retryable failure; a same-server dependency runs under the caller's gate.
func (m *Manager) startCrossServerDependency(ctx context.Context, depModule *storage.Module) error {
	transition, err := TryServerModuleMutation(depModule.ServerID)
	if err != nil {
		return fmt.Errorf("dependency server %s lifecycle is busy: %w", depModule.ServerID, err)
	}
	defer transition.Release()
	if depModule.ContainerID == "" {
		return m.createAndStartModule(ctx, depModule.ID, true)
	}
	return m.startModule(ctx, depModule.ID)
}

// waitForHealthy waits for a module to pass its health check
func (m *Manager) waitForHealthy(ctx context.Context, moduleID string, timeoutSeconds int) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return err
	}

	template, err := m.store.GetModuleTemplate(ctx, module.TemplateID)
	if err != nil {
		return err
	}

	// If no health check configured, just wait for container to be running
	if template.HealthCheckPath == "" && template.HealthCheckPort == 0 {
		m.logger.Debug("No health check configured for %s, checking container status", module.Name)
		return m.waitForRunning(ctx, moduleID, timeoutSeconds)
	}

	// Perform HTTP health check
	ticker := time.NewTicker(time.Duration(module.HealthCheckInterval) * time.Second)
	if module.HealthCheckInterval == 0 {
		ticker = time.NewTicker(5 * time.Second) // Default 5 second interval
	}
	defer ticker.Stop()

	timeout := time.After(time.Duration(timeoutSeconds) * time.Second)
	retries := module.HealthCheckRetries
	if retries == 0 {
		retries = 3 // Default 3 retries
	}

	failCount := 0
	dockerCli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("health check timed out after %d seconds", timeoutSeconds)
		case <-ticker.C:
			// Get container IP
			containerIP, err := dockerCli.GetModuleContainerIP(ctx, module.ContainerID)
			if err != nil {
				failCount++
				if failCount >= retries {
					return fmt.Errorf("failed to get container IP after %d retries", retries)
				}
				continue
			}

			// Perform health check
			healthURL := fmt.Sprintf("http://%s:%d%s", containerIP, template.HealthCheckPort, template.HealthCheckPath)
			if m.checkHealth(healthURL, module.HealthCheckTimeout) {
				m.logger.Info("Module %s is healthy", module.Name)
				return nil
			}

			failCount++
			m.logger.Debug("Health check failed for %s (attempt %d/%d)", module.Name, failCount, retries)
		}
	}
}

// waitForRunning waits for a module container to be in running state
func (m *Manager) waitForRunning(ctx context.Context, moduleID string, timeoutSeconds int) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	timeout := time.After(time.Duration(timeoutSeconds) * time.Second)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("container not running after %d seconds", timeoutSeconds)
		case <-ticker.C:
			status, err := m.GetModuleStatus(ctx, moduleID)
			if err != nil {
				continue
			}
			if status == storage.ModuleStatusRunning {
				return nil
			}
		}
	}
}

// checkHealth performs an HTTP health check
func (m *Manager) checkHealth(url string, timeoutSeconds int) bool {
	if timeoutSeconds == 0 {
		timeoutSeconds = 5
	}

	client := &http.Client{
		Timeout: time.Duration(timeoutSeconds) * time.Second,
	}

	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// StopModule stops a running module under the server's module lifecycle gate.
func (m *Manager) StopModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	return m.stopModule(ctx, moduleID)
}

// errStopUnconfirmed marks a stop after which the container runs, or may run.
var errStopUnconfirmed = errors.New("the container was not confirmed as stopped")

// observeStop reports what Docker says about a container after a stop that
// failed. A container that is gone counts as stopped.
func observeStop(ctx context.Context, cli *docker.Client, containerID string) (stopped, alive bool) {
	status, err := cli.GetContainerStatus(ctx, containerID)
	stopped = errdefs.IsNotFound(err) || err == nil && status == storage.StatusStopped
	return stopped, err == nil && moduleContainerStatusAlive(status)
}

// forgetContainer clears the ID of a container that is gone. Without an ID,
// nothing would settle the status "stopping" any more.
func forgetContainer(module *storage.Module) {
	module.ContainerID = ""
	if module.Status == storage.ModuleStatusStopping {
		module.Status = storage.ModuleStatusStopped
	}
}

func (m *Manager) stopModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	if module.ContainerID == "" {
		return fmt.Errorf("module has no container")
	}

	dockerCli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		return fmt.Errorf("failed to stop module %s: %w", module.Name, err)
	}

	// Update status
	module.Status = storage.ModuleStatusStopping
	if err := m.store.UpdateModuleStartState(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Remove proxy routes if any ports have proxy enabled
	if m.proxyManager != nil {
		hasProxyPort := false
		for _, port := range module.Ports {
			if port != nil && port.ProxyEnabled {
				hasProxyPort = true
				break
			}
		}
		if hasProxyPort {
			if err := m.proxyManager.RemoveModuleRoute(moduleID); err != nil {
				m.logger.Error("Failed to remove proxy route for module %s: %v", module.Name, err)
			}
		}
	}

	// Stop the container
	_, stopErr := dockerCli.StopContainer(ctx, module.ContainerID)
	stopped := stopErr == nil
	if stopErr != nil {
		m.logger.Error("Failed to stop module container: %v", stopErr)
		// The caller may have left before Docker answered, so look at the
		// container. The client bounds this call. A daemon that let the final
		// kill time out cannot tell either, so do not wait for it again.
		if !errors.Is(stopErr, context.DeadlineExceeded) {
			var alive bool
			stopped, alive = observeStop(context.WithoutCancel(ctx), dockerCli, module.ContainerID)
			if alive {
				module.Status = storage.ModuleStatusRunning
			}
		}
	}
	if stopped {
		module.Status = storage.ModuleStatusStopped
		module.PendingStartContainerID = ""
		m.initRuns.Delete(module.ID)
	}

	// Update status. If the container's state is unknown, it stays "stopping"
	// until a status poll or reconciliation sees the container.
	err = m.store.UpdateModuleStartState(ctx, module)
	if err != nil && stopped && ctx.Err() != nil {
		// Record a stop that happened even if the caller left meanwhile.
		stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = m.store.RecordModuleStopped(stateCtx, module.ID, module.ContainerID)
	}
	if err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}
	if !stopped {
		return fmt.Errorf("%w: %w", errStopUnconfirmed, stopErr)
	}

	m.logger.Info("Stopped module: %s", module.Name)
	return nil
}

// RestartModule restarts a module under one server module lifecycle gate.
func (m *Manager) RestartModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	if err := m.verifyManagedBlueMapWebapp(ctx, module, nil); err != nil {
		return err
	}
	stopErr := m.stopModule(ctx, moduleID)
	if stopErr != nil {
		stopErr = fmt.Errorf("failed to stop module: %w", stopErr)
		if !errors.Is(stopErr, errStopUnconfirmed) {
			return stopErr
		}
	}

	time.Sleep(1 * time.Second)

	if stopErr != nil {
		// The container may have exited since, which makes this a restart. Read
		// the module again: the first read did not hold the gate.
		if module, err := m.store.GetModule(ctx, moduleID); err == nil {
			if cli, err := m.resolveDocker(module.NodeID); err == nil {
				if stopped, _ := observeStop(ctx, cli, module.ContainerID); stopped {
					stopErr = nil
				}
			}
		}
	}

	// Start also if it runs on: the stop removed the proxy route.
	return errors.Join(stopErr, m.startModule(ctx, moduleID))
}

// RecreateModule recreates a module container under the server gate.
func (m *Manager) RecreateModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("%w: failed to get module: %w", ErrModuleRecreatePreMutation, err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrModuleRecreatePreMutation, err)
	}
	defer transition.Release()
	return m.recreateModule(ctx, moduleID)
}

// RecreateModuleReserved runs a recreate under a gate the update RPC reserved
// before acknowledging the request.
func (m *Manager) RecreateModuleReserved(ctx context.Context, moduleID string, reservation *ModuleTransition) error {
	if reservation == nil {
		return m.RecreateModule(ctx, moduleID)
	}
	// As in CreateAndStartModuleReserved, consume and release the caller's
	// handle even when the early lookup or ownership check rejects the work.
	defer reservation.Release()
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("%w: failed to get module: %w", ErrModuleRecreatePreMutation, err)
	}
	if owner := reservation.ServerID(); owner != "" && owner != module.ServerID {
		return fmt.Errorf("%w: module lifecycle reservation belongs to another server", ErrModuleRecreatePreMutation)
	}
	return m.recreateModule(ctx, moduleID)
}

func (m *Manager) recreateModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("%w: failed to get module: %w", ErrModuleRecreatePreMutation, err)
	}

	// Recreating swaps in a container built from the template. Background
	// callers have no user identity, so the persisted marker is the only
	// authorization they can present. A denial is decided before the existing
	// container is stopped or removed.
	template, err := m.store.GetModuleTemplate(ctx, module.TemplateID)
	if err != nil {
		denial := newHostExtensionDenial(module, nil, HostExtensionDenialTemplateUnresolved)
		auditHostExtensionDenial(m.store, denial, m.logger)
		m.recordHostExtensionProvisioningDenied(ctx, module)
		return fmt.Errorf("%w: %w", ErrModuleRecreatePreMutation, denial)
	}
	if denial := checkHostExtensionProvisioning(module, template, hasHostExtensionProvisioningGrant(ctx)); denial != nil {
		auditHostExtensionDenial(m.store, denial, m.logger)
		m.recordHostExtensionProvisioningDenied(ctx, module)
		return fmt.Errorf("%w: %w", ErrModuleRecreatePreMutation, denial)
	}
	if err := m.verifyManagedBlueMapWebapp(ctx, module, nil); err != nil {
		return fmt.Errorf("%w: %w", ErrModuleRecreatePreMutation, err)
	}

	dockerCli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		return fmt.Errorf("%w: failed to recreate module %s: %w", ErrModuleRecreatePreMutation, module.Name, err)
	}
	if module.ContainerID == "" && bluemapsetup.UsesManagedWebapp(module) {
		server, err := m.store.GetServer(ctx, module.ServerID)
		if err != nil {
			return fmt.Errorf("%w: load managed BlueMap server: %w", ErrModuleRecreatePreMutation, err)
		}
		if err := dockerCli.RemoveConflictingManagedBlueMap(ctx, module.ID, bluemapsetup.ManagedWebappImage, server.DataPath); err != nil {
			return fmt.Errorf("resolve unrecorded BlueMap container for recreation: %w", err)
		}
	}

	wasRunning := module.Status == storage.ModuleStatusRunning

	// Stop if running
	if wasRunning {
		if err := m.stopModule(ctx, moduleID); err != nil {
			m.logger.Error("Failed to stop module for recreation: %v", err)
		}
	}

	// Remove old container
	if module.ContainerID != "" {
		if err := dockerCli.RemoveContainer(ctx, module.ContainerID); err != nil {
			m.logger.Error("Failed to remove old module container: %v", err)
		}
		forgetContainer(module)
		// The status from before the stop lets reconciliation bring a running
		// module back if the creation below does not get far.
		if err := m.store.RecordModuleContainerRemoved(ctx, module.ID, module.Status); err != nil {
			m.logger.Error("Failed to record the removed container of module %s: %v", module.Name, err)
		}
	}

	// Create new container
	if err := m.createAndStartModule(ctx, moduleID, wasRunning); err != nil {
		return fmt.Errorf("failed to recreate module: %w", err)
	}

	return nil
}

// DeleteModule stops and removes a module and its container under the gate.
func (m *Manager) DeleteModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	return m.deleteModule(ctx, moduleID)
}

func (m *Manager) deleteModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	var dockerCli *docker.Client
	if module.ContainerID != "" || module.NodeID != "" {
		dockerCli, err = m.resolveDocker(module.NodeID)
		if err != nil {
			return fmt.Errorf("failed to delete module %s: %w", module.Name, err)
		}
	}

	// Stop if running
	if module.Status == storage.ModuleStatusRunning && module.ContainerID != "" {
		if err := m.stopModule(ctx, moduleID); err != nil {
			m.logger.Error("Failed to stop module for deletion: %v", err)
			// If the removal below works but reports an error, reconciliation
			// must not take the module for one that runs and create it again.
			if errors.Is(err, errStopUnconfirmed) {
				if err := m.store.UpdateModuleStatus(ctx, module.ID, storage.ModuleStatusStopping); err != nil {
					m.logger.Error("Failed to record the deletion of module %s: %v", module.Name, err)
				}
			}
		}
	}

	// Remove the recorded container first. It may be stale or already gone
	// after an out-of-band replace, so a 404 is not a failure: the label sweep
	// below is what finds the live sidecar and anything else the module owns.
	recordedRemoved := false
	if module.ContainerID != "" && dockerCli != nil {
		removeErr := dockerCli.RemoveContainer(ctx, module.ContainerID)
		if removeErr != nil && !errdefs.IsNotFound(removeErr) {
			return fmt.Errorf("failed to remove module container %s: %w", module.ContainerID, removeErr)
		}
		recordedRemoved = removeErr == nil
	}

	// Always resolve the remaining containers by the same module label and
	// installation scope reconciliation uses. This catches a replacement that
	// appeared after the record was written, a duplicate sidecar, and a
	// recorded container that was already a 404. Only containers owned by this
	// module are returned, so foreign containers are never touched.
	if dockerCli != nil {
		ownedIDs, err := dockerCli.ListModuleContainers(ctx, module.ID)
		if err != nil {
			return fmt.Errorf("failed to list module containers %s: %w", module.Name, err)
		}
		for _, containerID := range ownedIDs {
			if recordedRemoved && containerID == module.ContainerID {
				continue
			}
			if err := dockerCli.RemoveContainer(ctx, containerID); err != nil && !errdefs.IsNotFound(err) {
				return fmt.Errorf("failed to remove module container %s: %w", containerID, err)
			}
		}
	}

	if err := m.dropModuleRecord(ctx, module); err != nil {
		return err
	}
	m.logger.Info("Deleted module: %s", module.Name)
	return nil
}

// ForgetModule drops the panel record and API token without stopping or
// removing the container. Parent keep_data uses this so sidecar volumes are
// not purged by RemoveContainer (which always sets RemoveVolumes). It still
// takes the server gate: forgetting an attachment while an export reads the
// data would leave an untracked writer.
func (m *Manager) ForgetModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}
	transition, err := beginServerModuleMutation(ctx, module.ServerID)
	if err != nil {
		return err
	}
	defer transition.Release()
	if err := m.dropModuleRecord(ctx, module); err != nil {
		return err
	}
	m.logger.Info("Forgot module record %s; container %s left in place", module.Name, module.ContainerID)
	return nil
}

func (m *Manager) dropModuleRecord(ctx context.Context, module *storage.Module) error {
	if module.TokenID != "" {
		if err := m.store.DeleteAPITokenByID(ctx, module.TokenID); err != nil {
			return fmt.Errorf("failed to delete module API token: %w", err)
		}
	}
	if err := m.store.DeleteModule(ctx, module.ID); err != nil {
		return fmt.Errorf("failed to delete module from database: %w", err)
	}
	return nil
}

// GetModuleStatus returns current status from Docker
func (m *Manager) GetModuleStatus(ctx context.Context, moduleID string) (storage.ModuleStatus, error) {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return storage.ModuleStatusError, err
	}

	if module.ContainerID == "" {
		return storage.ModuleStatusStopped, nil
	}

	dockerCli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		return storage.ModuleStatusError, err
	}

	status, err := dockerCli.GetContainerStatus(ctx, module.ContainerID)
	if err != nil {
		return storage.ModuleStatusError, err
	}

	// Map ServerStatus to ModuleStatus
	switch status {
	case storage.StatusRunning:
		return storage.ModuleStatusRunning, nil
	case storage.StatusStarting:
		return storage.ModuleStatusStarting, nil
	case storage.StatusStopping:
		return storage.ModuleStatusStopping, nil
	case storage.StatusStopped:
		return storage.ModuleStatusStopped, nil
	case storage.StatusCreating:
		return storage.ModuleStatusCreating, nil
	default:
		return storage.ModuleStatusError, nil
	}
}

// AllocateModulePort finds an available port for a module
func (m *Manager) AllocateModulePort(ctx context.Context) (int, error) {
	return m.AllocateModulePortExcluding(ctx, nil)
}

// AllocateModulePortExcluding finds an available port, excluding any ports in the exclude map
func (m *Manager) AllocateModulePortExcluding(ctx context.Context, exclude map[int]bool) (int, error) {
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		return 0, err
	}

	usedPorts := make(map[int]bool)
	for _, module := range modules {
		for _, port := range module.Ports {
			if port != nil && port.HostPort > 0 {
				usedPorts[int(port.HostPort)] = true
			}
		}
	}

	// Also exclude ports passed in (allocated in same request)
	for port := range exclude {
		usedPorts[port] = true
	}

	// Find an available port in the configured range
	for port := m.config.Module.PortRangeMin; port <= m.config.Module.PortRangeMax; port++ {
		if !usedPorts[port] {
			return port, nil
		}
	}

	return 0, fmt.Errorf("no available module ports in range %d-%d", m.config.Module.PortRangeMin, m.config.Module.PortRangeMax)
}

// GetUsedModulePorts returns all ports currently in use by modules
func (m *Manager) GetUsedModulePorts(ctx context.Context) ([]int, error) {
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		return nil, err
	}

	ports := make([]int, 0)
	for _, module := range modules {
		for _, port := range module.Ports {
			if port != nil && port.HostPort > 0 {
				ports = append(ports, int(port.HostPort))
			}
		}
	}

	return ports, nil
}

// IsRunning returns whether the manager is running
func (m *Manager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}
