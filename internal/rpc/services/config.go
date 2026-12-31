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
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

var _ carbonpanelv1connect.ConfigServiceHandler = (*ConfigService)(nil)

type ConfigService struct {
	store           *storage.Store
	config          *config.Config
	docker          *docker.Client
	pool            *docker.ClientPool
	storageResolver *nodestorage.Resolver
	admission       *serverruntime.AdmissionCoordinator
	log             *logger.Logger
	enforcer        BatchAuthorizer
}

// BatchAuthorizer is the RBAC seam used to require server runtime access for
// runtime items in the shared update batch. *rbac.Enforcer satisfies it.
type BatchAuthorizer interface {
	Enforce(roles []string, resource, action, objectID string) (bool, error)
}

// SetEnforcer supplies the RBAC seam used for per-domain runtime item
// authorization. A config grant alone must not expose or discard a runtime
// item, so runtime rows need servers/update in addition to the shared batch
// endpoint's server_config permission.
func (s *ConfigService) SetEnforcer(enforcer BatchAuthorizer) {
	s.enforcer = enforcer
}

// SetStorageResolver supplies the instance-owned node storage resolver.
func (s *ConfigService) SetStorageResolver(resolver *nodestorage.Resolver) {
	s.storageResolver = resolver
}

// SetAdmissionCoordinator supplies the shared in-process start gate. Config
// recreation can start a replacement container, so it contends with ordinary
// starts on the same node (OSS-405).
func (s *ConfigService) SetAdmissionCoordinator(c *serverruntime.AdmissionCoordinator) {
	if c != nil {
		s.admission = c
	}
}

type configContainerRecreator interface {
	RecreateContainer(context.Context, string, *storage.Server, *storage.ServerConfig) (*docker.RecreateContainerResult, error)
}

// Creates new config service
func NewConfigService(store *storage.Store, cfg *config.Config, dockerCli *docker.Client, pool *docker.ClientPool, log *logger.Logger) *ConfigService {
	if pool == nil && dockerCli != nil {
		pool = docker.NewClientPool(store, dockerCli, log)
	}
	return &ConfigService{
		store:     store,
		config:    cfg,
		docker:    dockerCli,
		pool:      pool,
		admission: serverruntime.NewAdmissionCoordinator(),
		log:       log,
	}
}

