// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"
)

// TestModuleUpgradeAddsPendingStartContainerID opens a module row saved before
// the column existed. It must survive, with no start setup outstanding.
func TestModuleUpgradeAddsPendingStartContainerID(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateModule(ctx, &Module{
		ID: "legacy", Name: "Geyser", ServerID: "srv", TemplateID: "tpl",
		ContainerID: "existing", Status: ModuleStatusRunning, InitCommand: "setup",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Exec("ALTER TABLE modules DROP COLUMN pending_start_container_id").Error; err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}

	got, err := store.GetModule(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if got.PendingStartContainerID != "" || got.ContainerID != "existing" ||
		got.Status != ModuleStatusRunning || got.InitCommand != "setup" {
		t.Fatalf("upgraded module = %+v", got)
	}
	got.PendingStartContainerID = got.ContainerID
	if err := store.UpdateModuleStartState(ctx, got); err != nil {
		t.Fatalf("save to the upgraded table: %v", err)
	}
	saved, err := store.GetModule(ctx, "legacy")
	if err != nil || saved.PendingStartContainerID != "existing" {
		t.Fatalf("saved module = %+v, %v", saved, err)
	}
}
