// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func isModuleNotFoundError(err error) bool {
	return err != nil && err.Error() == "module not found"
}

func isServerNotFoundError(err error) bool {
	return err != nil && err.Error() == "server not found"
}

// ReconcileOutcome says what a module convergence pass did. It is returned
// rather than only logged so the reconciler and its tests can assert on it.
type ReconcileOutcome string

const (
	// ReconcileInSync means the recorded module state already matched the
	// container.
	ReconcileInSync ReconcileOutcome = "in_sync"
	// ReconcileAdopted means the container id or the status was corrected from
	// what the daemon reported.
	ReconcileAdopted ReconcileOutcome = "adopted"
	// ReconcileRecreated means a missing container was recreated for a running
	// module whose parent server is running.
	ReconcileRecreated ReconcileOutcome = "recreated"
	// ReconcileStopped means the module converged to stopped: the container was
	// already gone, or an orphan sidecar was stopped because its parent server
	// no longer exists.
	ReconcileStopped ReconcileOutcome = "stopped"
	// ReconcileSkipped means there was nothing safe to do: the module is gone,
	// its node cannot be reached, its parent is not running, or another action is
	// replacing its container.
	ReconcileSkipped ReconcileOutcome = "skipped"
	// ReconcileWaiting means convergence is blocked on a declared dependency,
	// a host port reservation, a parent server that is not yet running, or
	// another precondition that may clear later.
	ReconcileWaiting ReconcileOutcome = "waiting"
)

// moduleAction is the decision a pass makes before it touches Docker.
type moduleAction string

const (
	actionNone              moduleAction = "none"
	actionAdopt             moduleAction = "adopt"
	actionRecreate          moduleAction = "recreate"
	actionMarkGone          moduleAction = "mark_gone"
	actionStopOrphan        moduleAction = "stop_orphan"
	actionWaitForDependency moduleAction = "wait_for_dependency"
	actionWaitForPorts      moduleAction = "wait_for_ports"
	actionWaitForParent     moduleAction = "wait_for_parent"
)

// reconcileGates carries preconditions that only the module manager enforces at
// start time; the pure decision uses them so recreate and in_sync stay gated.
type reconcileGates struct {
	DependenciesReady bool
	HostPortsReady    bool
}

// ModuleObservation is what the daemon reported about a module's container.
type ModuleObservation struct {
	// Exists is false when no container could be resolved for the module.
	Exists bool
	// ContainerID is the daemon's id for the container, which may differ from
	// the recorded one after an external recreate.
	ContainerID string
	// Running is true when the container's state is running.
	Running bool
	// Alive is true when the daemon reports a live lifecycle state that is
	// not a clean stop: starting, restarting, unhealthy, or paused. A running
	// module must not be recorded as stopped just because Docker is mid
	// restart or a health check has not settled yet.
	Alive bool
}

// moduleObservationAlive reports whether the container holds a live identity.
// Running is kept as a fallback so callers that only know the coarse bit
// (older tests and fakes) still behave correctly.
func moduleObservationAlive(obs ModuleObservation) bool {
	return obs.Running || obs.Alive
}

// moduleObservationStatus maps a live container to the module's running
// state. Module records have no separate transient states, so starting,
// restarting, unhealthy, and paused all stay running until the next pass sees
// a terminal state.
func moduleObservationStatus(obs ModuleObservation) storage.ModuleStatus {
	if moduleObservationAlive(obs) {
		return storage.ModuleStatusRunning
	}
	return storage.ModuleStatusStopped
}

// ObservedModuleStatus preserves active states such as paused or restarting
// when a typed first-container adoption projects Docker status to a module.
func ObservedModuleStatus(status storage.ServerStatus) storage.ModuleStatus {
	return moduleObservationStatus(ModuleObservation{Alive: moduleContainerStatusAlive(status)})
}

// decideModule is the pure part of a convergence pass: given the record, the
// parent's stored status, the observed container, and readiness gates, it says
// what to do. Keeping this separate is what makes every branch testable without
// a daemon.
func decideModule(mod *storage.Module, parent *storage.Server, obs ModuleObservation, gates reconcileGates) moduleAction {
	if mod == nil {
		return actionNone
	}
	action := decideModuleObservation(mod, parent, obs)
	return applyReconcileGates(mod, action, gates)
}

