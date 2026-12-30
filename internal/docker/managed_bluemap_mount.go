// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/athNdev/carbon-panel/internal/alias"
	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/hostmount"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const managedBlueMapWebTarget = "/app/web"

var ErrManagedBlueMapWebMount = errors.New("the seeded BlueMap webapp requires its original writable /app/web bind")

var ErrManagedBlueMapImage = errors.New("the existing BlueMap container does not use the pinned renderer image")

var ErrManagedBlueMapContainerOwnership = errors.New("the existing BlueMap container could not be attributed to this module and installation")

// VerifyManagedBlueMapContainer checks the exact existing or returned container
// ID. Creation can return a previously adopted container, whose mounts and
// image may differ from the create request. A daemon 404 remains NotFound.
func (c *Client) VerifyManagedBlueMapContainer(ctx context.Context, containerID, image, serverDataPath string) error {
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	result, err := c.docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	return verifyManagedBlueMapRuntime(result.Container, image, serverDataPath)
}

func verifyManagedBlueMapRuntime(actual container.InspectResponse, image, serverDataPath string) error {
	if cfg := actual.Config; cfg == nil || cfg.Image != image {
		return fmt.Errorf("%w; recreate the module container to apply its managed settings", ErrManagedBlueMapImage)
	}
	if !ManagedBlueMapWebMountMatches(moduleRuntimeMounts(actual.Mounts), ManagedBlueMapWebSource(serverDataPath)) {
		return fmt.Errorf("%w; recreate the module container to apply its managed settings", ErrManagedBlueMapWebMount)
	}
	return nil
}

// ResolveOwnedManagedBlueMap verifies the daemon ID and exact ownership before
// an installer retry may adopt it or an explicit Recreate may remove it. A
// deterministic name by itself confers no ownership on a seeded module.
func (c *Client) ResolveOwnedManagedBlueMap(ctx context.Context, moduleID, image, serverDataPath string) (string, models.ServerStatus, error) {
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	resolved, err := c.ResolveModuleContainer(ctx, moduleID)
	if errors.Is(err, ErrContainerNotResolved) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	result, err := c.docker.ContainerInspect(ctx, resolved.ID, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	actual := result.Container
	if actual.ID != resolved.ID || actual.Config == nil || actual.Config.Labels["carbon-panel.module.id"] != moduleID {
		return "", "", ErrManagedBlueMapContainerOwnership
	}
	ours := strings.TrimSpace(c.config.InstallationID)
	if strings.TrimSpace(actual.Config.Labels[LabelInstallation]) != ours {
		return "", "", ErrManagedBlueMapContainerOwnership
	}
	return actual.ID, mapContainerState(actual.State), verifyManagedBlueMapRuntime(actual, image, serverDataPath)
}

// RemoveConflictingManagedBlueMap is used only for explicit Recreate when no
// ID was recorded. It retains volume data and leaves compatible containers
// for ordinary adoption. A transient or unowned result authorizes no removal.
func (c *Client) RemoveConflictingManagedBlueMap(ctx context.Context, moduleID, image, serverDataPath string) error {
	id, _, err := c.ResolveOwnedManagedBlueMap(ctx, moduleID, image, serverDataPath)
	if id == "" || (!errors.Is(err, ErrManagedBlueMapImage) && !errors.Is(err, ErrManagedBlueMapWebMount)) {
		return err
	}
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	_, err = c.docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func ManagedBlueMapWebSource(serverDataPath string) string {
	return hostmount.Translate(filepath.Join(serverDataPath, "modules", "bluemap", "web"))
}

// ManagedBlueMapWebMountMatches also rejects a mount that would shadow the
// verified webroot or one of its assets.
func ManagedBlueMapWebMountMatches(mounts []ModuleRuntimeMount, expected string) bool {
	found := false
	for _, mount := range mounts {
		target := path.Clean(mount.Target)
		if target != managedBlueMapWebTarget {
			if target == "/" || strings.HasPrefix(target, managedBlueMapWebTarget+"/") ||
				strings.HasPrefix(managedBlueMapWebTarget, target+"/") {
				return false
			}
			continue
		}
		if found || mount.Type != "bind" || mount.ReadOnly || !managedBlueMapHostPathMatches(mount.Source, expected) {
			return false
		}
		found = true
	}
	return found
}

func managedBlueMapHostPathMatches(source, expected string) bool {
	if source == "" || expected == "" {
		return false
	}
	source = filepath.Clean(source)
	expected = filepath.Clean(expected)
	return source == expected || (runtime.GOOS == "windows" && strings.EqualFold(source, expected))
}

// ValidateManagedBlueMapWebOverride protects the literal mount generated by
// the installer before a settings update can recreate its container. An
// interpolated target could shadow the path after this check.
func ValidateManagedBlueMapWebOverride(raw, serverDataPath string) error {
	var volumes []ModuleVolumeMount
	if err := json.Unmarshal([]byte(raw), &volumes); err != nil {
		return ErrManagedBlueMapWebMount
	}
	mounts := make([]ModuleRuntimeMount, 0, len(volumes))
	for _, volume := range volumes {
		if alias.HasUnresolvedVariables(volume.Target) {
			return ErrManagedBlueMapWebMount
		}
		kind := volume.Type
		if kind == "" {
			kind = "bind"
		}
		mounts = append(mounts, ModuleRuntimeMount{Type: kind, Source: volume.Source, Target: volume.Target, ReadOnly: volume.ReadOnly})
	}
	if !ManagedBlueMapWebMountMatches(mounts, filepath.Join(serverDataPath, "modules", "bluemap", "web")) {
		return ErrManagedBlueMapWebMount
	}
	return nil
}
