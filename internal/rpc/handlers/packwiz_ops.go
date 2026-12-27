// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// PackwizOperations is the single application operation for the JSON pack
// control family. The legacy /api/v1/packwiz/packs adapter and the generated
// PackwizService both call these methods so pack handling and error semantics
// cannot diverge between transports (ADR 0012).
type PackwizOperations struct {
	manager *packwiz.Manager
	config  *config.Config
	log     *logger.Logger
}

// NewPackwizOperations creates the shared pack-control operation.
func NewPackwizOperations(manager *packwiz.Manager) *PackwizOperations {
	return &PackwizOperations{manager: manager}
}

// SetConfig supplies runtime configuration for external provider clients.
func (o *PackwizOperations) SetConfig(cfg *config.Config) {
	if o == nil {
		return
	}
	o.config = cfg
}

// SetLogger supplies an optional logger for provider lookup errors.
func (o *PackwizOperations) SetLogger(log *logger.Logger) {
	if o == nil {
		return
	}
	o.log = log
}

func (o *PackwizOperations) modrinthConfig() *config.Config {
	if o != nil && o.config != nil {
		return o.config
	}
	return &config.Config{}
}

// PackwizError carries the legacy HTTP status and message for each transport
// to map independently.
type PackwizError struct {
	Status  int
	Message string
}

func (e *PackwizError) Error() string { return e.Message }

func packwizError(status int, format string, args ...any) *PackwizError {
	return &PackwizError{Status: status, Message: fmt.Sprintf(format, args...)}
}

// Ready reports whether the pack manager dependency is available.
func (o *PackwizOperations) Ready() bool { return o != nil && o.manager != nil }

// List returns all pack summaries.
func (o *PackwizOperations) List(ctx context.Context) ([]packwiz.PackSummary, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	packs, err := o.manager.ListPacks()
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to list packs: %v", err)
	}
	return packs, nil
}

// Get returns one pack. Any lookup failure is the legacy "pack not found" 404.
func (o *PackwizOperations) Get(ctx context.Context, packID string) (*packwiz.Pack, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	pack, err := o.manager.GetPack(packID)
	if err != nil {
		return nil, packwizError(http.StatusNotFound, "pack not found")
	}
	return pack, nil
}

// Clone copies a pack under a new name.
func (o *PackwizOperations) Clone(ctx context.Context, packID, name string) (*packwiz.Pack, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	cloned, err := o.manager.ClonePack(packID, name)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to clone pack: %v", err)
	}
	return cloned, nil
}

// Refresh re-indexes a pack's content lists.
func (o *PackwizOperations) Refresh(ctx context.Context, packID string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.RefreshPack(packID); err != nil {
		return packwizError(http.StatusInternalServerError, "failed to refresh pack: %v", err)
	}
	return nil
}

// CheckUpdates lists available updates, optionally filtered by content kind.
func (o *PackwizOperations) CheckUpdates(ctx context.Context, packID, kind string) ([]packwiz.ModUpdateInfo, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	updates, err := o.manager.CheckContentUpdatesContext(ctx, packID)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to check updates: %v", err)
	}
	if kind = strings.TrimSpace(kind); kind != "" {
		filtered := updates[:0]
		for _, update := range updates {
			if update.Kind == kind {
				filtered = append(filtered, update)
			}
		}
		updates = filtered
	}
	return updates, nil
}

// Delete removes a pack and its metadata.
func (o *PackwizOperations) Delete(ctx context.Context, packID string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.DeletePack(packID); err != nil {
		return packwizError(http.StatusInternalServerError, "failed to delete pack: %v", err)
	}
	return nil
}

// Create creates a new pack project.
func (o *PackwizOperations) Create(ctx context.Context, pack *packwiz.Pack) (*packwiz.Pack, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if pack == nil {
		pack = &packwiz.Pack{}
	}
	created, err := o.manager.CreatePack(pack)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to create pack: %v", err)
	}
	return created, nil
}

