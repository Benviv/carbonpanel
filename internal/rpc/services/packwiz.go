// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/internal/rpc/handlers"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// PackwizService exposes the generated contract for pack control. It delegates
// to handlers.PackwizOperations, the same shared operation the legacy
// /api/v1/packwiz/packs JSON adapter uses, so pack handling and error mapping
// cannot diverge between transports.
type PackwizService struct {
	ops *handlers.PackwizOperations
}

// NewPackwizService creates the generated packwiz service.
func NewPackwizService(ops *handlers.PackwizOperations) *PackwizService {
	return &PackwizService{ops: ops}
}

func packwizConnectError(err error) error {
	var opErr *handlers.PackwizError
	if !errors.As(err, &opErr) {
		return connect.NewError(connect.CodeInternal, err)
	}
	var code connect.Code
	switch opErr.Status {
	case http.StatusBadRequest:
		code = connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		code = connect.CodeUnauthenticated
	case http.StatusForbidden:
		code = connect.CodePermissionDenied
	case http.StatusNotFound:
		code = connect.CodeNotFound
	case http.StatusConflict, http.StatusUnprocessableEntity:
		code = connect.CodeFailedPrecondition
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		code = connect.CodeUnavailable
	default:
		code = connect.CodeInternal
	}
	return connect.NewError(code, errors.New(opErr.Message))
}

func packModToProto(m packwiz.ModItem) *v1.PackMod {
	return &v1.PackMod{
		Slug: m.Slug, Name: m.Name, FileName: m.FileName, Side: m.Side,
		Platform: m.Platform, ProjectId: m.ProjectID, VersionId: m.VersionID,
		DownloadUrl: m.DownloadURL, FileSize: m.FileSize, Pinned: m.Pinned,
		Kind: m.Kind, Optional: m.Optional, Default: m.Default,
		OptionDescription: m.OptionDescription, Hash: m.Hash,
		HashFormat: m.HashFormat, Sha512: m.SHA512,
	}
}

func packToProto(p *packwiz.Pack) *v1.Pack {
	if p == nil {
		return nil
	}
	items := func(list []packwiz.ModItem) []*v1.PackMod {
		out := make([]*v1.PackMod, 0, len(list))
		for _, m := range list {
			out = append(out, packModToProto(m))
		}
		return out
	}
	out := &v1.Pack{
		Id: p.ID, Name: p.Name, Author: p.Author, Version: p.Version,
		McVersion: p.MCVersion, ModLoader: p.ModLoader, LoaderVersion: p.LoaderVersion,
		UpdatedAt: p.UpdatedAt.Format(time.RFC3339Nano), Mods: items(p.Mods),
		Datapacks: items(p.Datapacks), Resourcepacks: items(p.ResourcePacks),
		Shaderpacks: items(p.ShaderPacks), DatapackFolder: p.DatapackFolder,
	}
	// Options preserves the pack.toml [options] table. Keep it verbatim as JSON
	// so the generated contract does not flatten provider-specific settings.
	if len(p.Options) > 0 {
		if raw, err := json.Marshal(p.Options); err == nil {
			out.Options = string(raw)
		}
	}
	return out
}

func packSummaryToProto(p packwiz.PackSummary) *v1.PackSummary {
	return &v1.PackSummary{
		Id: p.ID, Name: p.Name, Author: p.Author, Version: p.Version,
		McVersion: p.MCVersion, ModLoader: p.ModLoader, LoaderVersion: p.LoaderVersion,
		ModCount: int32(p.ModCount), UpdatedAt: p.UpdatedAt.Format(time.RFC3339Nano),
	}
}

