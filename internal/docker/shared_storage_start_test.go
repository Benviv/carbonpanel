// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestSharedStorageMarkerGuardsContainerLifecycle(t *testing.T) {
	var mutations atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
		case r.Method == http.MethodPost:
			mutations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	client, err := NewClient(fakeDockerHost(t, api), logger.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	mount := t.TempDir()
	client.nodeStorage = nodestorage.NodeInfo{ID: "node-b", StorageRoot: "/srv/node-b", ControllerStorageRoot: mount}
	ctx := context.Background()

	if err := client.StartContainer(ctx, "fixture"); !nodestorage.IsUnavailable(err) {
		t.Fatalf("start before mount verification = %v; want unavailable", err)
	}
	if err := client.RestartContainer(ctx, "fixture", 0); !nodestorage.IsUnavailable(err) {
		t.Fatalf("restart before mount verification = %v; want unavailable", err)
	}
	if _, err := client.RecreateContainer(ctx, "fixture", &models.Server{}, nil); !nodestorage.IsUnavailable(err) {
		t.Fatalf("recreate before mount verification = %v; want unavailable", err)
	}
	if got := mutations.Load(); got != 0 {
		t.Fatalf("unverified shared storage should prevent all Docker mutation, got %d", got)
	}

	testmount.Mark(t, mount, "node-b")
	if err := client.StartContainer(ctx, "fixture"); err != nil {
		t.Fatalf("start after installing the marker: %v", err)
	}
	if got := mutations.Load(); got != 1 {
		t.Fatalf("verified start mutation count = %d; want 1", got)
	}
}