// Update replaces a pack's metadata and content lists.
func (o *PackwizOperations) Update(ctx context.Context, packID string, pack *packwiz.Pack) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if pack == nil {
		return packwizError(http.StatusBadRequest, "pack is required")
	}
	pack.ID = packID
	if err := o.manager.UpdatePack(pack); err != nil {
		return packwizError(http.StatusInternalServerError, "failed to update pack: %v", err)
	}
	return nil
}

// SetDatapackFolder moves datapack metadata to a new pack-relative folder and
// records it in pack.toml.
func (o *PackwizOperations) SetDatapackFolder(ctx context.Context, packID, folder string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.SetDatapackFolder(packID, folder); err != nil {
		return packwizError(http.StatusBadRequest, "failed to set datapack folder: %v", err)
	}
	return nil
}

// SetMCVersionResult holds the stale-mod report and, when apply is true, the
// follow-up migration simulation or soft simulation error.
type SetMCVersionResult struct {
	Stale          *packwiz.StaleReport
	Migration      *packwiz.MigrationReport
	MigrationError string
}

// SetMCVersion previews (apply=false) or applies (apply=true) a Minecraft
// version change. When apply is true, stale marking succeeds even if the
// follow-up migration simulation fails; that error is returned in MigrationError.
func (o *PackwizOperations) SetMCVersion(ctx context.Context, packID, targetMC string, apply bool) (SetMCVersionResult, error) {
	if !o.Ready() {
		return SetMCVersionResult{}, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if targetMC == "" {
		return SetMCVersionResult{}, packwizError(http.StatusBadRequest, "target_mc is required")
	}
	if !apply {
		stale, err := o.manager.DryRunMCVersion(packID, targetMC)
		if err != nil {
			return SetMCVersionResult{}, packwizError(http.StatusInternalServerError, "failed to check MC version change: %v", err)
		}
		return SetMCVersionResult{Stale: stale}, nil
	}
	stale, err := o.manager.SetMCVersion(packID, targetMC)
	if err != nil {
		return SetMCVersionResult{}, packwizError(http.StatusInternalServerError, "failed to set MC version: %v", err)
	}
	pack, err := o.manager.GetPack(packID)
	if err != nil {
		return SetMCVersionResult{}, packwizError(http.StatusInternalServerError, "pack not found after MC version change")
	}
	migration, err := o.manager.SimulateMigrationContext(ctx, packID, targetMC, pack.ModLoader)
	if err != nil {
		// Stale marking succeeded; surface the simulation failure alongside.
		return SetMCVersionResult{Stale: stale, MigrationError: err.Error()}, nil
	}
	return SetMCVersionResult{Stale: stale, Migration: migration}, nil
}

// Migrate simulates (apply=false) or applies (apply=true) a target Minecraft
// version and mod loader migration. An empty targetLoader defaults to "fabric".
func (o *PackwizOperations) Migrate(ctx context.Context, packID, targetMC, targetLoader string, apply bool) (*packwiz.MigrationReport, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if targetMC == "" {
		return nil, packwizError(http.StatusBadRequest, "target_mc is required")
	}
	if targetLoader == "" {
		targetLoader = "fabric"
	}
	if apply {
		report, err := o.manager.ApplyMigration(packID, targetMC, targetLoader)
		if err != nil {
			return nil, packwizError(http.StatusInternalServerError, "failed to apply migration: %v", err)
		}
		return report, nil
	}
	report, err := o.manager.SimulateMigrationContext(ctx, packID, targetMC, targetLoader)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to simulate migration: %v", err)
	}
	return report, nil
}

// AddModResult is the soft result of a dependency-aware mod add. A resolver
// failure is not an operation failure: the requested mod was already installed,
// so the compatibility adapter and generated service both report success plus
// the resolver detail.
type AddModResult struct {
	DependencyError   string
	AddedDependencies []packwiz.ModItem
	Skipped           []string
	Unresolved        []packwiz.DependencyRef
}

