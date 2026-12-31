// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/bluemapdiscovery"
	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/worldview"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

const (
	blueMapTemplateID       = worldview.BuiltinBlueMapTemplateID
	blueMapConsentSignalKey = "bluemap_consent_accepted"
	blueMapReuseSignalKey   = "bluemap_reuse_config"
	blueMapSetupHeader      = "Carbonpanel-Bluemap-Setup"
	// blueMapManagedSignalKey isolates the World View managed action. Existing
	// operators creating a module from the Modules page do not need the new
	// consent metadata and keep the legacy generic path; they are not broken.
	blueMapManagedSignalKey = bluemapsetup.ManagedInstallMetadataKey

	// The lease covers the entire worker, including a cold image pull.
	defaultBlueMapStartupTimeout = 2 * time.Minute
)

func blueMapConfigPrecondition(cause error) *connect.Error {
	var reason, message string
	switch {
	case errors.Is(cause, bluemapdiscovery.ErrManagedConfigExists):
		reason, message = "retained-config", "BlueMap configuration was found. Reuse it to install the renderer with your settings."
	case errors.Is(cause, bluemapdiscovery.ErrReuseConfigMissing):
		reason, message = "config-missing", cause.Error()
	case errors.Is(cause, bluemapdiscovery.ErrReuseDownloadConsent):
		reason, message = "download-consent", cause.Error()
	case errors.Is(cause, bluemapdiscovery.ErrReuseWorldConfig):
		reason, message = "world-config", cause.Error()
	case errors.Is(cause, bluemapdiscovery.ErrManagedWebappPublication):
		reason, message = "webapp-storage", cause.Error()
	default:
		return connect.NewError(connect.CodeInternal, fmt.Errorf("prepare BlueMap configuration: %w", cause))
	}
	err := connect.NewError(connect.CodeFailedPrecondition, errors.New(message))
	err.Meta().Set(blueMapSetupHeader, reason)
	return err
}

