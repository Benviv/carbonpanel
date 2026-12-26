// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// TestProxyRecreateIsGated proves a routing change that recreates a running
// container acquires the shared node gate before touching Docker (OSS-405).
func TestProxyRecreateIsGated(t *testing.T) {
	// The routing change reads the server from the store before it reaches the
	// gate, so a wall-clock deadline can expire during that read on a slow host
	// and report "server not found". Run in a synctest bubble and wait for the
	// call to stop on the gate instead. The bubble's clock moves only when
	// every goroutine is blocked, so the deadline cannot pass before the gate.
	synctest.Test(t, func(t *testing.T) {
		store := setupTestStore(t)
		defer func() { _ = store.Close() }()
		svc := NewProxyService(store, nil, nil, nil, nil, nil, logger.New())
		ctx := context.Background()

		server := &storage.Server{
			ID: "srv", Name: "srv", NodeID: "node-proxy", ContainerID: "container-proxy",
			ProxyHostname: "old.example", Status: storage.StatusRunning,
			Port: 25565, Memory: 1024, DataPath: t.TempDir(),
		}
		if err := store.CreateServer(ctx, server); err != nil {
			t.Fatal(err)
		}
		assertServerUntouched := func(when string) {
			t.Helper()
			got, getErr := store.GetServer(ctx, "srv")
			if getErr != nil || got.ContainerID != "container-proxy" || got.ProxyHostname != "old.example" {
				t.Fatalf("%s: routing change changed server = %+v, %v", when, got, getErr)
			}
		}

		release, err := svc.admission.Acquire(ctx, "node-proxy")
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		gatedCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, callErr := svc.UpdateServerRouting(gatedCtx, connect.NewRequest(&v1.UpdateServerRoutingRequest{ServerId: "srv"}))
			result <- callErr
		}()

		// Wait returns once the routing change can go no further without the
		// gate or its deadline. It must still be running, with the server as
		// it was.
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("UpdateServerRouting returned %v while the node gate was held, want it to wait", err)
		default:
		}
		assertServerUntouched("while the node gate is held")

		// The node never frees up for this caller: the wait ends as a refusal.
		err = <-result
		if err == nil || connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), "node node-proxy start admission") {
			t.Fatalf("UpdateServerRouting error = %v, want deadline-exceeded admission refusal", err)
		}
		assertServerUntouched("after the refusal")
	})
}
