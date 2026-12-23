// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/indexers"
	_ "github.com/athNdev/carbon-panel/internal/indexers/fuego"
	_ "github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Compile-time check that ModpackService implements the interface
var _ carbonpanelv1connect.ModpackServiceHandler = (*ModpackService)(nil)

// ModpackService implements the Modpack service
type ModpackService struct {
	store         *storage.Store
	config        *config.Config
	log           *logger.Logger
	uploadManager *upload.Manager
}

// NewModpackService creates a new modpack service
func NewModpackService(store *storage.Store, cfg *config.Config, uploadManager *upload.Manager, log *logger.Logger) *ModpackService {
	return &ModpackService{
		store:         store,
		config:        cfg,
		log:           log,
		uploadManager: uploadManager,
	}
}

// getIndexer creates an indexer by name, looking up the fuego API key from settings when needed.
func (s *ModpackService) getIndexer(ctx context.Context, name string) (indexers.ModpackIndexer, error) {
	apiKey := ""
	if name == "fuego" {
		if globalSettings, _, err := s.store.GetGlobalSettings(ctx); err == nil && globalSettings != nil {
			if globalSettings.CFAPIKey != nil {
				apiKey = *globalSettings.CFAPIKey
			}
		}
	}
	idx, err := indexers.NewIndexer(name, apiKey, s.config)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return idx, nil
}

// mapIndexerError maps IndexerError kinds to appropriate connect error codes.
func mapIndexerError(err error, msg string) *connect.Error {
	var ie *indexers.IndexerError
	if errors.As(err, &ie) {
		switch ie.Kind {
		case indexers.ErrRateLimit:
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrAuth:
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrNotFound:
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrNetwork:
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %w", msg, err))
		}
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", msg, err))
}

// parseJavaVersionInt32 parses a stored Java major version string into int32,
// returning 0 when blank, non-numeric, or outside int32 bounds.
func parseJavaVersionInt32(raw string) int32 {
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
		return 0
	}
	return int32(v)
}

// SearchModpacks searches for modpacks
func (s *ModpackService) SearchModpacks(ctx context.Context, req *connect.Request[v1.SearchModpacksRequest]) (*connect.Response[v1.SearchModpacksResponse], error) {
	msg := req.Msg

	// Default pagination
	page := int(msg.Page)
	if page < 1 {
		page = 1
	}
	pageSize := int(msg.PageSize)
	if pageSize <= 0 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	// Search in local database
	modpacks, total, err := s.store.SearchIndexedModpacks(ctx, msg.Query, msg.GameVersion, msg.ModLoader, msg.Indexer, offset, pageSize)
	if err != nil {
		s.log.Error("Failed to search modpacks: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to search modpacks: %w", err))
	}

	// Convert to proto format and check if modpacks are favorited
	protoModpacks := make([]*v1.IndexedModpack, len(modpacks))
	for i, modpack := range modpacks {
		isFavorited, _ := s.store.IsModpackFavorited(ctx, modpack.ID)

		javaVersion := parseJavaVersionInt32(modpack.JavaVersion)

		protoModpacks[i] = &v1.IndexedModpack{
			Id:             modpack.ID,
			IndexerId:      modpack.IndexerID,
			Indexer:        modpack.Indexer,
			Name:           modpack.Name,
			Slug:           modpack.Slug,
			Summary:        modpack.Summary,
			Description:    modpack.Description,
			LogoUrl:        modpack.LogoURL,
			WebsiteUrl:     modpack.WebsiteURL,
			DownloadCount:  int32(modpack.DownloadCount),
			Categories:     modpack.Categories,
			GameVersions:   modpack.GameVersions,
			ModLoaders:     modpack.ModLoaders,
			LatestFileId:   modpack.LatestFileID,
			DateCreated:    timestamppb.New(modpack.DateCreated),
			DateModified:   timestamppb.New(modpack.DateModified),
			DateReleased:   timestamppb.New(modpack.DateReleased),
			McVersion:      modpack.MCVersion,
			JavaVersion:    javaVersion,
			DockerImage:    modpack.DockerImage,
			RecommendedRam: int32(modpack.RecommendedRAM),
			IsFavorited:    isFavorited,
			IndexError:     modpack.IndexError,
		}
	}

	return connect.NewResponse(&v1.SearchModpacksResponse{
		Modpacks: protoModpacks,
		Total:    int32(total),
		Page:     int32(page),
		PageSize: int32(pageSize),
	}), nil
}

// GetModpack gets a specific modpack
func (s *ModpackService) GetModpack(ctx context.Context, req *connect.Request[v1.GetModpackRequest]) (*connect.Response[v1.GetModpackResponse], error) {
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	// Check if favorited
	isFavorited, _ := s.store.IsModpackFavorited(ctx, req.Msg.Id)

	javaVersion := parseJavaVersionInt32(modpack.JavaVersion)

	protoModpack := &v1.IndexedModpack{
		Id:             modpack.ID,
		IndexerId:      modpack.IndexerID,
		Indexer:        modpack.Indexer,
		Name:           modpack.Name,
		Slug:           modpack.Slug,
		Summary:        modpack.Summary,
		Description:    modpack.Description,
		LogoUrl:        modpack.LogoURL,
		WebsiteUrl:     modpack.WebsiteURL,
		DownloadCount:  int32(modpack.DownloadCount),
		Categories:     modpack.Categories,
		GameVersions:   modpack.GameVersions,
		ModLoaders:     modpack.ModLoaders,
		LatestFileId:   modpack.LatestFileID,
		DateCreated:    timestamppb.New(modpack.DateCreated),
		DateModified:   timestamppb.New(modpack.DateModified),
		DateReleased:   timestamppb.New(modpack.DateReleased),
		McVersion:      modpack.MCVersion,
		JavaVersion:    javaVersion,
		DockerImage:    modpack.DockerImage,
		RecommendedRam: int32(modpack.RecommendedRAM),
		IsFavorited:    isFavorited,
		IndexError:     modpack.IndexError,
	}

	return connect.NewResponse(&v1.GetModpackResponse{
		Modpack: protoModpack,
	}), nil
}