func packUpdateToProto(u packwiz.ModUpdateInfo) *v1.PackUpdate {
	return &v1.PackUpdate{
		Slug: u.Slug, Name: u.Name, Kind: u.Kind, Platform: u.Platform,
		CurrentVersionId: u.CurrentVersionID, LatestVersionId: u.LatestVersionID,
		LatestFileName: u.LatestFileName, LatestDownloadUrl: u.LatestDownloadURL,
		LatestHashFormat: u.LatestHashFormat, LatestHash: u.LatestHash,
		LatestSha512: u.LatestSHA512, Changelog: u.Changelog,
		UpdateAvailable: u.UpdateAvailable, Pinned: u.Pinned,
	}
}

// ListPacks lists available Packwiz projects.
func (s *PackwizService) ListPacks(ctx context.Context, _ *connect.Request[v1.ListPacksRequest]) (*connect.Response[v1.ListPacksResponse], error) {
	packs, err := s.ops.List(ctx)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	out := make([]*v1.PackSummary, 0, len(packs))
	for _, p := range packs {
		out = append(out, packSummaryToProto(p))
	}
	return connect.NewResponse(&v1.ListPacksResponse{Packs: out}), nil
}

// GetPack returns one pack with its content lists.
func (s *PackwizService) GetPack(ctx context.Context, req *connect.Request[v1.GetPackRequest]) (*connect.Response[v1.GetPackResponse], error) {
	pack, err := s.ops.Get(ctx, req.Msg.PackId)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.GetPackResponse{Pack: packToProto(pack)}), nil
}

// ClonePack copies a pack under a new name.
func (s *PackwizService) ClonePack(ctx context.Context, req *connect.Request[v1.ClonePackRequest]) (*connect.Response[v1.ClonePackResponse], error) {
	cloned, err := s.ops.Clone(ctx, req.Msg.PackId, req.Msg.Name)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.ClonePackResponse{Pack: packToProto(cloned)}), nil
}

// RefreshPack re-indexes a pack.
func (s *PackwizService) RefreshPack(ctx context.Context, req *connect.Request[v1.RefreshPackRequest]) (*connect.Response[v1.RefreshPackResponse], error) {
	if err := s.ops.Refresh(ctx, req.Msg.PackId); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.RefreshPackResponse{Success: true, Message: "Pack re-indexed and refreshed successfully"}), nil
}

// CheckUpdates lists available content updates after the shared kind filter.
func (s *PackwizService) CheckUpdates(ctx context.Context, req *connect.Request[v1.CheckUpdatesRequest]) (*connect.Response[v1.CheckUpdatesResponse], error) {
	updates, err := s.ops.CheckUpdates(ctx, req.Msg.PackId, req.Msg.Kind)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	out := make([]*v1.PackUpdate, 0, len(updates))
	for _, u := range updates {
		out = append(out, packUpdateToProto(u))
	}
	return connect.NewResponse(&v1.CheckUpdatesResponse{Updates: out}), nil
}

// DeletePack removes a pack.
func (s *PackwizService) DeletePack(ctx context.Context, req *connect.Request[v1.DeletePackRequest]) (*connect.Response[v1.DeletePackResponse], error) {
	if err := s.ops.Delete(ctx, req.Msg.PackId); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.DeletePackResponse{Success: true}), nil
}

// protoToPackMod is the inverse of packModToProto. It lets the generated
// contract feed the same shared operation as the compatibility adapter instead
// of decoding a second, parallel mod shape.
func protoToPackMod(m *v1.PackMod) packwiz.ModItem {
	if m == nil {
		return packwiz.ModItem{}
	}
	return packwiz.ModItem{
		Slug: m.Slug, Name: m.Name, FileName: m.FileName, Side: m.Side,
		Platform: m.Platform, ProjectID: m.ProjectId, VersionID: m.VersionId,
		DownloadURL: m.DownloadUrl, FileSize: m.FileSize, Pinned: m.Pinned,
		Kind: m.Kind, Optional: m.Optional, Default: m.Default,
		OptionDescription: m.OptionDescription, Hash: m.Hash,
		HashFormat: m.HashFormat, SHA512: m.Sha512,
	}
}

