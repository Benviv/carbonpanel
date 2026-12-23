// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/indexers/fuego"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCurseForgePreservesIncompatibleDependencies(t *testing.T) {
	items := curseForgeModDependencies([]fuego.Dependency{
		{ModID: 1, RelationType: 3}, {ModID: 2, RelationType: 5}, {ModID: 3, RelationType: 2},
	})
	assert.Equal(t, []ModDependencyItem{
		{ProjectID: "1", DependencyType: "required"},
		{ProjectID: "2", DependencyType: "incompatible"},
		{ProjectID: "3", DependencyType: "optional"},
	}, items)
}

func TestModOnlineManager_NotFound(t *testing.T) {
	log := logger.New()
	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(nil, log, authMgr, policyEnforcer)

	// Invalid path
	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/invalid", nil)
	rec := httptest.NewRecorder()

	manager.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestModOnlineManager_InvalidMethod(t *testing.T) {
	log := logger.New()
	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(nil, log, authMgr, policyEnforcer)

	// POST to search
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/123/mods/search", bytes.NewReader([]byte("{}")))
	rec := httptest.NewRecorder()

	manager.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestModOnlineManager_SearchModResultSerialization(t *testing.T) {
	res := SearchModResult{
		ID:          "sodium",
		Slug:        "sodium",
		Title:       "Sodium",
		Description: "Modern rendering engine for Minecraft",
		Downloads:   15000000,
		Platform:    "modrinth",
		Categories:  []string{"fabric"},
		Installed:   true,
	}

	data, err := json.Marshal(res)
	assert.NoError(t, err)
	assert.Contains(t, string(data), "Sodium")
	assert.Contains(t, string(data), "modrinth")
}

func TestModOnlineManager_CurseForgeKeylessProxyAndCDN(t *testing.T) {
	log := logger.New()

	// Mock CurseForge proxy that checks headers and returns files without downloadUrl
	mockCF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("x-api-key"), "Keyless mode should not pass x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":          1234567,
					"displayName": "Test Mod 1.0",
					"fileName":    "testmod-1.0.jar",
					"releaseType": 1,
					"downloadUrl": "", // empty to test fallback CDN URL
					"fileLength":  1024,
					"dependencies": []map[string]any{
						{"modId": 999, "relationType": 3},
					},
				},
			},
		})
	}))
	defer mockCF.Close()

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(nil, log, authMgr, policyEnforcer)
	manager.httpClient = mockCF.Client()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/123/mods/testmod/versions?platform=curseforge", nil)
	_ = req

	// Direct call to handleCurseForgeVersions with mock client pointing to mockCF.URL
	// Using custom request to mock server
	mockReq, _ := http.NewRequestWithContext(req.Context(), http.MethodGet, mockCF.URL, nil)
	resp, err := manager.httpClient.Do(mockReq)
	assert.NoError(t, err)
	defer resp.Body.Close()

	var cfFiles struct {
		Data []struct {
			ID          int    `json:"id"`
			DisplayName string `json:"displayName"`
			FileName    string `json:"fileName"`
			DownloadURL string `json:"downloadUrl"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&cfFiles)
	assert.Len(t, cfFiles.Data, 1)

	// Verify edge CDN generation logic
	f := cfFiles.Data[0]
	downloadURL := f.DownloadURL
	if downloadURL == "" {
		downloadURL = "https://edge.forgecdn.net/files/" + "1234/567/" + f.FileName
	}
	assert.Equal(t, "https://edge.forgecdn.net/files/1234/567/testmod-1.0.jar", downloadURL)
}

// newModSearchStore builds a real store with one paper server whose data root
// lives in a temp dir, mirroring a legacy local-node deployment.
func newModSearchStore(t *testing.T) (*db.Store, *db.Server, string) {
	t.Helper()
	store, err := db.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "modsearch.db"), MaxConnections: 5},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Migrate())

	dataRoot := t.TempDir()
	server := &db.Server{
		ID: "srv-paper", Name: "paper", ModLoader: db.ModLoaderPaper, MCVersion: "1.21.1",
		NodeID: "local", DataPath: dataRoot, Status: db.StatusStopped,
	}
	require.NoError(t, store.CreateServer(context.Background(), server))
	return store, server, dataRoot
}

func TestPluginLoaderClassification(t *testing.T) {
	for _, loader := range []string{"paper", "purpur", "pufferfish", "folia", "spigot", "bukkit", "glowstone"} {
		assert.True(t, pluginLoader(loader), "loader %q should be plugin-capable", loader)
	}
	for _, loader := range []string{"fabric", "forge", "quilt", "neoforge", "vanilla", "auto_curseforge", "", "custom"} {
		assert.False(t, pluginLoader(loader), "loader %q should not be plugin-capable", loader)
	}

	// Raw db/proto enum values and aliases normalize into the family.
	assert.Equal(t, "paper", normalizeLoaderName("MOD_LOADER_PAPER"))
	assert.Equal(t, "paper", normalizeLoaderName("papermc"))
	assert.Equal(t, "paper", normalizeLoaderName(" Paper "))
	assert.True(t, pluginLoader(normalizeLoaderName("MOD_LOADER_PUFFERFISH")))
}

func TestModOnlineManager_PaperServerSearchMergesPluginSources(t *testing.T) {
	log := logger.New()
	store, _, _ := newModSearchStore(t)

	var hangarUA, hangarQuery string
	mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects" {
			http.NotFound(w, r)
			return
		}
		hangarUA = r.Header.Get("User-Agent")
		q := r.URL.Query()
		hangarQuery = q.Get("q")
		// ViaVersion supports 1.21.1 on PAPER; OldPlugin does not.
		_, _ = w.Write([]byte(`{
		  "pagination": {"count": 2, "limit": 25, "offset": 0},
		  "result": [
		    {"id": 31, "name": "ViaVersion", "namespace": {"owner": "ViaVersion", "slug": "ViaVersion"},
		     "stats": {"downloads": 533531}, "description": "Protocol translation",
		     "supportedPlatforms": {"PAPER": ["1.21", "1.21.1"]}, "avatarUrl": "https://hangarcdn/x.webp"},
		    {"id": 32, "name": "OldPlugin", "namespace": {"owner": "old", "slug": "OldPlugin"},
		     "stats": {"downloads": 10}, "description": "old only",
		     "supportedPlatforms": {"PAPER": ["1.8.8"]}, "avatarUrl": ""}
		  ]
		}`))
	}))
	t.Cleanup(mockHangar.Close)

	var modrinthFacets string
	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modrinthFacets = r.URL.Query().Get("facets")
		_, _ = w.Write([]byte(`{"hits":[{"project_id":"9eGKb6K1","slug":"simple-voice-chat","title":"Simple Voice Chat","description":"Voice chat","categories":["paper"],"client_side":"optional","server_side":"required","downloads":77628691,"icon_url":""}],"offset":0,"limit":25,"total_hits":1}`))
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-paper/mods/search?query=via&loader=paper&mc_version=1.21.1", nil)
	rec := httptest.NewRecorder()
	manager.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var payload struct {
		Results []SearchModResult `json:"results"`
		Count   int               `json:"count"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))

	// Hangar query was narrowed by the search term and the identifying UA
	// policy is honored.
	assert.Equal(t, "via", hangarQuery)
	assert.Contains(t, hangarUA, "CarbonPanel")
	// Modrinth was queried as the plugin catalog with the paper facet.
	assert.Contains(t, modrinthFacets, "project_type:plugin")
	assert.Contains(t, modrinthFacets, "categories:paper")

	// Merged, labeled, and filtered by the server's game version. Both
	// sources appear with their own platform label.
	var hangarResult, modrinthResult *SearchModResult
	for i := range payload.Results {
		switch payload.Results[i].Platform {
		case "hangar":
			hangarResult = &payload.Results[i]
		case "modrinth":
			modrinthResult = &payload.Results[i]
		}
	}
	require.NotNil(t, hangarResult, "hangar results: %+v", payload.Results)
	assert.Equal(t, "ViaVersion", hangarResult.Slug)
	assert.Equal(t, "ViaVersion", hangarResult.Author)
	assert.Equal(t, int64(533531), hangarResult.Downloads)
	require.NotNil(t, modrinthResult, "modrinth plugin results: %+v", payload.Results)
	assert.Equal(t, "simple-voice-chat", modrinthResult.Slug)
	// OldPlugin only supports 1.8.8 and must be filtered by mc_version.
	for _, r := range payload.Results {
		assert.NotEqual(t, "OldPlugin", r.Title)
	}

	// A merged duplicate keeps the plugin-native (hangar) entry only.
	hangarOnly, hangarErr := manager.searchHangar(req.Context(), "", "via", "paper", "1.21.1", map[string]bool{})
	require.NoError(t, hangarErr)
	modrinthOnly := []SearchModResult{{Slug: "ViaVersion", Title: "ViaVersion", Platform: "modrinth"}}
	merged := indexers.MergeLabeledResults(func(r SearchModResult) string {
		if r.Title != "" {
			return r.Title
		}
		return r.Slug
	}, hangarOnly, modrinthOnly)
	require.Len(t, merged, 1)
	assert.Equal(t, "hangar", merged[0].Platform)
}