// GetModpackBySlug gets a modpack by its slug
func (s *ModpackService) GetModpackBySlug(ctx context.Context, req *connect.Request[v1.GetModpackBySlugRequest]) (*connect.Response[v1.GetModpackBySlugResponse], error) {
	modpack, err := s.store.GetModpackBySlug(ctx, req.Msg.Slug)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to lookup modpack"))
	}

	// Not found is okay - return empty response
	if modpack == nil {
		return connect.NewResponse(&v1.GetModpackBySlugResponse{}), nil
	}

	javaVersion := parseJavaVersionInt32(modpack.JavaVersion)

	protoModpack := &v1.IndexedModpack{
		Id:             modpack.ID,
		IndexerId:      modpack.IndexerID,
		Indexer:        modpack.Indexer,
		Name:           modpack.Name,
		Slug:           modpack.Slug,
		Summary:        modpack.Summary,
		Description:    modpack.Description,
		LogoUrl:        modpack.LogoURL,
		WebsiteUrl:     modpack.WebsiteURL,
		DownloadCount:  int32(modpack.DownloadCount),
		Categories:     modpack.Categories,
		GameVersions:   modpack.GameVersions,
		ModLoaders:     modpack.ModLoaders,
		LatestFileId:   modpack.LatestFileID,
		DateCreated:    timestamppb.New(modpack.DateCreated),
		DateModified:   timestamppb.New(modpack.DateModified),
		DateReleased:   timestamppb.New(modpack.DateReleased),
		McVersion:      modpack.MCVersion,
		JavaVersion:    javaVersion,
		DockerImage:    modpack.DockerImage,
		RecommendedRam: int32(modpack.RecommendedRAM),
		IndexError:     modpack.IndexError,
	}

	return connect.NewResponse(&v1.GetModpackBySlugResponse{
		Modpack: protoModpack,
	}), nil
}

// GetModpackByURL gets a modpack by its website URL
func (s *ModpackService) GetModpackByURL(ctx context.Context, req *connect.Request[v1.GetModpackByURLRequest]) (*connect.Response[v1.GetModpackByURLResponse], error) {
	modpack, err := s.store.GetModpackByWebsiteURL(ctx, req.Msg.Url)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to lookup modpack"))
	}

	if modpack == nil {
		return connect.NewResponse(&v1.GetModpackByURLResponse{}), nil
	}

	javaVersion := parseJavaVersionInt32(modpack.JavaVersion)

	protoModpack := &v1.IndexedModpack{
		Id:             modpack.ID,
		IndexerId:      modpack.IndexerID,
		Indexer:        modpack.Indexer,
		Name:           modpack.Name,
		Slug:           modpack.Slug,
		Summary:        modpack.Summary,
		Description:    modpack.Description,
		LogoUrl:        modpack.LogoURL,
		WebsiteUrl:     modpack.WebsiteURL,
		DownloadCount:  int32(modpack.DownloadCount),
		Categories:     modpack.Categories,
		GameVersions:   modpack.GameVersions,
		ModLoaders:     modpack.ModLoaders,
		LatestFileId:   modpack.LatestFileID,
		DateCreated:    timestamppb.New(modpack.DateCreated),
		DateModified:   timestamppb.New(modpack.DateModified),
		DateReleased:   timestamppb.New(modpack.DateReleased),
		McVersion:      modpack.MCVersion,
		JavaVersion:    javaVersion,
		DockerImage:    modpack.DockerImage,
		RecommendedRam: int32(modpack.RecommendedRAM),
		IndexError:     modpack.IndexError,
	}

	return connect.NewResponse(&v1.GetModpackByURLResponse{
		Modpack: protoModpack,
	}), nil
}

// GetModpackConfig gets modpack configuration
func (s *ModpackService) GetModpackConfig(ctx context.Context, req *connect.Request[v1.GetModpackConfigRequest]) (*connect.Response[v1.GetModpackConfigResponse], error) {
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	modLoader := modpack.Indexer
	switch modpack.Indexer {
	case "manual":
		// For manual uploads, use the actual mod loader from the modpack
		var modLoaders []string
		if err := json.Unmarshal([]byte(modpack.ModLoaders), &modLoaders); err == nil && len(modLoaders) > 0 {
			// Use first mod loader from the list
			modLoader = modLoaders[0]
		}
	case "fuego":
		modLoader = "auto_curseforge"
	}

	config := map[string]string{
		"name":         modpack.Name,
		"description":  modpack.Summary,
		"mod_loader":   modLoader,
		"mc_version":   modpack.MCVersion,
		"memory":       strconv.Itoa(modpack.RecommendedRAM),
		"docker_image": modpack.DockerImage,
		"modpack_file": modpack.LatestFileID, // For manual modpacks, this is the file ID
	}

	return connect.NewResponse(&v1.GetModpackConfigResponse{
		Config: config,
	}), nil
}