func dependencyRefToProto(d packwiz.DependencyRef) *v1.PackDependencyRef {
	return &v1.PackDependencyRef{
		ProjectId: d.ProjectID, VersionId: d.VersionID,
		Title: d.Title, DependencyType: d.DependencyType,
		Platform: d.Platform,
	}
}

// AddPackMod adds one mod and, when requested, resolves required dependencies.
func (s *PackwizService) AddPackMod(ctx context.Context, req *connect.Request[v1.AddPackModRequest]) (*connect.Response[v1.AddPackModResponse], error) {
	msg := req.Msg
	result, err := s.ops.AddMod(ctx, msg.PackId, protoToPackMod(msg.Mod), msg.ResolveDependencies, msg.Loader, msg.McVersion)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	out := &v1.AddPackModResponse{
		Success:         true,
		DependencyError: result.DependencyError,
		Skipped:         result.Skipped,
	}
	for _, m := range result.AddedDependencies {
		out.AddedDependencies = append(out.AddedDependencies, packModToProto(m))
	}
	for _, d := range result.Unresolved {
		out.Unresolved = append(out.Unresolved, dependencyRefToProto(d))
	}
	return connect.NewResponse(out), nil
}

// AddUrlMod adds a mod from a direct download URL.
func (s *PackwizService) AddUrlMod(ctx context.Context, req *connect.Request[v1.AddUrlModRequest]) (*connect.Response[v1.AddUrlModResponse], error) {
	msg := req.Msg
	mod, err := s.ops.AddModFromURL(ctx, msg.PackId, packwiz.DirectURLModRequest{
		Name: msg.Name, FileName: msg.FileName, DownloadURL: msg.DownloadUrl,
		Side: msg.Side, Pinned: msg.Pinned,
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.AddUrlModResponse{Mod: packModToProto(*mod)}), nil
}

// UpdatePackMod changes one mod's side and pinned flag.
func (s *PackwizService) UpdatePackMod(ctx context.Context, req *connect.Request[v1.UpdatePackModRequest]) (*connect.Response[v1.UpdatePackModResponse], error) {
	msg := req.Msg
	if err := s.ops.UpdateMod(ctx, msg.PackId, msg.Slug, msg.Side, msg.Pinned); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.UpdatePackModResponse{Success: true}), nil
}

// DeletePackMod removes one mod from a pack.
func (s *PackwizService) DeletePackMod(ctx context.Context, req *connect.Request[v1.DeletePackModRequest]) (*connect.Response[v1.DeletePackModResponse], error) {
	msg := req.Msg
	if err := s.ops.DeleteMod(ctx, msg.PackId, msg.Slug); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.DeletePackModResponse{Success: true}), nil
}

// BatchPackMods applies one action to several mods. count is the number of
// successful entries; results preserves the outcome of every requested slug.
func (s *PackwizService) BatchPackMods(ctx context.Context, req *connect.Request[v1.BatchPackModsRequest]) (*connect.Response[v1.BatchPackModsResponse], error) {
	msg := req.Msg
	entries, err := s.ops.BatchMods(ctx, msg.PackId, msg.Action, msg.Slugs, msg.Side)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	results := make([]*v1.BatchPackModResult, 0, len(entries))
	var succeeded int32
	for _, entry := range entries {
		results = append(results, &v1.BatchPackModResult{
			Slug:      entry.Slug,
			Success:   entry.Success,
			Message:   entry.Message,
			ErrorCode: entry.ErrorCode,
		})
		if entry.Success {
			succeeded++
		}
	}
	return connect.NewResponse(&v1.BatchPackModsResponse{
		Success: true,
		Count:   succeeded,
		Results: results,
	}), nil
}

