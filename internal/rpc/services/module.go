// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/alias"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/bluemapsetup"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// moduleLifecycleReservation aliases the module package type so local
// variables named "module" do not shadow it.
type moduleLifecycleReservation = module.ModuleTransition

// Compile-time check that ModuleService implements the interface
var _ carbonpanelv1connect.ModuleServiceHandler = (*ModuleService)(nil)

// ModuleService implements the Module service
type ModuleService struct {
	store           *storage.Store
	docker          *docker.Client
	moduleManager   *module.Manager
	proxyManager    *proxy.Manager
	authManager     *auth.Manager
	config          *config.Config
	log             *logger.Logger
	logStreamer     *logger.LogStreamer
	storageResolver *nodestorage.Resolver
	enforcer        ModuleAuthorizer

	// blueMapInstallMu serializes the built-in BlueMap singleton check and
	// create path per controller process. It makes retries/concurrent tabs
	// converge on one module per server; it is explicitly NOT a cross-process
	// atomic reservation (ADR 0011/0015).
	blueMapInstallMu      sync.Mutex
	blueMapStarting       map[string]string // server ID to committed module ID, under blueMapInstallMu
	blueMapStartupTimeout time.Duration     // when zero, use the managed startup default
}

// ModuleAuthorizer is the mapped RBAC seam used for managed-install create and
// start checks. *rbac.Enforcer satisfies it; tests inject a scoped fake.
type ModuleAuthorizer interface {
	Enforce(roles []string, resource, action, objectID string) (bool, error)
}

// SetEnforcer supplies the RBAC seam used for managed-install authorization.
func (s *ModuleService) SetEnforcer(enforcer ModuleAuthorizer) {
	s.enforcer = enforcer
}

// requireModuleSecurityException gates a named sidecar confinement exception
// behind the existing elevated Docker permission. Missing identity or enforcer
// fails closed: a broadened profile is never granted by default.
func (s *ModuleService) requireModuleSecurityException(ctx context.Context) error {
	return requireModuleSecurityGrant(ctx, s.enforcer)
}

// requireModuleSecurityGrant is the shared named-profile decision used by the
// module RPCs and the server staged-recreate callback.
func requireModuleSecurityGrant(ctx context.Context, enforcer ModuleAuthorizer) error {
	user := auth.GetUserFromContext(ctx)
	if user == nil || enforcer == nil {
		return connect.NewError(connect.CodePermissionDenied,
			errors.New("named module security profile requires servers/manage_docker_privileged"))
	}
	allowed, err := enforcer.Enforce(user.Roles, rbac.ResourceServers, rbac.ActionManageDockerPrivileged, "*")
	if err != nil || !allowed {
		return connect.NewError(connect.CodePermissionDenied,
			errors.New("named module security profile requires servers/manage_docker_privileged"))
	}
	return nil
}

// requireModuleConfinementException re-applies the named-profile gate for a
// stored module. Start (with no container or a stale stored one) and recreate
// provision a container from the module's template, so they request the same
// confinement exception CreateModule gates from the request template. A module
// or template that cannot be loaded fails closed: the profile cannot be
// resolved, so no exception is granted.
func (s *ModuleService) requireModuleConfinementException(ctx context.Context, moduleID string) error {
	return requireStoredModuleConfinement(ctx, s.store, s.enforcer, moduleID)
}

// withHostExtensionGrant marks a user request that already passed the named
// profile permission check. It is deliberately a method so call handlers that
// have a local variable named module can still reach the package helper.
func (s *ModuleService) withHostExtensionGrant(ctx context.Context) context.Context {
	return module.WithHostExtensionProvisioningGrant(ctx)
}

// hostExtensionApprovalFor renders the persisted marker for a user grant. It
// returns an empty marker for every non-host-extension template. The caller
// must already have passed the named-profile permission check.
func hostExtensionApprovalFor(ctx context.Context, template *storage.ModuleTemplate) (string, error) {
	if template == nil || docker.ModuleSecurityProfile(template) != docker.ModuleProfileHostExtension {
		return "", nil
	}
	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return "", connect.NewError(connect.CodePermissionDenied,
			errors.New("named module security profile requires servers/manage_docker_privileged"))
	}
	approval, ok := module.BuildHostExtensionApproval(template, user.ID, user.Username, false)
	if !ok {
		return "", connect.NewError(connect.CodeInternal, errors.New("failed to build host-extension approval"))
	}
	return approval, nil
}

// refreshHostExtensionApproval persists a fresh marker after a user-initiated
// host-extension action that provisions a container. Non-host templates and
// failed lookups return without writing a marker.
func (s *ModuleService) refreshHostExtensionApproval(ctx context.Context, moduleID string) error {
	stored, err := s.store.GetModule(ctx, moduleID)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}
	template, err := s.store.GetModuleTemplate(ctx, stored.TemplateID)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}
	approval, err := hostExtensionApprovalFor(ctx, template)
	if err != nil || approval == "" {
		return err
	}
	if err := s.store.UpdateModuleHostExtensionApproval(ctx, moduleID, approval); err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to persist host-extension approval: %w", err))
	}
	return nil
}

// requireStoredModuleConfinement resolves a stored module and its template and
// demands the named-profile grant when the template broadens confinement.
// ServerService reuses it for staged module recreates so every user-initiated
// provisioning path makes the same decision.
func requireStoredModuleConfinement(ctx context.Context, store *storage.Store, enforcer ModuleAuthorizer, moduleID string) error {
	stored, err := store.GetModule(ctx, moduleID)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}
	template, err := store.GetModuleTemplate(ctx, stored.TemplateID)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}
	if docker.ModuleSecurityProfile(template) != docker.ModuleProfileHostExtension {
		return nil
	}
	return requireModuleSecurityGrant(ctx, enforcer)
}

// moduleTemplateSecurityIdentity renders the digest-relevant identity of a
// template by reusing the host-extension approval digest. Comparing it answers
// whether an edit can change the confinement boundary an approval covers; name,
// description and other presentation fields are deliberately absent.
func moduleTemplateSecurityIdentity(template *storage.ModuleTemplate) string {
	return module.HostExtensionProfileDigest(template)
}

// moduleTemplateUpdateNeedsSecurityGrant reports whether an update crosses the
// named host-extension boundary and therefore needs the elevated Docker grant.
// A profile change in either direction is gated: introducing the exception
// widens the boundary and removing it narrows it, which would strand existing
// modules whose stored container ID is rebuilt from the changed template. Once
// the template resolves to host-extension, any digest-relevant change is gated;
// baseline-only edits stay open to module_templates/update holders.
func moduleTemplateUpdateNeedsSecurityGrant(existing, proposed *storage.ModuleTemplate) bool {
	if existing == nil || proposed == nil {
		return true
	}
	existingProfile := docker.ModuleSecurityProfile(existing)
	proposedProfile := docker.ModuleSecurityProfile(proposed)
	if existingProfile != proposedProfile {
		return true
	}
	if proposedProfile != docker.ModuleProfileHostExtension {
		return false
	}
	return moduleTemplateSecurityIdentity(existing) != moduleTemplateSecurityIdentity(proposed)
}

// SetStorageResolver supplies the instance-owned node storage resolver.
func (s *ModuleService) SetStorageResolver(resolver *nodestorage.Resolver) {
	s.storageResolver = resolver
}

