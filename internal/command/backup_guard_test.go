// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package command

import (
	"context"
	"errors"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
)

func TestEnablesWorldSaves(t *testing.T) {
	cases := []struct {
		command string
		want    bool
	}{
		{"save-on", true},
		{"save on", true},
		{"SAVE-ON", true},
		{"  Save  On  ", true},
		{"/save-on", true},
		{"/SAVE ON", true},
		{"/ save-on", true},
		{"save-off", false},
		{"save-all", false},
		{"saveall", false},
		{"say save-on", false},
		{"", false},
		{"   ", false},
		{"//save-on", false},
		{"execute run save-on", true},
		{"/execute as @a run save-on", true},
		{"execute positioned 0 0 0 run SAVE ON", true},
		{"execute if block 0 0 0 minecraft:stone run save-on", true},
		{"execute run execute run save-on", true},
		{"execute run say save-on", false},
		{"execute run save-off", false},
		{"function demo:resume_saves", false},
		{"save-all\nsave-on", true},
		{"save-on\r\nsave-off", true},
		{"say hi\nsave on", true},
		{"list", false},
	}
	for _, tc := range cases {
		if got := EnablesWorldSaves(tc.command); got != tc.want {
			t.Errorf("EnablesWorldSaves(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

func TestHoldSaveCommandGuardLeavesOrdinaryCommandsAlone(t *testing.T) {
	store := testStore(t)
	createGuardServer(t, store, "srv-guard")

	guard, err := HoldSaveCommandGuard(context.Background(), store, &storage.Server{ID: "srv-guard", Name: "guard"}, "list")
	if err != nil {
		t.Fatalf("HoldSaveCommandGuard(list): %v", err)
	}
	if guard != nil {
		t.Fatal("ordinary command took a guard")
	}
	if tr, err := docker.TryBeginServerTransition("srv-guard"); err != nil {
		t.Fatalf("ordinary command claimed the transition: %v", err)
	} else {
		tr.Release()
	}
}

func TestHoldSaveCommandGuardHoldsTransitionUntilReleased(t *testing.T) {
	store := testStore(t)
	server := createGuardServer(t, store, "srv-guard")
	ctx := context.Background()

	guard, err := HoldSaveCommandGuard(ctx, store, server, "/save-on")
	if err != nil {
		t.Fatalf("HoldSaveCommandGuard: %v", err)
	}
	if guard == nil {
		t.Fatal("save-on did not take a guard")
	}
	if _, err := docker.TryBeginServerTransition(server.ID); !errors.Is(err, docker.ErrTransitionInFlight) {
		t.Fatalf("transition during guard = %v, want ErrTransitionInFlight", err)
	}
	guard.Release()
	tr, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		t.Fatalf("transition after release: %v", err)
	}
	tr.Release()
}

func TestHoldSaveCommandGuardRefusesWhileBackupOwnsServer(t *testing.T) {
	store := testStore(t)
	server := createGuardServer(t, store, "srv-guard")
	ctx := context.Background()

	op, _, err := store.BeginServerOperation(ctx, server.ID, "local", "cont", "guard-backup", "backup", "digest")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}

	guard, err := HoldSaveCommandGuard(ctx, store, server, "save-on")
	if guard != nil {
		t.Fatal("refused save-on kept a guard")
	}
	if err == nil {
		t.Fatal("save-on during a backup was allowed")
	}
	if !strings.Contains(err.Error(), op.ID) || !strings.Contains(err.Error(), "world saves stay off") {
		t.Fatalf("refusal = %v, want it to name backup %s and the save state", err, op.ID)
	}
	if errors.Is(err, ErrSaveGuardCheckFailed) {
		t.Fatalf("refusal mapped to a check failure: %v", err)
	}
	// The refusal must not keep the transition, or every later save-on would
	// report a phantom in-flight operation.
	tr, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		t.Fatalf("refusal kept the transition: %v", err)
	}
	tr.Release()
}

func createGuardServer(t *testing.T, store *storage.Store, id string) *storage.Server {
	t.Helper()
	server := &storage.Server{ID: id, Name: id, ContainerID: "cont-" + id, DataPath: t.TempDir()}
	if err := store.CreateServer(context.Background(), server); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	return server
}
