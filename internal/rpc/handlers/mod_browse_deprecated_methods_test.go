// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDeprecatedModBrowseHandlerRejectsWrongMethods pins the method contract
// declared in the registration inventory: install was POST, the two browse
// routes were GET. A retired path reached with the wrong method answers 405
// with an Allow header instead of claiming the route is gone.
func TestDeprecatedModBrowseHandlerRejectsWrongMethods(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		allow  string
	}{
		{"delete install", http.MethodDelete, "/api/v1/servers/srv-1/mods/install", http.MethodPost},
		{"put search", http.MethodPut, "/api/v1/servers/srv-1/mods/search", "GET, HEAD"},
		{"post versions", http.MethodPost, "/api/v1/servers/srv-1/mods/sodium/versions", "GET, HEAD"},
		{"options search", http.MethodOptions, "/api/v1/servers/srv-1/mods/search", "GET, HEAD"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			retired := &modBrowseShimCallCounter{}
			handler := NewDeprecatedModBrowseHandler(retired)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want %d; body %q", rec.Code, http.StatusMethodNotAllowed, rec.Body.String())
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("Allow = %q, want %q", got, tc.allow)
			}
			if retired.calls != 0 {
				t.Errorf("retired ModOnlineManager was called %d times, want 0", retired.calls)
			}
		})
	}
}

// TestDeprecatedModBrowseHandlerAcceptsHead keeps HEAD on the browse routes,
// matching net/http's GET handler semantics.
func TestDeprecatedModBrowseHandlerAcceptsHead(t *testing.T) {
	handler := NewDeprecatedModBrowseHandler(nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/v1/servers/srv-1/mods/search", nil))
	if rec.Code != http.StatusGone {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusGone)
	}
	wantLink := "</carbonpanel.v1.ModBrowseService/SearchMods>; rel=\"successor-version\""
	if got := rec.Header().Get("Link"); got != wantLink {
		t.Errorf("Link = %q, want %q", got, wantLink)
	}
}
