// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/packwiz"
)

// handleSearchContent searches Modrinth for one content kind. The pack supplies
// the default game version so the Studio does not have to repeat it.
func (h *PackwizHandler) handleSearchContent(w http.ResponseWriter, r *http.Request, packID string) {
	resp, err := h.ops.SearchContent(r.Context(), packID, ContentSearchQuery{
		Kind:        r.URL.Query().Get("kind"),
		Query:       r.URL.Query().Get("query"),
		GameVersion: r.URL.Query().Get("game_version"),
		Loader:      r.URL.Query().Get("loader"),
		Offset:      parseNonNegativeInt(r.URL.Query().Get("offset"), 0),
		Limit:       parseNonNegativeInt(r.URL.Query().Get("limit"), 20),
	})
	if err != nil {
		writePackwizError(w, err)
		return
	}
	results := make([]map[string]any, 0, len(resp.Results))
	for _, hit := range resp.Results {
		results = append(results, map[string]any{
			"id":            hit.ID,
			"slug":          hit.Slug,
			"title":         hit.Title,
			"description":   hit.Description,
			"icon_url":      hit.IconURL,
			"author":        hit.Author,
			"downloads":     hit.Downloads,
			"project_type":  hit.ProjectType,
			"game_versions": hit.GameVersions,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kind":         resp.Kind,
		"game_version": resp.GameVersion,
		"total_hits":   resp.TotalHits,
		"results":      results,
	})
}

// handleListContentVersions returns installable files for one Modrinth project,
// newest first, filtered by the pack's game version and the requested loader.
func (h *PackwizHandler) handleListContentVersions(w http.ResponseWriter, r *http.Request, packID string) {
	versions, err := h.ops.ListContentVersions(
		r.Context(),
		packID,
		r.URL.Query().Get("project_id"),
		r.URL.Query().Get("kind"),
		r.URL.Query().Get("game_version"),
		r.URL.Query().Get("loader"),
	)
	if err != nil {
		writePackwizError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(versions))
	for _, version := range versions {
		out = append(out, map[string]any{
			"id":             version.ID,
			"name":           version.Name,
			"version_number": version.VersionNumber,
			"version_type":   version.VersionType,
			"game_versions":  version.GameVersions,
			"loaders":        version.Loaders,
			"file_name":      version.FileName,
			"download_url":   version.DownloadURL,
			"file_size":      version.FileSize,
			"hash_format":    version.HashFormat,
			"hash":           version.Hash,
			"sha512":         version.SHA512,
			"changelog":      version.Changelog,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": out})
}

// handleAddContent adds a tracked Modrinth project, resolving the newest
// compatible file when the caller does not name a version.
func (h *PackwizHandler) handleAddContent(w http.ResponseWriter, r *http.Request, packID string) {
	var item packwiz.ModItem
	if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	slug, err := h.ops.AddContent(r.Context(), packID, item)
	if err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "slug": slug})
}

func (h *PackwizHandler) handleAddContentURL(w http.ResponseWriter, r *http.Request, packID string) {
	var req packwiz.DirectURLContentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	item, err := h.ops.AddContentFromURL(r.Context(), packID, req)
	if err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func (h *PackwizHandler) handleUploadContent(w http.ResponseWriter, r *http.Request, packID string) {
	var req struct {
		Kind              string `json:"kind"`
		UploadSessionID   string `json:"upload_session_id"`
		FileName          string `json:"file_name"`
		Name              string `json:"name"`
		Side              string `json:"side"`
		Pinned            bool   `json:"pinned"`
		Optional          bool   `json:"optional"`
		Default           bool   `json:"default"`
		OptionDescription string `json:"option_description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.UploadSessionID) == "" {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	item, err := h.ops.UploadContent(WithPackwizRequestOriginFromHTTP(r).Context(), packID, UploadContentInput{
		Kind:              req.Kind,
		UploadSessionID:   req.UploadSessionID,
		FileName:          req.FileName,
		Name:              req.Name,
		Side:              req.Side,
		Pinned:            req.Pinned,
		Optional:          req.Optional,
		Default:           req.Default,
		OptionDescription: req.OptionDescription,
	})
	if err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func (h *PackwizHandler) handleUpdateContent(w http.ResponseWriter, r *http.Request, packID, kind, slug string) {
	var patch packwiz.ContentPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.ops.UpdateContent(r.Context(), packID, kind, slug, patch); err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *PackwizHandler) handleDeleteContent(w http.ResponseWriter, r *http.Request, packID, kind, slug string) {
	if err := h.ops.DeleteContent(r.Context(), packID, kind, slug); err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *PackwizHandler) handleSetDatapackFolder(w http.ResponseWriter, r *http.Request, packID string) {
	var req struct {
		Folder string `json:"folder"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.ops.SetDatapackFolder(r.Context(), packID, req.Folder); err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "folder": req.Folder})
}

func modrinthProjectType(kind string) string {
	switch kind {
	case packwiz.ContentKindResourcePack:
		return "resourcepack"
	case packwiz.ContentKindShaderPack:
		return "shader"
	case packwiz.ContentKindDatapack:
		return "datapack"
	default:
		return "mod"
	}
}

func versionHasString(list []string, want string) bool {
	for _, value := range list {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}

// contentVersionFile picks the primary artifact of the expected type. Modrinth
// projects sometimes publish a mod jar and a datapack zip as sibling files.
func contentVersionFile(kind string, files []modrinth.File) *modrinth.File {
	wantExt := ".jar"
	if kind != packwiz.ContentKindMod {
		wantExt = ".zip"
	}
	var fallback *modrinth.File
	for i := range files {
		file := &files[i]
		if !strings.EqualFold(filepath.Ext(file.Filename), wantExt) {
			continue
		}
		if file.Primary {
			return file
		}
		if fallback == nil {
			fallback = file
		}
	}
	return fallback
}

func contentServeURL(r *http.Request, packID, folder, fileName string, trustProxy bool) string {
	return contentServeURLFromOrigin(PackwizRequestOrigin{
		Host:           r.Host,
		TLS:            r.TLS != nil,
		ForwardedProto: r.Header.Get("X-Forwarded-Proto"),
	}, packID, folder, fileName, trustProxy)
}

func parseNonNegativeInt(raw string, fallback int) int {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return fallback
	}
	return value
}
