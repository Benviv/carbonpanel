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
	"strconv"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/internal/alias"
	"github.com/athNdev/carbon-panel/internal/command"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/events"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// Module subsystem subscription to the central event bus
func (m *Manager) HandleServerEvent(ctx context.Context, event events.Event) {
	switch event.Type {
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START:
		m.autoStartModules(ctx, event.ServerID)
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_STOP:
		m.stopLifecycleModules(ctx, event.ServerID)
	}

	// Execute configured event hooks for every event type
	m.dispatchHooks(ctx, event.ServerID, event.Type)
}

// Starts modules with AutoStart enabled when the parent server starts
func (m *Manager) autoStartModules(ctx context.Context, serverID string) {
	modules, err := m.store.ListServerModules(ctx, serverID)
	if err != nil {
		m.logger.Error("Failed to list server modules for auto-start: %v", err)
		return
	}

	// Each action gets its own goroutine but a shared, bounded slot, so a burst
	// of server-start events across many modules cannot launch an unbounded
	// number of concurrent Docker operations.
	for _, module := range modules {
		if module.AutoStart && !module.Detached {
			go func(mod *storage.Module) {
				// The event that scheduled this outlives the dispatch, so keep
				// the bus' Values but not its cancellation.
				actCtx := context.WithoutCancel(ctx)
				if !m.acquireHookSlot(actCtx) {
					return
				}
				defer m.releaseHookSlot()

				// Small delay to let the server settle before starting modules.
				// Cancellable, so shutdown is not blocked for the full delay.
				if !sleepCtx(actCtx, 2*time.Second) {
					return
				}
				if err := m.StartModule(actCtx, mod.ID); err != nil {
					m.logger.Error("Failed to start module %s on server start: %v", mod.Name, err)
				} else {
					m.logger.Info("Started module %s with server", mod.Name)
				}
			}(module)
		}
	}
}

// Stops modules following server lifecycle when the parent server stops
func (m *Manager) stopLifecycleModules(ctx context.Context, serverID string) {
	modules, err := m.store.ListModulesFollowingServerLifecycle(ctx, serverID)
	if err != nil {
		m.logger.Error("Failed to list lifecycle modules for stop: %v", err)
		return
	}

	for _, module := range modules {
		if module.Status == storage.ModuleStatusRunning && !module.Detached {
			if err := m.StopModule(ctx, module.ID); err != nil {
				m.logger.Error("Failed to stop module %s on server stop: %v", module.Name, err)
			} else {
				m.logger.Info("Stopped module %s with server", module.Name)
			}
		}
	}
}

// Runs every module event hook subscribed to eventType for the server
func (m *Manager) dispatchHooks(ctx context.Context, serverID string, eventType v1.TriggeredEventType) {
	modules, err := m.store.ListServerModules(ctx, serverID)
	if err != nil {
		m.logger.Error("Failed to list modules for event hook dispatch: %v", err)
		return
	}

	for _, module := range modules {
		if len(module.EventHooks) == 0 {
			continue
		}
		for _, hook := range module.EventHooks {
			if hook == nil || hook.Event != eventType {
				continue
			}
			// Execute hook asynchronously, with a shared bounded slot so the
			// fan-out cannot spawn unbounded concurrent Docker operations.
			go func(mod *storage.Module, h *v1.ModuleEventHook) {
				actCtx := context.WithoutCancel(ctx)
				if !m.acquireHookSlot(actCtx) {
					return
				}
				defer m.releaseHookSlot()
				m.executeHook(actCtx, mod, h, serverID)
			}(module, hook)
		}
	}
}

