// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
)

// handleAddDatapack resolves a datapack from a search index (e.g. Modrinth),
// downloads it, and installs it into the pack's datapacks override directory.
// The manager validates the archive (and repairs wrapper-folder packaging)
// before it lands, so a broken download can never enter the pack.
func (h *PackwizHandler) handleAddDatapack(w http.ResponseWriter, r *http.Request, packID string) {
	var req struct {
		DatapackID  string `json:"datapack_id"`
		GameVersion string `json:"game_version"`
		FileName    string `json:"file_name"`
		Indexer     string `json:"indexer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.DatapackID) == "" {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	name, err := h.ops.AddDatapack(r.Context(), packID, AddDatapackInput{
		DatapackID:  req.DatapackID,
		GameVersion: req.GameVersion,
		FileName:    req.FileName,
		Indexer:     req.Indexer,
	})
	if err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "file_name": name})
}

// handleUploadDatapack installs a datapack from a completed chunked upload
// session into the pack's datapacks override directory. The manager validates
// the archive (and repairs wrapper-folder packaging) before it lands.
func (h *PackwizHandler) handleUploadDatapack(w http.ResponseWriter, r *http.Request, packID string) {
	var req struct {
		UploadSessionID string `json:"upload_session_id"`
		FileName        string `json:"file_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.UploadSessionID) == "" {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	name, err := h.ops.UploadDatapack(r.Context(), packID, req.UploadSessionID, req.FileName)
	if err != nil {
		writePackwizError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "file_name": name})
}