func protoToPack(p *v1.Pack) (*packwiz.Pack, error) {
	if p == nil {
		return &packwiz.Pack{}, nil
	}
	items := func(list []*v1.PackMod) []packwiz.ModItem {
		out := make([]packwiz.ModItem, 0, len(list))
		for _, m := range list {
			out = append(out, protoToPackMod(m))
		}
		return out
	}
	var options map[string]any
	if p.Options != "" {
		var raw any
		if err := json.Unmarshal([]byte(p.Options), &raw); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid pack options JSON: %w", err))
		}
		obj, ok := raw.(map[string]any)
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pack options must be a JSON object"))
		}
		options = obj
	}
	return &packwiz.Pack{
		ID: p.Id, Name: p.Name, Author: p.Author, Version: p.Version,
		MCVersion: p.McVersion, ModLoader: p.ModLoader, LoaderVersion: p.LoaderVersion,
		Mods: items(p.Mods), Datapacks: items(p.Datapacks),
		ResourcePacks: items(p.Resourcepacks), ShaderPacks: items(p.Shaderpacks),
		DatapackFolder: p.DatapackFolder, Options: options,
	}, nil
}

func staleReportToProto(r *packwiz.StaleReport) *v1.StaleReport {
	if r == nil {
		return nil
	}
	mods := make([]*v1.StaleModInfo, 0, len(r.StaleMods))
	for _, m := range r.StaleMods {
		mods = append(mods, &v1.StaleModInfo{
			Slug:             m.Slug,
			Name:             m.Name,
			Platform:         m.Platform,
			CurrentVersionId: m.CurrentVersionID,
			Reason:           m.Reason,
		})
	}
	return &v1.StaleReport{
		PackId:     r.PackID,
		PreviousMc: r.PreviousMC,
		NewMc:      r.NewMC,
		StaleMods:  mods,
		StaleCount: int32(r.StaleCount),
	}
}

func migrationReportToProto(r *packwiz.MigrationReport) *v1.MigrationReport {
	if r == nil {
		return nil
	}
	mods := make([]*v1.MigrationModItem, 0, len(r.Mods))
	for _, m := range r.Mods {
		mods = append(mods, &v1.MigrationModItem{
			Slug:              m.Slug,
			Name:              m.Name,
			Platform:          m.Platform,
			CurrentVersionId:  m.CurrentVersionID,
			TargetVersionId:   m.TargetVersionID,
			TargetFileName:    m.TargetFileName,
			TargetDownloadUrl: m.TargetDownloadURL,
			Compatible:        m.Compatible,
		})
	}
	return &v1.MigrationReport{
		PackId:            r.PackID,
		CurrentMc:         r.CurrentMC,
		CurrentLoader:     r.CurrentLoader,
		TargetMc:          r.TargetMC,
		TargetLoader:      r.TargetLoader,
		TotalMods:         int32(r.TotalMods),
		CompatibleCount:   int32(r.CompatibleCount),
		IncompatibleCount: int32(r.IncompatibleCount),
		Mods:              mods,
	}
}

// CreatePack creates a new Packwiz project.
func (s *PackwizService) CreatePack(ctx context.Context, req *connect.Request[v1.CreatePackRequest]) (*connect.Response[v1.CreatePackResponse], error) {
	pack, err := protoToPack(req.Msg.Pack)
	if err != nil {
		return nil, err
	}
	created, err := s.ops.Create(ctx, pack)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.CreatePackResponse{Pack: packToProto(created)}), nil
}

// UpdatePack replaces a pack's metadata and content lists.
func (s *PackwizService) UpdatePack(ctx context.Context, req *connect.Request[v1.UpdatePackRequest]) (*connect.Response[v1.UpdatePackResponse], error) {
	if req.Msg.Pack == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pack is required"))
	}
	pack, err := protoToPack(req.Msg.Pack)
	if err != nil {
		return nil, err
	}
	if err := s.ops.Update(ctx, req.Msg.PackId, pack); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.UpdatePackResponse{Success: true}), nil
}

// SetDatapackFolder moves datapack metadata to a new pack-relative folder.
func (s *PackwizService) SetDatapackFolder(ctx context.Context, req *connect.Request[v1.SetDatapackFolderRequest]) (*connect.Response[v1.SetDatapackFolderResponse], error) {
	if err := s.ops.SetDatapackFolder(ctx, req.Msg.PackId, req.Msg.Folder); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.SetDatapackFolderResponse{Success: true, Folder: req.Msg.Folder}), nil
}