func decideModuleObservation(mod *storage.Module, parent *storage.Server, obs ModuleObservation) moduleAction {
	if !obs.Exists {
		// A module that is not supposed to be running is simply recorded as
		// stopped. There is nothing to resurrect.
		if mod.Status != storage.ModuleStatusRunning {
			if mod.ContainerID != "" {
				return actionMarkGone
			}
			return actionNone
		}
		// A sidecar is never resurrected on its own: the parent server must be
		// up, otherwise the module would start against a world nobody is
		// serving. A parent that is still coming up (self-heal recreate
		// persists starting) must leave the child waiting, not mark it gone,
		// or the later running pass will not recreate it.
		if parent == nil || parent.Status == storage.StatusStopped || parent.Status == storage.StatusDeepSleep {
			return actionMarkGone
		}
		if parent.Status != storage.StatusRunning {
			return actionWaitForParent
		}
		return actionRecreate
	}

	// A sidecar whose parent server record is gone is an orphan. It must be
	// stopped and recorded as stopped rather than adopted or left running
	// without an owning server. Do not remove the container: RemoveContainer
	// purges volumes and this convergence must not casually destroy data.
	if parent == nil {
		return actionStopOrphan
	}

	if obs.ContainerID != "" && obs.ContainerID != mod.ContainerID {
		return actionAdopt
	}
	observedRunning := moduleObservationAlive(obs)
	recordedRunning := mod.Status == storage.ModuleStatusRunning
	if observedRunning && !recordedRunning {
		return actionAdopt
	}
	// A stop that was not confirmed at the time leaves the status "stopping".
	if !observedRunning && (recordedRunning || mod.Status == storage.ModuleStatusStopping) {
		return actionAdopt
	}
	return actionNone
}

// applyReconcileGates blocks recreate and in_sync while a running module still
// waits on a dependency or on a host port reservation.
func applyReconcileGates(mod *storage.Module, action moduleAction, gates reconcileGates) moduleAction {
	if mod == nil || mod.Status != storage.ModuleStatusRunning {
		return action
	}
	switch action {
	case actionRecreate:
		if !gates.DependenciesReady {
			return actionWaitForDependency
		}
		if !gates.HostPortsReady {
			return actionWaitForPorts
		}
	case actionNone:
		if !gates.DependenciesReady {
			return actionWaitForDependency
		}
	}
	return action
}

// ReconcileModule converges one module record with the container the daemon
// reports. It adopts a drifted container id or status, records a container that
// disappeared as stopped, stops an orphan sidecar whose parent server record is
// gone, and recreates a missing container only when the module and its parent
// server are both meant to be running.
//
// A node that cannot be reached leaves the record untouched: an unreachable
// daemon is not evidence that the container is gone. Missing or orphaned
// containers are never removed with volumes so sidecar data is not purged.
func (m *Manager) ReconcileModule(ctx context.Context, moduleID string) (ReconcileOutcome, error) {
	outcome, err := m.reconcileModule(ctx, moduleID)
	if errors.Is(err, errContainerReplaced) {
		// The container that was not found is no longer the module's.
		outcome, err = m.reconcileModule(ctx, moduleID)
	}
	return outcome, err
}

// errContainerReplaced ends a pass whose module got another container meanwhile.
var errContainerReplaced = errors.New("the module's container was replaced during reconciliation")

// containerReplaced returns errContainerReplaced if the module has a container. If
// it has none, a recreation may be about to create it, and another pass would wait
// for that and then start the module again.
func (m *Manager) containerReplaced(ctx context.Context, moduleID string) error {
	current, err := m.store.GetModule(ctx, moduleID)
	if err != nil && !isModuleNotFoundError(err) {
		return fmt.Errorf("get module: %w", err)
	}
	if err == nil && current.ContainerID != "" {
		return errContainerReplaced
	}
	return nil
}

