// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
)

// TestRollbackIsGated proves a rollback acquires the shared node gate before
// it can restart the container or replace any world files (OSS-405).
func TestRollbackIsGated(t *testing.T) {
	// The rollback records its journal entry before it reaches the gate, so a
	// wall-clock deadline can expire during those writes on a slow host and
	// report a different error. Run in a synctest bubble and wait for the
	// rollback to stop on the gate instead; no step depends on write speed.
	synctest.Test(t, func(t *testing.T) {
		store := setupTestStore(t)
		defer func() { _ = store.Close() }()
		ctx := context.Background()

		serverDir := t.TempDir()
		testFile := filepath.Join(serverDir, "server.properties")
		if err := os.WriteFile(testFile, []byte("port=25565\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Legacy local node keeps storage resolution self-contained in this seam.
		server := &db.Server{ID: uuid.NewString(), Name: "rollback-gated", NodeID: "", DataPath: serverDir, Status: db.StatusStopped}
		if err := store.CreateServer(ctx, server); err != nil {
			t.Fatal(err)
		}
		engine := NewEngine(store, nil, nil, logger.New(), Config{BackupDir: "", MaxSnapshots: 5})
		snap, err := engine.CreatePreUpdateSnapshot(ctx, server, "baseline")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(testFile, []byte("port=25577\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertWorldUntouched := func(when string) {
			t.Helper()
			content, readErr := os.ReadFile(testFile)
			if readErr != nil || string(content) != "port=25577\n" {
				t.Fatalf("%s: rollback changed world file: %q, %v", when, content, readErr)
			}
		}

		release, err := engine.admission.Acquire(ctx, "local")
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		gatedCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- engine.Rollback(gatedCtx, server, snap.ID) }()

		// Wait returns once the rollback can go no further without the gate
		// or a cancellation. It must still be running, with the world as it was.
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("Rollback returned %v while the node gate was held, want it to wait", err)
		default:
		}
		assertWorldUntouched("while the node gate is held")

		// The node never frees up for this caller: the wait ends as a refusal.
		cancel()
		err = <-result
		if err == nil || !strings.Contains(err.Error(), "start admission") {
			t.Fatalf("Rollback error = %v, want node admission refusal", err)
		}
		assertWorldUntouched("after the refusal")
	})
}