// SetMcVersion previews or applies a Minecraft version change.
func (s *PackwizService) SetMcVersion(ctx context.Context, req *connect.Request[v1.SetMcVersionRequest]) (*connect.Response[v1.SetMcVersionResponse], error) {
	result, err := s.ops.SetMCVersion(ctx, req.Msg.PackId, req.Msg.TargetMc, req.Msg.Apply)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.SetMcVersionResponse{
		Stale:          staleReportToProto(result.Stale),
		Migration:      migrationReportToProto(result.Migration),
		MigrationError: result.MigrationError,
	}), nil
}

// MigratePack simulates or applies a Minecraft version and loader migration.
func (s *PackwizService) MigratePack(ctx context.Context, req *connect.Request[v1.MigratePackRequest]) (*connect.Response[v1.MigratePackResponse], error) {
	report, err := s.ops.Migrate(ctx, req.Msg.PackId, req.Msg.TargetMc, req.Msg.TargetLoader, req.Msg.Apply)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.MigratePackResponse{Report: migrationReportToProto(report)}), nil
}

// ApplyUpdates applies one content update or all available updates for a kind.
func (s *PackwizService) ApplyUpdates(ctx context.Context, req *connect.Request[v1.ApplyUpdatesRequest]) (*connect.Response[v1.ApplyUpdatesResponse], error) {
	msg := req.Msg
	updatedCount, err := s.ops.ApplyUpdates(ctx, msg.PackId, handlers.ApplyUpdatesInput{
		Slug:            msg.Slug,
		Kind:            msg.Kind,
		TargetVersionID: msg.TargetVersionId,
		TargetFileName:  msg.TargetFileName,
		TargetURL:       msg.TargetUrl,
		HashFormat:      msg.HashFormat,
		Hash:            msg.Hash,
		SHA512:          msg.Sha512,
		ApplyAll:        msg.ApplyAll,
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.ApplyUpdatesResponse{
		Success:      true,
		UpdatedCount: int32(updatedCount),
	}), nil
}

// ListPackFiles lists override files stored inside a pack.
func (s *PackwizService) ListPackFiles(ctx context.Context, req *connect.Request[v1.ListPackFilesRequest]) (*connect.Response[v1.ListPackFilesResponse], error) {
	files, err := s.ops.ListFiles(ctx, req.Msg.PackId)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	out := make([]*v1.PackFileInfo, 0, len(files))
	for _, f := range files {
		out = append(out, &v1.PackFileInfo{
			Path:     f.Path,
			Size:     f.Size,
			ModTime:  f.ModTime.Format(time.RFC3339Nano),
			Category: f.Category,
		})
	}
	return connect.NewResponse(&v1.ListPackFilesResponse{Files: out}), nil
}

// SavePackFile writes a UTF-8 text override file at a pack-relative path.
func (s *PackwizService) SavePackFile(ctx context.Context, req *connect.Request[v1.SavePackFileRequest]) (*connect.Response[v1.SavePackFileResponse], error) {
	if err := s.ops.SaveTextFile(ctx, req.Msg.PackId, req.Msg.Path, req.Msg.Content); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.SavePackFileResponse{Success: true, Path: req.Msg.Path}), nil
}

// DeletePackFile deletes an override file at a pack-relative path.
func (s *PackwizService) DeletePackFile(ctx context.Context, req *connect.Request[v1.DeletePackFileRequest]) (*connect.Response[v1.DeletePackFileResponse], error) {
	if err := s.ops.DeleteFile(ctx, req.Msg.PackId, req.Msg.Path); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.DeletePackFileResponse{Success: true}), nil
}