// AddMod installs one mod entry. When resolveDependencies is set it also walks
// required transitive dependencies for the pack's loader/MC version. Both the
// legacy JSON adapter and the generated PackwizService call this method so
// per-item behavior cannot drift between transports.
func (o *PackwizOperations) AddMod(ctx context.Context, packID string, mod packwiz.ModItem, resolveDependencies bool, loader, mcVersion string) (AddModResult, error) {
	if !o.Ready() {
		return AddModResult{}, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.AddMod(packID, mod); err != nil {
		return AddModResult{}, packwizError(http.StatusInternalServerError, "failed to add mod: %v", err)
	}
	if !resolveDependencies {
		return AddModResult{}, nil
	}
	if loader == "" || mcVersion == "" {
		if pack, err := o.manager.GetPack(packID); err == nil {
			if loader == "" {
				loader = pack.ModLoader
			}
			if mcVersion == "" {
				mcVersion = pack.MCVersion
			}
		}
	}
	report, err := o.manager.AddModWithDependencies(packID, mod, loader, mcVersion, o.manager.NewHTTPDependencyFetcherContext(ctx))
	if err != nil {
		return AddModResult{DependencyError: err.Error()}, nil
	}
	return AddModResult{
		AddedDependencies: report.Added,
		Skipped:           report.Skipped,
		Unresolved:        report.Unresolved,
	}, nil
}

// AddModFromURL installs a mod described by a direct download URL.
func (o *PackwizOperations) AddModFromURL(ctx context.Context, packID string, req packwiz.DirectURLModRequest) (*packwiz.ModItem, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	mod, err := o.manager.AddModFromURL(packID, req)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to add mod from URL: %v", err)
	}
	return mod, nil
}

// UpdateMod changes a mod's side and pinned flag.
func (o *PackwizOperations) UpdateMod(ctx context.Context, packID, slug, side string, pinned bool) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.UpdateMod(packID, slug, side, pinned); err != nil {
		return packwizError(http.StatusInternalServerError, "failed to update mod: %v", err)
	}
	return nil
}

// DeleteMod removes one mod from a pack.
func (o *PackwizOperations) DeleteMod(ctx context.Context, packID, slug string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.DeleteMod(packID, slug); err != nil {
		return packwizError(http.StatusInternalServerError, "failed to remove mod: %v", err)
	}
	return nil
}

// PackwizBatchResult reports the outcome of one slug in a batch mutation.
// Per-entry failures stay visible so callers can report truthful outcomes
// instead of treating the requested count as a success count.
type PackwizBatchResult struct {
	Slug      string
	Success   bool
	Message   string
	ErrorCode string
}

// BatchMods applies one action to a set of slugs. It returns exactly one result
// per requested slug, in request order. A failure on one slug is captured in
// that slug's result and never stops the remaining entries, preserving the
// best-effort behavior shared by both transports. An error is returned only
// when the operation cannot start at all.
func (o *PackwizOperations) BatchMods(ctx context.Context, packID, action string, slugs []string, side string) ([]PackwizBatchResult, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	results := make([]PackwizBatchResult, 0, len(slugs))
	for _, slug := range slugs {
		result := PackwizBatchResult{Slug: slug, Success: true}
		var err error
		switch action {
		case "set_side":
			err = o.manager.UpdateMod(packID, slug, side, false)
		case "pin":
			err = o.manager.UpdateMod(packID, slug, "", true)
		case "unpin":
			err = o.manager.UpdateMod(packID, slug, "", false)
		case "remove":
			err = o.manager.DeleteMod(packID, slug)
		default:
			err = packwizError(http.StatusBadRequest, "unknown batch action %q", action)
		}
		if err != nil {
			result.Success = false
			result.ErrorCode = packwizBatchErrorCode(err)
			result.Message = err.Error()
		}
		results = append(results, result)
	}
	return results, nil
}

// packwizBatchErrorCode maps a shared operation failure to a stable per-entry
// code. It never includes the raw slug message in the code itself.
func packwizBatchErrorCode(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "mod not found"), strings.Contains(message, "pack not found"):
		return "not_found"
	case strings.Contains(message, "write"), strings.Contains(message, "permission"):
		return "write_failed"
	case strings.Contains(message, "unknown batch action"):
		return "invalid_action"
	default:
		return "mutation_failed"
	}
}