// Executes a single module event hook
func (m *Manager) executeHook(ctx context.Context, module *storage.Module, hook *v1.ModuleEventHook, serverID string) {
	// Apply delay if configured
	if hook.DelaySeconds > 0 {
		m.logger.Debug("Delaying hook action for module %s by %d seconds", module.Name, hook.DelaySeconds)
		// Cancellable: a hook configured with a long delay previously pinned a
		// goroutine for that whole duration, ignoring shutdown entirely.
		if !sleepCtx(ctx, time.Duration(hook.DelaySeconds)*time.Second) {
			m.logger.Debug("Hook action for module %s cancelled during configured delay", module.Name)
			return
		}
	}

	// Evaluate condition if specified
	if hook.Condition != "" {
		server, err := m.store.GetServer(ctx, serverID)
		if err != nil {
			m.logger.Error("Failed to get server for condition evaluation: %v", err)
			return
		}
		if !m.evaluateCondition(hook.Condition, server, module) {
			m.logger.Debug("Condition not met for hook on module %s: %s", module.Name, hook.Condition)
			return
		}
	}

	m.logger.Info("Executing hook action %s for module %s (event: %s)",
		hook.Action.String(), module.Name, hook.Event.String())

	switch hook.Action {
	case v1.ModuleEventAction_MODULE_EVENT_ACTION_START:
		if err := m.ensureModuleStarted(ctx, module); err != nil {
			m.logger.Error("Hook failed to start module %s: %v", module.Name, err)
		}

	case v1.ModuleEventAction_MODULE_EVENT_ACTION_STOP:
		if err := m.StopModule(ctx, module.ID); err != nil {
			m.logger.Error("Hook failed to stop module %s: %v", module.Name, err)
		}

	case v1.ModuleEventAction_MODULE_EVENT_ACTION_RESTART:
		if err := m.RestartModule(ctx, module.ID); err != nil {
			m.logger.Error("Hook failed to restart module %s: %v", module.Name, err)
		}

	case v1.ModuleEventAction_MODULE_EVENT_ACTION_EXEC:
		if err := m.execInModule(ctx, module, hook.Command); err != nil {
			m.logger.Error("Hook failed to exec in module %s: %v", module.Name, err)
		}

	case v1.ModuleEventAction_MODULE_EVENT_ACTION_RCON:
		if err := m.sendRCON(ctx, serverID, hook.Command); err != nil {
			m.logger.Error("Hook failed to send RCON for module %s: %v", module.Name, err)
		}

	default:
		m.logger.Warn("Unknown hook action for module %s: %v", module.Name, hook.Action)
	}
}

// Starts a module, creating its container if needed
func (m *Manager) ensureModuleStarted(ctx context.Context, module *storage.Module) error {
	cli, err := m.resolveDocker(module.NodeID)
	if err != nil {
		return err
	}
	obs, err := observeModule(ctx, cli, module.ID, module.ContainerID)
	if err != nil {
		return err
	}
	if obs.Exists {
		if obs.ContainerID != module.ContainerID {
			if module.HasSeededBlueMapWebapp() {
				parent, err := m.store.GetServer(ctx, module.ServerID)
				if err != nil {
					return err
				}
				if err := verifySeededBlueMapAdoption(ctx, cli, module, parent, obs.ContainerID); err != nil {
					return err
				}
			}
			if err := m.store.UpdateModuleContainerID(ctx, module.ID, obs.ContainerID); err != nil {
				return err
			}
			module.ContainerID = obs.ContainerID
		}
		// A hook retry may arrive after the first attempt already started the
		// container. StartModule on a live sidecar re-runs its init command, so
		// an ensure-start only finishes setup that attempt left outstanding.
		if moduleObservationAlive(obs) {
			status := moduleObservationStatus(obs)
			if module.Status != status {
				if err := m.store.UpdateModuleStatus(ctx, module.ID, status); err != nil {
					return err
				}
				module.Status = status
			}
			return m.resumeModuleStart(ctx, cli, module.ID)
		}
		return m.StartModule(ctx, module.ID)
	}
	if module.ContainerID == "" {
		return m.CreateAndStartModule(ctx, module.ID, true)
	}
	return m.StartModule(ctx, module.ID)
}