// NewModuleService creates a new module service
func NewModuleService(
	store *storage.Store,
	docker *docker.Client,
	moduleManager *module.Manager,
	proxyManager *proxy.Manager,
	authManager *auth.Manager,
	cfg *config.Config,
	logStreamer *logger.LogStreamer,
	log *logger.Logger,
) *ModuleService {
	return &ModuleService{
		store:         store,
		docker:        docker,
		moduleManager: moduleManager,
		proxyManager:  proxyManager,
		authManager:   authManager,
		config:        cfg,
		logStreamer:   logStreamer,
		log:           log,
	}
}

// Conversion functions

func dbModuleTemplateTypeToProto(t storage.ModuleTemplateType) v1.ModuleTemplateType {
	switch t {
	case storage.ModuleTemplateTypeBuiltin:
		return v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN
	case storage.ModuleTemplateTypeCustom:
		return v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_CUSTOM
	default:
		return v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_UNSPECIFIED
	}
}

// func protoModuleTemplateTypeToDB(t v1.ModuleTemplateType) storage.ModuleTemplateType {
// 	switch t {
// 	case v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN:
// 		return storage.ModuleTemplateTypeBuiltin
// 	case v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_CUSTOM:
// 		return storage.ModuleTemplateTypeCustom
// 	default:
// 		return storage.ModuleTemplateTypeCustom
// 	}
// }

// func dbModuleProtocolToProto(p storage.ModuleProtocol) v1.ModuleProtocol {
// 	switch p {
// 	case storage.ModuleProtocolTCP:
// 		return v1.ModuleProtocol_MODULE_PROTOCOL_TCP
// 	case storage.ModuleProtocolUDP:
// 		return v1.ModuleProtocol_MODULE_PROTOCOL_UDP
// 	default:
// 		return v1.ModuleProtocol_MODULE_PROTOCOL_UNSPECIFIED
// 	}
// }

// func protoModuleProtocolToDB(p v1.ModuleProtocol) storage.ModuleProtocol {
// 	switch p {
// 	case v1.ModuleProtocol_MODULE_PROTOCOL_TCP:
// 		return storage.ModuleProtocolTCP
// 	case v1.ModuleProtocol_MODULE_PROTOCOL_UDP:
// 		return storage.ModuleProtocolUDP
// 	default:
// 		return storage.ModuleProtocolTCP
// 	}
// }

func dbModuleStatusToProto(s storage.ModuleStatus) v1.ModuleStatus {
	switch s {
	case storage.ModuleStatusStopped:
		return v1.ModuleStatus_MODULE_STATUS_STOPPED
	case storage.ModuleStatusStarting:
		return v1.ModuleStatus_MODULE_STATUS_STARTING
	case storage.ModuleStatusRunning:
		return v1.ModuleStatus_MODULE_STATUS_RUNNING
	case storage.ModuleStatusStopping:
		return v1.ModuleStatus_MODULE_STATUS_STOPPING
	case storage.ModuleStatusError:
		return v1.ModuleStatus_MODULE_STATUS_ERROR
	case storage.ModuleStatusCreating:
		return v1.ModuleStatus_MODULE_STATUS_CREATING
	default:
		return v1.ModuleStatus_MODULE_STATUS_UNSPECIFIED
	}
}

func dbModuleTemplateToProto(t *storage.ModuleTemplate) *v1.ModuleTemplate {
	if t == nil {
		return nil
	}
	return &v1.ModuleTemplate{
		Id:                      t.ID,
		Name:                    t.Name,
		Description:             t.Description,
		Type:                    dbModuleTemplateTypeToProto(t.Type),
		DockerImage:             t.DockerImage,
		DefaultEnv:              t.DefaultEnv,
		DefaultVolumes:          t.DefaultVolumes,
		HealthCheckPath:         t.HealthCheckPath,
		HealthCheckPort:         int32(t.HealthCheckPort),
		RequiresServer:          t.RequiresServer,
		SupportsProxy:           t.SupportsProxy,
		Icon:                    t.Icon,
		Category:                t.Category,
		Documentation:           t.Documentation,
		CreatedAt:               timestamppb.New(t.CreatedAt),
		UpdatedAt:               timestamppb.New(t.UpdatedAt),
		Ports:                   t.Ports,
		SuggestedDependencies:   t.SuggestedDependencies,
		DefaultHooks:            t.DefaultHooks,
		Metadata:                t.Metadata,
		DefaultCmd:              t.DefaultCmd,
		DefaultAccessUrls:       t.DefaultAccessUrls,
		DefaultMemory:           int32(t.DefaultMemory),
		DefaultUid:              t.DefaultUID,
		DefaultGid:              t.DefaultGID,
		DefaultInitCommand:      t.DefaultInitCommand,
		DefaultInitCommandDelay: int32(t.DefaultInitCommandDelay),
		DefaultRestartAfterInit: t.DefaultRestartAfterInit,
	}
}

func dbModuleToProto(m *storage.Module, serverName, templateName, serverProxyHostname, createdByUsername string) *v1.Module {
	if m == nil {
		return nil
	}

	protoModule := &v1.Module{
		Id:                    m.ID,
		Name:                  m.Name,
		ServerId:              m.ServerID,
		TemplateId:            m.TemplateID,
		ContainerId:           m.ContainerID,
		Status:                dbModuleStatusToProto(m.Status),
		Config:                m.Config,
		EnvOverrides:          m.EnvOverrides,
		VolumeOverrides:       m.VolumeOverrides,
		Memory:                int32(m.Memory),
		CpuLimit:              m.CPULimit,
		AutoStart:             m.AutoStart,
		FollowServerLifecycle: m.FollowServerLifecycle,
		Detached:              m.Detached,
		DataPath:              m.DataPath,
		CreatedAt:             timestamppb.New(m.CreatedAt),
		UpdatedAt:             timestamppb.New(m.UpdatedAt),
		MemoryUsage:           m.MemoryUsage,
		CpuPercent:            m.CPUPercent,
		ServerName:            serverName,
		TemplateName:          templateName,
		ServerProxyHostname:   serverProxyHostname,
		Ports:                 m.Ports,
		Dependencies:          m.Dependencies,
		HealthCheckInterval:   int32(m.HealthCheckInterval),
		HealthCheckTimeout:    int32(m.HealthCheckTimeout),
		HealthCheckRetries:    int32(m.HealthCheckRetries),
		EventHooks:            m.EventHooks,
		Metadata:              m.Metadata,
		CmdOverride:           m.CmdOverride,
		AccessUrls:            m.AccessUrls,
		CreatedByUserId:       m.CreatedBy,
		CreatedByUsername:     createdByUsername,
		Uid:                   m.UID,
		Gid:                   m.GID,
		InitCommand:           m.InitCommand,
		InitCommandDelay:      int32(m.InitCommandDelay),
		RestartAfterInit:      m.RestartAfterInit,
	}

	if m.LastStarted != nil {
		protoModule.LastStarted = timestamppb.New(*m.LastStarted)
	}
	if _, reserved := m.Metadata[bluemapsetup.ManagedWebappMetadataKey]; reserved || m.ManagedBlueMapWebapp != "" {
		protoModule.Metadata = maps.Clone(m.Metadata)
		delete(protoModule.Metadata, bluemapsetup.ManagedWebappMetadataKey)
		if m.ManagedBlueMapWebapp != "" {
			if protoModule.Metadata == nil {
				protoModule.Metadata = make(map[string]string)
			}
			protoModule.Metadata[bluemapsetup.ManagedWebappMetadataKey] = m.ManagedBlueMapWebapp
		}
	}

	return protoModule
}