// GetModpackFiles gets modpack files
func (s *ModpackService) GetModpackFiles(ctx context.Context, req *connect.Request[v1.GetModpackFilesRequest]) (*connect.Response[v1.GetModpackFilesResponse], error) {
	files, err := s.store.GetIndexedModpackFiles(ctx, req.Msg.Id)
	if err != nil {
		s.log.Error("Failed to get modpack files: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get modpack files"))
	}

	protoFiles := make([]*v1.ModpackFile, len(files))
	for i, file := range files {
		// Parse game versions from JSON
		var gameVersions []string
		if file.GameVersions != "" {
			json.Unmarshal([]byte(file.GameVersions), &gameVersions)
		}

		protoFiles[i] = &v1.ModpackFile{
			Id:           file.ID,
			ModpackId:    file.ModpackID,
			DisplayName:  file.DisplayName,
			FileName:     file.FileName,
			FileDate:     timestamppb.New(file.FileDate),
			FileLength:   file.FileLength,
			ReleaseType:  file.ReleaseType,
			DownloadUrl:  file.DownloadURL,
			GameVersions: gameVersions,
			SortIndex:    int32(i),
			Sha256:       file.Sha256,
		}
	}

	return connect.NewResponse(&v1.GetModpackFilesResponse{
		Files: protoFiles,
	}), nil
}

// GetModpackVersions gets modpack versions
func (s *ModpackService) GetModpackVersions(ctx context.Context, req *connect.Request[v1.GetModpackVersionsRequest]) (*connect.Response[v1.GetModpackVersionsResponse], error) {
	// Get the modpack to determine its type
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	// Manual modpacks have no remote versions
	if modpack.Indexer == "manual" {
		return connect.NewResponse(&v1.GetModpackVersionsResponse{
			Versions: []*v1.Version{},
		}), nil
	}

	indexerClient, err := s.getIndexer(ctx, modpack.Indexer)
	if err != nil {
		return nil, err
	}

	// Get files from the indexer
	files, err := indexerClient.GetModpackFiles(ctx, modpack.IndexerID)
	if err != nil {
		s.log.Error("Failed to get modpack files from %s: %v", modpack.Indexer, err)
		return nil, mapIndexerError(err, "failed to get modpack versions")
	}

	// Convert files to versions
	versions := make([]*v1.Version, 0, len(files))
	for _, file := range files {
		versions = append(versions, &v1.Version{
			Id:            file.ID,
			DisplayName:   file.DisplayName,
			ReleaseType:   file.ReleaseType,
			FileDate:      timestamppb.New(file.FileDate),
			SortIndex:     int32(file.SortIndex),
			VersionNumber: file.VersionNumber,
			GameVersions:  file.GameVersions,
		})
	}

	// Sort by SortIndex to maintain API order (lower index = newer version)
	sort.Slice(versions, func(i, j int) bool {
		return versions[i].SortIndex < versions[j].SortIndex
	})

	return connect.NewResponse(&v1.GetModpackVersionsResponse{
		Versions: versions,
	}), nil
}

// SyncModpacks syncs modpacks
func (s *ModpackService) SyncModpacks(ctx context.Context, req *connect.Request[v1.SyncModpacksRequest]) (*connect.Response[v1.SyncModpacksResponse], error) {
	msg := req.Msg

	// Default to fuego if no indexer specified
	indexer := msg.Indexer
	if indexer == "" {
		indexer = "fuego"
	}

	indexerClient, err := s.getIndexer(ctx, indexer)
	if err != nil {
		return nil, err
	}

	// Search modpacks using the indexer
	searchResp, err := indexerClient.SearchModpacks(ctx, msg.Query, msg.GameVersion, msg.ModLoader, 0, 50)
	if err != nil {
		s.log.Error("Failed to search %s: %v", indexer, err)
		return nil, mapIndexerError(err, fmt.Sprintf("failed to search %s", indexer))
	}

	// Store modpacks in database
	synced := 0
	for _, modpack := range searchResp.Modpacks {
		// Convert to JSON strings for storage
		categoriesJSON, _ := json.Marshal(modpack.Categories)
		gameVersionsJSON, _ := json.Marshal(modpack.GameVersions)
		modLoadersJSON, _ := json.Marshal(modpack.ModLoaders)

		// Find the most recent Minecraft version from the game versions list
		mcVersion := minecraft.FindMostRecentMinecraftVersion(modpack.GameVersions)

		modLoader := storage.ModLoaderVanilla
		if len(modpack.ModLoaders) > 0 {
			modLoader = storage.ModLoader(modpack.ModLoaders[0])
		}

		javaVersion := docker.GetRequiredJavaVersion(mcVersion, modLoader)
		dockerImage := docker.GetOptimalDockerTag(mcVersion, modLoader, false)

		dbModpack := &storage.IndexedModpack{
			ServerSide:    modpack.ServerSide,
			ID:            modpack.ID,
			IndexerID:     modpack.IndexerID,
			Indexer:       modpack.Indexer,
			Name:          modpack.Name,
			Slug:          modpack.Slug,
			Summary:       modpack.Summary,
			Description:   modpack.Description,
			LogoURL:       modpack.LogoURL,
			WebsiteURL:    modpack.WebsiteURL,
			DownloadCount: modpack.DownloadCount,
			Categories:    string(categoriesJSON),
			GameVersions:  string(gameVersionsJSON),
			ModLoaders:    string(modLoadersJSON),
			LatestFileID:  modpack.LatestFileID,
			DateCreated:   modpack.DateCreated,
			DateModified:  modpack.DateModified,
			DateReleased:  modpack.DateReleased,
			// Computed fields
			MCVersion:      mcVersion,
			JavaVersion:    javaVersion,
			DockerImage:    dockerImage,
			RecommendedRAM: 6144, // 6GB for modpacks
		}

		if err := s.store.UpsertIndexedModpack(ctx, dbModpack); err != nil {
			s.log.Error("Failed to store modpack %s: %v", modpack.ID, err)
			continue
		}
		synced++
	}

	return connect.NewResponse(&v1.SyncModpacksResponse{
		SyncedCount: int32(synced),
		Message:     fmt.Sprintf("Synced %d of %d modpacks", synced, searchResp.TotalCount),
	}), nil
}