// Gets server config
func (s *ConfigService) GetServerConfig(ctx context.Context, req *connect.Request[v1.GetServerConfigRequest]) (*connect.Response[v1.GetServerConfigResponse], error) {
	msg := req.Msg

	// Get server to ensure it exists
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// Ensure config is synced with server
	if err := s.store.SyncServerConfigWithServer(ctx, server); err != nil {
		s.log.Error("Failed to sync server config: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to sync server configuration"))
	}

	// Get the synced config
	config, err := s.store.GetServerConfig(ctx, msg.ServerId)
	if err != nil {
		s.log.Error("Failed to get server config: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get server configuration"))
	}

	// Convert to categorized format
	categories, err := buildConfigCategories(config)
	if err != nil {
		s.log.Error("Failed to build config categories: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}

	return connect.NewResponse(&v1.GetServerConfigResponse{
		Categories: categories,
	}), nil
}

// Updates server config
func (s *ConfigService) UpdateServerConfig(ctx context.Context, req *connect.Request[v1.UpdateServerConfigRequest]) (*connect.Response[v1.UpdateServerConfigResponse], error) {
	transition, err := beginServerLifecycleTransition(req.Msg.ServerId)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	msg := req.Msg

	// Get server info
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// Scheduling stays available while the instance is active: these branches
	// write only the staged batch and never touch the live config or Docker.
	if msg.GetUpdateBatchWindow() {
		config, err := s.liveServerConfig(ctx, msg.ServerId)
		if err != nil {
			return nil, err
		}
		return s.updateBatchWindow(ctx, config, msg)
	}

	if msg.GetStage() {
		config, err := s.liveServerConfig(ctx, msg.ServerId)
		if err != nil {
			return nil, err
		}
		return s.stageServerConfig(ctx, config, msg)
	}

	// An immediate write can recreate the container. Refuse it under the
	// lifecycle transition before reading (or creating) the config row, applying
	// validation, or touching Docker when the owning node cannot confirm a stop.
	if err := s.confirmStoppedForImmediateConfig(ctx, server); err != nil {
		return nil, err
	}

	// Report a config that cannot be read as that, before anything is written.
	if _, err := s.liveServerConfig(ctx, msg.ServerId); err != nil {
		return nil, err
	}

	// Apply the updates to the config as it is now, not to an earlier read.
	// Take the server from the same moment, so that a recreation does not mix
	// an earlier server with a later config.
	var config *storage.ServerConfig
	var updateErr error
	if err := s.store.Transaction(ctx, func(tx *storage.Store) error {
		var err error
		config, err = tx.ChangeServerConfig(ctx, msg.ServerId, func(config *storage.ServerConfig) error {
			updateErr = applyConfigUpdates(config, msg.Updates)
			return updateErr
		})
		if err != nil {
			return err
		}
		server, err = tx.GetServer(ctx, msg.ServerId)
		return err
	}); err != nil {
		if updateErr != nil {
			s.log.Error("Failed to apply config updates: %v", updateErr)
			return nil, connect.NewError(connect.CodeInvalidArgument, updateErr)
		}
		s.log.Error("Failed to save server config: %v", err)
		if errors.Is(err, storage.ErrStagedModVersionChange) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to save server configuration"))
	}

	// If server has a container, we need to recreate it to apply a new env
	if server.ContainerID != "" {
		if err := s.recreateContainer(ctx, server, config); err != nil {
			s.log.Error("Config saved but container recreation failed: %v", err)
			var refusal *serverruntime.AdmissionError
			if errors.As(err, &refusal) {
				code := connect.CodeUnavailable
				if refusal.Kind == serverruntime.InvalidNode {
					code = connect.CodeFailedPrecondition
				}
				return nil, connect.NewError(code, err)
			}
			if errors.Is(err, context.Canceled) {
				return nil, connect.NewError(connect.CodeCanceled, fmt.Errorf("node %s start admission: %w", server.NodeID, err))
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("node %s start admission: %w", server.NodeID, err))
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("configuration saved but container recreation failed: %w", err))
		}
	}

	// Return updated config
	categories, err := buildConfigCategories(config)
	if err != nil {
		s.log.Error("Failed to build config categories: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}

	return connect.NewResponse(&v1.UpdateServerConfigResponse{
		Categories: categories,
	}), nil
}

// liveServerConfig reads the persisted config and builds the default value when
// its record is absent. It never writes to the server or Docker.
func (s *ConfigService) liveServerConfig(ctx context.Context, serverID string) (*storage.ServerConfig, error) {
	config, err := s.store.GetServerConfig(ctx, serverID)
	if err == nil {
		return config, nil
	}
	if errors.Is(err, storage.ErrServerConfigNotFound) {
		return s.store.CreateDefaultServerConfig(serverID), nil
	}
	s.log.Error("Failed to get server config: %v", err)
	return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get server configuration"))
}

// confirmStoppedForImmediateConfig is the direct-admission gate for an
// immediate Configuration save. The stored status is only a claim: a paused,
// deep-sleeping, starting, stopping or errored instance is not stopped, and a
// container that still exists must also be observed stopped on its owning
// node. Scheduling is the supported path while an instance is active.
func (s *ConfigService) confirmStoppedForImmediateConfig(ctx context.Context, server *storage.Server) error {
	if server == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("server is required"))
	}
	if server.Status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"server %s is %q; immediate configuration changes require a confirmed stop. Schedule these changes instead",
			server.ID, server.Status))
	}
	// A confirmed-stopped server with no container has nothing to recreate or
	// restart; the write is database-only.
	if server.ContainerID == "" {
		return nil
	}
	if s.pool == nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped: docker client pool is not configured", server.ID))
	}
	dockerCli, err := s.pool.GetClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		if err == nil {
			err = errors.New("no Docker client available")
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped on node %s: %w", server.ID, server.NodeID, err))
	}
	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped: %w", server.ID, err))
	}
	if status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"server %s is not confirmed stopped (container state %q); immediate configuration changes require a confirmed stop. Schedule these changes instead",
			server.ID, status))
	}
	return nil
}