// resolveCreatedByUsername looks up the username for a module's CreatedBy user ID
func (s *ModuleService) resolveCreatedByUsername(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}
	user, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return ""
	}
	return user.Username
}

// Template operations

func (s *ModuleService) ListModuleTemplates(ctx context.Context, req *connect.Request[v1.ListModuleTemplatesRequest]) (*connect.Response[v1.ListModuleTemplatesResponse], error) {
	templates, err := s.store.ListModuleTemplates(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list templates: %w", err))
	}

	msg := req.Msg
	var protoTemplates []*v1.ModuleTemplate
	for _, t := range templates {
		// Filter by type if specified
		if msg.Type != nil && *msg.Type != v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_UNSPECIFIED {
			if dbModuleTemplateTypeToProto(t.Type) != *msg.Type {
				continue
			}
		}
		// Filter by category if specified
		if msg.Category != nil && *msg.Category != "" && t.Category != *msg.Category {
			continue
		}
		protoTemplates = append(protoTemplates, dbModuleTemplateToProto(t))
	}

	return connect.NewResponse(&v1.ListModuleTemplatesResponse{
		Templates: protoTemplates,
	}), nil
}

func (s *ModuleService) GetModuleTemplate(ctx context.Context, req *connect.Request[v1.GetModuleTemplateRequest]) (*connect.Response[v1.GetModuleTemplateResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template ID is required"))
	}

	template, err := s.store.GetModuleTemplate(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}

	return connect.NewResponse(&v1.GetModuleTemplateResponse{
		Template: dbModuleTemplateToProto(template),
	}), nil
}

func (s *ModuleService) CreateModuleTemplate(ctx context.Context, req *connect.Request[v1.CreateModuleTemplateRequest]) (*connect.Response[v1.CreateModuleTemplateResponse], error) {
	msg := req.Msg
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}
	if msg.DockerImage == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("docker_image is required"))
	}

	// Check for duplicate name
	if _, err := s.store.GetModuleTemplateByName(ctx, msg.Name); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("template with this name already exists"))
	}

	template := &storage.ModuleTemplate{
		ID:                      uuid.New().String(),
		Name:                    msg.Name,
		Description:             msg.Description,
		Type:                    storage.ModuleTemplateTypeCustom, // User-created templates are always custom
		DockerImage:             msg.DockerImage,
		DefaultEnv:              msg.DefaultEnv,
		DefaultVolumes:          msg.DefaultVolumes,
		HealthCheckPath:         msg.HealthCheckPath,
		HealthCheckPort:         int(msg.HealthCheckPort),
		RequiresServer:          msg.RequiresServer,
		SupportsProxy:           msg.SupportsProxy,
		Icon:                    msg.Icon,
		Category:                msg.Category,
		Documentation:           msg.Documentation,
		Ports:                   msg.Ports,
		SuggestedDependencies:   msg.SuggestedDependencies,
		DefaultHooks:            msg.DefaultHooks,
		Metadata:                msg.Metadata,
		DefaultCmd:              msg.DefaultCmd,
		DefaultAccessUrls:       msg.DefaultAccessUrls,
		DefaultUID:              msg.DefaultUid,
		DefaultGID:              msg.DefaultGid,
		DefaultInitCommand:      msg.DefaultInitCommand,
		DefaultInitCommandDelay: int(msg.DefaultInitCommandDelay),
		DefaultRestartAfterInit: msg.DefaultRestartAfterInit,
	}

	if err := s.store.CreateModuleTemplate(ctx, template); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create template: %w", err))
	}

	return connect.NewResponse(&v1.CreateModuleTemplateResponse{
		Template: dbModuleTemplateToProto(template),
	}), nil
}

func (s *ModuleService) UpdateModuleTemplate(ctx context.Context, req *connect.Request[v1.UpdateModuleTemplateRequest]) (*connect.Response[v1.UpdateModuleTemplateResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template ID is required"))
	}

	existing, err := s.store.GetModuleTemplate(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}

	// Don't allow modifying built-in templates' core fields
	if existing.Type == storage.ModuleTemplateTypeBuiltin {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("cannot modify built-in template"))
	}

	// Apply the edit to a copy so a refused security decision leaves the stored
	// row (and anything returned to the caller) untouched.
	proposed := *existing
	if msg.Name != nil {
		proposed.Name = *msg.Name
	}
	if msg.Description != nil {
		proposed.Description = *msg.Description
	}
	if msg.DockerImage != nil {
		proposed.DockerImage = *msg.DockerImage
	}
	if msg.DefaultEnv != nil {
		proposed.DefaultEnv = *msg.DefaultEnv
	}
	if msg.DefaultVolumes != nil {
		proposed.DefaultVolumes = *msg.DefaultVolumes
	}
	if msg.HealthCheckPath != nil {
		proposed.HealthCheckPath = *msg.HealthCheckPath
	}
	if msg.HealthCheckPort != nil {
		proposed.HealthCheckPort = int(*msg.HealthCheckPort)
	}
	if msg.RequiresServer != nil {
		proposed.RequiresServer = *msg.RequiresServer
	}
	if msg.SupportsProxy != nil {
		proposed.SupportsProxy = *msg.SupportsProxy
	}
	if msg.Icon != nil {
		proposed.Icon = *msg.Icon
	}
	if msg.Category != nil {
		proposed.Category = *msg.Category
	}
	if msg.Documentation != nil {
		proposed.Documentation = *msg.Documentation
	}
	if len(msg.Ports) > 0 {
		proposed.Ports = msg.Ports
	}
	if len(msg.SuggestedDependencies) > 0 {
		proposed.SuggestedDependencies = msg.SuggestedDependencies
	}
	if len(msg.DefaultHooks) > 0 {
		proposed.DefaultHooks = msg.DefaultHooks
	}
	if len(msg.Metadata) > 0 {
		proposed.Metadata = msg.Metadata
	}
	if msg.DefaultCmd != nil {
		proposed.DefaultCmd = *msg.DefaultCmd
	}
	if len(msg.DefaultAccessUrls) > 0 {
		proposed.DefaultAccessUrls = msg.DefaultAccessUrls
	}
	if msg.DefaultUid != nil {
		proposed.DefaultUID = *msg.DefaultUid
	}
	if msg.DefaultGid != nil {
		proposed.DefaultGID = *msg.DefaultGid
	}
	if msg.DefaultInitCommand != nil {
		proposed.DefaultInitCommand = *msg.DefaultInitCommand
	}
	if msg.DefaultInitCommandDelay != nil {
		proposed.DefaultInitCommandDelay = int(*msg.DefaultInitCommandDelay)
	}
	if msg.DefaultRestartAfterInit != nil {
		proposed.DefaultRestartAfterInit = *msg.DefaultRestartAfterInit
	}

	// A template edit is an indirect module-provisioning permission: the next
	// container created from the template resolves the profile and fields
	// edited here. Reuse the same servers/manage_docker_privileged decision the
	// module RPCs apply whenever the edit introduces, removes, or redefines the
	// named host-extension exception. Ordinary presentation edits and all
	// baseline-only edits stay available to module_templates/update holders.
	if moduleTemplateUpdateNeedsSecurityGrant(existing, &proposed) {
		if err := s.requireModuleSecurityException(ctx); err != nil {
			return nil, err
		}
	}

	if err := s.store.UpdateModuleTemplate(ctx, &proposed); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update template: %w", err))
	}

	return connect.NewResponse(&v1.UpdateModuleTemplateResponse{
		Template: dbModuleTemplateToProto(&proposed),
	}), nil
}

