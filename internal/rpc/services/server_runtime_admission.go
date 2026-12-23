// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/containerd/errdefs"

	storage "github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// changedStopOnlyFields reports which restart-bound runtime values an immediate
// UpdateServer request actually changes. Presence alone is not a change: the
// whole-form editor sends unchanged values, and those must not be treated as a
// stop-only edit. OSS-509 owns the general no-op recreation behavior; this
// helper only decides whether the stop-only admission gate applies.
func changedStopOnlyFields(server *storage.Server, msg *v1.UpdateServerRequest) []string {
	if server == nil || msg == nil {
		return nil
	}
	var changed []string
	if msg.Port != nil && int(*msg.Port) != server.Port {
		changed = append(changed, "port")
	}
	if msg.GetMaxPlayers() > 0 && int(msg.GetMaxPlayers()) != server.MaxPlayers {
		changed = append(changed, "max players")
	}
	if msg.GetMemory() > 0 && int(msg.GetMemory()) != server.Memory {
		changed = append(changed, "memory")
	}
	if msg.GetClearAdditionalPorts() {
		if len(server.AdditionalPorts) > 0 {
			changed = append(changed, "additional ports")
		}
	} else if additionalPortsChangedForAdmission(server.AdditionalPorts, msg.GetAdditionalPorts()) {
		changed = append(changed, "additional ports")
	}
	if msg.DockerOverrides != nil && !dockerOverridesEqual(server.DockerOverrides, msg.DockerOverrides) {
		changed = append(changed, "Docker overrides")
	}
	if msg.GetMcVersion() != "" && msg.GetMcVersion() != server.MCVersion {
		changed = append(changed, "Minecraft version")
	}
	if msg.GetModLoader() != "" && parseModLoaderString(msg.GetModLoader()) != server.ModLoader {
		changed = append(changed, "mod loader")
	}
	if msg.LoaderVersion != nil && *msg.LoaderVersion != server.LoaderVersion {
		changed = append(changed, "loader version")
	}
	if msg.GetDockerImage() != "" && msg.GetDockerImage() != server.DockerImage {
		changed = append(changed, "Docker image")
	}
	return changed
}

// additionalPortsChangedForAdmission treats an empty request list as "not
// supplied", matching the update path; an explicit clear is handled by the
// caller before this comparison. It otherwise compares only the fields that
// change the container's published ports. A label-only or reordered edit is
// therefore immediate while a host/container/protocol/bind change is
// restart-bound.
func additionalPortsChangedForAdmission(current, requested []*v1.AdditionalPort) bool {
	if len(requested) == 0 {
		return false
	}
	return additionalPortRuntimeChanged(current, requested)
}

// confirmStoppedForRuntimeChange fails closed unless both the stored state and
// the owning node confirm the instance is stopped. Paused, deep-sleeping,
// starting and unknown containers are not confirmed stops; an unreachable node
// cannot prove one either.
func (s *ServerService) confirmStoppedForRuntimeChange(ctx context.Context, server *storage.Server) error {
	if server == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("server is required"))
	}
	if server.ContainerID == "" {
		return nil
	}
	if server.Status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"stop the server before changing restart-bound settings immediately; the recorded state is %q",
			server.Status))
	}
	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		if err == nil {
			err = errors.New("no Docker client for node")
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
			"stop the server before changing restart-bound settings immediately; the container is %q", status))
	}
	return nil
}

// confirmPendingRecreationCanProceed gates the retry of a failed recreation.
// The stored row already carries the requested runtime values, so there are no
// changed fields for confirmStoppedForRuntimeChange to check.
// Before persisting anything, require the owning node to confirm that the
// tracked container is still stopped (or already gone). A concurrent start or
// an unknown container state must refuse the retry and leave the pending row
// untouched instead of recreating a lifecycle that is no longer ours to replace.
func (s *ServerService) confirmPendingRecreationCanProceed(ctx context.Context, server *storage.Server) error {
	if server == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("server is required"))
	}
	if server.ContainerID == "" {
		return nil
	}
	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		if err == nil {
			err = errors.New("no Docker client for node")
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf(
			"docker node %q unavailable: %w", server.NodeID, err))
	}
	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm the tracked container for the pending recreation of server %s: %w", server.ID, err))
	}
	if status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot retry the pending recreation of server %s while its tracked container is %q; stop the server and retry the same Save",
			server.ID, status))
	}
	return nil
}
