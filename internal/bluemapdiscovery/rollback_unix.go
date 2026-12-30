// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build !windows

package bluemapdiscovery

import "os"

func renameManagedRegularFile(root *os.Root, live, quarantine string) error {
	// The quarantine path is an existing regular file. A directory cannot
	// replace it, including if a writer swaps the live path during rollback.
	return root.Rename(live, quarantine)
}
