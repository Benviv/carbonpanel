// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import "testing"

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
