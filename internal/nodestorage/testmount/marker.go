// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package testmount prepares verified shared-storage roots in tests.
package testmount

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
)

// Mark installs the operator marker in an existing test export.
func Mark(t testing.TB, root string, nodeIDs ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, nodestorage.SharedStorageMarker), []byte(strings.Join(nodeIDs, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