// ApplyUpdatesInput carries the fields needed to apply a single update or all
// available updates for a content kind.
type ApplyUpdatesInput struct {
	Slug            string
	Kind            string
	TargetVersionID string
	TargetFileName  string
	TargetURL       string
	HashFormat      string
	Hash            string
	SHA512          string
	ApplyAll        bool
}

// ApplyUpdates applies one content update or all available updates for a kind.
func (o *PackwizOperations) ApplyUpdates(ctx context.Context, packID string, req ApplyUpdatesInput) (int, error) {
	if !o.Ready() {
		return 0, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	kind := req.Kind
	if kind == "" {
		kind = packwiz.ContentKindMod
	}
	if req.ApplyAll {
		updates, err := o.manager.CheckContentUpdatesContext(ctx, packID)
		if err != nil {
			return 0, packwizError(http.StatusInternalServerError, "failed to check updates: %v", err)
		}
		updatedCount := 0
		for _, u := range updates {
			if u.Kind != kind || !u.UpdateAvailable || u.LatestVersionID == "" {
				continue
			}
			if err := o.manager.ApplyContentUpdate(packID, u.Kind, u.Slug, u.LatestVersionID, u.LatestFileName, u.LatestDownloadURL, u.LatestHashFormat, u.LatestHash, u.LatestSHA512); err == nil {
				updatedCount++
			}
		}
		return updatedCount, nil
	}
	if req.Slug == "" || req.TargetVersionID == "" {
		return 0, packwizError(http.StatusBadRequest, "slug and target_version_id are required")
	}
	if err := o.manager.ApplyContentUpdate(packID, kind, req.Slug, req.TargetVersionID, req.TargetFileName, req.TargetURL, req.HashFormat, req.Hash, req.SHA512); err != nil {
		return 0, packwizError(http.StatusInternalServerError, "failed to apply update: %v", err)
	}
	return 0, nil
}

// ListFiles lists override files stored inside a pack.
func (o *PackwizOperations) ListFiles(ctx context.Context, packID string) ([]packwiz.PackFileInfo, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	files, err := o.manager.ListPackFiles(packID)
	if err != nil {
		return nil, packwizError(http.StatusInternalServerError, "failed to list files: %v", err)
	}
	return files, nil
}

// SaveTextFile writes a UTF-8 text override file at a pack-relative path.
func (o *PackwizOperations) SaveTextFile(ctx context.Context, packID, relPath, content string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if relPath == "" {
		return packwizError(http.StatusBadRequest, "path is required")
	}
	if err := o.manager.SavePackFile(packID, relPath, strings.NewReader(content)); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, packwiz.ErrInvalidPackPath) {
			status = http.StatusBadRequest
		}
		return packwizError(status, "failed to save file: %v", err)
	}
	return nil
}

// DeleteFile deletes an override file at a pack-relative path.
func (o *PackwizOperations) DeleteFile(ctx context.Context, packID, relPath string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if relPath == "" {
		return packwizError(http.StatusBadRequest, "path query parameter is required")
	}
	if err := o.manager.DeletePackFile(packID, relPath); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, packwiz.ErrInvalidPackPath) {
			status = http.StatusBadRequest
		}
		return packwizError(status, "failed to delete file: %v", err)
	}
	return nil
}

// ContentSearchQuery carries Modrinth search parameters for a pack.
type ContentSearchQuery struct {
	Kind        string
	Query       string
	GameVersion string
	Loader      string
	Offset      int
	Limit       int
}

// ContentSearchHit is one Modrinth search hit projected for both transports.
type ContentSearchHit struct {
	ID           string
	Slug         string
	Title        string
	Description  string
	IconURL      string
	Author       string
	Downloads    int64
	ProjectType  string
	GameVersions []string
}

// ContentSearchResult is the response of SearchContent.
type ContentSearchResult struct {
	Kind        string
	GameVersion string
	TotalHits   int
	Results     []ContentSearchHit
}

