// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package minecraft

import (
	"testing"

	models "github.com/athNdev/carbon-panel/internal/db"
)

// TestSupportedModpackSelectionMatrix locks the loader/version selection half
// of docs/testing/modpack-compatibility-sweep.md:27-37. The sweep itself stays
// manual; this test is hermetic and starts no server, Docker container or
// network request.
func TestSupportedModpackSelectionMatrix(t *testing.T) {
	selections := []struct {
		pack    string
		loaders []models.ModLoader
		version string // pinned by the sweep row; empty when the table names no version
	}{
		{"Kreatopolis-server", []models.ModLoader{models.ModLoaderNeoForge}, "1.20.1"},
		{"Haste", []models.ModLoader{models.ModLoaderFabric}, ""},
		{"Cobblemon Official Modpack [NeoForge]", []models.ModLoader{models.ModLoaderNeoForge}, ""},
		{"Performium", []models.ModLoader{models.ModLoaderFabric}, ""},
		{"Homestead", []models.ModLoader{models.ModLoaderFabric, models.ModLoaderForge}, ""},
		{"The Dwellers", []models.ModLoader{models.ModLoaderForge, models.ModLoaderNeoForge}, ""},
		{"ArdaCraft", []models.ModLoader{models.ModLoaderFabric}, "1.20.1"},
		{"Fabulously Optimized", []models.ModLoader{models.ModLoaderFabric}, ""},
		{"Distant Horizons & Iris Shaders", []models.ModLoader{models.ModLoaderFabric}, ""},
	}

	available := make(map[string]bool, len(selections))
	for _, info := range GetAllModLoaders() {
		available[info.Name] = true
	}

	for _, tc := range selections {
		t.Run(tc.pack, func(t *testing.T) {
			for _, want := range tc.loaders {
				if !available[string(want)] {
					t.Fatalf("GetAllModLoaders does not offer %q", want)
				}
				got, ok := MatchModLoader(string(want))
				if !ok || got != want {
					t.Fatalf("MatchModLoader(%q) = %q, %v; want %q, true", want, got, ok, want)
				}
			}

			if tc.version == "" {
				return
			}
			if got := compareVersions(tc.version, "1.20.1"); got != 0 {
				t.Errorf("compareVersions(%q, %q) = %d, want 0", tc.version, "1.20.1", got)
			}
			if ok, known := MinecraftConstraintMatch("1.20.x", tc.version); !ok || !known {
				t.Errorf("MinecraftConstraintMatch(1.20.x, %q) = %v, %v; want true, true", tc.version, ok, known)
			}
			if ok, known := MinecraftConstraintMatch(">=1.20.1 <1.21", tc.version); !ok || !known {
				t.Errorf("MinecraftConstraintMatch(>=1.20.1 <1.21, %q) = %v, %v; want true, true", tc.version, ok, known)
			}
		})
	}

	t.Run("version ordering", func(t *testing.T) {
		if got := FindMostRecentMinecraftVersion([]string{"1.20.1", "1.20.4", "1.21", "1.21.1"}); got != "1.21.1" {
			t.Errorf("FindMostRecentMinecraftVersion = %q, want %q", got, "1.21.1")
		}
		if got := compareVersions("1.21.1", "1.20.1"); got <= 0 {
			t.Errorf("compareVersions(1.21.1, 1.20.1) = %d, want > 0", got)
		}
		if got := compareVersions("1.20.1", "1.20.1"); got != 0 {
			t.Errorf("compareVersions(1.20.1, 1.20.1) = %d, want 0", got)
		}
		if got := compareVersions("1.21.1-pre1", "1.21.1"); got >= 0 {
			t.Errorf("compareVersions(1.21.1-pre1, 1.21.1) = %d, want < 0", got)
		}
		if ok, known := MinecraftConstraintMatch(">=1.20.1 <1.21", "1.21.1"); ok || !known {
			t.Errorf("MinecraftConstraintMatch(>=1.20.1 <1.21, 1.21.1) = %v, %v; want false, true", ok, known)
		}
	})
}
