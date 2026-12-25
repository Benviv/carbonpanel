// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package module

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// A module lifecycle hook is unattended, so a hook that turns world saves back
// on must not reach the parent server while a backup owns it (OSS-358).
func TestSendRCONSaveOnRefusedWhileBackupOwnsServer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(&appconfig.Config{
		Database: appconfig.DatabaseConfig{Path: filepath.Join(dir, "panel.sqlite")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	server := &storage.Server{ID: "srv-hook", Name: "hook", ContainerID: "c-hook"}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	op, _, err := store.BeginServerOperation(ctx, server.ID, "local", "c-hook", "hook-guard", "backup", "digest")
	if err != nil {
		t.Fatal(err)
	}

	// The guard refuses before the sender is touched, so a nil sender is a
	// valid canary: reaching it would panic instead of returning an error.
	m := &Manager{store: store, logger: logger.New()}
	err = m.sendRCON(ctx, server.ID, "save-on")
	if err == nil {
		t.Fatal("hook save-on ran while a backup owned the server")
	}
	if !strings.Contains(err.Error(), op.ID) || !strings.Contains(err.Error(), "world saves stay off") {
		t.Fatalf("refusal = %v, want it to name backup %s and the save state", err, op.ID)
	}
}