// prepareBuiltinBlueMap apply the OSS-388 server-side rules to a CreateModule
// request for the built-in renderer. It runs inside ModuleService under the
// existing modules/create authorization and operation flow; there is no
// parallel unguarded install RPC.
//
// handled=true means the caller must return resp/err without creating a module.
// When handled=false the caller must finalize, committing config and handing
// the transition to the runtime worker after the module row has persisted.
// An existing provisioned module is adopted unchanged. A guarded explicit
// retry can finish an interrupted install before its first container.
func (s *ModuleService) prepareBuiltinBlueMap(
	ctx context.Context,
	msg *v1.CreateModuleRequest,
	server *storage.Server,
	template *storage.ModuleTemplate,
) (handled bool, resp *connect.Response[v1.CreateModuleResponse], finalize func(ok bool, moduleID string) error, err error) {
	if msg == nil || msg.TemplateId != blueMapTemplateID || msg.ServerId == "" ||
		!strings.EqualFold(strings.TrimSpace(msg.Metadata[blueMapManagedSignalKey]), "true") {
		return false, nil, nil, nil
	}

	s.blueMapInstallMu.Lock()
	var transition *docker.Transition
	release := func() {
		transition.Release()
		s.blueMapInstallMu.Unlock()
	}
	fail := func(err error) (bool, *connect.Response[v1.CreateModuleResponse], func(bool, string) error, error) {
		release()
		return true, nil, nil, err
	}

	user := auth.GetUserFromContext(ctx)
	if user == nil || user.ID == "" {
		return fail(connect.NewError(connect.CodeUnauthenticated, errors.New("blue map install requires an authenticated operator")))
	}

	// ALL authorization happens before ANY filesystem side effect. The RPC
	// interceptor checks modules/create; re-check here for direct handler calls
	// and to bind the decision to this exact server object.
	if s.enforcer == nil {
		return fail(connect.NewError(connect.CodePermissionDenied,
			errors.New("renderer cannot be created: no authorization enforcer is configured")))
	}
	allowedCreate, createErr := s.enforcer.Enforce(user.Roles, rbac.ResourceModules, rbac.ActionCreate, server.ID)
	if createErr != nil || !allowedCreate {
		reason := "modules/create permission is required to install a renderer"
		if createErr != nil {
			reason = "renderer create authorization could not be evaluated"
		}
		return fail(connect.NewError(connect.CodePermissionDenied, errors.New(reason)))
	}
	// Module creation and config staging must see the same owning world as a
	// server migration. Re-read under the existing lifecycle transition.
	startingID := s.blueMapStarting[server.ID]
	if startingID == "" {
		transition, err = docker.TryBeginServerTransition(server.ID)
		if err != nil {
			return fail(connect.NewError(connect.CodeAborted, err))
		}
	}
	// A managed worker already owns the transition when startingID is set.
	// Under the singleton lock this path may only adopt that committed row.
	if err := s.store.AssertNoServerOperation(ctx, server.ID); err != nil {
		return fail(connect.NewError(connect.CodeAborted, err))
	}
	current, err := s.store.GetServer(ctx, server.ID)
	if err != nil {
		return fail(rowReadError(ctx, s.log, err, "server", "the server no longer exists"))
	}
	*server = *current
	node, nodeErr := bluemapsetup.PrivateRendererNode(ctx, s.store, server.NodeID)
	if nodeErr != nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition, nodeErr))
	}
	if node.ID != "" && s.docker == nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the registered node has no configured controller Docker client for private BlueMap")))
	}
	// Singleton per server: idempotent retry/concurrent tabs converge on the
	// exact same module identity. No host port or renderer probe is involved.
	existing, listErr := s.store.ListModulesByTemplate(ctx, blueMapTemplateID)
	if listErr != nil {
		return fail(connect.NewError(connect.CodeInternal, fmt.Errorf("check existing renderer: %w", listErr)))
	}
	var currentModule *storage.Module
	var previousAssignment bool
	for _, module := range existing {
		if module == nil || module.ServerID != server.ID {
			continue
		}
		if !bluemapsetup.SameRendererNode(module.NodeID, server.NodeID) {
			previousAssignment = true
			continue
		}
		if currentModule == nil || module.ID < currentModule.ID {
			currentModule = module
		}
	}
	if startingID != "" && (currentModule == nil || currentModule.ID != startingID) {
		return fail(connect.NewError(connect.CodeAborted, docker.ErrTransitionInFlight))
	}
	resumeConfig := startingID == "" && currentModule != nil && currentModule.ManagedBlueMapWebapp == storage.BlueMapWebappPending
	resumeRuntime := startingID == "" && currentModule != nil &&
		((currentModule.ContainerID == "" && currentModule.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingContainer) ||
			(msg.StartImmediately && currentModule.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingStart))
	resuming := resumeConfig || resumeRuntime
	if currentModule != nil && !resuming {
		resp, convErr := s.blueMapResponse(ctx, currentModule)
		release()
		return true, resp, nil, convErr
	}
	if previousAssignment {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("a BlueMap module belongs to a previous node assignment; reconnect the old node and remove or migrate the module before retrying")))
	}

	// startImmediately is a SECOND privileged action. Check it here, before
	// world inspection and before any config staging or DB write.
	if msg.StartImmediately {
		allowedStart, startErr := s.enforcer.Enforce(user.Roles, rbac.ResourceModules, rbac.ActionStart, server.ID)
		if startErr != nil || !allowedStart {
			reason := "modules/start permission is required to start the renderer after creation"
			if startErr != nil {
				reason = "renderer start authorization could not be evaluated"
			}
			return fail(connect.NewError(connect.CodePermissionDenied, errors.New(reason)))
		}
	}

	// Explicit operator consent is a precondition, but the actor and time are
	// derived server-side from the authenticated principal and clock. Client
	// metadata for those fields is deliberately ignored.
	if !strings.EqualFold(strings.TrimSpace(msg.Metadata[blueMapConsentSignalKey]), "true") {
		return fail(connect.NewError(connect.CodeInvalidArgument,
			errors.New("explicit acceptance of the Mojang download and Minecraft EULA is required to install BlueMap")))
	}

	cfg, cfgErr := s.store.GetServerConfig(ctx, server.ID)
	if cfgErr != nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the server's world configuration could not be read; BlueMap needs an actual level folder")))
	}
	level := worldview.ActualLevelName(cfg)
	if level == "" {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the server's actual level name is invalid or unknown; a non-default world folder needs a valid plain folder name")))
	}

	// Pin the renderer version on the BACKEND, not by trusting a client field.
	if template == nil || template.DockerImage != "ghcr.io/bluemap-minecraft/bluemap:v5.29" {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the built-in BlueMap template is not the pinned v5.29 renderer; managed install refuses an unpinned image")))
	}

	// Backend world eligibility: Java Edition is the only supported edition
	// (Carbon Panel's server model is Java Edition). Read the ACTUAL level
	// folder and its dimensions through the confined node data accessor.
	if s.storageResolver == nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition,
			errors.New("node-owned storage is unavailable; the world folder cannot be verified for BlueMap")))
	}
	world, inspectErr := bluemapdiscovery.InspectManagedWorld(ctx, s.storageResolver, node, server, level)
	if inspectErr != nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"BlueMap needs a readable Minecraft Java Edition world at %q: %w", level, inspectErr)))
	}

	// Construct the managed variant entirely from server-side facts. Client
	// overrides of ports, volumes, command, init, dependencies or env are discarded.
	volumes, volErr := bluemapdiscovery.ManagedVolumes(server, level)
	if volErr != nil {
		return fail(connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("derive read-only world mount: %w", volErr)))
	}
	if resuming && currentModule.VolumeOverrides != volumes {
		return fail(connect.NewError(connect.CodeFailedPrecondition, errors.New("the unfinished BlueMap install belongs to a previous world or mount assignment")))
	}
	if resumeRuntime && currentModule.ContainerID == "" {
		if s.docker == nil {
			return fail(connect.NewError(connect.CodeFailedPrecondition, errors.New("the controller Docker client is required to resume BlueMap setup")))
		}
		id, observed, err := s.docker.ResolveOwnedManagedBlueMap(ctx, currentModule.ID, bluemapsetup.ManagedWebappImage, server.DataPath)
		if err != nil {
			return fail(connect.NewError(connect.CodeFailedPrecondition, err))
		}
		if id != "" && observed == storage.StatusError {
			return fail(connect.NewError(connect.CodeFailedPrecondition, errors.New("the managed BlueMap container state is unavailable before adoption")))
		}
		if msg.StartImmediately && currentModule.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingContainer {
			if err := s.store.RequestManagedBlueMapFirstStart(ctx, currentModule.ID); err != nil {
				return fail(connect.NewError(connect.CodeInternal, err))
			}
			currentModule.ManagedBlueMapWebapp = storage.BlueMapWebappAwaitingStart
		}
		if id != "" {
			status := module.ObservedModuleStatus(observed)
			if err := s.store.RecordManagedBlueMapFirstContainer(ctx, currentModule.ID, currentModule.ManagedBlueMapWebapp, id, status); err != nil {
				return fail(connect.NewError(connect.CodeInternal, fmt.Errorf("record the existing managed BlueMap container: %w", err)))
			}
			currentModule.ContainerID = id
			currentModule.Status = status
			if currentModule.ManagedBlueMapWebapp == storage.BlueMapWebappAwaitingContainer {
				currentModule.ManagedBlueMapWebapp = storage.BlueMapWebappReady
				resp, err := s.blueMapResponse(ctx, currentModule)
				release()
				return true, resp, nil, err
			}
		}
	}
	msg.Ports = bluemapdiscovery.ManagedPorts()
	msg.VolumeOverrides = volumes
	msg.CmdOverride = "-r -u -w"
	msg.Config = ""
	msg.EnvOverrides = "{}"
	msg.InitCommand = ""
	msg.InitCommandDelay = 0
	msg.RestartAfterInit = false
	msg.Dependencies = nil
	msg.AccessUrls = nil

	// Deterministic, consent-gated map config derived from the real readable
	// world (including custom level folder, _nether/_end and custom dimensions).
	// It is STAGED now and committed only after the module row persists; an
	// existing operator config is preserved, never overwritten.
	var stager *bluemapdiscovery.ManagedConfigStager
	switch {
	case resumeConfig:
		var stageErr error
		stager, stageErr = bluemapdiscovery.ResumeManagedConfig(ctx, s.storageResolver, node, server, world)
		if stageErr != nil {
			if errors.Is(stageErr, bluemapdiscovery.ErrManagedConfigExists) {
				return fail(connect.NewError(connect.CodeFailedPrecondition, stageErr))
			}
			return fail(blueMapConfigPrecondition(stageErr))
		}
	case resumeRuntime:
		// The bundle and config were already committed. Normal container
		// provisioning checks the assets and mounts again before touching Docker.
	case msg.Metadata[blueMapReuseSignalKey] == "true":
		if err := bluemapdiscovery.CheckRetainedConfig(ctx, s.storageResolver, node, server); err != nil {
			return fail(blueMapConfigPrecondition(err))
		}
	default:
		var stageErr error
		stager, stageErr = bluemapdiscovery.StageManagedConfig(ctx, s.storageResolver, node, server, world)
		if stageErr != nil {
			return fail(blueMapConfigPrecondition(stageErr))
		}
	}

	if msg.Metadata == nil {
		msg.Metadata = make(map[string]string)
	}
	delete(msg.Metadata, bluemapsetup.ManagedWebappMetadataKey)
	if stager != nil && stager.SeedsWebapp() {
		msg.Metadata[bluemapsetup.ManagedWebappMetadataKey] = bluemapsetup.ManagedWebappRelease
	}
	now := time.Now().UTC().Format(time.RFC3339)
	msg.Metadata["bluemap_consent"] = "accepted"
	msg.Metadata["bluemap_consent_by"] = user.ID
	msg.Metadata["bluemap_consent_at"] = now
	// Honest setup state: the RPC returns before the container is up. The
	// module status transitions through CREATING/STARTING/ERROR; clients must
	// read it and show the next action rather than claiming a ready map.
	msg.Metadata["bluemap_setup_state"] = "STARTING"
	msg.Metadata["bluemap_next_action"] = "Check module status and logs; if ERROR, retry start. A map appears only after the configured world renders tiles."

	// The actual image is pinned above; this is provenance for operators.
	msg.Metadata["bluemap_version"] = "v5.29"

	// finalize is idempotent. ok=true commits staged config after the module
	// row persists; ok=false (or persistence failure) rolls staging back.
	// After config commit the worker owns the lifecycle transition, while
	// concurrent requests can inspect the committed singleton under the mutex.
	var once sync.Once
	var commitErr error
	serverID, startImmediately := server.ID, msg.StartImmediately
	seeded := stager != nil && stager.SeedsWebapp()
	fin := func(ok bool, moduleID string) error {
		once.Do(func() {
			if ok && stager != nil {
				commitErr = stager.Commit()
			}
			if ok && commitErr == nil && seeded {
				completionCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				commitErr = s.store.CompleteManagedBlueMapWebapp(completionCtx, moduleID, serverID, server.NodeID, startImmediately)
			}
			if !ok || commitErr != nil {
				// Rollback stays INSIDE the singleton lock so no racing caller
				// can adopt a half-installed module row. Use a fresh bounded
				// context: the RPC context may already be canceled.
				commitErr = errors.Join(commitErr, stager.Cleanup())
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if ok && commitErr != nil && moduleID != "" && !seeded {
					if deleteErr := s.store.DeleteModule(cleanupCtx, moduleID); deleteErr != nil && s.log != nil {
						s.log.Error("managed BlueMap: rollback of module %s failed: %v", moduleID, deleteErr)
					}
				}
			}
			_ = stager.Close()
			if !ok || commitErr != nil {
				release()
				return
			}
			if s.blueMapStarting == nil {
				s.blueMapStarting = make(map[string]string)
			}
			s.blueMapStarting[serverID] = moduleID
			s.blueMapInstallMu.Unlock()
			go func() {
				defer func() {
					s.blueMapInstallMu.Lock()
					delete(s.blueMapStarting, serverID)
					transition.Release()
					s.blueMapInstallMu.Unlock()
				}()
				s.startManagedBlueMap(moduleID, startImmediately, resumeRuntime)
			}()
		})
		return commitErr
	}
	if resuming {
		if err := fin(true, currentModule.ID); err != nil {
			if errors.Is(err, bluemapdiscovery.ErrManagedConfigExists) {
				return true, nil, nil, connect.NewError(connect.CodeFailedPrecondition, err)
			}
			return true, nil, nil, blueMapConfigPrecondition(err)
		}
		if resumeConfig {
			currentModule.ManagedBlueMapWebapp = storage.BlueMapWebappConfiguredPhase(startImmediately)
		}
		resp, err := s.blueMapResponse(ctx, currentModule)
		return true, resp, nil, err
	}
	return false, nil, fin, nil
}