// Gets global settings
func (s *ConfigService) GetGlobalSettings(ctx context.Context, req *connect.Request[v1.GetGlobalSettingsRequest]) (*connect.Response[v1.GetGlobalSettingsResponse], error) {
	config, _, err := s.store.GetGlobalSettings(ctx)
	if err != nil {
		s.log.Error("Failed to get global settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get global settings"))
	}

	categories, err := buildConfigCategories(config)
	if err != nil {
		s.log.Error("Failed to build config categories: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}

	return connect.NewResponse(&v1.GetGlobalSettingsResponse{
		Categories: categories,
	}), nil
}

// Updates global settings
func (s *ConfigService) UpdateGlobalSettings(ctx context.Context, req *connect.Request[v1.UpdateGlobalSettingsRequest]) (*connect.Response[v1.UpdateGlobalSettingsResponse], error) {
	msg := req.Msg
	config, _, err := s.store.GetGlobalSettings(ctx)
	if err != nil {
		s.log.Error("Failed to get global settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get global settings"))
	}

	if err := applyConfigUpdates(config, msg.Updates); err != nil {
		s.log.Error("Failed to apply config updates: %v", err)
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("failed to apply configuration updates"))
	}

	if err := s.store.UpdateGlobalSettings(ctx, config); err != nil {
		s.log.Error("Failed to save global settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to save global settings"))
	}

	categories, err := buildConfigCategories(config)
	if err != nil {
		s.log.Error("Failed to build config categories: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}

	return connect.NewResponse(&v1.UpdateGlobalSettingsResponse{
		Categories: categories,
	}), nil
}

// SyncGlobalSettingsToServers propagates global defaults (like Ops and Whitelist) to all existing servers
func (s *ConfigService) SyncGlobalSettingsToServers(ctx context.Context, req *connect.Request[v1.SyncGlobalSettingsToServersRequest]) (*connect.Response[v1.SyncGlobalSettingsToServersResponse], error) {
	globalConfig, _, err := s.store.GetGlobalSettings(ctx)
	if err != nil {
		s.log.Error("Failed to get global settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get global settings"))
	}

	servers, err := s.store.ListServers(ctx)
	if err != nil {
		s.log.Error("Failed to list servers: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list servers"))
	}

	opsAndWhitelistOnly := req.Msg.OpsAndWhitelistOnly
	updatedCount := 0

	for _, srv := range servers {
		wrote, err := s.syncGlobalServerConfig(ctx, srv.ID, globalConfig, opsAndWhitelistOnly)
		if err != nil {
			s.log.Error("Failed to save synced config for server %s: %v", srv.Name, err)
			continue
		}
		if wrote {
			updatedCount++
		}
	}

	msg := fmt.Sprintf("Successfully synced default settings to %d server(s)", updatedCount)
	s.log.Info("%s", msg)
	return connect.NewResponse(&v1.SyncGlobalSettingsToServersResponse{
		UpdatedServersCount: int32(updatedCount),
		Message:             msg,
	}), nil
}

func (s *ConfigService) syncGlobalServerConfig(ctx context.Context, serverID string, defaults *storage.ServerConfig, opsAndWhitelistOnly bool) (bool, error) {
	transition, err := beginServerLifecycleTransition(serverID)
	if err != nil {
		return false, err
	}
	defer transition.Release()

	config, err := s.store.GetServerConfig(ctx, serverID)
	if errors.Is(err, storage.ErrServerConfigNotFound) {
		config = s.store.CreateDefaultServerConfig(serverID)
	} else if err != nil {
		return false, err
	}

	var fields []string
	global := reflect.ValueOf(defaults).Elem()
	target := reflect.ValueOf(config).Elem()
	for i := 0; i < target.NumField(); i++ {
		name := target.Type().Field(i).Name
		switch name {
		case "ID", "ServerID", "UpdatedAt", "Server", "RCONPassword",
			"Type", "Version", "Memory", "InitMemory", "MaxMemory", "ServerPort", "MaxPlayers":
			continue
		case "Ops", "OpsFile", "ExistingOpsFile", "UserAPIProvider", "EnableWhitelist",
			"Whitelist", "WhitelistFile", "OverrideWhitelist", "ExistingWhitelistFile", "EnforceWhitelist":
			// These fields also participate in an ops/whitelist-only sync.
		default:
			if opsAndWhitelistOnly {
				continue
			}
		}
		value := global.Field(i)
		if value.Kind() == reflect.Pointer && !value.IsNil() {
			target.Field(i).Set(value)
			fields = append(fields, name)
		}
	}
	return s.store.SaveSyncedServerConfig(ctx, config, fields)
}

