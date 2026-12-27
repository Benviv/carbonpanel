// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// fakeNodeTransport serves a node-owned data root from a controller-side
// directory in tests. It records every open so a test can prove node storage
// was reached through the transport rather than a controller path.
type fakeNodeTransport struct {
	root  string
	opens int
}

func (f *fakeNodeTransport) Open(_ context.Context, _ nodestorage.NodeInfo, _ string) (nodestorage.Accessor, error) {
	f.opens++
	return nodestorage.NewLocal(f.root)
}

func (f *fakeNodeTransport) OpenExisting(_ context.Context, _ nodestorage.NodeInfo, _ string) (nodestorage.Accessor, error) {
	f.opens++
	return nodestorage.NewLocal(f.root)
}

// seedTransportModServer creates a server whose storage exists only on the
// node: the node storage root is absent on the controller, so the node
// requires the remote transport.
func seedTransportModServer(t *testing.T, store *storage.Store, id, dataPath, absentStorageRoot string) *storage.Server {
	t.Helper()
	if _, err := os.Stat(absentStorageRoot); !os.IsNotExist(err) {
		t.Fatalf("node-only storage root %s unexpectedly exists: %v", absentStorageRoot, err)
	}
	return seedRemoteModServer(t, store, id, dataPath, absentStorageRoot)
}

func TestModInstallTransportWritesOnlyThroughAccessor(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	controller := filepath.Join(dir, "controller", "srv-data")
	nodeRoot := filepath.Join(dir, "node-storage")
	server := seedTransportModServer(t, store, "srv-transport-install", controller, filepath.Join(dir, "node-only-root"))
	transport := &fakeNodeTransport{root: nodeRoot}

	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-through-accessor"))
	}))
	t.Cleanup(download.Close)

	body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{{
		Name: "Example", FileName: "example.jar", DownloadURL: download.URL,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	manager := NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{
		ModrinthBaseURL: download.URL,
		StorageResolver: nodestorage.NewResolver(transport),
	})
	manager.handleInstall(rec, req, server)
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}

	got, err := os.ReadFile(filepath.Join(nodeRoot, "mods", "example.jar"))
	if err != nil || string(got) != "jar-through-accessor" {
		t.Fatalf("node jar = %q, %v", got, err)
	}
	if transport.opens != 1 {
		t.Fatalf("transport opens = %d, want 1", transport.opens)
	}
	if _, err := os.Stat(controller); !os.IsNotExist(err) {
		t.Fatalf("controller data path %s was created: %v", controller, err)
	}
}

func TestPackwizBakeTransportWritesOnlyThroughAccessor(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	store := setupTestStore(t)
	dir := t.TempDir()
	controller := filepath.Join(dir, "controller", "srv-data")
	nodeRoot := filepath.Join(dir, "node-storage")
	if err := os.MkdirAll(nodeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeRoot, "server.properties"), []byte("level-name=customworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := seedTransportModServer(t, store, "srv-transport-bake", controller, filepath.Join(dir, "node-only-root"))
	transport := &fakeNodeTransport{root: nodeRoot}

	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("baked-through-accessor"))
	}))
	t.Cleanup(download.Close)

	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{
		Name: "Transport Bake", MCVersion: "1.20.1", ModLoader: "fabric",
		Mods: []packwiz.ModItem{{
			Name: "Example", FileName: "example.jar", Side: "server", DownloadURL: download.URL,
		}},
		Datapacks: []packwiz.ModItem{{
			Name: "Data", FileName: "data.zip", Side: "server", DownloadURL: download.URL,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(DeployPackRequest{ServerID: server.ID, Mode: "bake"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(testAdminContext(context.Background()), http.MethodPost, "/deploy", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler := NewPackwizHandler(mgr, store, nil, logger.New(), nil, newTestDeployEnforcer(t, store), nil)
	handler.SetStorageResolver(nodestorage.NewResolver(transport))
	handler.handleDeploy(rec, req, pack.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("bake status = %d body %s", rec.Code, rec.Body.String())
	}

	got, err := os.ReadFile(filepath.Join(nodeRoot, "mods", "example.jar"))
	if err != nil || string(got) != "baked-through-accessor" {
		t.Fatalf("node mod jar = %q, %v", got, err)
	}
	// server.properties was read through the accessor: the node-side
	// level-name picks the datapack directory.
	if _, err := os.Stat(filepath.Join(nodeRoot, "customworld", "datapacks", "data.zip")); err != nil {
		t.Fatalf("node datapack: %v", err)
	}
	if transport.opens != 1 {
		t.Fatalf("transport opens = %d, want 1", transport.opens)
	}
	if _, err := os.Stat(controller); !os.IsNotExist(err) {
		t.Fatalf("controller data path %s was created: %v", controller, err)
	}
}

func TestInstalledModJarsTransportUsesAccessor(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	controller := filepath.Join(dir, "controller", "srv-data")
	nodeRoot := filepath.Join(dir, "node-storage")
	if err := os.MkdirAll(filepath.Join(nodeRoot, "mods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeRoot, "mods", "node-mod.jar"), []byte("node"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A controller-side decoy must never be reported as installed.
	if err := os.MkdirAll(filepath.Join(controller, "mods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controller, "mods", "controller-only.jar"), []byte("controller"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := seedTransportModServer(t, store, "srv-transport-installed", controller, filepath.Join(dir, "node-only-root"))
	transport := &fakeNodeTransport{root: nodeRoot}

	installed := installedModJars(context.Background(), store, server, nodestorage.NewResolver(transport))
	if !installed["node-mod.jar"] {
		t.Fatalf("node mod missing from installed set: %v", installed)
	}
	if installed["controller-only.jar"] {
		t.Fatalf("controller-side jar was read: %v", installed)
	}
	if transport.opens != 1 {
		t.Fatalf("transport opens = %d, want 1", transport.opens)
	}
}