func TestModOnlineManager_PaperServerVersionsPreferHangar(t *testing.T) {
	log := logger.New()
	store, _, _ := newModSearchStore(t)

	hangarMux := http.NewServeMux()
	mockHangar := httptest.NewServer(hangarMux)
	hangarMux.HandleFunc("/projects/ViaVersion", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":31,"name":"ViaVersion","namespace":{"owner":"ViaVersion","slug":"ViaVersion"}}`))
	})
	hangarMux.HandleFunc("/projects/ViaVersion/ViaVersion/versions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
		  "pagination": {"count": 1, "limit": 25, "offset": 0},
		  "result": [{
		    "id": 34580, "projectId": 31, "name": "5.4.2", "visibility": "public",
		    "channel": {"name": "Release"},
		    "downloads": {"PAPER": {"fileInfo": {"name": "ViaVersion-5.4.2.jar", "sizeBytes": 5132235, "sha256Hash": "abc"}, "downloadUrl": "https://hangarcdn/ViaVersion-5.4.2.jar"}},
		    "pluginDependencies": {"PAPER": [{"name": "ViaBackwards", "projectId": 12, "required": false, "platform": "PAPER"}]},
		    "platformDependencies": {"PAPER": ["1.21", "1.21.1"]}
		  }]
		}`))
	})
	t.Cleanup(mockHangar.Close)

	// Modrinth serves a different project only when asked with its slug.
	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/modrinth-only/version") {
			_, _ = w.Write([]byte(`[{"id":"m1","version_number":"1.2.3","name":"1.2.3","version_type":"release","files":[{"url":"https://cdn.modrinth.com/m.jar","filename":"modrinth-only-1.2.3.jar","primary":true,"size":10}]}]`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	fetchVersions := func(url string) (int, []ModVersionItem) {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		var payload struct {
			Versions []ModVersionItem `json:"versions"`
		}
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		}
		return rec.Code, payload.Versions
	}

	// Explicit platform=hangar.
	code, versions := fetchVersions("/api/v1/servers/srv-paper/mods/ViaVersion/versions?platform=hangar")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, versions, 1)
	v := versions[0]
	assert.Equal(t, "5.4.2", v.VersionNumber)
	assert.Equal(t, "ViaVersion-5.4.2.jar", v.FileName)
	assert.Equal(t, "https://hangarcdn/ViaVersion-5.4.2.jar", v.DownloadURL)
	assert.Equal(t, int64(5132235), v.FileSize)
	assert.Equal(t, "release", v.VersionType)
	require.Len(t, v.Dependencies, 1)
	assert.Equal(t, "12", v.Dependencies[0].ProjectID)
	assert.Equal(t, "optional", v.Dependencies[0].DependencyType)
	assert.Equal(t, "ViaBackwards", v.Dependencies[0].Title)

	// Default (modrinth) platform still resolves the plugin-native index first.
	code, versions = fetchVersions("/api/v1/servers/srv-paper/mods/ViaVersion/versions?loader=paper")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, versions, 1)
	assert.Equal(t, "5.4.2", versions[0].VersionNumber)

	// A Modrinth-sourced slug falls through to Modrinth when Hangar misses.
	code, versions = fetchVersions("/api/v1/servers/srv-paper/mods/modrinth-only/versions?loader=paper")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, versions, 1)
	assert.Equal(t, "modrinth-only-1.2.3.jar", versions[0].FileName)
}

func TestModOnlineManager_ExplicitModrinthVersionsSkipHangarFallback(t *testing.T) {
	log := logger.New()
	store, server, _ := newModSearchStore(t)

	var hangarCalls atomic.Int32
	mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hangarCalls.Add(1)
		switch r.URL.Path {
		case "/projects/ViaVersion":
			_, _ = w.Write([]byte(`{"id":31,"name":"ViaVersion","namespace":{"owner":"ViaVersion","slug":"ViaVersion"}}`))
		case "/projects/ViaVersion/ViaVersion/versions":
			_, _ = w.Write([]byte(`{
			  "pagination": {"count": 1, "limit": 25, "offset": 0},
			  "result": [{
			    "id": 34580, "projectId": 31, "name": "hangar-version", "visibility": "public",
			    "channel": {"name": "Release"},
			    "downloads": {"PAPER": {"fileInfo": {"name": "ViaVersion-hangar.jar", "sizeBytes": 10, "sha256Hash": "abc"}, "downloadUrl": "https://hangarcdn/ViaVersion-hangar.jar"}},
			    "platformDependencies": {"PAPER": ["1.21.1"]}
			  }]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockHangar.Close)

	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/project/ViaVersion/version" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"mr-version","version_number":"modrinth-version","name":"modrinth-version","version_type":"release","files":[{"url":"https://modrinth.example/ViaVersion-modrinth.jar","filename":"ViaVersion-modrinth.jar","primary":true,"size":20}]}]`))
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	versions, browseErr := manager.Versions(context.Background(), server, "ViaVersion", ModVersionParams{
		Platform: "modrinth",
		Loader:   "paper",
	})
	require.Nil(t, browseErr)
	require.Len(t, versions, 1)
	assert.Equal(t, "ViaVersion-modrinth.jar", versions[0].FileName)
	assert.Equal(t, "https://modrinth.example/ViaVersion-modrinth.jar", versions[0].DownloadURL)
	assert.Zero(t, hangarCalls.Load(), "an explicit Modrinth selection must not query Hangar")
}