func (m *Manager) reconcileModule(ctx context.Context, moduleID string) (ReconcileOutcome, error) {
	if strings.TrimSpace(moduleID) == "" {
		return ReconcileSkipped, nil
	}

	mod, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		if isModuleNotFoundError(err) {
			// Deleted between the event and this pass; nothing to converge.
			return ReconcileSkipped, nil
		}
		return ReconcileSkipped, fmt.Errorf("load module %s: %w", moduleID, err)
	}
	if mod == nil {
		return ReconcileSkipped, nil
	}

	cli, err := m.resolveDocker(mod.NodeID)
	if err != nil {
		return ReconcileSkipped, fmt.Errorf("resolve docker for module %s: %w", mod.Name, err)
	}

	obs, err := observeModule(ctx, cli, mod.ID, mod.ContainerID)
	if err != nil {
		return ReconcileSkipped, err
	}

	parent, err := m.store.GetServer(ctx, mod.ServerID)
	if err != nil {
		if !isServerNotFoundError(err) {
			return ReconcileSkipped, fmt.Errorf("load parent server for module %s: %w", mod.Name, err)
		}
		parent = nil
	}
	// Only a module that is to run on waits for its dependencies, one of which
	// may have been deleted.
	depsReady := true
	if mod.Status == storage.ModuleStatusRunning && (!obs.Exists || moduleObservationAlive(obs)) {
		depsReady, err = m.moduleDependenciesRunning(ctx, mod)
		if err != nil {
			return ReconcileSkipped, fmt.Errorf("check dependencies for module %s: %w", mod.Name, err)
		}
	}
	portsReady := true
	if mod.Status == storage.ModuleStatusRunning && parent != nil && parent.Status == storage.StatusRunning {
		portsReady, err = m.moduleHostPortsReadyForRecreate(ctx, mod, parent, cli)
		if err != nil {
			return ReconcileSkipped, fmt.Errorf("check module ports for %s: %w", mod.Name, err)
		}
	}
	gates := reconcileGates{
		DependenciesReady: depsReady,
		HostPortsReady:    portsReady,
	}
	action := decideModule(mod, parent, obs, gates)

	switch action {
	case actionNone:
		return ReconcileInSync, nil

	case actionMarkGone:
		recorded, err := m.store.RecordModuleContainerGone(ctx, mod.ID, mod.ContainerID)
		if err == nil && !recorded {
			// Its ID has changed. If it was cleared, the status may need settling.
			recorded, err = m.store.SettleModuleWithoutContainer(ctx, mod.ID)
		}
		if err != nil {
			return ReconcileSkipped, fmt.Errorf("record module %s as stopped: %w", mod.Name, err)
		}
		if !recorded {
			return ReconcileSkipped, m.containerReplaced(ctx, mod.ID)
		}
		m.logger.Info("Module %s has no container; recorded as stopped", mod.Name)
		return ReconcileStopped, nil

	case actionStopOrphan:
		containerID := obs.ContainerID
		if containerID == "" {
			containerID = mod.ContainerID
		}
		if containerID != "" {
			if _, err := cli.StopContainer(ctx, containerID); err != nil {
				return ReconcileSkipped, fmt.Errorf("stop orphan module %s container: %w", mod.Name, err)
			}
		}
		if err := m.store.UpdateModuleStatus(ctx, mod.ID, storage.ModuleStatusStopped); err != nil {
			return ReconcileSkipped, fmt.Errorf("record orphan module %s as stopped: %w", mod.Name, err)
		}
		if mod.ContainerID != "" {
			if err := m.store.UpdateModuleContainerID(ctx, mod.ID, ""); err != nil {
				return ReconcileSkipped, fmt.Errorf("clear container id for orphan module %s: %w", mod.Name, err)
			}
		}
		m.logger.Info("Stopped orphan module %s because its parent server record is gone", mod.Name)
		return ReconcileStopped, nil

	case actionAdopt:
		if obs.ContainerID != "" && obs.ContainerID != mod.ContainerID {
			obs, err = verifySeededBlueMapAdoption(ctx, cli, mod, parent, obs)
			if err != nil {
				return ReconcileSkipped, err
			}
			if err := m.recordObservedModuleContainer(ctx, mod, obs); err != nil {
				return ReconcileSkipped, fmt.Errorf("adopt container for module %s: %w", mod.Name, err)
			}
			m.logger.Info("Adopted container %s for module %s", shortID(obs.ContainerID), mod.Name)
		}
		status := moduleObservationStatus(obs)
		if status != mod.Status {
			if err := m.store.CorrectModuleStatus(ctx, mod.ID, mod.Status, status); err != nil {
				return ReconcileSkipped, fmt.Errorf("record module %s status: %w", mod.Name, err)
			}
		}
		return ReconcileAdopted, nil

	case actionRecreate:
		if err := m.restoreMissingModuleContainer(ctx, mod.ID); err != nil {
			return ReconcileSkipped, fmt.Errorf("recreate module %s: %w", mod.Name, err)
		}
		m.logger.Info("Recreated missing container for module %s", mod.Name)
		return ReconcileRecreated, nil

	case actionWaitForDependency:
		m.logger.Info("Module %s is waiting for a dependency before it can converge", mod.Name)
		return ReconcileWaiting, nil

	case actionWaitForPorts:
		m.logger.Info("Module %s is waiting for host port reservations before recreate", mod.Name)
		return ReconcileWaiting, nil

	case actionWaitForParent:
		m.logger.Info("Module %s is waiting for its parent server before it can converge", mod.Name)
		return ReconcileWaiting, nil

	default:
		return ReconcileSkipped, nil
	}
}

