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
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func seedRemoteModServer(t *testing.T, store *storage.Store, id, dataPath, storageRoot string) *storage.Server {
	t.Helper()
	ctx := context.Background()
	// A fixture directory represents a mounted export. Empty or absent roots
	// are reserved for the remote-only and unavailable storage cases.
	if info, err := os.Stat(storageRoot); err == nil && info.IsDir() {
		testmount.Mark(t, storageRoot, id+"-node")
	}
	if err := store.CreateNode(ctx, &storage.Node{
		ID: id + "-node", Name: id + "-node", Host: "tcp://10.3.0.4:2375", Enabled: true,
		StorageRoot: storageRoot,
	}); err != nil {
		t.Fatal(err)
	}
	server := &storage.Server{
		ID: id, Name: id, NodeID: id + "-node", DataPath: dataPath,
		ModLoader: storage.ModLoaderFabric, MCVersion: "1.20.1",
	}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveServerConfig(ctx, &storage.ServerConfig{ID: id + "-cfg", ServerID: id}); err != nil {
		t.Fatal(err)
	}
	return server
}

func TestInstalledModsComeFromTheMappedRoot(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	mappedMods := filepath.Join(mount, "srv-data", "mods")
	controllerMods := filepath.Join(dir, "controller", "srv-data", "mods")
	if err := os.MkdirAll(mappedMods, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(controllerMods, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mappedMods, "from-mount.jar"), []byte("mount"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controllerMods, "from-controller.jar"), []byte("controller"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-mods", filepath.Join(dir, "controller", "srv-data"), mount)

	installed := installedModJars(context.Background(), store, server)
	if !installed["from-mount.jar"] || installed["from-controller.jar"] {
		t.Fatalf("installed = %v", installed)
	}
}

func TestInstallModWritesTheMappedRoot(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	controller := filepath.Join(dir, "controller", "srv-data", "mods")
	if err := os.MkdirAll(controller, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controller, "from-controller.jar"), []byte("controller"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-install", filepath.Join(dir, "controller", "srv-data"), mount)

	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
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
	NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: download.URL}).handleInstall(rec, req, server)
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(mount, "srv-data", "mods", "example.jar"))
	if err != nil || string(got) != "jar-bytes" {
		t.Fatalf("mapped jar = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(controller, "example.jar")); !os.IsNotExist(err) {
		t.Fatalf("controller jar exists: %v", err)
	}
}

func TestInstallModInterruptedRetryPreservesExistingJAR(t *testing.T) {
	root := t.TempDir()
	modsDir := filepath.Join(root, "mods")
	if err := os.MkdirAll(modsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jarPath := filepath.Join(modsDir, "example.jar")
	if err := os.WriteFile(jarPath, []byte("complete-jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	brokenDownload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "32")
		_, _ = w.Write([]byte("partial"))
	}))
	t.Cleanup(brokenDownload.Close)
	store := setupTestStore(t)
	server := &storage.Server{ID: "retry", Name: "retry", DataPath: root, ModLoader: storage.ModLoaderFabric}
	resp, err := NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: brokenDownload.URL}).Install(t.Context(), server, []InstallModItem{
		{Name: "Example", FileName: "example.jar", DownloadURL: brokenDownload.URL},
	}, ModInstallActor{})
	if err != nil || resp.Success || len(resp.Errors) != 1 || len(resp.Installed) != 0 {
		t.Fatalf("bad retry was not reported: %+v, %v", resp, err)
	}
	if got, err := os.ReadFile(jarPath); err != nil || string(got) != "complete-jar" {
		t.Fatalf("retry changed the already-installed jar: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(modsDir); err != nil || len(entries) != 1 {
		t.Fatalf("interrupted retry left staged data: %v, %v", entries, err)
	}
}

func TestInstallModLegacyFilenameKeyRoundTrip(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-legacy-key2", filepath.Join(dir, "controller", "srv-data"), mount)

	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
	}))
	t.Cleanup(download.Close)

	payload := `{"items":[{"name":"Example","filename":"legacy.jar","download_url":"` + download.URL + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader([]byte(payload)))
	rec := httptest.NewRecorder()
	NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: download.URL}).handleInstall(rec, req, server)
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}
	var resp InstallModsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v body %s", err, rec.Body.String())
	}
	if !resp.Success || len(resp.Installed) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	got, err := os.ReadFile(filepath.Join(mount, "srv-data", "mods", "legacy.jar"))
	if err != nil || string(got) != "jar-bytes" {
		t.Fatalf("mapped jar = %q, %v", got, err)
	}
}

func TestInstallModConfinesTraversalFilenames(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-traversal", filepath.Join(dir, "controller", "srv-data"), mount)

	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
	}))
	t.Cleanup(download.Close)

	body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{{
		Name: "Evil", FileName: "../evil.jar", DownloadURL: download.URL,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: download.URL}).handleInstall(rec, req, server)
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.jar")); !os.IsNotExist(err) {
		t.Fatalf("traversal escaped mods dir")
	}
	got, err := os.ReadFile(filepath.Join(mount, "srv-data", "mods", "evil.jar"))
	if err != nil || string(got) != "jar-bytes" {
		t.Fatalf("mapped jar = %q, %v", got, err)
	}
}

