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

// DeprecatedModBrowseHandler retires the three legacy mod browse/install REST
// routes in favour of the generated ModBrowseService procedures. It answers
// each route with 410 Gone, a Link header, and a JSON body naming the successor
// procedure; it never authenticates, reads the store, calls a provider, or
// writes a mod.
//
// Next is optional and is never invoked. It exists so a test (or an operator
// instrumentation wrapper) can prove the retired ModOnlineManager is not
// reached once the shim is mounted.
type DeprecatedModBrowseHandler struct {
	Next http.Handler
}

// NewDeprecatedModBrowseHandler returns the 410 shim for the retired REST
// adapter. The legacy /api/v1/servers/{id}/mods/* paths stay registered so old
// clients get an actionable response instead of a silent 404.
func NewDeprecatedModBrowseHandler(next http.Handler) *DeprecatedModBrowseHandler {
	return &DeprecatedModBrowseHandler{Next: next}
}

func (h *DeprecatedModBrowseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	successor, ok := modBrowseSuccessor(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if allow := modBrowseAllow(r.URL.Path); !methodAllowed(r.Method, allow) {
		w.Header().Set("Allow", allow)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Link", "<"+successor+">; rel=\"successor-version\"")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":     "gone",
		"message":   "REST route retired; use the ModBrowseService proto procedure",
		"successor": successor,
	})
}

// modBrowseSuccessor maps the retired REST shapes to their generated proto
// procedures:
//
//	GET  /api/v1/servers/{id}/mods/search            -> SearchMods
//	GET  /api/v1/servers/{id}/mods/{slug}/versions   -> GetModVersions
//	POST /api/v1/servers/{id}/mods/install           -> InstallMods
func modBrowseSuccessor(path string) (string, bool) {
	tail := strings.TrimPrefix(path, "/api/v1/servers/")
	parts := strings.Split(strings.Trim(tail, "/"), "/")
	if len(parts) < 3 || parts[1] != "mods" {
		return "", false
	}
	switch {
	case len(parts) == 3 && parts[2] == "search":
		return "/carbonpanel.v1.ModBrowseService/SearchMods", true
	case len(parts) == 4 && parts[2] != "" && parts[3] == "versions":
		return "/carbonpanel.v1.ModBrowseService/GetModVersions", true
	case len(parts) == 3 && parts[2] == "install":
		return "/carbonpanel.v1.ModBrowseService/InstallMods", true
	}
	return "", false
}

// modBrowseAllow is the Allow value for a retired shape: install was a POST,
// the two browse routes were GETs (HEAD included for parity with net/http).
func modBrowseAllow(path string) string {
	if strings.HasSuffix(strings.Trim(path, "/"), "/install") {
		return http.MethodPost
	}
	return "GET, HEAD"
}

func methodAllowed(method, allow string) bool {
	for _, candidate := range strings.Split(allow, ",") {
		if strings.TrimSpace(candidate) == method {
			return true
		}
	}
	return false
}
