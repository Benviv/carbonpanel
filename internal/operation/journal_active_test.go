// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"errors"
	"testing"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestRunJournaledMapsActiveOperationToInProgress(t *testing.T) {
	ctx := context.Background()
	store := openJournalStore(t)
	server := &db.Server{ID: "srv-busy", Name: "Busy", NodeID: "node", Status: db.StatusStopped}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.BeginServerOperation(ctx, server.ID, "node", "c1", "other:start", "start", "d1"); err != nil {
		t.Fatal(err)
	}
	err := RunJournaled(ctx, store, logger.New(), server, "req-2", "restart", func() error {
		t.Fatal("mutate must not run while another operation owns the server")
		return nil
	})
	if !errors.Is(err, ErrInProgress) || !errors.Is(err, db.ErrActiveOperation) {
		t.Fatalf("expected ErrInProgress wrapping ErrActiveOperation, got %v", err)
	}
}
