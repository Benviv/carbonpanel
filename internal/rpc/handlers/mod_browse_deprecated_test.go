// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// modBrowseShimCallCounter stands in for the retired ModOnlineManager. The 410
// shim must never reach it, so any call fails the test.
type modBrowseShimCallCounter struct{ calls int }

func (c *modBrowseShimCallCounter) ServeHTTP(http.ResponseWriter, *http.Request) {
	c.calls++
}

func TestDeprecatedModBrowseHandlerReturnsGoneWithSuccessor(t *testing.T) {
	tests := []struct {
		name      string
		method    string
		path      string
		successor string
	}{
		{
			name:      "search",
			method:    http.MethodGet,
			path:      "/api/v1/servers/srv-1/mods/search?query=sodium",
			successor: "/carbonpanel.v1.ModBrowseService/SearchMods",
		},
		{
			name:      "versions",
			method:    http.MethodGet,
			path:      "/api/v1/servers/srv-1/mods/sodium/versions?platform=modrinth",
			successor: "/carbonpanel.v1.ModBrowseService/GetModVersions",
		},
		{
			name:      "install",
			method:    http.MethodPost,
			path:      "/api/v1/servers/srv-1/mods/install",
			successor: "/carbonpanel.v1.ModBrowseService/InstallMods",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			retired := &modBrowseShimCallCounter{}
			handler := NewDeprecatedModBrowseHandler(retired)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"items":[]}`)))

			if rec.Code != http.StatusGone {
				t.Fatalf("status = %d, want %d; body %q", rec.Code, http.StatusGone, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			wantLink := "<" + tc.successor + ">; rel=\"successor-version\""
			if got := rec.Header().Get("Link"); got != wantLink {
				t.Errorf("Link = %q, want %q", got, wantLink)
			}
			var body struct {
				Error     string `json:"error"`
				Message   string `json:"message"`
				Successor string `json:"successor"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %v; body %q", err, rec.Body.String())
			}
			if body.Successor != tc.successor {
				t.Errorf("successor = %q, want %q", body.Successor, tc.successor)
			}
			if !strings.Contains(rec.Body.String(), tc.successor) {
				t.Errorf("body does not name successor %q: %q", tc.successor, rec.Body.String())
			}
			if body.Error != "gone" || body.Message == "" {
				t.Errorf("unexpected body: %+v", body)
			}
			if retired.calls != 0 {
				t.Errorf("retired ModOnlineManager was called %d times, want 0", retired.calls)
			}
		})
	}
}

func TestDeprecatedModBrowseHandlerLeavesOtherServerPathsNotFound(t *testing.T) {
	retired := &modBrowseShimCallCounter{}
	handler := NewDeprecatedModBrowseHandler(retired)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/servers/srv-1/console", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if retired.calls != 0 {
		t.Errorf("retired ModOnlineManager was called %d times, want 0", retired.calls)
	}
}
