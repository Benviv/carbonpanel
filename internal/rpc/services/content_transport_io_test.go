// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// transportContentFixture creates a node whose storage root exists only on the
// node (no controller mount), with one server on it. recordingTransport is
// wired so a routed pipeline would show up as an opened transport; the
// controller-local phantom root is deliberately left absent.
func transportContentFixture(t *testing.T) (*storage.Store, *storage.Server, *recordingTransport, string) {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	workerRoot := filepath.Join(t.TempDir(), "worker-data")
	if err := os.MkdirAll(workerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &recordingTransport{workerRoot: workerRoot}
	phantomRoot := filepath.Join(t.TempDir(), "phantom-node-root")
	if err := store.CreateNode(ctx, &storage.Node{
		ID: "transport-content", Name: "transport-content", Host: "tcp://10.0.0.70:2375", Enabled: true,
		StorageRoot: phantomRoot,
	}); err != nil {
		t.Fatal(err)
	}
	server := &storage.Server{
		ID: "srv-content-transport", Name: "srv-content-transport", NodeID: "transport-content",
		ModLoader: storage.ModLoaderFabric,
		DataPath:  filepath.Join("var", "data", "servers", "srv-content-transport"),
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	return store, server, rt, phantomRoot
}

func requireTransportOnlyRefusal(t *testing.T, err error, operation string) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("%s: code = %v, want unavailable (%v)", operation, connect.CodeOf(err), err)
	}
	if !errors.Is(err, nodestorage.ErrUnavailable) {
		t.Fatalf("%s: error does not wrap ErrUnavailable: %v", operation, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "transport-only") || !strings.Contains(msg, "transport-content") {
		t.Fatalf("%s: error must name the transport-only node: %v", operation, err)
	}
	if !strings.Contains(msg, operation) {
		t.Fatalf("%s: error must name the operation: %v", operation, err)
	}
}

// TestTransportOnlyModContentNeverTouchesControllerPath seeds the exact
// controller-local tree a fail-open read would use. Every mod operation must
// refuse with a clear typed error and leave the phantom tree untouched.
func TestTransportOnlyModContentNeverTouchesControllerPath(t *testing.T) {
	store, server, rt, phantomRoot := transportContentFixture(t)
	ctx := context.Background()

	const fileName = "phantom.jar"
	modID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(server.ID+fileName)).String()

	svc := NewModService(store, nil, nil, logger.New())
	svc.SetStorageResolver(nodestorage.NewResolver(rt))

	if _, err := svc.ListMods(ctx, connect.NewRequest(&v1.ListModsRequest{ServerId: server.ID})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod listing")
	} else {
		t.Fatal("ListMods must refuse transport-only storage instead of listing the controller path")
	}
	if _, err := svc.GetMod(ctx, connect.NewRequest(&v1.GetModRequest{ServerId: server.ID, ModId: modID})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod lookup")
	} else {
		t.Fatal("GetMod must refuse transport-only storage instead of reading the controller path")
	}

	disabled := false
	if _, err := svc.UpdateMod(ctx, connect.NewRequest(&v1.UpdateModRequest{
		ServerId: server.ID, ModId: modID, Enabled: &disabled,
	})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod update")
	} else {
		t.Fatal("UpdateMod must refuse transport-only storage instead of renaming on the controller")
	}
	if _, err := svc.DeleteMod(ctx, connect.NewRequest(&v1.DeleteModRequest{ServerId: server.ID, ModId: modID})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod delete")
	} else {
		t.Fatal("DeleteMod must refuse transport-only storage instead of deleting on the controller")
	}
	if _, err := svc.GetFabricOptimizationStack(ctx, connect.NewRequest(&v1.GetFabricOptimizationStackRequest{ServerId: server.ID})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod optimization stack")
	} else {
		t.Fatal("GetFabricOptimizationStack must refuse transport-only storage")
	}
	if _, err := svc.InstallFabricOptimizationStack(ctx, connect.NewRequest(&v1.InstallFabricOptimizationStackRequest{ServerId: server.ID})); err != nil {
		requireTransportOnlyRefusal(t, err, "mod optimization stack install")
	} else {
		t.Fatal("InstallFabricOptimizationStack must refuse transport-only storage")
	}

	if rt.opened != 0 {
		t.Fatalf("refusals must not open a transport, opened %d times", rt.opened)
	}
	if _, err := os.Stat(phantomRoot); !os.IsNotExist(err) {
		t.Fatalf("refusal created or touched the controller-local node root: %v", err)
	}
}

// TestTransportOnlyDatapackContentNeverTouchesControllerPath does the same for
// datapacks, including proving an indexed install never downloads or creates
// the controller-local world directory.
func TestTransportOnlyDatapackContentNeverTouchesControllerPath(t *testing.T) {
	store, server, rt, phantomRoot := transportContentFixture(t)
	ctx := context.Background()

	var hits atomic.Int32
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("must-not-download"))
	}))
	defer download.Close()

	dp := NewDatapackService(store, &config.Config{}, nil, logger.New())
	dp.SetStorageResolver(nodestorage.NewResolver(rt))
	dp.indexer = &fakeDatapackIndexer{
		name: "modrinth",
		file: &indexers.DatapackFile{Filename: "phantom.zip", DownloadURL: download.URL},
	}

	if _, err := dp.ListDatapacks(ctx, connect.NewRequest(&v1.ListDatapacksRequest{ServerId: server.ID})); err != nil {
		requireTransportOnlyRefusal(t, err, "datapack listing")
	} else {
		t.Fatal("ListDatapacks must refuse transport-only storage instead of listing the controller path")
	}
	if _, err := dp.DeleteDatapack(ctx, connect.NewRequest(&v1.DeleteDatapackRequest{ServerId: server.ID, FileName: "phantom.zip"})); err != nil {
		requireTransportOnlyRefusal(t, err, "datapack delete")
	} else {
		t.Fatal("DeleteDatapack must refuse transport-only storage instead of deleting on the controller")
	}
	if _, err := dp.InstallDatapack(ctx, connect.NewRequest(&v1.InstallDatapackRequest{ServerId: server.ID, DatapackId: "phantom"})); err != nil {
		requireTransportOnlyRefusal(t, err, "datapack install")
	} else {
		t.Fatal("InstallDatapack must refuse transport-only storage instead of writing the controller path")
	}
	if _, err := dp.UploadDatapack(ctx, connect.NewRequest(&v1.UploadDatapackRequest{
		ServerId: server.ID, UploadSessionId: "phantom-session", FileName: "phantom.zip",
	})); err != nil {
		requireTransportOnlyRefusal(t, err, "datapack upload")
	} else {
		t.Fatal("UploadDatapack must refuse transport-only storage instead of renaming onto the controller")
	}

	if rt.opened != 0 {
		t.Fatalf("refusals must not open a transport, opened %d times", rt.opened)
	}
	if hits.Load() != 0 {
		t.Fatalf("refused datapack install downloaded the file %d times", hits.Load())
	}
	if _, err := os.Stat(phantomRoot); !os.IsNotExist(err) {
		t.Fatalf("refusal created or touched the controller-local node root: %v", err)
	}
}
