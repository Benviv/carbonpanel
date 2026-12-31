// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/athNdev/carbon-panel/pkg/utils"
)

type packwizRequestOriginKey struct{}

// PackwizRequestOrigin carries HTTP request origin metadata needed to construct
// absolute pack-serving URLs for uploaded content and Mode A live-sync deploys.
type PackwizRequestOrigin struct {
	Host           string
	TLS            bool
	ForwardedProto string
}

// WithPackwizRequestOrigin attaches request origin metadata to ctx.
func WithPackwizRequestOrigin(ctx context.Context, origin PackwizRequestOrigin) context.Context {
	return context.WithValue(ctx, packwizRequestOriginKey{}, origin)
}

// WithPackwizRequestOriginFromHTTP attaches origin metadata extracted from r.
func WithPackwizRequestOriginFromHTTP(r *http.Request) *http.Request {
	return r.WithContext(WithPackwizRequestOrigin(r.Context(), PackwizRequestOrigin{
		Host:           r.Host,
		TLS:            r.TLS != nil,
		ForwardedProto: r.Header.Get("X-Forwarded-Proto"),
	}))
}

func packwizRequestOriginFromContext(ctx context.Context) PackwizRequestOrigin {
	if origin, ok := ctx.Value(packwizRequestOriginKey{}).(PackwizRequestOrigin); ok {
		return origin
	}
	return PackwizRequestOrigin{}
}