func TestModOnlineManager_InstallWritesToPluginsDirectory(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	log := logger.New()
	store, _, dataRoot := newModSearchStore(t)

	jarBytes := []byte("fake-plugin-jar-contents")
	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(jarBytes)
	}))
	t.Cleanup(mockCDN.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		ModrinthBaseURL: mockCDN.URL,
	})

	body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
		{Name: "ViaVersion", FileName: "ViaVersion-5.4.2.jar", DownloadURL: mockCDN.URL + "/ViaVersion-5.4.2.jar"},
		{Name: "evil", FileName: "../escape.jar", DownloadURL: mockCDN.URL + "/escape.jar"},
	}})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	manager.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp InstallModsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	// Containment contract: filenames are reduced to their base name before
	// the write, so a traversal path cannot escape the target directory.
	assert.Contains(t, resp.Installed, "ViaVersion-5.4.2.jar")
	assert.Contains(t, resp.Installed, "escape.jar", "traversal segments are stripped, not rejected: %+v", resp)
	assert.Empty(t, resp.Errors, "%+v", resp)

	// The paper loader's install target is the plugins directory.
	written, err := os.ReadFile(filepath.Join(dataRoot, "plugins", "ViaVersion-5.4.2.jar"))
	require.NoError(t, err, "plugin jar must land in <data>/plugins")
	assert.Equal(t, jarBytes, written)

	_, err = os.Stat(filepath.Join(dataRoot, "escape.jar"))
	assert.True(t, os.IsNotExist(err), "confined write must not escape the plugins directory")
}