// ValidateProviderKey checks a content-provider credential against its upstream
// API without storing it. The shared indexers operation owns the behavior; the
// RPC keeps provider-side outcomes as a soft result (valid/message) and never
// turns them into connect errors, matching the legacy REST adapter.
func (s *ConfigService) ValidateProviderKey(ctx context.Context, req *connect.Request[v1.ValidateProviderKeyRequest]) (*connect.Response[v1.ValidateProviderKeyResponse], error) {
	result := indexers.ValidateProviderKey(ctx, req.Msg.GetProvider(), req.Msg.GetApiKey(), req.Msg.GetUserAgent())
	return connect.NewResponse(&v1.ValidateProviderKeyResponse{
		Valid:   result.Valid,
		Message: result.Message,
	}), nil
}

// updateBatchWindow retargets the server's one open batch. It never writes a
// config value or touches Docker; an empty batch with no pending item is
// refused by the store so the UI cannot invent a schedule.
func (s *ConfigService) updateBatchWindow(ctx context.Context, config *storage.ServerConfig, msg *v1.UpdateServerConfigRequest) (*connect.Response[v1.UpdateServerConfigResponse], error) {
	if len(msg.GetUpdates()) != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a schedule edit cannot carry config updates"))
	}
	// Rescheduling follows the same per-item-domain permission as reading or
	// discarding the batch: a staged or applied runtime item needs servers/update
	// in addition to the shared server_config grant. Config-only batches keep
	// their existing permission.
	hasRuntime, err := s.openBatchHasRuntimeItems(ctx, msg.ServerId)
	if err != nil {
		return nil, err
	}
	if hasRuntime {
		if err := s.authorizeRuntimeItems(ctx, msg.ServerId); err != nil {
			return nil, err
		}
	}
	window, applyAt, idleMinutes, err := configStageWindow(msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if _, err := s.store.UpdateOpenBatchWindow(ctx, msg.ServerId, msg.GetExpectedBatchId(), window, applyAt, idleMinutes, msg.GetExpectedBatchRevision()); err != nil {
		return nil, connect.NewError(stageErrorCode(err), err)
	}
	categories, err := buildConfigCategories(config)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}
	return connect.NewResponse(&v1.UpdateServerConfigResponse{
		Categories: categories,
		Staged:     true,
	}), nil
}

func (s *ConfigService) stageServerConfig(ctx context.Context, config *storage.ServerConfig, msg *v1.UpdateServerConfigRequest) (*connect.Response[v1.UpdateServerConfigResponse], error) {
	window, applyAt, idleMinutes, err := configStageWindow(msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	copied := *config
	if err := applyConfigUpdates(&copied, msg.Updates); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	desired, err := storage.ServerConfigToMap(&copied)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read server configuration"))
	}
	// Keep explicit values even when they equal this earlier read. The store
	// computes the diff against the live config after admission.
	updates := make(map[string]any, len(msg.Updates))
	for key := range msg.Updates {
		if value, ok := desired[key]; ok {
			updates[key] = value
		}
	}
	if len(updates) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no differences vs current config"))
	}
	_, receipt, err := s.store.StageServerConfigUpdateExpectingRevisionReceipt(ctx, msg.ServerId, updates, window, applyAt, idleMinutes, msg.GetExpectedBatchId(), msg.GetExpectedBatchRevision())
	if err != nil {
		return nil, connect.NewError(stageErrorCode(err), err)
	}
	categories, err := buildConfigCategories(config)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to format configuration"))
	}
	return connect.NewResponse(&v1.UpdateServerConfigResponse{
		Categories:    categories,
		Staged:        true,
		BatchId:       receipt.BatchID,
		BatchRevision: receipt.Revision,
	}), nil
}

