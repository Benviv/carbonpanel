// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package serverruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/moby/moby/api/types/container"
)

type resolveFunc func(context.Context, string) (*container.Summary, error)

func (f resolveFunc) ResolveContainer(ctx context.Context, id string) (*container.Summary, error) {
	return f(ctx, id)
}

func TestReconcileContainerIdentityPreservesRoutingClaim(t *testing.T) {
	ctx := context.Background()
	store := newRecoveryTestStore(t)
	server := &db.Server{
		ID: "server-rec", Name: "Rec", NodeID: "node", ModLoader: db.ModLoaderVanilla,
		MCVersion: "1.21.1", Status: db.StatusStopped, ContainerID: "stale",
		DataPath: t.TempDir(), ProxyHostname: "old.example.com", ProxyListenerID: "primary",
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimServerRouting(ctx, server.ID, "new.example.com", "secondary", "old.example.com", "primary")
	if err != nil {
		t.Fatal(err)
	}

	adopted, err := ReconcileContainerIdentity(ctx, store, resolveFunc(func(context.Context, string) (*container.Summary, error) {
		return &container.Summary{ID: "canonical-1"}, nil
	}), server)
	if err != nil || !adopted || server.ContainerID != "canonical-1" {
		t.Fatalf("adopted=%v id=%q err=%v", adopted, server.ContainerID, err)
	}
	got, err := store.GetServer(ctx, server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContainerID != "canonical-1" || got.ProxyHostname != claimed.ProxyHostname || got.ProxyListenerID != claimed.ProxyListenerID {
		t.Fatalf("unexpected server state: %+v", got)
	}

	if _, err := ReconcileContainerIdentity(ctx, store, resolveFunc(func(context.Context, string) (*container.Summary, error) {
		return nil, docker.ErrContainerNotResolved
	}), server); !errors.Is(err, docker.ErrContainerNotResolved) {
		t.Fatalf("expected ErrContainerNotResolved, got %v", err)
	}
}

func TestRecreationErrorPreflightFlag(t *testing.T) {
	ctx := context.Background()
	store := newRecoveryTestStore(t)
	server := &db.Server{ID: "srv-pre", Name: "Pre", NodeID: "node", ContainerID: "old", Status: db.StatusRunning}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}

	_, err := Recreate(ctx, store, recreateFunc(func(context.Context, string, *db.Server, *db.ServerConfig) (*docker.RecreateContainerResult, error) {
		return &docker.RecreateContainerResult{NewContainerID: "old"}, fmt.Errorf("%w: bad port", docker.ErrRecreatePreflight)
	}), server, &db.ServerConfig{})
	var recErr *RecreationError
	if !errors.As(err, &recErr) || !recErr.Preflight {
		t.Fatalf("expected Preflight=true, got %T %v", err, err)
	}

	_, err = Recreate(ctx, store, recreateFunc(func(context.Context, string, *db.Server, *db.ServerConfig) (*docker.RecreateContainerResult, error) {
		return &docker.RecreateContainerResult{NewContainerID: "old"}, errors.New("post-stop boom")
	}), server, &db.ServerConfig{})
	recErr = nil
	if !errors.As(err, &recErr) || recErr.Preflight {
		t.Fatalf("expected Preflight=false, got %T %v", err, err)
	}
}
