// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"errors"
	"maps"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/docker"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// CreateServer and UpdateServer must apply the same rule to Docker override
// labels: keys in the panel's own namespace are refused, others are kept.

func TestCreateServer_ReservedLabelKey_Rejected(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"only label":             {"carbon-panel.example": "x"},
		"beside an ordinary one": {"com.example.team": "blue", "carbon-panel.example": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, _ := newDockerOverrideAuthorizationTestService(t)

			_, err := svc.CreateServer(ctxWithRole("operator"), connect.NewRequest(&v1.CreateServerRequest{
				Name:            "reserved-label",
				NodeId:          "test-node",
				McVersion:       "1.20.1",
				DockerImage:     "java21",
				Port:            25575,
				DockerOverrides: &v1.DockerOverrides{Labels: labels},
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument || !errors.Is(err, docker.ErrDockerLabelReserved) {
				t.Errorf("CreateServer() error = %v, want CodeInvalidArgument with ErrDockerLabelReserved", err)
			}
			servers, listErr := svc.store.ListServers(t.Context())
			if listErr != nil {
				t.Fatalf("list servers: %v", listErr)
			}
			if len(servers) != 0 {
				t.Errorf("a refused create stored %d server(s), want none", len(servers))
			}
		})
	}
}

func TestCreateServer_OrdinaryLabels_Kept(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	// Only the "carbon-panel." namespace is reserved, not keys that resemble it.
	want := map[string]string{"com.example.team": "blue", "carbon-panelist": "y"}

	resp, err := svc.CreateServer(ctxWithRole("operator"), connect.NewRequest(&v1.CreateServerRequest{
		Name:            "ordinary-label",
		NodeId:          "test-node",
		McVersion:       "1.20.1",
		DockerImage:     "java21",
		Port:            25576,
		DockerOverrides: &v1.DockerOverrides{Labels: maps.Clone(want)},
	}))
	if err != nil {
		t.Fatalf("CreateServer() error = %v", err)
	}
	stored, err := svc.store.GetServer(t.Context(), resp.Msg.Server.Id)
	if err != nil {
		t.Fatalf("reload server: %v", err)
	}
	if got := stored.DockerOverrides.GetLabels(); !maps.Equal(got, want) {
		t.Errorf("stored labels = %v, want %v", got, want)
	}
}

func TestUpdateServer_ReservedLabelKey_Rejected(t *testing.T) {
	svc, _ := newDockerOverrideAuthorizationTestService(t)
	ctx := ctxWithRole("operator")
	want := map[string]string{"com.example.team": "blue"}

	created, err := svc.CreateServer(ctx, connect.NewRequest(&v1.CreateServerRequest{
		Name:            "reserved-label-update",
		NodeId:          "test-node",
		McVersion:       "1.20.1",
		DockerImage:     "java21",
		Port:            25577,
		DockerOverrides: &v1.DockerOverrides{Labels: maps.Clone(want)},
	}))
	if err != nil {
		t.Fatalf("create server fixture: %v", err)
	}
	id := created.Msg.Server.Id
	waitForServerTransition(t, id)

	_, err = svc.UpdateServer(ctx, connect.NewRequest(&v1.UpdateServerRequest{
		Id:              id,
		DockerOverrides: &v1.DockerOverrides{Labels: map[string]string{"carbon-panel.example": "x"}},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !errors.Is(err, docker.ErrDockerLabelReserved) {
		t.Errorf("UpdateServer() error = %v, want CodeInvalidArgument with ErrDockerLabelReserved", err)
	}
	stored, err := svc.store.GetServer(t.Context(), id)
	if err != nil {
		t.Fatalf("reload server: %v", err)
	}
	if got := stored.DockerOverrides.GetLabels(); !maps.Equal(got, want) {
		t.Errorf("stored labels after a refused update = %v, want %v", got, want)
	}
}