func stageErrorCode(err error) connect.Code {
	if errors.Is(err, storage.ErrUpdateBatchConflict) || errors.Is(err, storage.ErrNoOpenUpdateBatch) || errors.Is(err, storage.ErrStagedModVersionChange) {
		return connect.CodeFailedPrecondition
	}
	// A locked database is the store's failure and the request may be sound.
	// It is Internal, as a store error that says "failed to" is below and as
	// an unclassified one is in runtimeStageErrorCode, and not a refusal of
	// the caller's arguments.
	if storage.IsDatabaseLocked(err) {
		return connect.CodeInternal
	}
	if strings.Contains(err.Error(), "server not found") {
		return connect.CodeNotFound
	}
	if strings.Contains(err.Error(), "failed to") {
		return connect.CodeInternal
	}
	return connect.CodeInvalidArgument
}

func configStageWindow(msg *v1.UpdateServerConfigRequest) (storage.UpdateWindow, *time.Time, int, error) {
	switch msg.GetWindow() {
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_UNSPECIFIED, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART:
		return storage.UpdateWindowNextRestart, nil, 0, nil
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_AT_TIME:
		if msg.GetApplyAtUnix() == 0 {
			return "", nil, 0, errors.New("apply time is required")
		}
		at := time.Unix(msg.GetApplyAtUnix(), 0).UTC()
		return storage.UpdateWindowAtTime, &at, 0, nil
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE:
		if msg.GetIdleMinutes() <= 0 {
			return "", nil, 0, errors.New("idle minutes must be positive")
		}
		return storage.UpdateWindowIdle, nil, int(msg.GetIdleMinutes()), nil
	default:
		return "", nil, 0, errors.New("unknown update window")
	}
}

func (s *ConfigService) recreateContainer(ctx context.Context, server *storage.Server, config *storage.ServerConfig) error {
	release, err := s.admission.Acquire(ctx, server.NodeID)
	if err != nil {
		return fmt.Errorf("node %s start admission: %w", server.NodeID, err)
	}
	defer release()

	if s.pool == nil {
		return fmt.Errorf("docker client pool not configured")
	}
	dockerCli, err := s.pool.GetClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		if err == nil {
			err = fmt.Errorf("no docker client available")
		}
		return fmt.Errorf("failed to resolve docker client for node %s: %w", server.NodeID, err)
	}
	serverruntime.PrepareConfig(ctx, s.store, nil, config)
	return recreateServerContainerWithClient(ctx, s.store, dockerCli, s.log, server, config)
}

func recreateServerContainerWithClient(ctx context.Context, store *storage.Store, dockerCli configContainerRecreator, log *logger.Logger, server *storage.Server, config *storage.ServerConfig) error {
	result, recreateErr := serverruntime.Recreate(ctx, store, dockerCli, server, config)
	if recreateErr != nil {
		return fmt.Errorf("failed to recreate container with updated configuration: %w", recreateErr)
	}

	server.ContainerID = result.NewContainerID
	fields := map[string]interface{}{
		"container_id": server.ContainerID,
	}
	if result.WasRunning {
		server.Status = storage.StatusStarting
		now := time.Now()
		server.LastStarted = &now
		fields["last_started"] = now
	} else {
		// Recreating a paused container unpauses its replacement; status helper
		// records it as stopped while preserving an intentional deep-sleep state.
		server.Status = statusAfterContainerRecreation(server.Status, false)
	}
	fields["status"] = server.Status
	if err := store.UpdateServerFields(ctx, server.ID, fields); err != nil {
		return fmt.Errorf("container recreated but server state could not be saved: %w", err)
	}
	if log != nil {
		log.Info("Container recreated with updated configuration")
	}
	return nil
}