// Executes a command inside a module container
func (m *Manager) execInModule(ctx context.Context, module *storage.Module, command string) error {
	if module.ContainerID == "" {
		return nil // Cannot exec in non-existent container
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	cli, err := docker.NewLocator(m.pool, m.docker, m.store).For(ctx, module.NodeID)
	if err != nil {
		return err
	}
	_, err = cli.Exec(ctx, module.ContainerID, []string{command})
	return err
}

// Sends an RCON command to the parent server via the command sender
func (m *Manager) sendRCON(ctx context.Context, serverID string, rconCommand string) error {
	server, err := m.store.GetServer(ctx, serverID)
	if err != nil {
		return err
	}

	if server.ContainerID == "" {
		m.logger.Warn("Cannot send RCON: server %s has no container", server.Name)
		return nil
	}

	// A module lifecycle hook is unattended, so a hook that turns world saves
	// back on has to take the same guard the console entry points take.
	// Otherwise a module start or stop can resume world writes in the middle
	// of a backup (OSS-358).
	guard, err := command.HoldSaveCommandGuard(ctx, m.store, server, rconCommand)
	if err != nil {
		return err
	}
	defer guard.Release()

	_, err = m.sender.SendCommand(ctx, server.ID, rconCommand)
	return err
}

// evaluateCondition evaluates a simple condition expression using the alias system.
// Condition format: <alias> <operator> <value>
// Examples:
//   - "{{server.players_online}} == 0"
//   - "{{server.players_online}} > 5"
//   - "{{server.status}} == running"
//   - "{{module.status}} == stopped"
//
// The alias system dynamically resolves any field from Server or Module structs.
// See alias.GetAvailableAliases() for all available aliases.
func (m *Manager) evaluateCondition(condition string, server *storage.Server, module *storage.Module) bool {
	condition = strings.TrimSpace(condition)
	if condition == "" {
		return true
	}

	// Build alias context for resolution
	ctx := &alias.Context{
		Server: server,
		Module: module,
	}

	// Resolve all aliases in the condition string first
	resolved := alias.Substitute(condition, ctx)

	// Parse condition: <resolved_value> <operator> <expected_value>
	var actualValue, operator, expectedValue string

	// Try different operators in order of specificity
	operators := []string{"==", "!=", "<=", ">=", "<", ">"}
	for _, op := range operators {
		if parts := strings.SplitN(resolved, op, 2); len(parts) == 2 {
			actualValue = strings.TrimSpace(parts[0])
			operator = op
			expectedValue = strings.TrimSpace(parts[1])
			break
		}
	}

	if operator == "" {
		m.logger.Warn("Invalid condition format (no operator found): %s", condition)
		return false
	}

	// Compare values
	return m.compareValues(actualValue, operator, expectedValue)
}

// compareConditionValues is the pure, unit-testable core of condition
// comparison (MINE-127): numeric when both sides parse, case-insensitive
// string equality otherwise. It reports whether the operator is supported
// for the operand types; callers own logging. Kept in-package because the
// only caller is Manager.evaluateCondition — no pkg home earned yet.
func compareConditionValues(actual, operator, expected string) (result bool, supported bool) {
	// Try numeric comparison first
	actualNum, actualErr := strconv.ParseFloat(actual, 64)
	expectedNum, expectedErr := strconv.ParseFloat(expected, 64)

	if actualErr == nil && expectedErr == nil {
		// Both are numeric
		switch operator {
		case "==":
			return actualNum == expectedNum, true
		case "!=":
			return actualNum != expectedNum, true
		case "<":
			return actualNum < expectedNum, true
		case ">":
			return actualNum > expectedNum, true
		case "<=":
			return actualNum <= expectedNum, true
		case ">=":
			return actualNum >= expectedNum, true
		default:
			return false, false
		}
	}

	// String comparison
	actual = strings.ToLower(actual)
	expected = strings.ToLower(expected)
	switch operator {
	case "==":
		return actual == expected, true
	case "!=":
		return actual != expected, true
	default:
		return false, false
	}
}

// Compares two values using the specified operator
func (m *Manager) compareValues(actual, operator, expected string) bool {
	result, supported := compareConditionValues(actual, operator, expected)
	if !supported {
		m.logger.Warn("Operator %s not supported for these operands", operator)
	}
	return result
}