// SearchContent searches Modrinth for installable content of one kind.
func (s *PackwizService) SearchContent(ctx context.Context, req *connect.Request[v1.SearchContentRequest]) (*connect.Response[v1.SearchContentResponse], error) {
	msg := req.Msg
	resp, err := s.ops.SearchContent(ctx, msg.PackId, handlers.ContentSearchQuery{
		Kind:        msg.Kind,
		Query:       msg.Query,
		GameVersion: msg.GameVersion,
		Loader:      msg.Loader,
		Offset:      int(msg.Offset),
		Limit:       int(msg.Limit),
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	results := make([]*v1.ContentSearchResult, 0, len(resp.Results))
	for _, hit := range resp.Results {
		results = append(results, &v1.ContentSearchResult{
			Id:           hit.ID,
			Slug:         hit.Slug,
			Title:        hit.Title,
			Description:  hit.Description,
			IconUrl:      hit.IconURL,
			Author:       hit.Author,
			Downloads:    hit.Downloads,
			ProjectType:  hit.ProjectType,
			GameVersions: hit.GameVersions,
		})
	}
	return connect.NewResponse(&v1.SearchContentResponse{
		Kind:        resp.Kind,
		GameVersion: resp.GameVersion,
		TotalHits:   int32(resp.TotalHits),
		Results:     results,
	}), nil
}

// ListContentVersions lists installable versions for a Modrinth project.
func (s *PackwizService) ListContentVersions(ctx context.Context, req *connect.Request[v1.ListContentVersionsRequest]) (*connect.Response[v1.ListContentVersionsResponse], error) {
	msg := req.Msg
	versions, err := s.ops.ListContentVersions(ctx, msg.PackId, msg.ProjectId, msg.Kind, msg.GameVersion, msg.Loader)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	out := make([]*v1.ContentVersion, 0, len(versions))
	for _, v := range versions {
		out = append(out, &v1.ContentVersion{
			Id:            v.ID,
			Name:          v.Name,
			VersionNumber: v.VersionNumber,
			VersionType:   v.VersionType,
			GameVersions:  v.GameVersions,
			Loaders:       v.Loaders,
			FileName:      v.FileName,
			DownloadUrl:   v.DownloadURL,
			FileSize:      v.FileSize,
			HashFormat:    v.HashFormat,
			Hash:          v.Hash,
			Sha512:        v.SHA512,
			Changelog:     v.Changelog,
		})
	}
	return connect.NewResponse(&v1.ListContentVersionsResponse{Versions: out}), nil
}

// AddContent adds a tracked content item, resolving the newest compatible file when needed.
func (s *PackwizService) AddContent(ctx context.Context, req *connect.Request[v1.AddContentRequest]) (*connect.Response[v1.AddContentResponse], error) {
	slug, err := s.ops.AddContent(ctx, req.Msg.PackId, protoToPackMod(req.Msg.Item))
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.AddContentResponse{Success: true, Slug: slug}), nil
}

// AddContentUrl adds a content item from a direct download URL.
func (s *PackwizService) AddContentUrl(ctx context.Context, req *connect.Request[v1.AddContentUrlRequest]) (*connect.Response[v1.AddContentUrlResponse], error) {
	msg := req.Msg
	item, err := s.ops.AddContentFromURL(ctx, msg.PackId, packwiz.DirectURLContentRequest{
		Kind:              msg.Kind,
		Name:              msg.Name,
		FileName:          msg.FileName,
		DownloadURL:       msg.DownloadUrl,
		Side:              msg.Side,
		Pinned:            msg.Pinned,
		Optional:          msg.Optional,
		Default:           msg.Default,
		OptionDescription: msg.OptionDescription,
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.AddContentUrlResponse{Item: packModToProto(*item)}), nil
}

func protoToContentPatch(p *v1.ContentPatch) packwiz.ContentPatch {
	if p == nil {
		return packwiz.ContentPatch{}
	}
	return packwiz.ContentPatch{
		Name:              p.Name,
		FileName:          p.FileName,
		Side:              p.Side,
		Pinned:            p.Pinned,
		Optional:          p.Optional,
		Default:           p.Default,
		OptionDescription: p.OptionDescription,
		DownloadURL:       p.DownloadUrl,
		HashFormat:        p.HashFormat,
		Hash:              p.Hash,
		SHA512:            p.Sha512,
	}
}

// UpdateContent patches metadata on an existing content item.
func (s *PackwizService) UpdateContent(ctx context.Context, req *connect.Request[v1.UpdateContentRequest]) (*connect.Response[v1.UpdateContentResponse], error) {
	msg := req.Msg
	if err := s.ops.UpdateContent(ctx, msg.PackId, msg.Kind, msg.Slug, protoToContentPatch(msg.Patch)); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.UpdateContentResponse{Success: true}), nil
}

// DeleteContent removes one content item from a pack.
func (s *PackwizService) DeleteContent(ctx context.Context, req *connect.Request[v1.DeleteContentRequest]) (*connect.Response[v1.DeleteContentResponse], error) {
	msg := req.Msg
	if err := s.ops.DeleteContent(ctx, msg.PackId, msg.Kind, msg.Slug); err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.DeleteContentResponse{Success: true}), nil
}