// The request marker only selects the guarded installer. Persist it from
// the server's decision, and retain that decision across metadata replacements.
func blueMapModuleMetadata(requested map[string]string, managed bool) map[string]string {
	metadata := maps.Clone(requested)
	delete(metadata, blueMapManagedSignalKey)
	delete(metadata, blueMapReuseSignalKey)
	delete(metadata, bluemapsetup.ManagedWebappMetadataKey)
	if managed {
		if metadata == nil {
			metadata = make(map[string]string)
		}
		metadata[blueMapManagedSignalKey] = "true"
	}
	return metadata
}

func isManagedBlueMapModule(module *storage.Module) bool {
	return module.TemplateID == blueMapTemplateID && module.ServerID != "" &&
		strings.EqualFold(strings.TrimSpace(module.Metadata[blueMapManagedSignalKey]), "true")
}

// beginManagedBlueMapStart serializes manual starts with the managed install
// worker, including its terminal status write, and with server transitions.
func (s *ModuleService) beginManagedBlueMapStart(ctx context.Context, module *storage.Module) (*storage.Module, *docker.Transition, error) {
	if !isManagedBlueMapModule(module) {
		return module, nil, nil
	}
	transition, err := docker.TryBeginServerTransition(module.ServerID)
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeAborted, err)
	}
	fail := func(code connect.Code, err error) (*storage.Module, *docker.Transition, error) {
		transition.Release()
		return nil, nil, connect.NewError(code, err)
	}
	if err := s.store.AssertNoServerOperation(ctx, module.ServerID); err != nil {
		return fail(connect.CodeAborted, err)
	}
	current, err := s.store.GetModule(ctx, module.ID)
	if err != nil {
		return fail(connect.CodeNotFound, errors.New("module not found"))
	}
	if current.ServerID != module.ServerID || !isManagedBlueMapModule(current) {
		return fail(connect.CodeAborted, errors.New("managed renderer assignment changed; retry the request"))
	}
	server, err := s.store.GetServer(ctx, current.ServerID)
	if err != nil {
		transition.Release()
		return nil, nil, rowReadError(ctx, s.log, err, "server", "renderer server not found")
	}
	if !bluemapsetup.SameRendererNode(current.NodeID, server.NodeID) {
		return fail(connect.CodeFailedPrecondition, errors.New("the managed renderer belongs to a previous node assignment"))
	}
	if _, err := bluemapsetup.PrivateRendererNode(ctx, s.store, server.NodeID); err != nil {
		return fail(connect.CodeFailedPrecondition, err)
	}
	if current.ManagedBlueMapWebapp == storage.BlueMapWebappPending {
		return fail(connect.CodeFailedPrecondition, bluemapsetup.ErrManagedWebappPending)
	}
	return current, transition, nil
}

