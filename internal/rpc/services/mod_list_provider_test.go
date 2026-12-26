// SPDX-License-Identifier: MPL-2.0
package services

import (
	"context"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

func TestListModsUsesConfiguredProviderNotScheduledLookup(t *testing.T) {
	ctx := context.Background()
	store, server, um := newContentStageFixture(t, "list-provider", storage.StatusRunning)

	loader, game := "fabric", "1.21.1"
	cfg := store.CreateDefaultServerConfig(server.ID)
	cfg.Type, cfg.Version = &loader, &game
	require.NoError(t, store.SaveServerConfig(ctx, cfg))

	body := []byte("installed")
	modsDir := filepath.Join(server.DataPath, "mods")
	require.NoError(t, os.MkdirAll(modsDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(modsDir, "mod.jar"), body, 0o600))
	installedHash := fmt.Sprintf("%x", sha512.Sum512(body))
	nextHash := fmt.Sprintf("%x", sha512.Sum512([]byte("next")))

	installed := modrinth.Version{
		ID: "installed", ProjectID: "project", VersionNumber: "1",
		DatePublished: "2025-01-01T00:00:00Z", VersionType: "release", Status: "listed",
		Loaders: []string{loader}, GameVersions: []string{game},
		Files: []modrinth.File{{Filename: "mod.jar", Hashes: modrinth.Hashes{SHA512: installedHash}}},
	}
	candidate := modrinth.Version{
		ID: "configured-update", ProjectID: "project", VersionNumber: "2",
		DatePublished: "2025-02-01T00:00:00Z", VersionType: "release", Status: "listed",
		Loaders: []string{loader}, GameVersions: []string{game},
		Files: []modrinth.File{{Filename: "mod-2.jar", Primary: true, Hashes: modrinth.Hashes{SHA512: nextHash}}},
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version_files":
			_ = json.NewEncoder(w).Encode(map[string]modrinth.Version{installedHash: installed})
		case "/version_files/update":
			_ = json.NewEncoder(w).Encode(map[string]modrinth.Version{installedHash: candidate})
		case "/projects":
			_ = json.NewEncoder(w).Encode([]modrinth.ProjectDetails{{ID: "project", ServerSide: "required"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	previousBaseURL := modrinth.BaseURL
	modrinth.BaseURL = provider.URL
	t.Cleanup(func() { modrinth.BaseURL = previousBaseURL })

	// A scheduled lookup with a deliberately different candidate must not win:
	// ListMods is an interactive read and uses the configured provider.
	scheduled := newPreviewFixture()
	scheduled.next.ID = "scheduled-lookup-update"
	svc := NewModService(store, nil, um, logger.New())
	svc.SetModUpdateLookup(scheduled)

	res, err := svc.ListMods(ctx, connect.NewRequest(&v1.ListModsRequest{ServerId: server.ID, CheckUpdates: true}))
	require.NoError(t, err)
	require.Len(t, res.Msg.Mods, 1)
	preview := res.Msg.Mods[0].UpdatePreview
	require.NotNil(t, preview)
	require.Equal(t, "available", preview.State)
	require.Equal(t, "modrinth", preview.Provider)
	require.Equal(t, "configured-update", preview.CandidateVersionId)
	require.Equal(t, "2", preview.CandidateVersion)
}