// ImportUploadedModpack imports a modpack from a completed chunked upload session
func (s *ModpackService) ImportUploadedModpack(ctx context.Context, req *connect.Request[v1.ImportUploadedModpackRequest]) (*connect.Response[v1.ImportUploadedModpackResponse], error) {
	msg := req.Msg

	s.log.Info("Starting modpack upload import with sessionId: %s", msg.UploadSessionId)

	// Validate upload session
	if msg.UploadSessionId == "" {
		s.log.Error("Error during modpack upload import: upload_session_id is empty")
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("upload_session_id is required"))
	}

	// Get temp file path and original filename from upload manager. The
	// upload session is bound to its creator, not to the session ID alone.
	ownerID := uploadOwnerID(ctx)
	tempPath, originalFilename, err := s.uploadManager.GetTempPathFor(msg.UploadSessionId, ownerID)
	if err != nil {
		if denied := ownerMismatchError(err); denied != nil {
			return nil, denied
		}
		s.log.Error("Failed to get upload session %s: %v", msg.UploadSessionId, err)
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("upload session not found or not completed"))
	}

	var modpackID string

	cleanupOnError := func() {
		if tempPath != "" { // Remove tmp file just in case session wiped by goroutine
			if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
				s.log.Error("Failed to remove temp file %s: %v", tempPath, err)
			}
		}
		_ = s.uploadManager.CancelFor(msg.UploadSessionId, ownerID)
		if modpackID != "" {
			if err := s.store.DeleteIndexedModpack(ctx, modpackID); err != nil {
				s.log.Error("Failed to cleanup modpack %s from database: %v", modpackID, err)
			}
		}
	}

	// Validate file extension
	if !strings.HasSuffix(strings.ToLower(originalFilename), ".zip") {
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("modpack must be a ZIP file"))
	}

	// Open zip file for reading
	zipReader, err := zip.OpenReader(tempPath)
	if err != nil {
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid ZIP file"))
	}
	defer zipReader.Close()

	// Look for manifest.json to determine modpack type
	var manifestFile *zip.File
	for _, f := range zipReader.File {
		if f.Name == "manifest.json" || strings.HasSuffix(f.Name, "/manifest.json") {
			manifestFile = f
			break
		}
	}

	if manifestFile == nil {
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("no manifest.json found in modpack"))
	}

	// Read manifest
	manifestReader, err := manifestFile.Open()
	if err != nil {
		s.log.Error("Failed to open manifest: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read manifest"))
	}
	defer manifestReader.Close()

	var manifest struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Author      string `json:"author"`
		Description string `json:"description,omitempty"`
		Minecraft   struct {
			Version    string `json:"version"`
			ModLoaders []struct {
				ID      string `json:"id"`
				Primary bool   `json:"primary"`
			} `json:"modLoaders"`
		} `json:"minecraft"`
	}

	if err := json.NewDecoder(manifestReader).Decode(&manifest); err != nil {
		s.log.Error("Failed to parse manifest: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid manifest.json"))
	}

	// Generate ID for the uploaded modpack
	modpackID = uuid.New().String()

	// Determine mod loader from manifest
	var modLoader storage.ModLoader
	loaderID := ""
	for _, ml := range manifest.Minecraft.ModLoaders {
		if loaderID == "" || ml.Primary {
			loaderID = ml.ID
		}
	}
	if matched, ok := minecraft.MatchModLoader(loaderID); ok {
		modLoader = matched
	}

	if modLoader == "" {
		modLoader = storage.ModLoaderCustom
	}

	javaVersion := docker.GetRequiredJavaVersion(manifest.Minecraft.Version, modLoader)
	dockerImage := docker.GetOptimalDockerTag(manifest.Minecraft.Version, modLoader, false)

	// Create database entry
	gameVersionsJSON, _ := json.Marshal([]string{manifest.Minecraft.Version})
	modLoadersJSON, _ := json.Marshal([]string{string(modLoader)})

	dbModpack := &storage.IndexedModpack{
		ID:             modpackID,
		IndexerID:      modpackID,
		Indexer:        "manual",
		Name:           manifest.Name,
		Slug:           strings.ToLower(strings.ReplaceAll(manifest.Name, " ", "-")),
		Summary:        fmt.Sprintf("Version %s by %s", manifest.Version, manifest.Author),
		Description:    manifest.Description,
		LogoURL:        "", // No logo for manual uploads
		WebsiteURL:     "",
		DownloadCount:  0,
		Categories:     "[]",
		GameVersions:   string(gameVersionsJSON),
		ModLoaders:     string(modLoadersJSON),
		LatestFileID:   modpackID,
		DateCreated:    time.Now(),
		DateModified:   time.Now(),
		DateReleased:   time.Now(),
		MCVersion:      manifest.Minecraft.Version,
		JavaVersion:    javaVersion,
		DockerImage:    dockerImage,
		RecommendedRAM: 6144, // 6GB for modpacks
	}

	if err := s.store.UpsertIndexedModpack(ctx, dbModpack); err != nil {
		s.log.Error("Failed to store modpack: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack"))
	}

	// Store zip and create directory for manual modpacks if it doesn't exist
	manualDir := filepath.Join(s.config.Storage.DataDir, "modpacks", "manual")
	if err := os.MkdirAll(manualDir, 0755); err != nil {
		s.log.Error("Failed to create manual modpacks directory: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack file"))
	}

	// Get file size before moving
	fileInfo, err := os.Stat(tempPath)
	if err != nil {
		s.log.Error("Failed to stat temp file: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to process upload"))
	}
	fileSize := fileInfo.Size()

	// Move file from temp location to storage
	destPath := filepath.Join(manualDir, modpackID+".zip")
	if err := os.Rename(tempPath, destPath); err != nil {
		// If rename fails (cross-device), fall back to copy
		if err := files.CopyFile(tempPath, destPath); err != nil {
			s.log.Error("Failed to move modpack file: %v", err)
			cleanupOnError()
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack file"))
		}
		os.Remove(tempPath)
	}

	// Cleanup the upload session
	_ = s.uploadManager.CleanupSessionFor(msg.UploadSessionId, ownerID)

	// Create a file entry for the uploaded modpack
	dbFile := &storage.IndexedModpackFile{
		ID:               modpackID,
		ModpackID:        modpackID,
		DisplayName:      originalFilename,
		FileName:         originalFilename,
		FileDate:         time.Now(),
		FileLength:       fileSize,
		ReleaseType:      "1",      // Release
		DownloadURL:      destPath, // Store local path
		GameVersions:     string(gameVersionsJSON),
		ModLoader:        string(modLoader),
		ServerPackFileID: nil,
	}

	if err := s.store.UpsertIndexedModpackFile(ctx, dbFile); err != nil {
		s.log.Error("Failed to store modpack file entry: %v", err)
		// Don't fail the upload, just log the error
	}

	s.log.Info("Successfully imported uploaded modpack '%s' (id: %s) from session %s", manifest.Name, modpackID, msg.UploadSessionId)

	// Convert to proto format for response
	javaVersionNum := parseJavaVersionInt32(dbModpack.JavaVersion)

	protoModpack := &v1.IndexedModpack{
		Id:             dbModpack.ID,
		IndexerId:      dbModpack.IndexerID,
		Indexer:        dbModpack.Indexer,
		Name:           dbModpack.Name,
		Slug:           dbModpack.Slug,
		Summary:        dbModpack.Summary,
		Description:    dbModpack.Description,
		LogoUrl:        dbModpack.LogoURL,
		WebsiteUrl:     dbModpack.WebsiteURL,
		DownloadCount:  int32(dbModpack.DownloadCount),
		Categories:     dbModpack.Categories,
		GameVersions:   dbModpack.GameVersions,
		ModLoaders:     dbModpack.ModLoaders,
		LatestFileId:   dbModpack.LatestFileID,
		DateCreated:    timestamppb.New(dbModpack.DateCreated),
		DateModified:   timestamppb.New(dbModpack.DateModified),
		DateReleased:   timestamppb.New(dbModpack.DateReleased),
		McVersion:      dbModpack.MCVersion,
		JavaVersion:    javaVersionNum,
		DockerImage:    dbModpack.DockerImage,
		RecommendedRam: int32(dbModpack.RecommendedRAM),
		IsFavorited:    false,
		IndexError:     dbModpack.IndexError,
	}

	return connect.NewResponse(&v1.ImportUploadedModpackResponse{
		Modpack: protoModpack,
		Message: fmt.Sprintf("Modpack '%s' v%s by %s uploaded successfully", manifest.Name, manifest.Version, manifest.Author),
	}), nil
}