// PackwizOperations is the single application operation for the JSON pack
// control family. The legacy /api/v1/packwiz/packs adapter and the generated
// PackwizService both call these methods so pack handling and error semantics
// cannot diverge between transports (ADR 0012).
type PackwizOperations struct {
	manager         *packwiz.Manager
	config          *config.Config
	log             *logger.Logger
	store           *storage.Store
	uploadManager   *upload.Manager
	storageResolver *nodestorage.Resolver
	enforcer        *rbac.Enforcer
	// deploying holds the ID of every server a deploy is running on so HTTP
	// and Connect serialize deploys on the same map.
	deploying sync.Map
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

// SetStore supplies the database store for datapack API keys and server deploys.
func (o *PackwizOperations) SetStore(store *storage.Store) {
	if o == nil {
		return
	}
	o.store = store
}

// SetUploadManager supplies the upload session manager for content and datapack uploads.
func (o *PackwizOperations) SetUploadManager(um *upload.Manager) {
	if o == nil {
		return
	}
	o.uploadManager = um
}

// SetStorageResolver supplies the node storage resolver for baked deploys.
func (o *PackwizOperations) SetStorageResolver(resolver *nodestorage.Resolver) {
	if o == nil {
		return
	}
	o.storageResolver = resolver
}

// SetEnforcer supplies the RBAC enforcer used for defense-in-depth deploy authorization.
func (o *PackwizOperations) SetEnforcer(enforcer *rbac.Enforcer) {
	if o == nil {
		return
	}
	o.enforcer = enforcer
}

func (o *PackwizOperations) modrinthConfig() *config.Config {
	if o != nil && o.config != nil {
		return o.config
	}
	return &config.Config{}
}

// PackwizError carries the legacy HTTP status and message for each transport
// to map independently. PlainText tells the legacy HTTP adapter to keep an
// http.Error plain-text body for statuses that otherwise write JSON.
type PackwizError struct {
	Status    int
	Message   string
	PlainText bool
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

// UploadContentInput carries metadata for installing a content item from a
// completed chunked upload session.
type UploadContentInput struct {
	Kind              string
	UploadSessionID   string
	FileName          string
	Name              string
	Side              string
	Pinned            bool
	Optional          bool
	Default           bool
	OptionDescription string
}

// UploadContent installs a content item from a completed upload session owned
// by the authenticated caller in ctx.
func (o *PackwizOperations) UploadContent(ctx context.Context, packID string, req UploadContentInput) (*packwiz.ModItem, error) {
	if !o.Ready() {
		return nil, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if o.uploadManager == nil {
		return nil, packwizError(http.StatusInternalServerError, "upload manager not initialized")
	}
	if strings.TrimSpace(req.UploadSessionID) == "" {
		return nil, packwizError(http.StatusBadRequest, "invalid request body")
	}
	if !packwiz.ValidContentKind(req.Kind) {
		return nil, packwizError(http.StatusBadRequest, "invalid content kind")
	}

	ownerID := uploadOwnerIDFromContext(ctx)
	tempPath, originalFilename, err := o.uploadManager.GetTempPathFor(req.UploadSessionID, ownerID)
	if err != nil {
		if errors.Is(err, upload.ErrOwnerMismatch) {
			return nil, packwizError(http.StatusForbidden, "upload session belongs to another user")
		}
		return nil, packwizError(http.StatusNotFound, "upload session not found or not completed")
	}
	cleanup := func() {
		_ = os.Remove(tempPath)
		_ = o.uploadManager.CleanupSessionFor(req.UploadSessionID, ownerID)
	}

	fileName := strings.TrimSpace(req.FileName)
	if fileName == "" {
		fileName = filepath.Base(originalFilename)
	}

	f, err := os.Open(tempPath)
	if err != nil {
		cleanup()
		return nil, packwizError(http.StatusInternalServerError, "uploaded file unavailable")
	}
	defer func() { _ = f.Close() }()

	folder, err := o.manager.ContentFolder(packID, req.Kind)
	if err != nil {
		cleanup()
		return nil, packwizError(http.StatusNotFound, "pack not found")
	}
	trustProxy := o.config != nil && o.config.Server.TrustProxy
	serveURL := contentServeURLFromOrigin(packwizRequestOriginFromContext(ctx), packID, folder, fileName, trustProxy)
	item, installErr := o.manager.AddContentFile(packID, req.Kind, fileName, packwiz.ContentUploadMetadata{
		Name:              req.Name,
		Side:              req.Side,
		Pinned:            req.Pinned,
		Optional:          req.Optional,
		Default:           req.Default,
		OptionDescription: req.OptionDescription,
	}, serveURL, f)
	cleanup()
	if installErr != nil {
		return nil, packwizError(http.StatusBadRequest, "failed to install content: %v", installErr)
	}
	return item, nil
}

// AddDatapackInput carries parameters for resolving and installing an indexed
// datapack into a pack's overrides directory.
type AddDatapackInput struct {
	DatapackID  string
	GameVersion string
	FileName    string
	Indexer     string
}

// AddDatapack resolves a datapack from a search index (e.g. Modrinth),
// downloads it, and installs it into the pack's datapacks override directory.
func (o *PackwizOperations) AddDatapack(ctx context.Context, packID string, req AddDatapackInput) (string, error) {
	if !o.Ready() {
		return "", packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if strings.TrimSpace(packID) == "" {
		return "", packwizError(http.StatusBadRequest, "pack_id is required")
	}
	if strings.TrimSpace(req.DatapackID) == "" {
		return "", packwizError(http.StatusBadRequest, "invalid request body")
	}
	// Fail fast on a bad override name before doing any network work.
	if name := strings.TrimSpace(req.FileName); name != "" {
		if err := minecraft.ValidateDatapackFilename(name); err != nil {
			return "", packwizError(http.StatusBadRequest, "%s", err.Error())
		}
	}
	if _, err := o.manager.GetPack(packID); err != nil {
		return "", packwizError(http.StatusNotFound, "pack not found")
	}

	apiKey := ""
	if o.store != nil {
		if globalSettings, _, err := o.store.GetGlobalSettings(ctx); err == nil && globalSettings != nil && globalSettings.CFAPIKey != nil {
			apiKey = *globalSettings.CFAPIKey
		}
	}
	idxs, err := indexers.DatapackIndexersFor(req.Indexer, apiKey, o.config)
	if err != nil {
		return "", packwizError(http.StatusBadGateway, "datapack index unavailable: %v", err)
	}
	file, resolved, err := indexers.FirstDatapackLatestFile(ctx, req.DatapackID, req.GameVersion, idxs)
	if err != nil {
		if o.log != nil {
			o.log.Error("Failed to resolve studio datapack %s: %v", req.DatapackID, err)
		}
		return "", packwizError(http.StatusBadGateway, "could not resolve datapack file: %v", err)
	}

	name := strings.TrimSpace(req.FileName)
	if name == "" {
		name = filepath.Base(file.Filename)
	}

	indexerOrigin := indexers.DatapackIndexerOrigin(resolved)
	providerPolicy := utils.ProviderEgressPolicy(
		minecraft.DownloadAllowsPrivate(indexerOrigin),
		minecraft.ProviderDownloadHosts(indexerOrigin)...)
	redactedURL := utils.RedactURL(file.DownloadURL)
	if _, err := utils.ValidateURLForEgress(file.DownloadURL, providerPolicy); err != nil {
		if o.log != nil {
			o.log.Warn("provider egress blocked studio datapack %s: %v", redactedURL, err)
		}
		return "", packwizError(http.StatusBadGateway, "download URL rejected by provider egress policy")
	}
	client := utils.NewSafeHTTPClientForEgress(5*time.Minute, providerPolicy)
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, file.DownloadURL, nil)
	if err != nil {
		if o.log != nil {
			o.log.Warn("invalid studio datapack download URL %s: %v", redactedURL, err)
		}
		return "", packwizError(http.StatusBadGateway, "invalid download URL")
	}
	dlReq.Header.Set("User-Agent", "CarbonPanel/2.x (Datapack Installer)")

	resp, err := client.Do(dlReq)
	if err != nil {
		if o.log != nil {
			o.log.Error("Failed to download studio datapack %s: %v", redactedURL, err)
		}
		return "", packwizError(http.StatusBadGateway, "download failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", packwizError(http.StatusBadGateway, "download failed: remote returned status %d", resp.StatusCode)
	}

	if err := o.manager.AddDatapackFile(packID, name, resp.Body); err != nil {
		if o.log != nil {
			o.log.Error("Failed to install studio datapack %s into %s: %v", name, packID, err)
		}
		return "", packwizError(http.StatusBadRequest, "failed to install datapack: %v", err)
	}

	if o.log != nil {
		o.log.Info("Installed studio datapack %s into pack %s", name, packID)
	}
	return name, nil
}

// UploadDatapack installs a datapack from a completed chunked upload session
// into the pack's datapacks override directory.
func (o *PackwizOperations) UploadDatapack(ctx context.Context, packID, sessionID, fileName string) (string, error) {
	if !o.Ready() {
		return "", packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if o.uploadManager == nil {
		return "", packwizError(http.StatusInternalServerError, "upload manager not initialized")
	}
	if strings.TrimSpace(packID) == "" {
		return "", packwizError(http.StatusBadRequest, "pack_id is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return "", packwizError(http.StatusBadRequest, "invalid request body")
	}
	if _, err := o.manager.GetPack(packID); err != nil {
		return "", packwizError(http.StatusNotFound, "pack not found")
	}

	ownerID := uploadOwnerIDFromContext(ctx)
	tempPath, originalFilename, err := o.uploadManager.GetTempPathFor(sessionID, ownerID)
	if err != nil {
		if errors.Is(err, upload.ErrOwnerMismatch) {
			return "", packwizError(http.StatusForbidden, "upload session belongs to another user")
		}
		return "", packwizError(http.StatusNotFound, "upload session not found or not completed")
	}

	name := strings.TrimSpace(fileName)
	if name == "" {
		name = filepath.Base(originalFilename)
	}
	if err := minecraft.ValidateDatapackFilename(name); err != nil {
		_ = os.Remove(tempPath)
		_ = o.uploadManager.CleanupSessionFor(sessionID, ownerID)
		return "", packwizError(http.StatusBadRequest, "%s", err.Error())
	}

	f, err := os.Open(tempPath)
	if err != nil {
		_ = o.uploadManager.CleanupSessionFor(sessionID, ownerID)
		return "", packwizError(http.StatusInternalServerError, "uploaded file unavailable")
	}
	installErr := o.manager.AddDatapackFile(packID, name, f)
	_ = f.Close()
	_ = os.Remove(tempPath)
	_ = o.uploadManager.CleanupSessionFor(sessionID, ownerID)
	if installErr != nil {
		return "", packwizError(http.StatusBadRequest, "failed to install datapack: %v", installErr)
	}

	if o.log != nil {
		o.log.Info("Uploaded studio datapack %s into pack %s", name, packID)
	}
	return name, nil
}

// DeployPackResult reports the outcome of a live-sync or baked modpack deploy.
type DeployPackResult struct {
	Mode       string
	URL        string
	Installed  int
	Datapacks  int
	ClientOnly int
	Message    string
}

// authorizeServerDeploy enforces defense-in-depth RBAC requiring servers/update
// on the target server ID. Both HTTP and Connect already check global
// modpacks/create; this prevents a modpacks-only role from deploying to a
// server it is not allowed to update. Fails closed on missing enforcer or user.
func (o *PackwizOperations) authorizeServerDeploy(ctx context.Context, serverID string) error {
	if o.enforcer == nil {
		return packwizError(http.StatusForbidden, "rbac enforcer unavailable")
	}
	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return packwizError(http.StatusUnauthorized, "authentication required")
	}
	allowed, err := o.enforcer.Enforce(user.Roles, rbac.ResourceServers, rbac.ActionUpdate, serverID)
	if err != nil {
		return packwizError(http.StatusInternalServerError, "rbac enforcement error: %v", err)
	}
	if !allowed && o.store != nil && user.ID != "" {
		want := rbac.ResourceServers + "." + rbac.ActionUpdate
		for _, p := range o.store.SubuserPermissions(ctx, serverID, user.ID) {
			if p == want {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return packwizError(http.StatusForbidden, "insufficient permissions for %s/%s on this server", rbac.ResourceServers, rbac.ActionUpdate)
	}
	return nil
}

// Deploy deploys a pack to a server in Mode A ("sync") or Mode B ("bake").
// Both HTTP and Connect share the same deploying sync.Map and enforce
// servers/update on serverID.
func (o *PackwizOperations) Deploy(ctx context.Context, packID, serverID, mode string) (DeployPackResult, error) {
	if !o.Ready() {
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "pack manager not initialized")
	}
	if o.store == nil {
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "store not initialized")
	}
	if err := o.authorizeServerDeploy(ctx, serverID); err != nil {
		return DeployPackResult{}, err
	}

	pack, err := o.manager.GetPack(packID)
	if err != nil {
		return DeployPackResult{}, packwizError(http.StatusNotFound, "pack not found")
	}

	// One deploy at a time on a server, from the first read to the end of a
	// rollback. A second would otherwise take this one's version and loader,
	// which may still be rolled back, for the ones to restore.
	if _, busy := o.deploying.LoadOrStore(serverID, true); busy {
		return DeployPackResult{}, packwizError(http.StatusConflict,
			"a modpack deploy is already running on this server; wait for it to finish, then deploy again")
	}
	defer o.deploying.Delete(serverID)

	server, err := o.store.GetServer(ctx, serverID)
	if err != nil {
		// Only a row that is gone is a server that does not exist.
		if errors.Is(err, storage.ErrServerNotFound) {
			return DeployPackResult{}, packwizError(http.StatusNotFound, "server not found")
		}
		if o.log != nil && ctx.Err() == nil {
			o.log.Error("Failed to get server: %v", err)
		}
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to get server")
	}

	if _, err := o.store.GetServerConfig(ctx, serverID); err != nil {
		// A server deleted since the read above has no config either. A server
		// that is still there without a config row stays an internal error.
		if errors.Is(err, storage.ErrServerConfigNotFound) {
			if _, gone := o.store.GetServer(ctx, serverID); errors.Is(gone, storage.ErrServerNotFound) {
				return DeployPackResult{}, packwizError(http.StatusNotFound, "server not found")
			}
		}
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to get server config")
	}

	if mode != "sync" {
		if err := pack.ValidateServerBake(); err != nil {
			return DeployPackResult{}, packwizError(http.StatusUnprocessableEntity, "%s", err.Error())
		}
	}

	// Align Minecraft version and mod loader
	server.MCVersion = pack.MCVersion
	server.ModLoader = storage.ModLoader(strings.ToLower(pack.ModLoader))
	deployed := storage.ServerRuntime{MCVersion: server.MCVersion, ModLoader: server.ModLoader}

	if mode == "sync" {
		// Mode A: Live Sync URL
		host := packwizRequestOriginFromContext(ctx).Host
		if host == "" {
			host = "localhost:8080"
		}
		packURL := fmt.Sprintf("http://%s/api/v1/packwiz/%s/pack.toml", host, packID)
		// The server and its config change together or not at all, so a failed
		// sync has nothing to roll back.
		if _, err := o.store.SetServerRuntime(ctx, server.ID, deployed, &packURL); err != nil {
			return DeployPackResult{}, runtimeWritePackwizError(err)
		}
		return DeployPackResult{
			Mode:    "sync",
			URL:     packURL,
			Message: fmt.Sprintf("Server configured with PACKWIZ_URL=%s", packURL),
		}, nil
	}

	// Mode B: bake into the server's data directory on the node's mapped
	// storage. A transport-only node is written through its storage accessor;
	// a controller-local or shared-storage node keeps the mapped-path
	// behaviour.
	write, err := module.TryBeginServerDataWrite(server.ID)
	if errors.Is(err, module.ErrModuleArchiveExport) || errors.Is(err, module.ErrStagedPublication) {
		return DeployPackResult{}, &PackwizError{Status: http.StatusConflict, Message: err.Error(), PlainText: true}
	}
	if err != nil {
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "%s", err.Error())
	}
	defer write.Release()

	info, transport, nodeErr := serverStorageNode(ctx, o.store, server)
	if nodeErr != nil {
		if o.log != nil {
			o.log.Error("packwiz bake storage: %v", nodeErr)
		}
		return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to resolve server storage")
	}

	var dataRoot string
	var result packwiz.BakeResult
	var previous storage.ServerRuntime
	if transport {
		accessor, err := o.storageResolver.ForNode(ctx, info, server.DataPath)
		if err != nil {
			if nodestorage.IsUnavailable(err) {
				if o.log != nil {
					o.log.Error("packwiz bake refused: %v", err)
				}
				return DeployPackResult{}, packwizError(http.StatusServiceUnavailable, "node storage is not available")
			}
			if o.log != nil {
				o.log.Error("packwiz bake storage: %v", err)
			}
			return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to resolve server storage")
		}
		defer func() {
			if closeErr := accessor.Close(); closeErr != nil && o.log != nil {
				o.log.Warn("closing packwiz bake storage: %v", closeErr)
			}
		}()

		modsPrefix := minecraft.GetModsPath("", server.ModLoader)
		if modsPrefix == "" {
			return DeployPackResult{}, packwizError(http.StatusBadRequest, "server does not support mods")
		}

		levelName := ""
		if propsData, readErr := accessor.ReadFile("server.properties"); readErr == nil {
			if props, parseErr := minecraft.ParseServerProperties(bytes.NewReader(propsData)); parseErr == nil {
				levelName = props.GetString("level-name", "")
			}
		}

		if previous, err = o.store.SetServerRuntime(ctx, server.ID, deployed, nil); err != nil {
			return DeployPackResult{}, runtimeWritePackwizError(err)
		}

		result, err = o.manager.BakeToServerContentThrough(ctx, packID,
			nodeArchiveSink{accessor: accessor, dir: modsPrefix},
			nodeArchiveSink{accessor: accessor, dir: minecraft.GetDatapacksPath("", levelName)},
		)
		if err != nil {
			note, gone := o.restoreRuntime(ctx, server.ID, deployed, previous, err)
			if gone {
				return DeployPackResult{}, packwizError(http.StatusNotFound, "server not found")
			}
			return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to bake to server: %v%s", err, note)
		}
		dataRoot = accessor.Root()
	} else {
		var err error
		dataRoot, err = serverDataDirectory(ctx, o.store, server, true, o.storageResolver)
		if err != nil {
			if nodestorage.IsUnavailable(err) {
				if o.log != nil {
					o.log.Error("packwiz bake refused: %v", err)
				}
				return DeployPackResult{}, packwizError(http.StatusServiceUnavailable, "node storage is not available")
			}
			if o.log != nil {
				o.log.Error("packwiz bake storage: %v", err)
			}
			return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to resolve server storage")
		}
		modsDir := minecraft.GetModsPath(dataRoot, server.ModLoader)
		if modsDir == "" {
			return DeployPackResult{}, packwizError(http.StatusBadRequest, "server does not support mods")
		}

		levelName := ""
		if props, propErr := minecraft.LoadServerProperties(dataRoot); propErr == nil {
			levelName = props.GetString("level-name", "")
		}

		if previous, err = o.store.SetServerRuntime(ctx, server.ID, deployed, nil); err != nil {
			return DeployPackResult{}, runtimeWritePackwizError(err)
		}

		result, err = o.manager.BakeToServerContent(packID, modsDir, minecraft.GetDatapacksPath(dataRoot, levelName))
		if err != nil {
			note, gone := o.restoreRuntime(ctx, server.ID, deployed, previous, err)
			if gone {
				return DeployPackResult{}, packwizError(http.StatusNotFound, "server not found")
			}
			return DeployPackResult{}, packwizError(http.StatusInternalServerError, "failed to bake to server: %v%s", err, note)
		}
	}

	if len(result.Missing) > 0 {
		return DeployPackResult{}, o.incompleteBake(ctx, server.ID, result, deployed, previous)
	}
	note, err := o.checkBakedRuntime(ctx, server.ID, deployed)
	if err != nil {
		return DeployPackResult{}, err
	}

	installed := []string{fmt.Sprintf("%d mod(s)", result.Mods)}
	if result.Datapacks > 0 {
		installed = append(installed, fmt.Sprintf("%d datapack(s)", result.Datapacks))
	}
	message := fmt.Sprintf("Baked %s into %s", strings.Join(installed, " and "), dataRoot)
	if result.ClientOnly > 0 {
		message += fmt.Sprintf("; %d client-side item(s) ship through packwiz sync or an export", result.ClientOnly)
	}
	if n := len(result.MissingOptional); n > 0 {
		message += fmt.Sprintf("; %d optional item(s) were not installed: %s", n, firstMissing(result.MissingOptional))
	}
	message += note

	return DeployPackResult{
		Mode:       "bake",
		Installed:  result.Mods,
		Datapacks:  result.Datapacks,
		ClientOnly: result.ClientOnly,
		Message:    message,
	}, nil
}

func uploadOwnerIDFromContext(ctx context.Context) string {
	if user := auth.GetUserFromContext(ctx); user != nil {
		return user.ID
	}
	return ""
}

func contentServeURLFromOrigin(origin PackwizRequestOrigin, packID, folder, fileName string, trustProxy bool) string {
	scheme := "http"
	if origin.TLS {
		scheme = "https"
	}
	// A client-supplied forwarded proto is only meaningful behind a declared
	// trusted proxy; otherwise it would inject an arbitrary URL scheme into
	// generated pack manifests.
	if trustProxy {
		if proto := strings.TrimSpace(origin.ForwardedProto); proto != "" {
			scheme = proto
		}
	}
	parts := strings.Split(strings.Trim(folder, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return fmt.Sprintf("%s://%s/api/v1/packwiz/%s/%s/%s", scheme, origin.Host, url.PathEscape(packID), strings.Join(parts, "/"), url.PathEscape(fileName))
}

func runtimeWritePackwizError(err error) error {
	if errors.Is(err, storage.ErrServerNotFound) {
		return packwizError(http.StatusNotFound, "server not found")
	}
	return packwizError(http.StatusInternalServerError, "failed to update server: %v", err)
}

// incompleteBake reports a bake that could not install every required item. If
// it changed no file, the version and loader it replaced are put back. If it
// did, the server keeps the ones that the installed files need.
func (o *PackwizOperations) incompleteBake(ctx context.Context, serverID string, result packwiz.BakeResult, deployed, previous storage.ServerRuntime) error {
	installed := result.Mods + result.Datapacks
	missing := append(slices.Clone(result.Missing), result.MissingOptional...)
	reason := fmt.Sprintf("%d of %d server-side item(s) were not installed: %s", len(missing), installed+len(missing), firstMissing(missing))
	if o.log != nil {
		o.log.Warn("packwiz bake: server %s, %d item(s) installed, not installed: %q", serverID, installed, missing)
	}
	if result.Changed {
		note, err := o.checkBakedRuntime(ctx, serverID, deployed)
		var opErr *PackwizError
		if errors.As(err, &opErr) {
			if opErr.Status == http.StatusNotFound {
				return err
			}
			reason += "; " + opErr.Message
		} else {
			reason += fmt.Sprintf("; %d were, and the server stays on Minecraft %s and the %s loader%s", installed, deployed.MCVersion, deployed.ModLoader, note)
		}
	} else {
		note, gone := o.restoreRuntime(ctx, serverID, deployed, previous, errors.New("no item was installed"))
		if gone {
			return packwizError(http.StatusNotFound, "server not found")
		}
		reason += "; no file on the server was changed" + note
	}
	return packwizError(http.StatusInternalServerError, "failed to bake to server: %s. Deploy again, or in Modpack Studio replace or remove "+
		"what is missing, or set its side to client if the server does not need it", reason)
}

// firstMissing lists the first items of missing for an answer.
func firstMissing(missing []string) string {
	const most = 5
	if len(missing) <= most {
		return strings.Join(missing, ", ")
	}
	return fmt.Sprintf("%s and %d more, which the panel log names", strings.Join(missing[:most], ", "), len(missing)-most)
}

// checkBakedRuntime reports a server that another request changed or deleted
// while the pack was installed. A newer version and loader are kept. If the
// server cannot be read, the bake still succeeded and note asks for the check.
func (o *PackwizOperations) checkBakedRuntime(ctx context.Context, serverID string, deployed storage.ServerRuntime) (note string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	now, err := o.store.GetServer(ctx, serverID)
	if errors.Is(err, storage.ErrServerNotFound) {
		return "", packwizError(http.StatusNotFound, "server not found")
	}
	if err != nil {
		if o.log != nil {
			o.log.Error("packwiz bake: failed to read server %s after the bake: %v", serverID, err)
		}
		return fmt.Sprintf("; the server could not be read again, so check that it still has Minecraft %s and the %s loader",
			deployed.MCVersion, deployed.ModLoader), nil
	}
	if deployed.SameAs(storage.ServerRuntime{MCVersion: now.MCVersion, ModLoader: now.ModLoader}) {
		return "", nil
	}
	if o.log != nil {
		o.log.Warn("packwiz bake: server %s was changed to %q %q while a pack for %q %q was installed",
			serverID, now.MCVersion, now.ModLoader, deployed.MCVersion, deployed.ModLoader)
	}
	return "", packwizError(http.StatusConflict, "the server was changed to Minecraft %s and the %s loader while the pack was installed, "+
		"and the pack is for Minecraft %s and %s; deploy again to use the pack's", now.MCVersion, now.ModLoader, deployed.MCVersion, deployed.ModLoader)
}

// restoreRuntime puts back what a failed bake replaced, if it replaced anything.
// gone reports a server that was deleted meanwhile. One that cannot be read is
// not taken for deleted.
func (o *PackwizOperations) restoreRuntime(ctx context.Context, serverID string, deployed, previous storage.ServerRuntime, bakeErr error) (note string, gone bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if previous.SameAs(deployed) {
		_, err := o.store.GetServer(ctx, serverID)
		if err != nil && o.log != nil {
			o.log.Error("packwiz bake: failed to read server %s after bake error: %v (original: %v)", serverID, err, bakeErr)
		}
		return "", errors.Is(err, storage.ErrServerNotFound)
	}
	restored, err := o.store.RestoreServerRuntime(ctx, serverID, deployed, previous)
	if err != nil {
		if o.log != nil {
			o.log.Error("packwiz bake rollback failed after bake error: %v (original: %v); server %s, from %q %q back to %q %q, loader build %q",
				err, bakeErr, serverID, deployed.MCVersion, deployed.ModLoader, previous.MCVersion, previous.ModLoader, previous.LoaderVersion)
		}
		now, readErr := o.store.GetServer(ctx, serverID)
		gone = errors.Is(err, storage.ErrServerNotFound) || errors.Is(readErr, storage.ErrServerNotFound)
		changed := readErr == nil && (now.MCVersion != deployed.MCVersion || now.ModLoader != deployed.ModLoader)
		if !gone && !changed {
			note = fmt.Sprintf("; the server's Minecraft version and mod loader could not be put back: "+
				"this deploy set them to %q and %q, so they may no longer match the server's files", deployed.MCVersion, deployed.ModLoader)
			if previous.LoaderVersion != "" && previous.ModLoader != deployed.ModLoader {
				note += fmt.Sprintf(", and it cleared the pinned loader build %q", previous.LoaderVersion)
			}
		}
	} else if !restored && o.log != nil {
		o.log.Warn("packwiz bake rollback skipped: server %s has a newer version or loader (original: %v)", serverID, bakeErr)
	}
	return note, gone
}