func (s *ModuleService) DeleteModuleTemplate(ctx context.Context, req *connect.Request[v1.DeleteModuleTemplateRequest]) (*connect.Response[v1.DeleteModuleTemplateResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template ID is required"))
	}

	template, err := s.store.GetModuleTemplate(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}

	// Don't allow deleting built-in templates
	if template.Type == storage.ModuleTemplateTypeBuiltin {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("cannot delete built-in template"))
	}

	if err := s.store.DeleteModuleTemplate(ctx, msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete template: %w", err))
	}

	return connect.NewResponse(&v1.DeleteModuleTemplateResponse{}), nil
}

// Module operations

func (s *ModuleService) ListModules(ctx context.Context, req *connect.Request[v1.ListModulesRequest]) (*connect.Response[v1.ListModulesResponse], error) {
	msg := req.Msg

	var modules []*storage.Module
	var err error

	if msg.ServerId != nil && *msg.ServerId != "" {
		modules, err = s.store.ListServerModules(ctx, *msg.ServerId)
	} else if msg.TemplateId != nil && *msg.TemplateId != "" {
		modules, err = s.store.ListModulesByTemplate(ctx, *msg.TemplateId)
	} else {
		modules, err = s.store.ListModules(ctx)
	}

	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list modules: %w", err))
	}

	// Enrich with server and template names, and update status from Docker
	var protoModules []*v1.Module
	for _, m := range modules {
		// Get actual status from Docker and update if different
		if m.ContainerID != "" {
			actualStatus, err := s.moduleManager.GetModuleStatus(ctx, m.ID)
			if err == nil && actualStatus != m.Status {
				m.Status = actualStatus
				if err := s.store.RecordModuleStatus(ctx, m.ID, m.ContainerID, m.Status); err != nil {
					s.log.Error("Failed to record the status of module %s: %v", m.Name, err)
				}
			}
		} else if m.Status == storage.ModuleStatusCreating {
			// If no container but status is Creating, check if creation stalled
			// This can happen if container creation failed silently
			// Give it some grace period (30 seconds) before marking as error
			if time.Since(m.UpdatedAt) > 30*time.Second {
				m.Status = storage.ModuleStatusError
				if err := s.store.RecordStalledModuleCreation(ctx, m.ID); err != nil {
					s.log.Error("Failed to record the status of module %s: %v", m.Name, err)
				}
			}
		}

		serverName := ""
		serverProxyHostname := ""
		if server, err := s.store.GetServer(ctx, m.ServerID); err == nil {
			serverName = server.Name
			serverProxyHostname = server.ProxyHostname
		}

		templateName := ""
		if template, err := s.store.GetModuleTemplate(ctx, m.TemplateID); err == nil {
			templateName = template.Name
		}

		createdByUsername := s.resolveCreatedByUsername(ctx, m.CreatedBy)
		protoModules = append(protoModules, dbModuleToProto(m, serverName, templateName, serverProxyHostname, createdByUsername))
	}

	return connect.NewResponse(&v1.ListModulesResponse{
		Modules: protoModules,
	}), nil
}