// SearchContent searches Modrinth for one content kind, defaulting game_version
// from the pack when omitted.
func (o *PackwizOperations) SearchContent(ctx context.Context, packID string, req ContentSearchQuery) (ContentSearchResult, error) {
	if !o.Ready() {
		return ContentSearchResult{}, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = packwiz.ContentKindDatapack
	}
	if !packwiz.ValidContentKind(kind) {
		return ContentSearchResult{}, packwizError(http.StatusBadRequest, "invalid content kind")
	}
	gameVersion := strings.TrimSpace(req.GameVersion)
	if gameVersion == "" {
		if pack, err := o.manager.GetPack(packID); err == nil {
			gameVersion = pack.MCVersion
		}
	}
	loader := strings.TrimSpace(req.Loader)
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	client := modrinth.NewClient(o.modrinthConfig())
	resp, err := client.SearchProjects(ctx, modrinthProjectType(kind), req.Query, gameVersion, loader, offset, limit)
	if err != nil {
		if o.log != nil {
			o.log.Error("Content search failed for %s: %v", kind, err)
		}
		return ContentSearchResult{}, packwizError(http.StatusBadGateway, "search failed")
	}

	results := make([]ContentSearchHit, 0, len(resp.Hits))
	for _, hit := range resp.Hits {
		results = append(results, ContentSearchHit{
			ID:           hit.ProjectID,
			Slug:         hit.Slug,
			Title:        hit.Title,
			Description:  hit.Description,
			IconURL:      hit.IconURL,
			Author:       hit.Author,
			Downloads:    hit.Downloads,
			ProjectType:  hit.ProjectType,
			GameVersions: hit.Versions,
		})
	}
	return ContentSearchResult{
		Kind:        kind,
		GameVersion: gameVersion,
		TotalHits:   resp.TotalHits,
		Results:     results,
	}, nil
}

// ContentVersionItem is one installable file version returned by Modrinth.
type ContentVersionItem struct {
	ID            string
	Name          string
	VersionNumber string
	VersionType   string
	GameVersions  []string
	Loaders       []string
	FileName      string
	DownloadURL   string
	FileSize      int64
	HashFormat    string
	Hash          string
	SHA512        string
	Changelog     string
}

// ListContentVersions returns installable versions for one Modrinth project,
// filtered by the pack's game version and optional loader.
func (o *PackwizOperations) ListContentVersions(ctx context.Context, packID, projectID, kind, gameVersion, loader string) ([]ContentVersionItem, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, packwizError(http.StatusBadRequest, "project_id is required")
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = packwiz.ContentKindDatapack
	}
	gameVersion = strings.TrimSpace(gameVersion)
	if gameVersion == "" {
		if pack, err := o.manager.GetPack(packID); err == nil {
			gameVersion = pack.MCVersion
		}
	}
	loader = strings.TrimSpace(loader)

	client := modrinth.NewClient(o.modrinthConfig())
	versions, err := client.GetModpackVersions(ctx, projectID)
	if err != nil {
		if o.log != nil {
			o.log.Error("Content versions failed for %s: %v", projectID, err)
		}
		return nil, packwizError(http.StatusBadGateway, "version lookup failed")
	}

	out := make([]ContentVersionItem, 0, len(versions))
	for _, version := range versions {
		if gameVersion != "" && !versionHasString(version.GameVersions, gameVersion) {
			continue
		}
		if loader != "" && !versionHasString(version.Loaders, loader) {
			continue
		}
		file := contentVersionFile(kind, version.Files)
		if file == nil {
			continue
		}
		hashFormat, hash := "sha512", file.Hashes.SHA512
		if hash == "" {
			hashFormat, hash = "sha1", file.Hashes.SHA1
		}
		changelog := ""
		if version.Changelog != nil {
			changelog = *version.Changelog
		}
		out = append(out, ContentVersionItem{
			ID:            version.ID,
			Name:          version.Name,
			VersionNumber: version.VersionNumber,
			VersionType:   version.VersionType,
			GameVersions:  version.GameVersions,
			Loaders:       version.Loaders,
			FileName:      file.Filename,
			DownloadURL:   file.URL,
			FileSize:      file.Size,
			HashFormat:    hashFormat,
			Hash:          hash,
			SHA512:        file.Hashes.SHA512,
			Changelog:     changelog,
		})
	}
	return out, nil
}

