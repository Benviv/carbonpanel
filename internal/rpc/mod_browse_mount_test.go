// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rpc

import (
	"os"
	"strings"
	"testing"
)

// TestDeprecatedModBrowseShimIsMounted pins the production registration. The
// handler tests build the shim directly, so deleting the mount in server.go
// would keep them green while requests fell through to the frontend catch-all
// (which answers 200 HTML). This test reads the registration as text because
// building a full Server for a mux assertion needs the whole dependency graph.
func TestDeprecatedModBrowseShimIsMounted(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	want := `mux.Handle("/api/v1/servers/", handlers.NewDeprecatedModBrowseHandler(s.modBrowseManager))`
	if !strings.Contains(string(source), want) {
		t.Fatalf("server.go no longer mounts the 410 shim:\n%s", want)
	}
}

// TestModBrowseServiceIsGivenTheServerLogger pins the registration of the
// service that replaced those routes, as text for the same reason. Without the
// logger the service still answers a failed server read, and its cause is
// written nowhere.
func TestModBrowseServiceIsGivenTheServerLogger(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	want := `services.NewModBrowseService(s.store, s.modBrowseManager, s.log)`
	if !strings.Contains(string(source), want) {
		t.Fatalf("server.go no longer gives the mod browse service its logger:\n%s", want)
	}
}