// Maps updates w/ reflection
func applyConfigUpdates(config any, updates map[string]string) error {
	configValue := reflect.ValueOf(config).Elem()
	configType := configValue.Type()

	for key, strValue := range updates {
		// Find the field by json tag
		fieldIndex := -1
		for i := 0; i < configType.NumField(); i++ {
			field := configType.Field(i)
			jsonTag := field.Tag.Get("json")
			if jsonTag == key {
				fieldIndex = i
				break
			}
		}

		if fieldIndex == -1 {
			continue // Skip unknown fields
		}

		field := configType.Field(fieldIndex)
		envTag := field.Tag.Get("env")
		if (envTag == "JVM_OPTS" || envTag == "JVM_XX_OPTS" || envTag == "JVM_DD_OPTS" || key == "jvmOpts" || key == "jvmXxOpts" || key == "jvmDdOpts") && strValue != "" {
			if err := docker.ValidateJVMOptions(strValue); err != nil {
				return fmt.Errorf("invalid JVM options for %s: %w", key, err)
			}
		}

		fieldValue := configValue.Field(fieldIndex)
		if !fieldValue.CanSet() {
			continue
		}

		// Unset
		if strValue == "" {
			if fieldValue.Kind() == reflect.Pointer {
				fieldValue.Set(reflect.Zero(fieldValue.Type()))
				continue
			}
			fieldValue.Set(reflect.Zero(fieldValue.Type()))
			continue
		}

		targetType := fieldValue.Type()
		isPtr := targetType.Kind() == reflect.Pointer
		if isPtr {
			targetType = targetType.Elem()
		}

		var val reflect.Value

		switch targetType.Kind() {
		case reflect.String:
			val = reflect.ValueOf(strValue)
		case reflect.Bool:
			b, err := strconv.ParseBool(strValue)
			if err != nil {
				return fmt.Errorf("invalid boolean for key %s: %v", key, err)
			}
			val = reflect.ValueOf(b)
		case reflect.Int:
			i, err := strconv.ParseInt(strValue, 10, strconv.IntSize)
			if err != nil {
				return fmt.Errorf("invalid integer for key %s: %v", key, err)
			}
			if i < math.MinInt || i > math.MaxInt {
				return fmt.Errorf("integer out of range for key %s: %d", key, i)
			}
			val = reflect.ValueOf(int(i))
		case reflect.Int32:
			i, err := strconv.ParseInt(strValue, 10, 32)
			if err != nil {
				return fmt.Errorf("invalid integer for key %s: %v", key, err)
			}
			if i < math.MinInt32 || i > math.MaxInt32 {
				return fmt.Errorf("integer out of range for key %s: %d", key, i)
			}
			val = reflect.ValueOf(int32(i))
		case reflect.Int64:
			i, err := strconv.ParseInt(strValue, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid integer for key %s: %v", key, err)
			}
			val = reflect.ValueOf(i)
		case reflect.Float32, reflect.Float64:
			f, err := strconv.ParseFloat(strValue, 64)
			if err != nil {
				return fmt.Errorf("invalid float for key %s: %v", key, err)
			}
			if targetType.Kind() == reflect.Float32 {
				val = reflect.ValueOf(float32(f))
			} else {
				val = reflect.ValueOf(f)
			}
		default:
			// Skip complex types we don't support updating this way
			continue
		}

		if isPtr {
			// New pointer and set value
			ptr := reflect.New(targetType)
			ptr.Elem().Set(val)
			fieldValue.Set(ptr)
		} else {
			fieldValue.Set(val)
		}
	}

	return nil
}