// AddContent adds a tracked Modrinth content item, resolving the newest
// compatible file when the caller does not name a download URL or file name.
func (o *PackwizOperations) AddContent(ctx context.Context, packID string, item packwiz.ModItem) (string, error) {
	if !o.Ready() {
		return "", packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if !packwiz.ValidContentKind(item.Kind) {
		return "", packwizError(http.StatusBadRequest, "invalid content kind")
	}
	if strings.TrimSpace(item.Name) == "" {
		return "", packwizError(http.StatusBadRequest, "name is required")
	}
	if item.Platform == "" {
		item.Platform = "modrinth"
	}
	if item.Platform == "modrinth" && strings.TrimSpace(item.ProjectID) == "" {
		return "", packwizError(http.StatusBadRequest, "project_id is required for Modrinth content")
	}
	if strings.TrimSpace(item.DownloadURL) == "" || strings.TrimSpace(item.FileName) == "" {
		if err := o.resolveModrinthContent(ctx, packID, &item); err != nil {
			return "", packwizError(http.StatusBadGateway, "%s", err.Error())
		}
	}
	if item.Slug == "" {
		item.Slug = packwiz.SanitizeSlug(item.Name)
	}
	if err := o.manager.AddContent(packID, item); err != nil {
		return "", packwizError(http.StatusBadRequest, "failed to add content: %v", err)
	}
	return item.Slug, nil
}

func (o *PackwizOperations) resolveModrinthContent(ctx context.Context, packID string, item *packwiz.ModItem) error {
	pack, err := o.manager.GetPack(packID)
	if err != nil {
		return err
	}
	client := modrinth.NewClient(o.modrinthConfig())
	versions, err := client.GetModpackVersions(ctx, item.ProjectID)
	if err != nil {
		return fmt.Errorf("version lookup failed: %w", err)
	}
	for _, version := range versions {
		if item.VersionID != "" && version.ID != item.VersionID {
			continue
		}
		if !versionHasString(version.GameVersions, pack.MCVersion) {
			continue
		}
		if item.Kind == packwiz.ContentKindMod && !versionHasString(version.Loaders, pack.ModLoader) {
			continue
		}
		file := contentVersionFile(item.Kind, version.Files)
		if file == nil {
			continue
		}
		item.VersionID = version.ID
		if item.FileName == "" {
			item.FileName = filepath.Base(file.Filename)
		}
		item.DownloadURL = file.URL
		item.FileSize = file.Size
		item.HashFormat, item.Hash = "sha512", file.Hashes.SHA512
		if item.Hash == "" {
			item.HashFormat, item.Hash = "sha1", file.Hashes.SHA1
		}
		item.SHA512 = file.Hashes.SHA512
		return nil
	}
	return fmt.Errorf("no compatible %s version found for Minecraft %s", item.Kind, pack.MCVersion)
}

// AddContentFromURL adds a content item from a direct download URL.
func (o *PackwizOperations) AddContentFromURL(ctx context.Context, packID string, req packwiz.DirectURLContentRequest) (*packwiz.ModItem, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	item, err := o.manager.AddContentFromURL(packID, req)
	if err != nil {
		return nil, packwizError(http.StatusBadRequest, "failed to add content: %v", err)
	}
	return item, nil
}

// UpdateContent patches metadata on an existing content item.
func (o *PackwizOperations) UpdateContent(ctx context.Context, packID, kind, slug string, patch packwiz.ContentPatch) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.UpdateContent(packID, kind, slug, patch); err != nil {
		return packwizError(http.StatusBadRequest, "failed to update content: %v", err)
	}
	return nil
}

// DeleteContent removes one content item from a pack.
func (o *PackwizOperations) DeleteContent(ctx context.Context, packID, kind, slug string) error {
	if !o.Ready() {
		return packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if err := o.manager.DeleteContent(packID, kind, slug); err != nil {
		return packwizError(http.StatusBadRequest, "failed to delete content: %v", err)
	}
	return nil
}