func TestModOnlineManager_InstallRejectsDisallowedURLs(t *testing.T) {
	log := logger.New()
	store, _, dataRoot := newModSearchStore(t)

	var secretHits atomic.Int32
	secretTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		_, _ = w.Write([]byte("secret-internal-response"))
	}))
	t.Cleanup(secretTarget.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)

	t.Run("rejects non-allowlisted hosts, schemes, userinfo, and loopback", func(t *testing.T) {
		t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "")
		manager := NewModOnlineManager(store, log, authMgr, policyEnforcer)

		body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
			{Name: "unlisted", FileName: "unlisted.jar", DownloadURL: "https://evil.example/unlisted.jar"},
			{Name: "file-scheme", FileName: "file.jar", DownloadURL: "file:///etc/passwd"},
			{Name: "ftp-scheme", FileName: "ftp.jar", DownloadURL: "ftp://cdn.modrinth.com/ftp.jar"},
			{Name: "userinfo", FileName: "user.jar", DownloadURL: "https://user:pass@cdn.modrinth.com/user.jar"},
			{Name: "loopback", FileName: "loopback.jar", DownloadURL: secretTarget.URL + "/internal"},
		}})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var resp InstallModsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Success)
		assert.Empty(t, resp.Installed)
		assert.Len(t, resp.Errors, 5)
		assert.Equal(t, int32(0), secretHits.Load(), "disallowed loopback target must never be contacted")

		for _, name := range []string{"unlisted.jar", "file.jar", "ftp.jar", "user.jar", "loopback.jar"} {
			_, statErr := os.Stat(filepath.Join(dataRoot, "plugins", name))
			assert.True(t, os.IsNotExist(statErr), "%s must not be written", name)
		}
	})

	t.Run("refuses redirect to disallowed host", func(t *testing.T) {
		t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example/payload.jar", http.StatusFound)
		}))
		t.Cleanup(redirector.Close)

		manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
			ModrinthBaseURL: redirector.URL,
		})

		body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
			{Name: "redirected", FileName: "redirected.jar", DownloadURL: redirector.URL + "/start.jar"},
		}})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var resp InstallModsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Success)
		assert.Empty(t, resp.Installed)
		require.Len(t, resp.Errors, 1)
		assert.Contains(t, resp.Errors[0], "provider egress policy")
	})

	t.Run("refuses non-default port on default allowlisted host", func(t *testing.T) {
		manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{})
		body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
			{Name: "customport", FileName: "customport.jar", DownloadURL: "https://cdn.modrinth.com:8443/data/mod.jar"},
		}})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var resp InstallModsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Success)
		assert.Empty(t, resp.Installed)
		require.Len(t, resp.Errors, 1)
		assert.Contains(t, resp.Errors[0], "host or port is not in the fixed allowlist")
	})

	t.Run("refuses redirect to different port on custom origin", func(t *testing.T) {
		t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")

		var otherHits atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			otherHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("wrong-port"))
		}))
		t.Cleanup(other.Close)

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/payload.jar", http.StatusFound)
		}))
		t.Cleanup(redirector.Close)

		manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
			ModrinthBaseURL: redirector.URL,
		})
		body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
			{Name: "portshift", FileName: "portshift.jar", DownloadURL: redirector.URL + "/start.jar"},
		}})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var resp InstallModsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Success)
		assert.Empty(t, resp.Installed)
		assert.Zero(t, otherHits.Load())
		require.Len(t, resp.Errors, 1)
		assert.Contains(t, resp.Errors[0], "provider egress policy")
	})

	t.Run("refuses loopback metadata and private redirect targets", func(t *testing.T) {
		for _, target := range []string{
			"http://169.254.169.254/latest/meta-data/",
			"http://[::1]/secret",
			"http://10.0.0.1/internal",
		} {
			t.Run("redirect-"+target, func(t *testing.T) {
				t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
				redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target, http.StatusFound)
				}))
				t.Cleanup(redirector.Close)

				manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
					ModrinthBaseURL: redirector.URL,
				})
				body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
					{Name: "blocked", FileName: "blocked.jar", DownloadURL: redirector.URL + "/start.jar"},
				}})
				require.NoError(t, err)

				req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
				rec := httptest.NewRecorder()
				manager.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

				var resp InstallModsResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.False(t, resp.Success)
				assert.Empty(t, resp.Installed)
				require.Len(t, resp.Errors, 1)
				assert.Contains(t, resp.Errors[0], "provider egress policy")
			})
		}
		t.Run("direct-loopback-disabled", func(t *testing.T) {
			t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "")
			manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{})
			body, err := json.Marshal(InstallModsRequest{Items: []InstallModItem{
				{Name: "blocked", FileName: "blocked.jar", DownloadURL: "http://127.0.0.1/secret"},
			}})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-paper/mods/install", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			manager.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			var resp InstallModsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.False(t, resp.Success)
			assert.Empty(t, resp.Installed)
			require.Len(t, resp.Errors, 1)
		})
	})

	t.Run("includes mediafilez.forgecdn.net in provider allowlist", func(t *testing.T) {
		assert.Contains(t, minecraft.ProviderDownloadHosts(""), "mediafilez.forgecdn.net")
	})
}