func (m *Manager) moduleDependenciesRunning(ctx context.Context, mod *storage.Module) (bool, error) {
	if mod == nil || len(mod.Dependencies) == 0 {
		return true, nil
	}
	for _, dep := range mod.Dependencies {
		if dep == nil || dep.ModuleId == "" {
			continue
		}
		depModule, err := m.store.GetModule(ctx, dep.ModuleId)
		if err != nil {
			return false, err
		}
		if depModule == nil || depModule.Status != storage.ModuleStatusRunning {
			return false, nil
		}
	}
	return true, nil
}

// modulePublishesHostPort mirrors docker.publishModuleHostPort so reconcile can
// decide which recorded ports must be free before recreate.
func modulePublishesHostPort(port *v1.ModulePort) bool {
	return port != nil && port.HostPort > 0 && (!port.ProxyEnabled || port.ExposePublic)
}

func (m *Manager) moduleHostPortsReadyForRecreate(ctx context.Context, mod *storage.Module, server *storage.Server, cli *docker.Client) (bool, error) {
	if mod == nil || cli == nil {
		return true, nil
	}
	hostname := ""
	if server != nil {
		hostname = server.ProxyHostname
	}
	for _, port := range mod.Ports {
		if !modulePublishesHostPort(port) {
			continue
		}
		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}
		conflict, err := m.store.CheckPortAvailability(ctx, int(port.HostPort), protocol, port.ProxyEnabled, hostname, mod.ID)
		if err != nil {
			return false, err
		}
		if conflict != nil {
			return false, nil
		}
		allocated, err := cli.AllocatedHostPorts(ctx, protocol)
		if err != nil {
			return false, err
		}
		if allocated[int(port.HostPort)] {
			return false, nil
		}
	}
	return true, nil
}

// restoreMissingModuleContainer brings a running module back when the daemon
// has no container for it. It does not RemoveContainer: that call always sets
// RemoveVolumes, and a missing (or externally replaced) sidecar must not
// casually purge data. If a labeled container appeared between decide and
// restore, it is adopted instead of creating a duplicate.
func (m *Manager) restoreMissingModuleContainer(ctx context.Context, moduleID string) error {
	mod, err := m.store.GetModule(ctx, moduleID)
	if err != nil || mod == nil {
		return err
	}
	parent, err := m.store.GetServer(ctx, mod.ServerID)
	if err != nil || parent == nil {
		return fmt.Errorf("parent server missing for module %s", mod.Name)
	}
	if parent.Status != storage.StatusRunning {
		return fmt.Errorf("parent server for module %s is %s", mod.Name, parent.Status)
	}
	cli, err := m.resolveDocker(mod.NodeID)
	if err != nil {
		return err
	}
	obs, err := observeModule(ctx, cli, mod.ID, mod.ContainerID)
	if err != nil {
		return err
	}
	if obs.Exists {
		if obs.ContainerID != "" && obs.ContainerID != mod.ContainerID {
			obs, err = verifySeededBlueMapAdoption(ctx, cli, mod, parent, obs)
			if err != nil {
				return err
			}
			if err := m.recordObservedModuleContainer(ctx, mod, obs); err != nil {
				return err
			}
		}
		status := moduleObservationStatus(obs)
		if status != mod.Status {
			if err := m.store.UpdateModuleStatus(ctx, mod.ID, status); err != nil {
				return err
			}
		}
		return nil
	}
	// A missing container would be provisioned from the template. Reconcile is
	// a background caller with no user identity, so the persisted marker is
	// required. Decide before clearing the recorded id or mutating status so a
	// denial leaves the evidence intact and cannot create a container.
	template, err := m.store.GetModuleTemplate(ctx, mod.TemplateID)
	if err != nil {
		denial := newHostExtensionDenial(mod, nil, HostExtensionDenialTemplateUnresolved)
		auditHostExtensionDenial(m.store, denial, m.logger)
		m.recordHostExtensionProvisioningDenied(ctx, mod)
		return denial
	}
	if denial := checkHostExtensionProvisioning(mod, template, hasHostExtensionProvisioningGrant(ctx)); denial != nil {
		auditHostExtensionDenial(m.store, denial, m.logger)
		m.recordHostExtensionProvisioningDenied(ctx, mod)
		return denial
	}
	if mod.ContainerID != "" {
		cleared, err := m.store.ClearModuleContainerID(ctx, mod.ID, mod.ContainerID)
		if err != nil {
			return fmt.Errorf("clear vanished container id: %w", err)
		}
		if !cleared {
			if err := m.containerReplaced(ctx, mod.ID); err != nil {
				return err
			}
		}
	}
	return m.CreateAndStartModule(ctx, moduleID, true)
}

