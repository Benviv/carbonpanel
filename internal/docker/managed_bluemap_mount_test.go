// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func TestSeededBlueMapWebMountRejectsMissingAndShadowedMounts(t *testing.T) {
	const canonical = "/server/modules/bluemap/web"
	correct := ModuleRuntimeMount{Type: "bind", Source: canonical, Target: "/app/web"}
	if !ManagedBlueMapWebMountMatches([]ModuleRuntimeMount{correct}, canonical) {
		t.Fatal("the canonical writable bind must be accepted")
	}
	for name, mounts := range map[string][]ModuleRuntimeMount{
		"absent":                   nil,
		"different source":         {{Type: "bind", Source: "/server/other/web", Target: "/app/web"}},
		"readonly":                 {{Type: "bind", Source: canonical, Target: "/app/web", ReadOnly: true}},
		"volume in place of bind":  {{Type: "volume", Source: canonical, Target: "/app/web"}},
		"duplicate":                {correct, correct},
		"child shadows assets":     {correct, {Type: "bind", Source: "/server/other", Target: "/app/web/assets"}},
		"ancestor shadows webroot": {correct, {Type: "bind", Source: "/server/other", Target: "/app"}},
	} {
		t.Run(name, func(t *testing.T) {
			if ManagedBlueMapWebMountMatches(mounts, canonical) {
				t.Fatal("unsafe effective mount was accepted")
			}
		})
	}
}
func TestCreateSeededBlueMapRefusesMismatchedExistingContainer(t *testing.T) {
	const seededImage = "ghcr.io/bluemap-minecraft/bluemap@sha256:bb49bfdef996c6fd9cf68c8c6a2b79189e6711fa90ae4d43cf22d81a6811301e"
	const containerID = "abc123-seeded-container"
	root := t.TempDir()
	expected := ManagedBlueMapWebSource(root)
	mounts, err := json.Marshal([]ModuleVolumeMount{{Source: expected, Target: "/app/web", CreateDir: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, image, source string
		expectedErr         error
		lookupByName        bool
	}{
		{"legacy image at the deterministic name", "ghcr.io/bluemap-minecraft/bluemap:v5.29", expected, ErrManagedBlueMapImage, true},
		{"foreign webroot", seededImage, filepath.Join(root, "other-webroot"), ErrManagedBlueMapWebMount, false},
		{"matching existing container", seededImage, expected, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					writes.Add(1)
					w.WriteHeader(http.StatusTeapot)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
				case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
					_, _ = w.Write([]byte("{\"Id\":\"sha256:fixture\"}"))
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					if tc.lookupByName {
						_, _ = w.Write([]byte("[]"))
					} else {
						_, _ = w.Write([]byte("[{\"Id\":\"" + containerID + "\",\"State\":\"running\"}]"))
					}
				case strings.HasSuffix(r.URL.Path, "/containers/carbon-panel-module-seeded-module/json"):
					_, _ = w.Write([]byte("{\"Id\":\"" + containerID + "\",\"State\":{\"Status\":\"running\"}}"))
				case strings.HasSuffix(r.URL.Path, "/containers/"+containerID+"/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": containerID, "Config": map[string]any{"Image": tc.image, "Labels": map[string]string{"carbon-panel.module.id": "seeded-module"}},
						"Mounts": []map[string]any{{"Type": "bind", "Source": tc.source, "Destination": "/app/web", "RW": true}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			cli, err := NewClient("tcp://"+strings.TrimPrefix(daemon.URL, "http://"), logger.New())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cli.Close() }()
			module := &models.Module{ID: "seeded-module", ServerID: "s", TemplateID: "builtin-bluemap",
				ManagedBlueMapWebapp: models.BlueMapWebappReady, VolumeOverrides: string(mounts)}
			id, err := cli.CreateModuleContainer(context.Background(), module, &models.ModuleTemplate{DockerImage: seededImage},
				&models.Server{ID: "s", DataPath: root}, nil, nil)
			if !errors.Is(err, tc.expectedErr) || (err == nil && id != containerID) || (err != nil && id != "") {
				t.Fatalf("returned id %q, err %v, want %v", id, err, tc.expectedErr)
			}
			if writes.Load() != 0 {
				t.Fatalf("read-only adoption made %d Docker writes", writes.Load())
			}
		})
	}
}