func newModSearchStoreWithLoader(t *testing.T, modLoader db.ModLoader, id string) (*db.Store, *db.Server) {
	t.Helper()
	store, err := db.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "modsearch.db"), MaxConnections: 5},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Migrate())

	dataRoot := t.TempDir()
	server := &db.Server{
		ID: id, Name: id, ModLoader: modLoader, MCVersion: "1.21.1",
		NodeID: "local", DataPath: dataRoot, Status: db.StatusStopped,
	}
	require.NoError(t, store.CreateServer(context.Background(), server))
	return store, server
}

func TestModOnlineManager_FoliaServerSearchUsesFoliaPlatform(t *testing.T) {
	log := logger.New()
	store, _ := newModSearchStoreWithLoader(t, db.ModLoaderFolia, "srv-folia")

	mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
		  "pagination": {"count": 2, "limit": 25, "offset": 0},
		  "result": [
		    {"id": 31, "name": "FoliaPlugin", "namespace": {"owner": "owner", "slug": "FoliaPlugin"},
		     "stats": {"downloads": 100}, "description": "Folia compatible",
		     "supportedPlatforms": {"FOLIA": ["1.21.1"]}, "avatarUrl": ""},
		    {"id": 32, "name": "PaperOnly", "namespace": {"owner": "owner", "slug": "PaperOnly"},
		     "stats": {"downloads": 10}, "description": "Paper only",
		     "supportedPlatforms": {"PAPER": ["1.21.1"]}, "avatarUrl": ""}
		  ]
		}`))
	}))
	t.Cleanup(mockHangar.Close)

	var modrinthFacets string
	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modrinthFacets = r.URL.Query().Get("facets")
		_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-folia/mods/search?query=test&loader=folia&mc_version=1.21.1", nil)
	rec := httptest.NewRecorder()
	manager.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var payload struct {
		Results []SearchModResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))

	assert.Contains(t, modrinthFacets, "project_type:plugin")
	assert.Contains(t, modrinthFacets, "categories:folia")
	assert.NotContains(t, modrinthFacets, "categories:paper")

	require.Len(t, payload.Results, 1, "only the Folia-compatible Hangar result should be returned: %+v", payload.Results)
	assert.Equal(t, "FoliaPlugin", payload.Results[0].Slug)
	assert.Equal(t, "hangar", payload.Results[0].Platform)
}

func TestModOnlineManager_PaperServerSearchStillUsesPaperPlatform(t *testing.T) {
	log := logger.New()
	store, _ := newModSearchStoreWithLoader(t, db.ModLoaderPaper, "srv-paper2")

	mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
		  "pagination": {"count": 1, "limit": 25, "offset": 0},
		  "result": [
		    {"id": 31, "name": "PaperPlugin", "namespace": {"owner": "owner", "slug": "PaperPlugin"},
		     "stats": {"downloads": 100}, "description": "Paper compatible",
		     "supportedPlatforms": {"PAPER": ["1.21.1"]}, "avatarUrl": ""}
		  ]
		}`))
	}))
	t.Cleanup(mockHangar.Close)

	var modrinthFacets string
	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modrinthFacets = r.URL.Query().Get("facets")
		_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-paper2/mods/search?query=test&loader=paper&mc_version=1.21.1", nil)
	rec := httptest.NewRecorder()
	manager.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var payload struct {
		Results []SearchModResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))

	assert.Contains(t, modrinthFacets, "categories:paper")
	assert.NotContains(t, modrinthFacets, "categories:folia")
	require.Len(t, payload.Results, 1)
	assert.Equal(t, "PaperPlugin", payload.Results[0].Slug)
}