func (m *Manager) recordObservedModuleContainer(ctx context.Context, mod *storage.Module, obs ModuleObservation) error {
	if mod.ContainerID == "" && (mod.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingContainer || mod.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingStart) {
		status := moduleObservationStatus(obs)
		if err := m.store.RecordManagedBlueMapFirstContainer(ctx, mod.ID, mod.ManagedBlueMapWebapp, obs.ContainerID, status); err != nil {
			return err
		}
		mod.Status = status
		return nil
	}
	return m.store.UpdateModuleContainerID(ctx, mod.ID, obs.ContainerID)
}

func verifySeededBlueMapAdoption(ctx context.Context, cli *docker.Client, mod *storage.Module, parent *storage.Server, obs ModuleObservation) (ModuleObservation, error) {
	if !bluemapsetup.UsesManagedWebapp(mod) {
		return obs, nil
	}
	if !bluemapsetup.SameRendererNode(mod.NodeID, parent.NodeID) {
		return ModuleObservation{}, errors.New("the managed BlueMap renderer belongs to a previous node assignment")
	}
	id, status, err := cli.ResolveOwnedManagedBlueMap(ctx, mod.ID, bluemapsetup.ManagedWebappImage, parent.DataPath)
	if err != nil {
		return ModuleObservation{}, err
	}
	if id != obs.ContainerID {
		return ModuleObservation{}, errors.New("the managed BlueMap container changed before adoption")
	}
	if status == storage.StatusError {
		return ModuleObservation{}, errors.New("the managed BlueMap container state is unavailable before adoption")
	}
	return ModuleObservation{Exists: true, ContainerID: id, Running: status == storage.StatusRunning, Alive: moduleContainerStatusAlive(status)}, nil
}

// observeModule resolves and inspects a module's container. A container that
// cannot be found yields Exists=false and no error; a daemon failure is an
// error so the caller leaves the record alone.
func observeModule(ctx context.Context, cli *docker.Client, moduleID, recordedID string) (ModuleObservation, error) {
	summary, err := cli.ResolveModuleContainerPreferring(ctx, moduleID, recordedID)
	if err != nil {
		if errors.Is(err, docker.ErrContainerNotResolved) {
			return ModuleObservation{Exists: false}, nil
		}
		return ModuleObservation{}, fmt.Errorf("resolve module container: %w", err)
	}
	if summary == nil || summary.ID == "" {
		return ModuleObservation{Exists: false}, nil
	}

	status, err := cli.GetContainerStatus(ctx, summary.ID)
	if err != nil {
		return ModuleObservation{}, fmt.Errorf("inspect module container: %w", err)
	}
	return ModuleObservation{
		Exists:      true,
		ContainerID: summary.ID,
		Running:     status == storage.StatusRunning,
		Alive:       moduleContainerStatusAlive(status),
	}, nil
}

// moduleContainerStatusAlive mirrors the server observer's notion of a live
// container. A starting, restarting, unhealthy, or paused sidecar still owns
// its identity and must not be recorded as a clean stop.
func moduleContainerStatusAlive(status storage.ServerStatus) bool {
	switch status {
	case storage.StatusRunning, storage.StatusStarting, storage.StatusUnhealthy, storage.StatusPaused:
		return true
	default:
		return false
	}
}

func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}