func (s *ModuleService) GetModule(ctx context.Context, req *connect.Request[v1.GetModuleRequest]) (*connect.Response[v1.GetModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	module, err := s.store.GetModule(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}

	// Get actual status from Docker and update if different
	if module.ContainerID != "" {
		actualStatus, err := s.moduleManager.GetModuleStatus(ctx, msg.Id)
		if err == nil && actualStatus != module.Status {
			module.Status = actualStatus
			if err := s.store.RecordModuleStatus(ctx, module.ID, module.ContainerID, module.Status); err != nil {
				s.log.Error("Failed to record the status of module %s: %v", module.Name, err)
			}
		}
	}

	// Enrich with server and template names
	serverName := ""
	serverProxyHostname := ""
	if server, err := s.store.GetServer(ctx, module.ServerID); err == nil {
		serverName = server.Name
		serverProxyHostname = server.ProxyHostname
	}

	templateName := ""
	if template, err := s.store.GetModuleTemplate(ctx, module.TemplateID); err == nil {
		templateName = template.Name
	}

	createdByUsername := s.resolveCreatedByUsername(ctx, module.CreatedBy)
	return connect.NewResponse(&v1.GetModuleResponse{
		Module: dbModuleToProto(module, serverName, templateName, serverProxyHostname, createdByUsername),
	}), nil
}

func (s *ModuleService) CreateModule(ctx context.Context, req *connect.Request[v1.CreateModuleRequest]) (*connect.Response[v1.CreateModuleResponse], error) {
	msg := req.Msg
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}
	if msg.ServerId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	if msg.TemplateId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template_id is required"))
	}

	// Verify server exists
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// Verify template exists
	template, err := s.store.GetModuleTemplate(ctx, msg.TemplateId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}

	// A named confinement exception is only granted to callers holding the
	// existing elevated Docker permission. The Docker layer still applies the
	// baseline; this gate decides whether the exception may be requested.
	// A successful grant is persisted on the module row before the asynchronous
	// create starts, so background provisioning can validate it later.
	hostExtensionApproval := ""
	if docker.ModuleSecurityProfile(template) == docker.ModuleProfileHostExtension {
		if err := s.requireModuleSecurityException(ctx); err != nil {
			return nil, err
		}
		hostExtensionApproval, err = hostExtensionApprovalFor(ctx, template)
		if err != nil {
			return nil, err
		}
	}

	// OSS-388: the built-in renderer is a server-side singleton. Adoption and
	// consent/eligibility are decided here, not in the browser. The lock is
	// held by the winner until the module row is persisted below.
	handled, adopted, finalizeBlueMap, prepErr := s.prepareBuiltinBlueMap(ctx, msg, server, template)
	if handled {
		return adopted, prepErr
	}
	if finalizeBlueMap != nil {
		// Any early return rolls staging back; a successful persist commits it.
		defer func() { _ = finalizeBlueMap(false, "") }()
	}

	// Reserve the module lifecycle before acknowledging a create whose
	// container is provisioned asynchronously. An export that starts after the
	// response must observe this claim instead of racing the new writer.
	var moduleReservation *moduleLifecycleReservation
	if finalizeBlueMap == nil {
		moduleReservation, err = s.moduleManager.ReserveModuleLifecycle(ctx, server.ID)
		if err != nil {
			return nil, moduleLifecycleError(err)
		}
		defer func() {
			if moduleReservation != nil {
				moduleReservation.Release()
			}
		}()
	}

	// Use ports from request, or fall back to template defaults
	ports := msg.Ports
	if len(ports) == 0 {
		ports = template.Ports
	}

	// Allocate host ports for any port entries that need it
	// Track ports allocated in this request to avoid duplicates
	allocatedInRequest := make(map[int]bool)
	for _, port := range ports {
		if port == nil || port.ContainerPort == 0 {
			continue
		}
		// A negative HostPort is the private, proxy-only sentinel: no host
		// port is allocated or published for the managed renderer sidecar.
		if port.HostPort < 0 {
			continue
		}
		if port.HostPort == 0 {
			allocatedPort, err := s.moduleManager.AllocateModulePortExcluding(ctx, allocatedInRequest)
			if err != nil {
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("failed to allocate port: %w", err))
			}
			port.HostPort = int32(allocatedPort)
			allocatedInRequest[allocatedPort] = true
		}
	}

	// Verify all ports are available (considering proxy/protocol rules)
	for _, port := range ports {
		if port == nil || port.HostPort <= 0 {
			continue
		}
		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}
		conflict, err := s.store.CheckPortAvailability(ctx, int(port.HostPort), protocol, port.ProxyEnabled, server.ProxyHostname, "")
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check port availability: %w", err))
		}
		if conflict != nil {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("port %d/%s: %s (used by %s)", port.HostPort, protocol, conflict.Reason, conflict.Module.Name))
		}
	}

	moduleID := uuid.New().String()

	module := &storage.Module{
		ID:                    moduleID,
		Name:                  msg.Name,
		ServerID:              msg.ServerId,
		TemplateID:            msg.TemplateId,
		NodeID:                server.NodeID,
		Status:                storage.ModuleStatusStopped,
		Config:                msg.Config,
		EnvOverrides:          msg.EnvOverrides,
		VolumeOverrides:       msg.VolumeOverrides,
		Memory:                int(msg.Memory),
		CPULimit:              msg.CpuLimit,
		AutoStart:             msg.AutoStart,
		FollowServerLifecycle: msg.FollowServerLifecycle,
		Detached:              msg.Detached,
		Ports:                 ports,
		Dependencies:          msg.Dependencies,
		HealthCheckInterval:   int(msg.HealthCheckInterval),
		HealthCheckTimeout:    int(msg.HealthCheckTimeout),
		HealthCheckRetries:    int(msg.HealthCheckRetries),
		EventHooks:            msg.EventHooks,
		Metadata:              blueMapModuleMetadata(msg.Metadata, finalizeBlueMap != nil),
		CmdOverride:           msg.CmdOverride,
		AccessUrls:            msg.AccessUrls,
		UID:                   msg.Uid,
		GID:                   msg.Gid,
		InitCommand:           msg.InitCommand,
		InitCommandDelay:      int(msg.InitCommandDelay),
		RestartAfterInit:      msg.RestartAfterInit,
		HostExtensionApproval: hostExtensionApproval,
	}

	// Generate module API token tied to the creating user
	if user := auth.GetUserFromContext(ctx); user != nil {
		module.CreatedBy = user.ID
		if s.authManager != nil {
			plaintext, token, err := s.authManager.GenerateModuleToken(ctx, user.ID, msg.Name, moduleID)
			if err != nil {
				s.log.Error("Failed to generate module token: %v", err)
			} else {
				module.TokenID = token.ID
				module.TokenPlaintext = plaintext
			}
		}
	}

	// Use template defaults for access URLs if not provided
	if len(module.AccessUrls) == 0 {
		module.AccessUrls = template.DefaultAccessUrls
	}

	if module.Memory == 0 {
		if template.DefaultMemory > 0 {
			module.Memory = template.DefaultMemory
		} else {
			module.Memory = 512 // Default 512MB
		}
	}

	if module.UID == "" && template.DefaultUID != "" {
		module.UID = template.DefaultUID
	}
	if module.GID == "" && template.DefaultGID != "" {
		module.GID = template.DefaultGID
	}
	if module.InitCommand == "" && template.DefaultInitCommand != "" {
		module.InitCommand = template.DefaultInitCommand
	}
	if module.InitCommandDelay == 0 && template.DefaultInitCommandDelay > 0 {
		module.InitCommandDelay = template.DefaultInitCommandDelay
	}
	if !module.RestartAfterInit && template.DefaultRestartAfterInit {
		module.RestartAfterInit = template.DefaultRestartAfterInit
	}

	if finalizeBlueMap != nil && msg.Metadata[bluemapsetup.ManagedWebappMetadataKey] == storage.BlueMapWebappReady {
		module.ManagedBlueMapWebapp = storage.BlueMapWebappPending
	}
	if err := s.store.CreateModule(ctx, module); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create module: %w", err))
	}
	if finalizeBlueMap != nil {
		if commitErr := finalizeBlueMap(true, module.ID); commitErr != nil {
			// A seeded install stays pending for a guarded retry. The previous
			// managed path rolls back the just-created row.
			return nil, blueMapConfigPrecondition(commitErr)
		}
		if module.ManagedBlueMapWebapp == storage.BlueMapWebappPending {
			module.ManagedBlueMapWebapp = storage.BlueMapWebappConfiguredPhase(msg.StartImmediately)
		}
	} else {
		reservation := moduleReservation
		moduleReservation = nil
		go s.createModuleContainer(module.ID, msg.StartImmediately, reservation)
	}

	createdByUsername := s.resolveCreatedByUsername(ctx, module.CreatedBy)
	return connect.NewResponse(&v1.CreateModuleResponse{
		Module: dbModuleToProto(module, server.Name, template.Name, server.ProxyHostname, createdByUsername),
	}), nil
}

func (s *ModuleService) createModuleContainer(moduleID string, startImmediately bool, reservation *moduleLifecycleReservation) {
	if err := s.moduleManager.CreateAndStartModuleReserved(context.Background(), moduleID, startImmediately, reservation); err != nil {
		s.log.Error("Failed to create module container: %v", err)
	}
}

// moduleLifecycleError maps the manager's fail-closed gate refusals onto
// retryable RPC codes. A mutation during an archive export did not run.
func moduleLifecycleError(err error) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	switch {
	case errors.Is(err, module.ErrModuleArchiveExport):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("a server archive export is in progress; retry after it finishes"))
	case errors.Is(err, module.ErrStagedPublication):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("a staged update is applying to this server, or a backup restore is replacing its data; retry after it finishes"))
	case errors.Is(err, module.ErrModuleLifecycleInFlight):
		return connect.NewError(connect.CodeAborted, errors.New("another module lifecycle operation is in progress; retry"))
	case errors.Is(err, docker.ErrManagedBlueMapWebMount), errors.Is(err, docker.ErrManagedBlueMapImage), errors.Is(err, docker.ErrManagedBlueMapContainerOwnership):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