var maxRemoteModpackSize int64 = 2 * 1024 * 1024 * 1024 // 2GB limit to prevent disk exhaustion

// safeRemoteDownloadError keeps the useful part of a transport failure without
// reflecting the request URL. *url.Error keeps the whole URL in its message,
// including sensitive query values; its innermost cause is usually the dial
// or timeout detail. If even that still carries a URL, drop it entirely.
func safeRemoteDownloadError(err error) string {
	if err == nil {
		return ""
	}
	cause := err
	for {
		next := errors.Unwrap(cause)
		if next == nil {
			break
		}
		cause = next
	}
	text := cause.Error()
	if strings.Contains(text, "://") {
		return "<redacted-url-error>"
	}
	return text
}

// ImportRemoteModpack imports a modpack from a remote URL (e.g. GitHub release, CDN, static host)
func (s *ModpackService) ImportRemoteModpack(ctx context.Context, req *connect.Request[v1.ImportRemoteModpackRequest]) (*connect.Response[v1.ImportRemoteModpackResponse], error) {
	msg := req.Msg

	rawURL := strings.TrimSpace(msg.Url)
	if rawURL == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("url is required"))
	}

	// Remote modpack import is a controller-scoped archive fetch: there is no
	// destination server/node whose named identity could authorise RFC1918
	// egress. ADR 0043 requires archive traffic to use a named policy, so the
	// caller-supplied allow_private_network override (also deliberately not
	// exposed through MCP) can no longer unlock private targets on its own.
	// Loopback and link-local stay blocked for every class in production;
	// Go test fixtures opt in explicitly with DISCO_ALLOW_LOOPBACK_TEST=1.
	redactedURL := utils.RedactURL(rawURL)
	archivePolicy := utils.ArchiveEgressPolicy(false, "")
	parsedURL, err := utils.ValidateURLForEgress(rawURL, archivePolicy)
	if err != nil {
		s.log.Warn("archive egress policy blocked remote modpack URL %s: %v", redactedURL, err)
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("archive egress policy blocked URL %s: %w", redactedURL, err))
	}

	s.log.Info("Starting remote modpack download from URL: %s", redactedURL)

	// One policy object guards the initial request, dial time and redirects.
	client := utils.NewSafeHTTPClientForEgress(10*time.Minute, archivePolicy)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create request: %w", err))
	}

	httpReq.Header.Set("User-Agent", "CarbonPanel/2.x (Modpack Downloader)")
	if msg.AuthToken != "" {
		token := strings.TrimSpace(msg.AuthToken)
		if strings.HasPrefix(token, "Bearer ") || strings.HasPrefix(token, "token ") {
			httpReq.Header.Set("Authorization", token)
		} else {
			httpReq.Header.Set("Authorization", "Bearer "+token)
		}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		// net/http's *url.Error embeds the full request URL, including any
		// token/signature query values. Log only the innermost cause and drop
		// anything that still carries a URL, so a failed download cannot
		// reflect a secret into the log (ADR 0043).
		s.log.Error("Failed to download modpack from %s: %v", redactedURL, safeRemoteDownloadError(err))
		return nil, connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("failed to download modpack from %s", redactedURL))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("remote server returned HTTP %d", resp.StatusCode))
	}

	// Create temp file for download
	tempFile, err := os.CreateTemp("", "modpack-remote-*.zip")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create temp file: %w", err))
	}
	tempPath := tempFile.Name()
	defer func() {
		tempFile.Close()
		os.Remove(tempPath)
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tempFile, hasher), io.LimitReader(resp.Body, maxRemoteModpackSize+1))
	if err != nil {
		s.log.Error("Failed to save remote modpack to temp file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to save downloaded file: %w", err))
	}
	tempFile.Close()

	if written > maxRemoteModpackSize {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("remote modpack exceeds maximum allowed size (2GB)"))
	}

	sha256Hex := hex.EncodeToString(hasher.Sum(nil))

	if written < 100 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("downloaded file is too small or invalid"))
	}

	// Determine modpack name from user input or URL filename
	packName := strings.TrimSpace(msg.Name)
	if packName == "" {
		base := filepath.Base(parsedURL.Path)
		base = strings.TrimSuffix(base, filepath.Ext(base))
		if base != "" && base != "/" && base != "." {
			packName = base
		} else {
			packName = "Remote Modpack"
		}
	}

	mcVersion := strings.TrimSpace(msg.McVersion)
	modLoaderStr := strings.ToLower(strings.TrimSpace(msg.ModLoader))
	var modLoader storage.ModLoader

	// Attempt to inspect ZIP file for CurseForge manifest.json or Modrinth modrinth.index.json
	zipReader, zipErr := zip.OpenReader(tempPath)
	if zipErr == nil {
		for _, f := range zipReader.File {
			// Check CurseForge manifest.json
			if f.Name == "manifest.json" || strings.HasSuffix(f.Name, "/manifest.json") {
				if r, err := f.Open(); err == nil {
					var manifest struct {
						Name        string `json:"name"`
						Version     string `json:"version"`
						Author      string `json:"author"`
						Description string `json:"description,omitempty"`
						Minecraft   struct {
							Version    string `json:"version"`
							ModLoaders []struct {
								ID      string `json:"id"`
								Primary bool   `json:"primary"`
							} `json:"modLoaders"`
						} `json:"minecraft"`
					}
					if err := json.NewDecoder(r).Decode(&manifest); err == nil {
						if manifest.Name != "" && msg.Name == "" {
							packName = manifest.Name
						}
						if manifest.Minecraft.Version != "" && mcVersion == "" {
							mcVersion = manifest.Minecraft.Version
						}
						for _, ml := range manifest.Minecraft.ModLoaders {
							if ml.Primary || modLoader == "" {
								if matched, ok := minecraft.MatchModLoader(ml.ID); ok {
									modLoader = matched
								}
							}
						}
					}
					r.Close()
				}
				break
			}

			// Check Modrinth modrinth.index.json
			if f.Name == "modrinth.index.json" || strings.HasSuffix(f.Name, "/modrinth.index.json") {
				if r, err := f.Open(); err == nil {
					var mrIndex struct {
						Name         string            `json:"name"`
						Summary      string            `json:"summary"`
						Dependencies map[string]string `json:"dependencies"`
					}
					if err := json.NewDecoder(r).Decode(&mrIndex); err == nil {
						if mrIndex.Name != "" && msg.Name == "" {
							packName = mrIndex.Name
						}
						if v, ok := mrIndex.Dependencies["minecraft"]; ok && mcVersion == "" {
							mcVersion = v
						}
						if _, ok := mrIndex.Dependencies["fabric-loader"]; ok && modLoader == "" {
							modLoader = storage.ModLoaderFabric
						} else if _, ok := mrIndex.Dependencies["forge"]; ok && modLoader == "" {
							modLoader = storage.ModLoaderForge
						} else if _, ok := mrIndex.Dependencies["neoforge"]; ok && modLoader == "" {
							modLoader = storage.ModLoaderNeoForge
						} else if _, ok := mrIndex.Dependencies["quilt-loader"]; ok && modLoader == "" {
							modLoader = storage.ModLoaderQuilt
						}
					}
					r.Close()
				}
				break
			}
		}
		zipReader.Close()
	}

	// Fallback detection from user inputs or defaults
	if modLoader == "" {
		if matched, ok := minecraft.MatchModLoader(modLoaderStr); ok {
			modLoader = matched
		} else {
			modLoader = storage.ModLoaderCustom
		}
	}

	if mcVersion == "" {
		mcVersion = "1.20.1" // Sensible modern default if completely unspecified
	}

	javaVersion := docker.GetRequiredJavaVersion(mcVersion, modLoader)
	dockerImage := docker.GetOptimalDockerTag(mcVersion, modLoader, false)

	modpackID := uuid.New().String()

	// Ensure storage directory exists
	manualDir := filepath.Join(s.config.Storage.DataDir, "modpacks", "manual")
	if err := os.MkdirAll(manualDir, 0755); err != nil {
		s.log.Error("Failed to create modpacks directory: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to initialize modpack storage"))
	}

	destZipPath := filepath.Join(manualDir, modpackID+".zip")
	if err := files.CopyFile(tempPath, destZipPath); err != nil {
		s.log.Error("Failed to copy modpack to %s: %v", destZipPath, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to store modpack file"))
	}

	gameVersionsJSON, _ := json.Marshal([]string{mcVersion})
	modLoadersJSON, _ := json.Marshal([]string{string(modLoader)})

	summary := msg.Description
	if summary == "" {
		summary = fmt.Sprintf("Imported from %s", parsedURL.Host)
	}

	dbModpack := &storage.IndexedModpack{
		ID:             modpackID,
		IndexerID:      modpackID,
		Indexer:        "manual", // Use "manual" for seamless compatibility with server deployer
		Name:           packName,
		Slug:           strings.ToLower(strings.ReplaceAll(packName, " ", "-")),
		Summary:        summary,
		Description:    msg.Description,
		LogoURL:        "",
		WebsiteURL:     rawURL,
		DownloadCount:  0,
		Categories:     "[]",
		GameVersions:   string(gameVersionsJSON),
		ModLoaders:     string(modLoadersJSON),
		LatestFileID:   modpackID,
		DateCreated:    time.Now(),
		DateModified:   time.Now(),
		DateReleased:   time.Now(),
		MCVersion:      mcVersion,
		JavaVersion:    javaVersion,
		DockerImage:    dockerImage,
		RecommendedRAM: 6144,
	}

	if err := s.store.UpsertIndexedModpack(ctx, dbModpack); err != nil {
		os.Remove(destZipPath)
		s.log.Error("Failed to store modpack in database: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to register modpack"))
	}

	dbFile := &storage.IndexedModpackFile{
		ID:           modpackID,
		ModpackID:    modpackID,
		DisplayName:  packName,
		FileName:     filepath.Base(destZipPath),
		FileDate:     time.Now(),
		FileLength:   written,
		ReleaseType:  "1",
		DownloadURL:  destZipPath,
		GameVersions: string(gameVersionsJSON),
		ModLoader:    string(modLoader),
		Sha256:       sha256Hex,
	}

	_ = s.store.UpsertIndexedModpackFile(ctx, dbFile)

	s.log.Info("Successfully imported remote modpack '%s' (id: %s) from %s", packName, modpackID, redactedURL)

	javaVersionNum := parseJavaVersionInt32(dbModpack.JavaVersion)
	protoModpack := &v1.IndexedModpack{
		Id:             dbModpack.ID,
		IndexerId:      dbModpack.IndexerID,
		Indexer:        dbModpack.Indexer,
		Name:           dbModpack.Name,
		Slug:           dbModpack.Slug,
		Summary:        dbModpack.Summary,
		Description:    dbModpack.Description,
		LogoUrl:        dbModpack.LogoURL,
		WebsiteUrl:     dbModpack.WebsiteURL,
		DownloadCount:  int32(dbModpack.DownloadCount),
		Categories:     dbModpack.Categories,
		GameVersions:   dbModpack.GameVersions,
		ModLoaders:     dbModpack.ModLoaders,
		LatestFileId:   dbModpack.LatestFileID,
		DateCreated:    timestamppb.New(dbModpack.DateCreated),
		DateModified:   timestamppb.New(dbModpack.DateModified),
		DateReleased:   timestamppb.New(dbModpack.DateReleased),
		McVersion:      dbModpack.MCVersion,
		JavaVersion:    javaVersionNum,
		DockerImage:    dbModpack.DockerImage,
		RecommendedRam: int32(dbModpack.RecommendedRAM),
		IsFavorited:    false,
		IndexError:     dbModpack.IndexError,
	}

	return connect.NewResponse(&v1.ImportRemoteModpackResponse{
		Modpack: protoModpack,
		Message: fmt.Sprintf("Modpack '%s' imported successfully from %s", packName, parsedURL.Host),
		Sha256:  sha256Hex,
	}), nil
}