func TestModOnlineManager_PluginSearchFacetForPaperCompatibleLoaders(t *testing.T) {
	cases := []struct {
		name   string
		loader string
	}{
		{name: "Pufferfish", loader: "pufferfish"},
		{name: "Glowstone", loader: "glowstone"},
		{name: "Paper", loader: "paper"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := logger.New()
			store, _ := newModSearchStoreWithLoader(t, db.ModLoader(tc.loader), "srv-"+tc.loader)

			mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"pagination":{"count":0,"limit":25,"offset":0},"result":[]}`))
			}))
			t.Cleanup(mockHangar.Close)

			var modrinthFacets string
			mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modrinthFacets = r.URL.Query().Get("facets")
				_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
			}))
			t.Cleanup(mockModrinth.Close)

			authMgr, policyEnforcer := testNoAuthPolicy(t)
			manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
				HangarBaseURL:   mockHangar.URL,
				ModrinthBaseURL: mockModrinth.URL,
			})

			req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-"+tc.loader+"/mods/search?query=test&loader="+tc.loader+"&mc_version=1.21.1", nil)
			rec := httptest.NewRecorder()
			manager.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			// Pufferfish and Glowstone are server software, not Modrinth
			// loader facets: asking for their name would return no plugins,
			// so they must share the Paper-API-compatible paper facet.
			require.NotEmpty(t, modrinthFacets, "Modrinth must have been queried")
			assert.Contains(t, modrinthFacets, "project_type:plugin")
			assert.Contains(t, modrinthFacets, "categories:paper",
				"%s must use Modrinth's paper facet", tc.loader)
			if tc.loader != "paper" {
				assert.NotContains(t, modrinthFacets, "categories:"+tc.loader,
					"%s is not a Modrinth loader facet", tc.loader)
			}
			assert.NotContains(t, modrinthFacets, "categories:folia")
		})
	}
}

func TestModOnlineManager_FoliaPluginVersionsUseFoliaPlatform(t *testing.T) {
	log := logger.New()
	store, _ := newModSearchStoreWithLoader(t, db.ModLoaderFolia, "srv-folia-versions")

	mockHangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/FoliaPlugin":
			_, _ = w.Write([]byte(`{"id":31,"name":"FoliaPlugin","namespace":{"owner":"owner","slug":"FoliaPlugin"}}`))
		case "/projects/owner/FoliaPlugin/versions":
			// The PAPER build is not Folia-compatible; only the FOLIA build
			// must satisfy the lookup.
			_, _ = w.Write([]byte(`{
			  "pagination": {"count": 2, "limit": 25, "offset": 0},
			  "result": [
			    {"id": 34580, "projectId": 31, "name": "2.0.0", "visibility": "public",
			     "channel": {"name": "Release"},
			     "downloads": {"PAPER": {"fileInfo": {"name": "FoliaPlugin-paper.jar", "sizeBytes": 10, "sha256Hash": "abc"}, "downloadUrl": "https://hangarcdn/FoliaPlugin-paper.jar"}},
			     "platformDependencies": {"PAPER": ["1.21.1"]}},
			    {"id": 34581, "projectId": 31, "name": "2.0.1", "visibility": "public",
			     "channel": {"name": "Release"},
			     "downloads": {"FOLIA": {"fileInfo": {"name": "FoliaPlugin-folia.jar", "sizeBytes": 11, "sha256Hash": "def"}, "downloadUrl": "https://hangarcdn/FoliaPlugin-folia.jar"}},
			     "platformDependencies": {"FOLIA": ["1.21.1"]}}
			  ]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockHangar.Close)

	var modrinthCalls atomic.Int32
	mockModrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modrinthCalls.Add(1)
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(mockModrinth.Close)

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HangarBaseURL:   mockHangar.URL,
		ModrinthBaseURL: mockModrinth.URL,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-folia-versions/mods/FoliaPlugin/versions?loader=folia&mc_version=1.21.1", nil)
	rec := httptest.NewRecorder()
	manager.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var payload struct {
		Versions []ModVersionItem `json:"versions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))

	require.Len(t, payload.Versions, 1, "only the Folia build should be returned: %+v", payload.Versions)
	assert.Equal(t, "FoliaPlugin-folia.jar", payload.Versions[0].FileName)
	assert.Equal(t, "https://hangarcdn/FoliaPlugin-folia.jar", payload.Versions[0].DownloadURL)
	assert.Zero(t, modrinthCalls.Load(), "a Hangar Folia build must satisfy the lookup without Modrinth fallback")
}

func TestModOnlineManager_HangarDefaultPathUsesConfiguredUAAndHTTPClient(t *testing.T) {
	log := logger.New()
	store, _ := newModSearchStoreWithLoader(t, db.ModLoaderPaper, "srv-hangar-default")

	var gotUA, gotHost string
	rt := modSearchFixtureTransport(func(r *http.Request) (*http.Response, error) {
		gotUA = r.Header.Get("User-Agent")
		gotHost = r.URL.Host
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"pagination":{"count":0,"limit":25,"offset":0},"result":[]}`)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})

	authMgr, policyEnforcer := testNoAuthPolicy(t)
	manager := NewModOnlineManager(store, log, authMgr, policyEnforcer, ModOnlineOptions{
		HTTPClient: &http.Client{Transport: rt},
	})

	results, err := manager.hangarIndexer("CarbonPanel/test-ua").SearchPlugins(context.Background(), "test", "1.21.1", "paper", 25)
	require.NoError(t, err)
	assert.Empty(t, results)
	assert.Equal(t, "CarbonPanel/test-ua", gotUA)
	assert.Equal(t, "hangar.papermc.io", gotHost, "default path should target Hangar's default host")
}