func (s *ModuleService) UpdateModule(ctx context.Context, req *connect.Request[v1.UpdateModuleRequest]) (*connect.Response[v1.UpdateModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	module, err := s.store.GetModule(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}

	// Updating a module created with the named host-extension profile reuses
	// the elevated grant, whether the change is applied now or staged for the
	// next restart. Decide before any stage row, lifecycle reservation, or
	// asynchronous recreate exists.
	if err := s.requireModuleConfinementException(ctx, module.ID); err != nil {
		return nil, err
	}

	template, err := s.store.GetModuleTemplate(ctx, module.TemplateID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}
	hostExtensionApproval, err := hostExtensionApprovalFor(ctx, template)
	if err != nil {
		return nil, err
	}

	module, transition, err := s.beginManagedBlueMapStart(ctx, module)
	if err != nil {
		return nil, err
	}
	defer func() { transition.Release() }()

	needsRecreate := false
	before := moduleScalars{
		Name:                  module.Name,
		Config:                module.Config,
		EnvOverrides:          module.EnvOverrides,
		VolumeOverrides:       module.VolumeOverrides,
		Memory:                module.Memory,
		CPULimit:              module.CPULimit,
		CmdOverride:           module.CmdOverride,
		UID:                   module.UID,
		GID:                   module.GID,
		AutoStart:             module.AutoStart,
		FollowServerLifecycle: module.FollowServerLifecycle,
		Detached:              module.Detached,
		InitCommand:           module.InitCommand,
		InitCommandDelay:      module.InitCommandDelay,
		RestartAfterInit:      module.RestartAfterInit,
	}

	// Update fields if provided
	if msg.Name != nil {
		module.Name = *msg.Name
	}
	if msg.Config != nil {
		module.Config = *msg.Config
	}
	if msg.EnvOverrides != nil {
		if *msg.EnvOverrides != module.EnvOverrides {
			module.EnvOverrides = *msg.EnvOverrides
			needsRecreate = true
		}
	}
	if msg.VolumeOverrides != nil {
		if bluemapsetup.UsesManagedWebapp(module) {
			server, err := s.store.GetServer(ctx, module.ServerID)
			if err != nil {
				return nil, rowReadError(ctx, s.log, err, "server", "renderer server not found")
			}
			if err := docker.ValidateManagedBlueMapWebOverride(*msg.VolumeOverrides, server.DataPath); err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err)
			}
		}
		if *msg.VolumeOverrides != module.VolumeOverrides {
			module.VolumeOverrides = *msg.VolumeOverrides
			needsRecreate = true
		}
	}
	if msg.Memory != nil {
		if int(*msg.Memory) != module.Memory {
			module.Memory = int(*msg.Memory)
			needsRecreate = true
		}
	}
	if msg.CpuLimit != nil {
		module.CPULimit = *msg.CpuLimit
	}
	if msg.AutoStart != nil {
		module.AutoStart = *msg.AutoStart
	}
	if msg.FollowServerLifecycle != nil {
		module.FollowServerLifecycle = *msg.FollowServerLifecycle
	}
	if msg.Detached != nil {
		module.Detached = *msg.Detached
	}
	if len(msg.Ports) > 0 {
		// Get server for hostname context
		server, err := s.store.GetServer(ctx, module.ServerID)
		if err != nil {
			return nil, serverReadError(ctx, s.log, err)
		}

		// Validate new ports are available (excluding current module)
		for _, port := range msg.Ports {
			if port == nil || port.HostPort == 0 {
				continue
			}
			protocol := port.Protocol
			if protocol == "" {
				protocol = "tcp"
			}
			conflict, err := s.store.CheckPortAvailability(ctx, int(port.HostPort), protocol, port.ProxyEnabled, server.ProxyHostname, module.ID)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check port availability: %w", err))
			}
			if conflict != nil {
				return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("port %d/%s: %s (used by %s)", port.HostPort, protocol, conflict.Reason, conflict.Module.Name))
			}
		}

		module.Ports = msg.Ports
		needsRecreate = true
	}
	if len(msg.Dependencies) > 0 {
		module.Dependencies = msg.Dependencies
	}
	if msg.HealthCheckInterval != nil {
		module.HealthCheckInterval = int(*msg.HealthCheckInterval)
	}
	if msg.HealthCheckTimeout != nil {
		module.HealthCheckTimeout = int(*msg.HealthCheckTimeout)
	}
	if msg.HealthCheckRetries != nil {
		module.HealthCheckRetries = int(*msg.HealthCheckRetries)
	}
	if len(msg.EventHooks) > 0 {
		module.EventHooks = msg.EventHooks
	}
	if len(msg.Metadata) > 0 {
		module.Metadata = blueMapModuleMetadata(msg.Metadata, isManagedBlueMapModule(module))
	}
	if msg.CmdOverride != nil {
		if *msg.CmdOverride != module.CmdOverride {
			module.CmdOverride = *msg.CmdOverride
			needsRecreate = true
		}
	}
	if len(msg.AccessUrls) > 0 {
		module.AccessUrls = msg.AccessUrls
	}
	if msg.Uid != nil {
		if *msg.Uid != module.UID {
			module.UID = *msg.Uid
			needsRecreate = true
		}
	}
	if msg.Gid != nil {
		if *msg.Gid != module.GID {
			module.GID = *msg.Gid
			needsRecreate = true
		}
	}
	if msg.InitCommand != nil {
		module.InitCommand = *msg.InitCommand
	}
	if msg.InitCommandDelay != nil {
		module.InitCommandDelay = int(*msg.InitCommandDelay)
	}
	if msg.RestartAfterInit != nil {
		module.RestartAfterInit = *msg.RestartAfterInit
	}

	// A successful authorized update refreshes the marker for the current
	// template/profile, whether the fields are applied now or staged.
	if hostExtensionApproval != "" {
		module.HostExtensionApproval = hostExtensionApproval
	}

	if msg.GetStage() {
		if len(msg.Ports) > 0 || len(msg.Dependencies) > 0 || len(msg.EventHooks) > 0 || len(msg.Metadata) > 0 || len(msg.AccessUrls) > 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("stage this module change without ports, dependencies, hooks, metadata, or access URLs"))
		}
		fields := stagedModuleFields(before, module)
		if len(fields) == 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no stageable module change"))
		}
		server, err := s.store.GetServer(ctx, module.ServerID)
		if err != nil {
			return nil, serverReadError(ctx, s.log, err)
		}
		if _, err := staging.StageModuleChange(ctx, s.store, server, module.ID, "module "+module.Name, needsRecreate, fields, s.storageResolver); err != nil {
			if nodestorage.IsUnavailable(err) {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			if errors.Is(err, storage.ErrUpdateBatchConflict) {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err)
			}
			// An owner of the data path refuses the stage before it writes.
			return nil, moduleLifecycleError(err)
		}
		if hostExtensionApproval != "" {
			if err := s.store.UpdateModuleHostExtensionApproval(ctx, module.ID, hostExtensionApproval); err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to persist host-extension approval: %w", err))
			}
		}
		fresh, err := s.store.GetModule(ctx, module.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		return connect.NewResponse(&v1.UpdateModuleResponse{
			Module: s.moduleProto(ctx, fresh),
			Staged: true,
		}), nil
	}

	// Reserve the module lifecycle before the update is acknowledged when its
	// asynchronous recreate will mutate the container. The reservation is
	// handed to that worker, so an export cannot slip into the window between
	// the response and the recreate.
	var moduleReservation *moduleLifecycleReservation
	if needsRecreate {
		moduleReservation, err = s.moduleManager.ReserveModuleLifecycle(ctx, module.ServerID)
		if err != nil {
			return nil, moduleLifecycleError(err)
		}
		defer func() {
			if moduleReservation != nil {
				moduleReservation.Release()
			}
		}()
	}

	if err := s.store.UpdateModule(ctx, module); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update module: %w", err))
	}

	// Recreate container if needed
	if needsRecreate && module.ContainerID != "" {
		// The managed update already owns the assignment. Hand the same
		// transition to recreation, so the async worker cannot start on a
		// node that changed after the update's eligibility check.
		workerTransition := transition
		transition = nil
		reservation := moduleReservation
		moduleReservation = nil
		go func(moduleID string) {
			defer workerTransition.Release()
			bgCtx := context.Background()
			if workerTransition != nil {
				var cancel context.CancelFunc
				bgCtx, cancel = context.WithTimeout(bgCtx, s.managedBlueMapTimeout())
				defer cancel()
			}
			if err := s.moduleManager.RecreateModuleReserved(bgCtx, moduleID, reservation); err != nil {
				s.log.Error("Failed to recreate module container: %v", err)
			}
		}(module.ID)
	}

	// Get enrichment data
	serverName := ""
	serverProxyHostname := ""
	if server, err := s.store.GetServer(ctx, module.ServerID); err == nil {
		serverName = server.Name
		serverProxyHostname = server.ProxyHostname
	}
	templateName := ""
	if template, err := s.store.GetModuleTemplate(ctx, module.TemplateID); err == nil {
		templateName = template.Name
	}

	createdByUsername := s.resolveCreatedByUsername(ctx, module.CreatedBy)
	return connect.NewResponse(&v1.UpdateModuleResponse{
		Module: dbModuleToProto(module, serverName, templateName, serverProxyHostname, createdByUsername),
	}), nil
}