func buildConfigCategories(config any) ([]*v1.ConfigCategory, error) {
	categories := []*v1.ConfigCategory{
		{Name: "JVM Configuration", Properties: []*v1.ConfigProperty{}},
		{Name: "Server Settings", Properties: []*v1.ConfigProperty{}},
		{Name: "Game Settings", Properties: []*v1.ConfigProperty{}},
		{Name: "World Generation", Properties: []*v1.ConfigProperty{}},
		{Name: "RCON", Properties: []*v1.ConfigProperty{}},
		{Name: "Resource Pack", Properties: []*v1.ConfigProperty{}},
		{Name: "Management Server", Properties: []*v1.ConfigProperty{}},
		{Name: "Ops/Admins", Properties: []*v1.ConfigProperty{}},
		{Name: "Whitelist", Properties: []*v1.ConfigProperty{}},
		{Name: "CurseForge", Properties: []*v1.ConfigProperty{}},
		{Name: "Modrinth", Properties: []*v1.ConfigProperty{}},
	}

	configValue := reflect.ValueOf(config).Elem()
	configType := configValue.Type()

	for i := 0; i < configType.NumField(); i++ {
		field := configType.Field(i)
		jsonTag := field.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" || jsonTag == "id" || jsonTag == "serverId" || jsonTag == "updatedAt" {
			continue
		}

		// Metadata tags
		envTag := field.Tag.Get("env")
		defaultTag := field.Tag.Get("default")
		descTag := field.Tag.Get("desc")
		inputTag := field.Tag.Get("input")
		requiredTag := field.Tag.Get("required")
		labelTag := field.Tag.Get("label")
		systemTag := field.Tag.Get("system")
		ephemeralTag := field.Tag.Get("ephemeral")

		fieldValue := configValue.Field(i)
		var strValue string
		if fieldValue.Kind() == reflect.Pointer {
			if fieldValue.IsNil() {
				// explicitly nil/unset
				strValue = ""
			} else {
				// dereference and stringify
				strValue = fmt.Sprintf("%v", fieldValue.Elem().Interface())
			}
		} else {
			// stringify direct value
			strValue = fmt.Sprintf("%v", fieldValue.Interface())
		}

		label := labelTag
		if label == "" {
			label = jsonTag
		}

		prop := &v1.ConfigProperty{
			Key:         jsonTag,
			Label:       label,
			Value:       strValue,
			Type:        inputTag,
			Description: descTag,
			Required:    requiredTag == "true",
			System:      systemTag == "true",
			Ephemeral:   ephemeralTag == "true",
			EnvVar:      envTag,
		}

		// Only set default_value if it's explicitly specified in the struct tag
		if defaultTag != "" {
			prop.DefaultValue = &defaultTag
		}

		if inputTag == "select" {
			prop.Options = getSelectOptions(jsonTag)
		}

		categoryIndex := getCategoryIndex(jsonTag)
		if categoryIndex >= 0 && categoryIndex < len(categories) {
			categories[categoryIndex].Properties = append(categories[categoryIndex].Properties, prop)
		}
	}

	// Filter empty
	var nonEmptyCategories []*v1.ConfigCategory
	for _, cat := range categories {
		if len(cat.Properties) > 0 {
			nonEmptyCategories = append(nonEmptyCategories, cat)
		}
	}

	return nonEmptyCategories, nil
}

// getSelectOptions returns options for select fields
func getSelectOptions(key string) []string {
	switch key {
	case "difficulty":
		return []string{"peaceful", "easy", "normal", "hard"}
	case "mode":
		return []string{"creative", "survival", "adventure", "spectator"}
	case "cfSetLevelFrom":
		return []string{"", "WORLD_FILE", "OVERRIDES"}
	case "userApiProvider":
		return []string{"playerdb", "mojang"}
	case "existingOpsFile":
		return []string{"SKIP", "SYNCHRONIZE", "MERGE", "SYNC_FILE_MERGE_LIST"}
	case "existingWhitelistFile":
		return []string{"SKIP", "SYNCHRONIZE", "MERGE", "SYNC_FILE_MERGE_LIST"}
	case "modrinthDownloadDependencies":
		return []string{"none", "required", "optional"}
	case "modrinthProjectsDefaultVersionType":
		return []string{"release", "beta", "alpha"}
	case "modrinthModpackVersionType":
		return []string{"release", "beta", "alpha"}
	case "modrinthLoader":
		return []string{"forge", "fabric", "quilt"}
	default:
		return []string{}
	}
}