func TestInstallModRefusesAnUnreachableRemoteNode(t *testing.T) {
	store := setupTestStore(t)
	controller := filepath.Join(t.TempDir(), "controller", "srv-data")
	server := seedRemoteModServer(t, store, "srv-bare", controller, "")

	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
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
	NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: download.URL}).handleInstall(rec, req, server)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(controller); !os.IsNotExist(err) {
		t.Fatalf("controller data path %s: %v", controller, err)
	}
}

func TestPackwizBakeWritesTheMappedRoot(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-bake", filepath.Join(dir, "controller", "srv-data"), mount)

	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("baked-jar"))
	}))
	t.Cleanup(download.Close)

	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&packwiz.Pack{
		Name: "Bake", MCVersion: "1.20.1", ModLoader: "fabric",
		Mods: []packwiz.ModItem{{
			Name: "Example", FileName: "example.jar", Side: "server", DownloadURL: download.URL,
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
	NewPackwizHandler(mgr, store, nil, logger.New(), nil, newTestDeployEnforcer(t, store), nil).handleDeploy(rec, req, pack.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("bake status = %d body %s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(mount, "srv-data", "mods", "example.jar"))
	if err != nil || string(got) != "baked-jar" {
		t.Fatalf("mapped jar = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "controller", "srv-data", "mods", "example.jar")); !os.IsNotExist(err) {
		t.Fatalf("controller jar exists: %v", err)
	}
}

func TestPackwizBakeRejectsUnresolvedCurseForgeManifestMods(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-cf-bake", filepath.Join(dir, "controller", "srv-data"), mount)

	archive := testZipBytes(t, map[string]string{"manifest.json": `{
		"name": "CurseForge Pack",
		"minecraft": {"version": "1.20.4", "modLoaders": [{"id": "forge-49.0.1", "primary": true}]},
		"files": [
			{"projectID": 100, "fileID": 101, "required": false},
			{"projectID": 200, "fileID": 201, "required": true}
		]
	}`})
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	pack, err := mgr.ImportCurseForge(bytes.NewReader(archive), int64(len(archive)), packwiz.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("bake requested a direct download despite the unavailable required entry")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(download.Close)
	if err := mgr.AddMod(pack.ID, packwiz.ModItem{
		Slug: "a-available", Name: "Available", FileName: "available.jar", Side: "server", DownloadURL: download.URL,
	}); err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(DeployPackRequest{ServerID: server.ID, Mode: "bake"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(testAdminContext(context.Background()), http.MethodPost, "/deploy", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	NewPackwizHandler(mgr, store, nil, logger.New(), nil, newTestDeployEnforcer(t, store), nil).handleDeploy(rec, req, pack.ID)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bake status = %d body %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(response.Error, "no direct download URL is available for CurseForge project 200, file 201") ||
		!strings.Contains(response.Error, "CurseForge modpack library") {
		t.Fatalf("unexpected bake error: %q", response.Error)
	}
	if _, err := os.Stat(filepath.Join(mount, "srv-data")); !os.IsNotExist(err) {
		t.Fatalf("mapped data directory changed: %v", err)
	}
	got, err := store.GetServer(context.Background(), server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MCVersion != server.MCVersion || got.ModLoader != server.ModLoader {
		t.Fatalf("bake changed the server version and loader to %s / %s", got.MCVersion, got.ModLoader)
	}
}

func TestInstallModWritesActivityLog(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	mount := filepath.Join(dir, "mount")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatal(err)
	}
	server := seedRemoteModServer(t, store, "srv-activity", filepath.Join(dir, "controller", "srv-data"), mount)

	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
	}))
	t.Cleanup(download.Close)

	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	// Success installs one mod.
	body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{{
		Name: "Example", FileName: "example.jar", DownloadURL: download.URL,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	NewModOnlineManager(store, logger.New(), nil, nil, ModOnlineOptions{ModrinthBaseURL: download.URL}).handleInstall(rec, req, server)
	if rec.Code != http.StatusOK {
		t.Fatalf("install status = %d body %s", rec.Code, rec.Body.String())
	}

	// Failure (missing filename) still audits.
	bad, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{{
		Name: "Broken", DownloadURL: download.URL,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	badReq := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(bad))
	badRec := httptest.NewRecorder()
	NewModOnlineManager(store, logger.New(), nil, nil).handleInstall(badRec, badReq, server)
	if badRec.Code != http.StatusOK {
		t.Fatalf("failed install status = %d body %s", badRec.Code, badRec.Body.String())
	}

	rows, err := activity.List(store.DB(), server.ID, "", time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("activity rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.Event != activity.EventModInstall {
			t.Fatalf("event = %q, want %q", row.Event, activity.EventModInstall)
		}
	}
	// Same-second timestamps can tie, so match rows by content, not order.
	var sawFailure, sawSuccess bool
	for _, row := range rows {
		if strings.Contains(row.Properties, "missing url or filename") {
			sawFailure = true
		}
		if strings.Contains(row.Properties, "example.jar") {
			sawSuccess = true
		}
	}
	if !sawFailure {
		t.Fatalf("no failure row; rows = %+v", rows)
	}
	if !sawSuccess {
		t.Fatalf("no success row; rows = %+v", rows)
	}
}