// UploadContent installs a content item from a completed upload session.
func (s *PackwizService) UploadContent(ctx context.Context, req *connect.Request[v1.UploadContentRequest]) (*connect.Response[v1.UploadContentResponse], error) {
	msg := req.Msg
	item, err := s.ops.UploadContent(ctx, msg.PackId, handlers.UploadContentInput{
		Kind:              msg.Kind,
		UploadSessionID:   msg.UploadSessionId,
		FileName:          msg.FileName,
		Name:              msg.Name,
		Side:              msg.Side,
		Pinned:            msg.Pinned,
		Optional:          msg.Optional,
		Default:           msg.Default,
		OptionDescription: msg.OptionDescription,
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.UploadContentResponse{Item: packModToProto(*item)}), nil
}

// AddDatapack resolves and installs an indexed datapack into a pack's overrides.
func (s *PackwizService) AddDatapack(ctx context.Context, req *connect.Request[v1.AddDatapackRequest]) (*connect.Response[v1.AddDatapackResponse], error) {
	msg := req.Msg
	fileName, err := s.ops.AddDatapack(ctx, msg.PackId, handlers.AddDatapackInput{
		DatapackID:  msg.DatapackId,
		GameVersion: msg.GameVersion,
		FileName:    msg.FileName,
		Indexer:     msg.Indexer,
	})
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.AddDatapackResponse{Success: true, FileName: fileName}), nil
}

// UploadDatapack installs a datapack from a completed upload session.
func (s *PackwizService) UploadDatapack(ctx context.Context, req *connect.Request[v1.PackwizServiceUploadDatapackRequest]) (*connect.Response[v1.PackwizServiceUploadDatapackResponse], error) {
	msg := req.Msg
	fileName, err := s.ops.UploadDatapack(ctx, msg.PackId, msg.UploadSessionId, msg.FileName)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.PackwizServiceUploadDatapackResponse{Success: true, FileName: fileName}), nil
}

// DeployPack deploys a pack to a server in live-sync or baked mode.
func (s *PackwizService) DeployPack(ctx context.Context, req *connect.Request[v1.DeployPackRequest]) (*connect.Response[v1.DeployPackResponse], error) {
	msg := req.Msg
	result, err := s.ops.Deploy(ctx, msg.PackId, msg.ServerId, msg.Mode)
	if err != nil {
		return nil, packwizConnectError(err)
	}
	return connect.NewResponse(&v1.DeployPackResponse{
		Success:    true,
		Mode:       result.Mode,
		Url:        result.URL,
		Installed:  int32(result.Installed),
		Datapacks:  int32(result.Datapacks),
		ClientOnly: int32(result.ClientOnly),
		Message:    result.Message,
	}), nil
}