// Category a property belongs to
func getCategoryIndex(key string) int {
	switch key {
	// JVM Configuration (0)
	case "uid", "gid", "memory", "initMemory", "maxMemory", "tz", "enableRollingLogs",
		"enableJmx", "jmxHost", "useAikarFlags", "useGenerationalZgc", "useMeowiceFlags", "useMeowiceGraalvmFlags",
		"jvmOpts", "jvmXxOpts", "jvmDdOpts", "extraArgs", "logTimestamp":
		return 0

	// Server Settings (1)
	case "type", "customServer", "customJarExec", "eula", "version", "motd", "icon", "overrideIcon", "serverName",
		"serverPort", "console", "gui", "stopDuration", "setupOnly", "execDirectly",
		"stopServerAnnounceDelay", "proxy", "useFlareFlags", "useSimdFlags",
		"serverPropertiesEscapeUnicode", "bugReportLink", "customServerProperties":
		return 1

	// Game Settings (2)
	case "difficulty", "maxPlayers", "allowNether", "announcePlayerAchievements",
		"enableCommandBlock", "forceGamemode", "hardcore", "snooperEnabled", "maxBuildHeight",
		"spawnAnimals", "spawnMonsters", "spawnNpcs", "spawnProtection", "viewDistance",
		"mode", "pvp", "onlineMode", "allowFlight", "playerIdleTimeout", "syncChunkWrites",
		"enableStatus", "entityBroadcastRangePercentage", "functionPermissionLevel",
		"networkCompressionThreshold", "opPermissionLevel", "preventProxyConnections",
		"useNativeTransport", "simulationDistance", "enableQuery", "queryPort",
		"acceptsTransfers", "broadcastConsoleToOps", "enforceSecureProfile",
		"hideOnlinePlayers", "logIps", "maxChainedNeighborUpdates", "pauseWhenEmptySeconds",
		"rateLimit", "statusHeartbeatInterval":
		return 2

	// World Generation (3)
	case "generateStructures", "maxWorldSize", "seed", "levelType", "generatorSettings", "level",
		"regionFileCompression":
		return 3

	// RCON (4)
	case "enableRcon", "rconPassword", "rconPort", "rconCmdsStartup",
		"rconCmdsOnConnect", "rconCmdsFirstConnect", "rconCmdsOnDisconnect", "rconCmdsLastDisconnect":
		return 4

	// Resource Pack (5)
	case "resourcePack", "resourcePackSha1", "resourcePackEnforce", "resourcePackId", "resourcePackPrompt":
		return 5

	// Management Server (6)
	case "managementServerAllowedOrigins", "managementServerEnabled", "managementServerHost",
		"managementServerPort", "managementServerSecret", "managementServerTlsEnabled",
		"managementServerTlsKeystore", "managementServerTlsKeystorePassword":
		return 6

	// Ops/Admins (7)
	case "userApiProvider", "ops", "opsFile", "existingOpsFile":
		return 7

	// Whitelist (8)
	case "enableWhitelist", "whitelist", "whitelistFile", "overrideWhitelist",
		"existingWhitelistFile", "enforceWhitelist":
		return 8

	// CurseForge (9)
	case "cfApiKey", "cfApiKeyFile", "cfPageUrl", "cfSlug", "cfFileId", "cfModpackZip", "cfFilenameMatcher",
		"cfExcludeIncludeFile", "cfExcludeMods", "cfForceIncludeFiles", "cfForceSynchronize",
		"cfSetLevelFrom", "cfParallelDownloads", "cfOverridesSkipExisting", "cfForceReinstallModloader":
		return 9

	// Modrinth (10)
	case "modrinthModpack", "modrinthModpackVersionType", "modrinthVersion", "modrinthLoader",
		"modrinthIgnoreMissingFiles", "modrinthExcludeFiles", "modrinthForceIncludeFiles",
		"modrinthForceSynchronize", "modrinthDefaultExcludeIncludes", "modrinthOverridesExclusions",
		"modrinthProjects", "modrinthDownloadDependencies", "modrinthProjectsDefaultVersionType",
		"versionFromModrinthProjects", "modrinthToken", "modrinthUserAgent", "packwizUrl":
		return 10

	default:
		return -1 // Unknown
	}
}