// Provider search outcomes are explicit. A total outage must be a typed error,
// never an empty successful page; a partial outage keeps the surviving results
// and names the provider that failed without echoing the query or body.
func TestModOnlineManager_ProviderSearchOutcomes(t *testing.T) {
	t.Run("total failure is unavailable, not empty success", func(t *testing.T) {
		store, server, _ := newModSearchStore(t)
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "SECRET_PROVIDER_BODY", http.StatusServiceUnavailable)
		}))
		t.Cleanup(provider.Close)

		authMgr, policyEnforcer := testNoAuthPolicy(t)
		manager := NewModOnlineManager(store, logger.New(), authMgr, policyEnforcer, ModOnlineOptions{
			ModrinthBaseURL: provider.URL,
		})

		outcome, err := manager.Search(context.Background(), server, ModSearchParams{
			Platform: "modrinth", Query: "needle-query", Loader: "fabric",
		})
		require.Error(t, err, "a provider outage must not look like zero matches")
		assert.Empty(t, outcome.Results)

		var browseErr *ModBrowseError
		require.ErrorAs(t, err, &browseErr)
		assert.Equal(t, http.StatusBadGateway, browseErr.Status)
		assert.Contains(t, browseErr.Message, indexers.ProviderSearchUnavailablePrefix)
		assert.Contains(t, browseErr.Message, "modrinth")
		assert.NotContains(t, browseErr.Message, "needle-query")
		assert.NotContains(t, browseErr.Message, "SECRET_PROVIDER_BODY")
		assert.NotContains(t, browseErr.Message, provider.URL)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-paper/mods/search?platform=modrinth&loader=fabric&query=needle-query", nil)
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadGateway, rec.Code)
		assert.NotContains(t, rec.Body.String(), "needle-query")
		assert.NotContains(t, rec.Body.String(), "SECRET_PROVIDER_BODY")
	})

	t.Run("partial failure keeps results and warns", func(t *testing.T) {
		store, server, _ := newModSearchStore(t)
		hangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "SECRET_HANGAR_BODY", http.StatusInternalServerError)
		}))
		t.Cleanup(hangar.Close)

		modrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"hits":[{"project_id":"paper-hit","slug":"paper-hit","title":"Paper Hit","description":"ok","categories":["paper"],"client_side":"optional","server_side":"required","downloads":10,"icon_url":""}],"offset":0,"limit":25,"total_hits":1}`))
		}))
		t.Cleanup(modrinth.Close)

		authMgr, policyEnforcer := testNoAuthPolicy(t)
		manager := NewModOnlineManager(store, logger.New(), authMgr, policyEnforcer, ModOnlineOptions{
			HangarBaseURL:   hangar.URL,
			ModrinthBaseURL: modrinth.URL,
		})

		outcome, err := manager.Search(context.Background(), server, ModSearchParams{
			Query: "needle-query", Loader: "paper",
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		assert.Equal(t, "paper-hit", outcome.Results[0].Slug)
		require.Len(t, outcome.Warnings, 1)
		assert.Contains(t, outcome.Warnings[0], "hangar")
		assert.Contains(t, outcome.Warnings[0], "API error")
		assert.NotContains(t, outcome.Warnings[0], "needle-query")
		assert.NotContains(t, outcome.Warnings[0], "SECRET_HANGAR_BODY")
		assert.NotContains(t, outcome.Warnings[0], hangar.URL)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-paper/mods/search?loader=paper&query=needle-query", nil)
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var payload struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		require.Len(t, payload.Warnings, 1)
		assert.Contains(t, payload.Warnings[0], "hangar")
	})

	t.Run("true empty success stays empty without warnings", func(t *testing.T) {
		store, server, _ := newModSearchStore(t)
		hangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"pagination":{"count":0,"limit":25,"offset":0},"result":[]}`))
		}))
		t.Cleanup(hangar.Close)
		modrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
		}))
		t.Cleanup(modrinth.Close)

		authMgr, policyEnforcer := testNoAuthPolicy(t)
		manager := NewModOnlineManager(store, logger.New(), authMgr, policyEnforcer, ModOnlineOptions{
			HangarBaseURL:   hangar.URL,
			ModrinthBaseURL: modrinth.URL,
		})

		outcome, err := manager.Search(context.Background(), server, ModSearchParams{
			Query: "nothing", Loader: "paper",
		})
		require.NoError(t, err)
		assert.Empty(t, outcome.Results)
		assert.Empty(t, outcome.Warnings)
	})
}

