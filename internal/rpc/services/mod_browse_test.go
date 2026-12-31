// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/rpc/handlers"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func seedModBrowseServer(t *testing.T, store *storage.Store) *storage.Server {
	t.Helper()
	server := &storage.Server{
		ID: "srv-browse", Name: "srv-browse", NodeID: "local",
		DataPath:  filepath.Join(t.TempDir(), "data"),
		ModLoader: storage.ModLoaderFabric, MCVersion: "1.20.1",
	}
	if err := store.CreateServer(context.Background(), server); err != nil {
		t.Fatal(err)
	}
	return server
}

// TestModBrowseServiceSearchUsesSharedOperation verifies that the generated
// service maps the shared browse result (including int64 and side fields) and
// that Studio's "none" browse mode resolves without a server row.
func TestModBrowseServiceSearchUsesSharedOperation(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			t.Errorf("unexpected provider path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":[{"project_id":"AANobbMI","slug":"sodium","title":"Sodium","description":"fast","icon_url":"https://icon/sodium.png","author":"jelly","downloads":123456,"categories":["optimization"],"client_side":"required","server_side":"optional"}],"total_hits":1,"limit":25,"offset":0}`))
	}))
	defer provider.Close()

	store := setupTestStore(t)
	manager := handlers.NewModOnlineManager(store, logger.New(), nil, nil, handlers.ModOnlineOptions{ModrinthBaseURL: provider.URL})
	svc := NewModBrowseService(store, manager, nil)

	resp, err := svc.SearchMods(context.Background(), connect.NewRequest(&v1.SearchModsRequest{
		ServerId: "none", Query: "sodium", Platform: "modrinth",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.Count != 1 || len(resp.Msg.Results) != 1 {
		t.Fatalf("unexpected response %v", resp.Msg)
	}
	got := resp.Msg.Results[0]
	if got.Id != "AANobbMI" || got.Slug != "sodium" || got.IconUrl != "https://icon/sodium.png" ||
		got.Downloads != 123456 || got.ClientSide != "required" || got.ServerSide != "optional" ||
		got.Platform != "modrinth" || len(got.Categories) != 1 || got.Categories[0] != "optimization" {
		t.Fatalf("shared result was not mapped to proto: %v", got)
	}
}

// TestModBrowseServiceInstallMatchesSharedOperation installs the same batch
// through the generated service and the shared operation, then compares the
// reported outcome and the bytes written to the mods directory.
func TestModBrowseServiceInstallMatchesSharedOperation(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	store := setupTestStore(t)
	server := seedModBrowseServer(t, store)
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("jar-bytes"))
	}))
	defer download.Close()

	manager := handlers.NewModOnlineManager(store, logger.New(), nil, nil, handlers.ModOnlineOptions{ModrinthBaseURL: download.URL})
	svc := NewModBrowseService(store, manager, nil)
	items := []handlers.InstallModItem{{Name: "Example", FileName: "example.jar", DownloadURL: download.URL}}

	protoResp, err := svc.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
		ServerId: server.ID,
		Items:    []*v1.InstallModEntry{{Name: "Example", FileName: "example.jar", DownloadUrl: download.URL}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	sharedResp, browseErr := manager.Install(context.Background(), server, items, handlers.ModInstallActor{})
	if browseErr != nil {
		t.Fatal(browseErr)
	}
	if !protoResp.Msg.Success || protoResp.Msg.Success != sharedResp.Success ||
		len(protoResp.Msg.Installed) != 1 || protoResp.Msg.Installed[0] != "example.jar" ||
		protoResp.Msg.Installed[0] != sharedResp.Installed[0] || protoResp.Msg.Message != sharedResp.Message {
		t.Fatalf("generated response %v differs from shared response %v", protoResp.Msg, sharedResp)
	}
	got, err := os.ReadFile(filepath.Join(server.DataPath, "mods", "example.jar"))
	if err != nil || string(got) != "jar-bytes" {
		t.Fatalf("installed jar = %q, %v", got, err)
	}
}

// TestModBrowseServiceErrorMapping proves the generated service preserves the
// shared operation's failure semantics: unknown resources, invalid input and
// per-item download failures are not collapsed into a generic success.
func TestModBrowseServiceErrorMapping(t *testing.T) {
	store := setupTestStore(t)
	seedModBrowseServer(t, store)

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer failing.Close()

	manager := handlers.NewModOnlineManager(store, logger.New(), nil, nil)
	svc := NewModBrowseService(store, manager, nil)

	if _, err := svc.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
		ServerId: "missing", Items: []*v1.InstallModEntry{{FileName: "a.jar", DownloadUrl: failing.URL}},
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown server code = %v, want NotFound (%v)", connect.CodeOf(err), err)
	}

	if _, err := svc.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
		ServerId: "srv-browse",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty items code = %v, want InvalidArgument (%v)", connect.CodeOf(err), err)
	}

	pub, err := module.TryBeginServerStagedPublication("srv-browse")
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
		ServerId: "srv-browse",
		Items:    []*v1.InstallModEntry{{Name: "Blocked", FileName: "blocked.jar", DownloadUrl: failing.URL}},
	}))
	pub.Release()
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), module.ErrStagedPublication.Error()) {
		t.Fatalf("held module gate code/err = %v / %v, want FailedPrecondition", connect.CodeOf(err), err)
	}

	resp, err := svc.InstallMods(context.Background(), connect.NewRequest(&v1.InstallModsRequest{
		ServerId: "srv-browse",
		Items:    []*v1.InstallModEntry{{Name: "Broken", FileName: "broken.jar", DownloadUrl: failing.URL}},
	}))
	if err != nil {
		t.Fatalf("per-item failure should stay in the response: %v", err)
	}
	if resp.Msg.Success || len(resp.Msg.Errors) != 1 || len(resp.Msg.Installed) != 0 {
		t.Fatalf("per-item failure was not preserved: %v", resp.Msg)
	}

	if _, err := svc.GetModVersions(context.Background(), connect.NewRequest(&v1.GetModVersionsRequest{
		ServerId: "missing", Project: "sodium",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown server versions code = %v, want NotFound (%v)", connect.CodeOf(err), err)
	}
}

// Provider outages are mapped across the generated transport without turning
// them into an empty catalog: a total outage is CodeUnavailable and a partial
// one keeps the results plus the provider warning.
func TestModBrowseServiceSearchProviderOutcomes(t *testing.T) {
	store := setupTestStore(t)
	server := &storage.Server{
		ID: "srv-paper-browse", Name: "srv-paper-browse", NodeID: "local",
		DataPath:  filepath.Join(t.TempDir(), "data"),
		ModLoader: storage.ModLoaderPaper, MCVersion: "1.21.1",
	}
	if err := store.CreateServer(context.Background(), server); err != nil {
		t.Fatal(err)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SECRET_PROVIDER_BODY", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
	}))
	defer empty.Close()

	total := handlers.NewModOnlineManager(store, logger.New(), nil, nil, handlers.ModOnlineOptions{ModrinthBaseURL: down.URL})
	_, err := NewModBrowseService(store, total, nil).SearchMods(context.Background(), connect.NewRequest(&v1.SearchModsRequest{
		ServerId: server.ID, Platform: "modrinth", Loader: "fabric", Query: "needle-query",
	}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("total outage code = %v, want Unavailable (%v)", connect.CodeOf(err), err)
	}
	if !strings.Contains(err.Error(), indexers.ProviderSearchUnavailablePrefix) ||
		strings.Contains(err.Error(), "SECRET_PROVIDER_BODY") ||
		strings.Contains(err.Error(), "needle-query") {
		t.Fatalf("total outage leaked details: %v", err)
	}

	hangarDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SECRET_HANGAR_BODY", http.StatusInternalServerError)
	}))
	defer hangarDown.Close()
	modrinthHit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[{"project_id":"paper-hit","slug":"paper-hit","title":"Paper Hit","description":"ok","categories":["paper"],"client_side":"optional","server_side":"required","downloads":10,"icon_url":""}],"offset":0,"limit":25,"total_hits":1}`))
	}))
	defer modrinthHit.Close()

	partial := handlers.NewModOnlineManager(store, logger.New(), nil, nil, handlers.ModOnlineOptions{
		HangarBaseURL: hangarDown.URL, ModrinthBaseURL: modrinthHit.URL,
	})
	resp, err := NewModBrowseService(store, partial, nil).SearchMods(context.Background(), connect.NewRequest(&v1.SearchModsRequest{
		ServerId: server.ID, Loader: "paper", Query: "needle-query",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.Results) != 1 || resp.Msg.Results[0].Slug != "paper-hit" {
		t.Fatalf("partial outage lost surviving results: %v", resp.Msg)
	}
	if len(resp.Msg.Warnings) != 1 || !strings.Contains(resp.Msg.Warnings[0], "hangar") {
		t.Fatalf("partial outage warning missing: %v", resp.Msg.Warnings)
	}
	if strings.Contains(resp.Msg.Warnings[0], "SECRET_HANGAR_BODY") || strings.Contains(resp.Msg.Warnings[0], "needle-query") {
		t.Fatalf("partial outage warning leaked details: %v", resp.Msg.Warnings)
	}
}