func (s *ModuleService) guardManagedBlueMapStart(ctx context.Context, moduleID string) (*docker.Transition, error) {
	module, err := s.store.GetModule(ctx, moduleID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get module: %w", err))
	}
	_, transition, err := s.beginManagedBlueMapStart(ctx, module)
	return transition, err
}

func (s *ModuleService) managedBlueMapTimeout() time.Duration {
	if s.blueMapStartupTimeout == 0 {
		return defaultBlueMapStartupTimeout
	}
	return s.blueMapStartupTimeout
}

func (s *ModuleService) startManagedBlueMap(moduleID string, startImmediately, resumeRuntime bool) {
	ctx, cancel := context.WithTimeout(context.Background(), s.managedBlueMapTimeout())
	defer cancel()
	var err error
	if startImmediately && resumeRuntime {
		// StartModule can continue a recorded container or create one when
		// interrupted before Docker creation. It re-verifies seeded runtime
		// facts before the start and settles that exact pending first start.
		err = s.moduleManager.StartModule(ctx, moduleID)
	} else {
		err = s.moduleManager.CreateAndStartModule(ctx, moduleID, startImmediately)
	}
	if err == nil {
		return
	}
	s.log.Error("Managed BlueMap startup failed for module %s: %v", moduleID, err)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}

	// Keep the recorded container after a timeout so an operator can retry Start.
	statusCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.store.UpdateModuleStatus(statusCtx, moduleID, storage.ModuleStatusError); err != nil {
		s.log.Error("Failed to mark managed BlueMap module %s as errored: %v", moduleID, err)
	}
}

func (s *ModuleService) blueMapResponse(ctx context.Context, module *storage.Module) (*connect.Response[v1.CreateModuleResponse], error) {
	username := ""
	if module.CreatedBy != "" {
		username = s.resolveCreatedByUsername(ctx, module.CreatedBy)
	}
	serverName, templateName, proxyHostname := "", "", ""
	if server, err := s.store.GetServer(ctx, module.ServerID); err == nil && server != nil {
		serverName, proxyHostname = server.Name, server.ProxyHostname
	}
	if template, err := s.store.GetModuleTemplate(ctx, module.TemplateID); err == nil && template != nil {
		templateName = template.Name
	}
	return connect.NewResponse(&v1.CreateModuleResponse{
		Module: dbModuleToProto(module, serverName, templateName, proxyHostname, username),
	}), nil
}