// DeleteModpack deletes a modpack
func (s *ModpackService) DeleteModpack(ctx context.Context, req *connect.Request[v1.DeleteModpackRequest]) (*connect.Response[v1.DeleteModpackResponse], error) {
	modpackID := req.Msg.Id

	// Get the modpack to verify it exists and is a manual modpack
	modpack, err := s.store.GetIndexedModpack(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to get modpack: %v", err)
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	// Only allow deletion of manual modpacks
	if modpack.Indexer != "manual" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("only custom uploaded modpacks can be deleted"))
	}

	// Check if any servers are using this modpack
	serversInUse, err := s.store.CheckModpackInUse(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to check modpack usage: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check modpack usage"))
	}

	if len(serversInUse) > 0 {
		serverNames := make([]string, len(serversInUse))
		for i, srv := range serversInUse {
			serverNames[i] = srv.Name
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("cannot delete modpack: currently in use by servers: %s", strings.Join(serverNames, ", ")))
	}

	// Get modpack files
	files, err := s.store.GetIndexedModpackFiles(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to get modpack files: %v", err)
	}

	// Delete the physical ZIP file
	if len(files) > 0 && files[0].DownloadURL != "" {
		filePath := files[0].DownloadURL
		if err := os.Remove(filePath); err != nil {
			s.log.Error("Failed to delete modpack file %s: %v", filePath, err)
			// Continue with database deletion even if file deletion fails
		} else {
			s.log.Info("Deleted modpack file: %s", filePath)
		}
	}

	// Delete from database
	if err := s.store.DeleteIndexedModpack(ctx, modpackID); err != nil {
		s.log.Error("Failed to delete modpack from database: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete modpack"))
	}

	s.log.Info("Successfully deleted modpack %s (%s)", modpack.Name, modpackID)
	return connect.NewResponse(&v1.DeleteModpackResponse{
		Message: fmt.Sprintf("Modpack '%s' deleted successfully", modpack.Name),
	}), nil
}