type moduleScalars struct {
	Name                  string
	Config                string
	EnvOverrides          string
	VolumeOverrides       string
	Memory                int
	CPULimit              float64
	CmdOverride           string
	UID                   string
	GID                   string
	AutoStart             bool
	FollowServerLifecycle bool
	Detached              bool
	InitCommand           string
	InitCommandDelay      int
	RestartAfterInit      bool
}

func stagedModuleFields(before moduleScalars, module *storage.Module) map[string]staging.ModuleField {
	fields := map[string]staging.ModuleField{}
	if before.Name != module.Name {
		fields["name"] = staging.ModuleField{Base: before.Name, Value: module.Name}
	}
	if before.Config != module.Config {
		fields["config"] = staging.ModuleField{Base: before.Config, Value: module.Config}
	}
	if before.EnvOverrides != module.EnvOverrides {
		fields["env_overrides"] = staging.ModuleField{Base: before.EnvOverrides, Value: module.EnvOverrides}
	}
	if before.VolumeOverrides != module.VolumeOverrides {
		fields["volume_overrides"] = staging.ModuleField{Base: before.VolumeOverrides, Value: module.VolumeOverrides}
	}
	if before.Memory != module.Memory {
		fields["memory"] = staging.ModuleField{Base: before.Memory, Value: module.Memory}
	}
	if before.CPULimit != module.CPULimit {
		fields["cpu_limit"] = staging.ModuleField{Base: before.CPULimit, Value: module.CPULimit}
	}
	if before.CmdOverride != module.CmdOverride {
		fields["cmd_override"] = staging.ModuleField{Base: before.CmdOverride, Value: module.CmdOverride}
	}
	if before.UID != module.UID {
		fields["uid"] = staging.ModuleField{Base: before.UID, Value: module.UID}
	}
	if before.GID != module.GID {
		fields["gid"] = staging.ModuleField{Base: before.GID, Value: module.GID}
	}
	if before.AutoStart != module.AutoStart {
		fields["auto_start"] = staging.ModuleField{Base: before.AutoStart, Value: module.AutoStart}
	}
	if before.FollowServerLifecycle != module.FollowServerLifecycle {
		fields["follow_server_lifecycle"] = staging.ModuleField{Base: before.FollowServerLifecycle, Value: module.FollowServerLifecycle}
	}
	if before.Detached != module.Detached {
		fields["detached"] = staging.ModuleField{Base: before.Detached, Value: module.Detached}
	}
	if before.InitCommand != module.InitCommand {
		fields["init_command"] = staging.ModuleField{Base: before.InitCommand, Value: module.InitCommand}
	}
	if before.InitCommandDelay != module.InitCommandDelay {
		fields["init_command_delay"] = staging.ModuleField{Base: before.InitCommandDelay, Value: module.InitCommandDelay}
	}
	if before.RestartAfterInit != module.RestartAfterInit {
		fields["restart_after_init"] = staging.ModuleField{Base: before.RestartAfterInit, Value: module.RestartAfterInit}
	}
	return fields
}

func (s *ModuleService) moduleProto(ctx context.Context, module *storage.Module) *v1.Module {
	serverName := ""
	serverProxyHostname := ""
	if server, err := s.store.GetServer(ctx, module.ServerID); err == nil {
		serverName = server.Name
		serverProxyHostname = server.ProxyHostname
	}
	templateName := ""
	if template, err := s.store.GetModuleTemplate(ctx, module.TemplateID); err == nil {
		templateName = template.Name
	}
	return dbModuleToProto(module, serverName, templateName, serverProxyHostname, s.resolveCreatedByUsername(ctx, module.CreatedBy))
}