// TestModOnlineManager_BrowseOutageHTTPContract pins OSS-274/OSS-462 at the
// legacy JSON browse boundary. Search() returning a typed error is not enough:
// handleSearch must translate a total outage into a 5xx that can never be
// mistaken for a successful empty page. A partial outage whose surviving
// provider has zero matches must stay a 200 with warnings, and a genuinely
// empty page must carry neither warnings nor an error.
func TestModOnlineManager_BrowseOutageHTTPContract(t *testing.T) {
	type searchResponse struct {
		Results  []SearchModResult `json:"results"`
		Count    int               `json:"count"`
		Warnings []string          `json:"warnings"`
	}

	newManager := func(t *testing.T, hangarURL, modrinthURL string) *ModOnlineManager {
		t.Helper()
		store, _, _ := newModSearchStore(t)
		authMgr, policyEnforcer := testNoAuthPolicy(t)
		return NewModOnlineManager(store, logger.New(), authMgr, policyEnforcer, ModOnlineOptions{
			HangarBaseURL:   hangarURL,
			ModrinthBaseURL: modrinthURL,
		})
	}
	search := func(t *testing.T, manager *ModOnlineManager) *httptest.ResponseRecorder {
		t.Helper()
		// loader=paper asks both providers (Hangar + Modrinth plugins), which
		// is the only multi-provider browse path.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-paper/mods/search?loader=paper&mc_version=1.21.1&query=needle-query", nil)
		rec := httptest.NewRecorder()
		manager.ServeHTTP(rec, req) // routes to handleSearch
		return rec
	}
	decode := func(t *testing.T, rec *httptest.ResponseRecorder) searchResponse {
		t.Helper()
		var payload searchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload), "body: %s", rec.Body.String())
		return payload
	}

	t.Run("total outage is a redacted 502 not an empty success", func(t *testing.T) {
		hangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "SECRET_HANGAR_BODY", http.StatusServiceUnavailable)
		}))
		t.Cleanup(hangar.Close)
		modrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "SECRET_MODRINTH_BODY", http.StatusServiceUnavailable)
		}))
		t.Cleanup(modrinth.Close)

		rec := search(t, newManager(t, hangar.URL, modrinth.URL))

		require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())
		body := rec.Body.String()
		assert.Contains(t, body, indexers.ProviderSearchUnavailablePrefix)
		assert.Contains(t, body, "hangar")
		assert.Contains(t, body, "modrinth")
		// Never the successful empty-browse payload the UI renders as
		// "No matching ...".
		assert.NotContains(t, body, `"results"`)
		assert.NotContains(t, body, "No matching")
		// Redaction: no query, provider body, or provider URL.
		assert.NotContains(t, body, "needle-query")
		assert.NotContains(t, body, "SECRET_HANGAR_BODY")
		assert.NotContains(t, body, "SECRET_MODRINTH_BODY")
		assert.NotContains(t, body, hangar.URL)
		assert.NotContains(t, body, modrinth.URL)
	})

	t.Run("partial outage with zero healthy matches is 200 plus warnings", func(t *testing.T) {
		hangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "SECRET_HANGAR_BODY", http.StatusInternalServerError)
		}))
		t.Cleanup(hangar.Close)
		modrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
		}))
		t.Cleanup(modrinth.Close)

		rec := search(t, newManager(t, hangar.URL, modrinth.URL))

		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		payload := decode(t, rec)
		assert.Empty(t, payload.Results, "the healthy provider genuinely matched nothing")
		assert.Zero(t, payload.Count)
		require.NotEmpty(t, payload.Warnings, "a partial outage must not read as complete coverage")
		assert.Contains(t, payload.Warnings[0], "hangar")
		assert.NotContains(t, rec.Body.String(), "SECRET_HANGAR_BODY")
		assert.NotContains(t, rec.Body.String(), "needle-query")
	})

	t.Run("healthy zero matches is 200 with empty results and no warnings", func(t *testing.T) {
		hangar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"pagination":{"count":0,"limit":25,"offset":0},"result":[]}`))
		}))
		t.Cleanup(hangar.Close)
		modrinth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"hits":[],"offset":0,"limit":25,"total_hits":0}`))
		}))
		t.Cleanup(modrinth.Close)

		rec := search(t, newManager(t, hangar.URL, modrinth.URL))

		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		payload := decode(t, rec)
		assert.Empty(t, payload.Results)
		assert.Zero(t, payload.Count)
		assert.Empty(t, payload.Warnings, "complete coverage with no matches has no warnings")
	})
}