// ToggleFavorite toggles modpack favorite status
func (s *ModpackService) ToggleFavorite(ctx context.Context, req *connect.Request[v1.ToggleFavoriteRequest]) (*connect.Response[v1.ToggleFavoriteResponse], error) {
	modpackID := req.Msg.Id

	// Check if already favorited
	isFavorited, err := s.store.IsModpackFavorited(ctx, modpackID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check favorite status"))
	}

	if isFavorited {
		// Remove favorite
		if err := s.store.RemoveModpackFavorite(ctx, modpackID); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to remove favorite"))
		}
	} else {
		// Add favorite
		if err := s.store.AddModpackFavorite(ctx, modpackID); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to add favorite"))
		}
	}

	return connect.NewResponse(&v1.ToggleFavoriteResponse{
		IsFavorited: !isFavorited,
		Message:     fmt.Sprintf("Modpack %s", map[bool]string{true: "unfavorited", false: "favorited"}[isFavorited]),
	}), nil
}

// ListFavorites lists favorite modpacks
func (s *ModpackService) ListFavorites(ctx context.Context, req *connect.Request[v1.ListFavoritesRequest]) (*connect.Response[v1.ListFavoritesResponse], error) {
	modpacks, err := s.store.ListFavoriteModpacks(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list favorites"))
	}

	// Convert to proto format
	protoModpacks := make([]*v1.IndexedModpack, len(modpacks))
	for i, modpack := range modpacks {
		javaVersion := parseJavaVersionInt32(modpack.JavaVersion)

		protoModpacks[i] = &v1.IndexedModpack{
			Id:             modpack.ID,
			IndexerId:      modpack.IndexerID,
			Indexer:        modpack.Indexer,
			Name:           modpack.Name,
			Slug:           modpack.Slug,
			Summary:        modpack.Summary,
			Description:    modpack.Description,
			LogoUrl:        modpack.LogoURL,
			WebsiteUrl:     modpack.WebsiteURL,
			DownloadCount:  int32(modpack.DownloadCount),
			Categories:     modpack.Categories,
			GameVersions:   modpack.GameVersions,
			ModLoaders:     modpack.ModLoaders,
			LatestFileId:   modpack.LatestFileID,
			DateCreated:    timestamppb.New(modpack.DateCreated),
			DateModified:   timestamppb.New(modpack.DateModified),
			DateReleased:   timestamppb.New(modpack.DateReleased),
			McVersion:      modpack.MCVersion,
			JavaVersion:    javaVersion,
			DockerImage:    modpack.DockerImage,
			RecommendedRam: int32(modpack.RecommendedRAM),
			IsFavorited:    true, // All returned modpacks are favorited
			IndexError:     modpack.IndexError,
		}
	}

	return connect.NewResponse(&v1.ListFavoritesResponse{
		Modpacks: protoModpacks,
	}), nil
}