func (s *ModuleService) DeleteModule(ctx context.Context, req *connect.Request[v1.DeleteModuleRequest]) (*connect.Response[v1.DeleteModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	if err := s.moduleManager.DeleteModule(ctx, msg.Id); err != nil {
		return nil, moduleLifecycleError(fmt.Errorf("failed to delete module: %w", err))
	}

	return connect.NewResponse(&v1.DeleteModuleResponse{}), nil
}

// Lifecycle operations

func (s *ModuleService) StartModule(ctx context.Context, req *connect.Request[v1.StartModuleRequest]) (*connect.Response[v1.StartModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	module, err := s.store.GetModule(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}

	// Every start may provision a container from the template: with no stored
	// container this RPC creates one, and with a stale stored ID the manager
	// clears the ID and recreates it. Both re-apply the template's confinement
	// profile, so the named exception needs the same grant as CreateModule
	// before either manager call is made.
	if err := s.requireModuleConfinementException(ctx, module.ID); err != nil {
		return nil, err
	}
	// The user grant covers any container this start provisions when the
	// stored id is empty or stale. Background/event-hook starts never carry
	// this context marker and must present the persisted approval instead.
	ctx = s.withHostExtensionGrant(ctx)

	module, transition, err := s.beginManagedBlueMapStart(ctx, module)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	// If no container exists, create one first
	if module.ContainerID == "" {
		if err := s.moduleManager.CreateAndStartModule(ctx, msg.Id, true); err != nil {
			return nil, moduleLifecycleError(fmt.Errorf("failed to create and start module: %w", err))
		}
	} else {
		if err := s.moduleManager.StartModule(ctx, msg.Id); err != nil {
			return nil, moduleLifecycleError(fmt.Errorf("failed to start module: %w", err))
		}
	}

	return connect.NewResponse(&v1.StartModuleResponse{
		Status: "started",
	}), nil
}

func (s *ModuleService) StopModule(ctx context.Context, req *connect.Request[v1.StopModuleRequest]) (*connect.Response[v1.StopModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	if err := s.moduleManager.StopModule(ctx, msg.Id); err != nil {
		return nil, moduleLifecycleError(fmt.Errorf("failed to stop module: %w", err))
	}

	return connect.NewResponse(&v1.StopModuleResponse{
		Status: "stopped",
	}), nil
}

func (s *ModuleService) RestartModule(ctx context.Context, req *connect.Request[v1.RestartModuleRequest]) (*connect.Response[v1.RestartModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	// Restart stops the module and its start step rebuilds a missing or stale
	// container from the template, re-applying the template's confinement
	// profile. Decide the named exception before the transition or any manager
	// call so a denial cannot be masked by stop/start work.
	if err := s.requireModuleConfinementException(ctx, msg.Id); err != nil {
		return nil, err
	}
	// The user grant covers the start step's rebuild of a missing or stale
	// container. A marker refresh is reserved for create/update/stage/recreate.
	ctx = s.withHostExtensionGrant(ctx)

	transition, err := s.guardManagedBlueMapStart(ctx, msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()
	if err := s.moduleManager.RestartModule(ctx, msg.Id); err != nil {
		return nil, moduleLifecycleError(fmt.Errorf("failed to restart module: %w", err))
	}

	return connect.NewResponse(&v1.RestartModuleResponse{
		Status: "restarted",
	}), nil
}

func (s *ModuleService) RecreateModule(ctx context.Context, req *connect.Request[v1.RecreateModuleRequest]) (*connect.Response[v1.RecreateModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	transition, err := s.guardManagedBlueMapStart(ctx, msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()
	// Recreation provisions a new container from the template, re-requesting
	// its confinement exception, so the create-time grant must hold here too.
	if err := s.requireModuleConfinementException(ctx, msg.Id); err != nil {
		return nil, err
	}
	// This is a fresh authorized grant: refresh the persisted marker before
	// the manager decides whether the recreate may proceed.
	if err := s.refreshHostExtensionApproval(ctx, msg.Id); err != nil {
		return nil, err
	}
	if err := s.moduleManager.RecreateModule(ctx, msg.Id); err != nil {
		return nil, moduleLifecycleError(fmt.Errorf("failed to recreate module: %w", err))
	}

	return connect.NewResponse(&v1.RecreateModuleResponse{
		Status: "recreated",
	}), nil
}

// Logs and status

func (s *ModuleService) GetModuleLogs(ctx context.Context, req *connect.Request[v1.GetModuleLogsRequest]) (*connect.Response[v1.GetModuleLogsResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}

	module, err := s.store.GetModule(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}

	if module.ContainerID == "" {
		return connect.NewResponse(&v1.GetModuleLogsResponse{
			Logs:  []*v1.LogEntry{},
			Total: 0,
		}), nil
	}

	tail := int(msg.Tail)
	if tail == 0 {
		tail = 100
	}

	// Get structured log entries from the log streamer if available
	var protoLogs []*v1.LogEntry
	if s.logStreamer != nil {
		protoLogs = s.logStreamer.GetLogs(module.ContainerID, tail)
	}

	return connect.NewResponse(&v1.GetModuleLogsResponse{
		Logs:  protoLogs,
		Total: int32(len(protoLogs)),
	}), nil
}

func (s *ModuleService) GetNextAvailableModulePort(ctx context.Context, req *connect.Request[v1.GetNextAvailableModulePortRequest]) (*connect.Response[v1.GetNextAvailableModulePortResponse], error) {
	port, err := s.moduleManager.AllocateModulePort(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}

	usedPorts, err := s.moduleManager.GetUsedModulePorts(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	var protoUsedPorts []*v1.UsedPort
	for _, p := range usedPorts {
		protoUsedPorts = append(protoUsedPorts, &v1.UsedPort{
			Port:  int32(p),
			InUse: true,
		})
	}

	return connect.NewResponse(&v1.GetNextAvailableModulePortResponse{
		Port:      int32(port),
		UsedPorts: protoUsedPorts,
	}), nil
}

// GetAvailableAliases returns all available aliases for module/template configuration
func (s *ModuleService) GetAvailableAliases(ctx context.Context, req *connect.Request[v1.GetAvailableAliasesRequest]) (*connect.Response[v1.GetAvailableAliasesResponse], error) {
	msg := req.Msg

	// Build alias context from request
	aliasCtx := alias.NewContext()
	aliasCtx.Config = s.config

	// Get server context if provided
	if msg.ServerId != nil && *msg.ServerId != "" {
		if server, err := s.store.GetServer(ctx, *msg.ServerId); err == nil {
			aliasCtx.Server = server
			// Also get server config for server.config.* aliases
			if serverConfig, err := s.store.GetServerConfig(ctx, *msg.ServerId); err == nil {
				aliasCtx.ServerConfig = serverConfig
			}
		}
	}

	// Get module context if provided
	if msg.ModuleId != nil && *msg.ModuleId != "" {
		if mod, err := s.store.GetModule(ctx, *msg.ModuleId); err == nil {
			aliasCtx.Module = mod
		}
	}

	// Get all available aliases dynamically using reflection
	availableAliases := alias.GetAvailableAliases(aliasCtx)

	// Convert to proto messages
	var protoAliases []*v1.AliasInfo
	for _, a := range availableAliases {
		protoAliases = append(protoAliases, &v1.AliasInfo{
			Alias:        a.Alias,
			Description:  a.Description,
			Category:     aliasCategoryToProto(a.Category),
			ExampleValue: a.ExampleValue,
		})
	}

	return connect.NewResponse(&v1.GetAvailableAliasesResponse{
		Aliases: protoAliases,
	}), nil
}

// Get all aliases with resolved values for ctx
func (s *ModuleService) GetResolvedAliases(ctx context.Context, req *connect.Request[v1.GetResolvedAliasesRequest]) (*connect.Response[v1.GetResolvedAliasesResponse], error) {
	msg := req.Msg
	aliasCtx := alias.NewContext()
	aliasCtx.Config = s.config

	if msg.ServerId != nil && *msg.ServerId != "" {
		if server, err := s.store.GetServer(ctx, *msg.ServerId); err == nil {
			aliasCtx.Server = server
			if serverConfig, err := s.store.GetServerConfig(ctx, *msg.ServerId); err == nil {
				aliasCtx.ServerConfig = serverConfig
			}
		}
	}

	if msg.ModuleId != nil && *msg.ModuleId != "" {
		if mod, err := s.store.GetModule(ctx, *msg.ModuleId); err == nil {
			aliasCtx.Module = mod
			if siblings, err := s.store.ListServerModules(ctx, mod.ServerID); err == nil {
				aliasCtx.Modules = make(map[string]*storage.Module)
				for _, sib := range siblings {
					aliasCtx.Modules[sib.Name] = sib
				}
			}
		}
	}

	resolved := alias.GetResolvedAliases(aliasCtx)
	return connect.NewResponse(&v1.GetResolvedAliasesResponse{Aliases: resolved}), nil
}

// aliasCategoryToProto converts internal alias category to proto enum
func aliasCategoryToProto(c alias.Category) v1.AliasCategory {
	switch c {
	case alias.CategoryServer:
		return v1.AliasCategory_ALIAS_CATEGORY_SERVER
	case alias.CategoryModule:
		return v1.AliasCategory_ALIAS_CATEGORY_MODULE
	case alias.CategorySpecial:
		return v1.AliasCategory_ALIAS_CATEGORY_SPECIAL
	default:
		return v1.AliasCategory_ALIAS_CATEGORY_UNSPECIFIED
	}
}