// GetIndexerStatus gets indexer status
func (s *ModpackService) GetIndexerStatus(ctx context.Context, req *connect.Request[v1.GetIndexerStatusRequest]) (*connect.Response[v1.GetIndexerStatusResponse], error) {
	// Get all modpacks and count
	modpacksByIndexer := make(map[string]int32)
	totalModpacks := int32(0)

	// Get all modpacks from database to count by indexer
	allModpacks, totalCount, err := s.store.ListIndexedModpacks(ctx, 0, 10000)
	if err == nil {
		totalModpacks = int32(totalCount)

		// Count by indexer
		for _, modpack := range allModpacks {
			if _, exists := modpacksByIndexer[modpack.Indexer]; !exists {
				modpacksByIndexer[modpack.Indexer] = 0
			}
			modpacksByIndexer[modpack.Indexer]++
		}
	}

	indexersAvailable := map[string]bool{
		"fuego":    true, // Available via API key or keyless community proxy
		"modrinth": true, // Modrinth doesn't require API key
		"manual":   true, // Manual uploads always available
	}

	return connect.NewResponse(&v1.GetIndexerStatusResponse{
		IndexersAvailable: indexersAvailable,
		TotalModpacks:     totalModpacks,
		ModpacksByIndexer: modpacksByIndexer,
	}), nil
}

// SyncModpackFiles syncs modpack files
func (s *ModpackService) SyncModpackFiles(ctx context.Context, req *connect.Request[v1.SyncModpackFilesRequest]) (*connect.Response[v1.SyncModpackFilesResponse], error) {
	modpackID := req.Msg.Id

	// Get the modpack to determine its indexer
	modpack, err := s.store.GetIndexedModpack(ctx, modpackID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	indexerClient, err := s.getIndexer(ctx, modpack.Indexer)
	if err != nil {
		return nil, err
	}

	// Get files from the indexer
	files, err := indexerClient.GetModpackFiles(ctx, modpack.IndexerID)
	if err != nil {
		s.log.Error("Failed to get modpack files: %v", err)
		modpack.IndexError = err.Error()
		_ = s.store.UpsertIndexedModpack(ctx, modpack)
		return nil, mapIndexerError(err, "failed to get modpack files")
	}

	if modpack.IndexError != "" {
		modpack.IndexError = ""
		_ = s.store.UpsertIndexedModpack(ctx, modpack)
	}

	// Store files in database
	synced := 0
	for _, file := range files {
		// Convert to JSON strings for storage
		gameVersionsJSON, _ := json.Marshal(file.GameVersions)

		dbFile := &storage.IndexedModpackFile{
			ID:               file.ID,
			ModpackID:        modpackID,
			DisplayName:      file.DisplayName,
			FileName:         file.FileName,
			FileDate:         file.FileDate,
			FileLength:       file.FileLength,
			ReleaseType:      file.ReleaseType,
			DownloadURL:      file.DownloadURL,
			GameVersions:     string(gameVersionsJSON),
			ModLoader:        file.ModLoader,
			ServerPackFileID: file.ServerPackFileID,
		}

		if err := s.store.UpsertIndexedModpackFile(ctx, dbFile); err != nil {
			s.log.Error("Failed to store modpack file %s: %v", file.ID, err)
			continue
		}
		synced++
	}

	return connect.NewResponse(&v1.SyncModpackFilesResponse{
		SyncedCount: int32(synced),
		Message:     fmt.Sprintf("Synced %d of %d files", synced, len(files)),
	}), nil
}
