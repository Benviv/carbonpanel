// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// The ordinary Panel build has no synthetic session bootstrap. The public demo
// build aliases this module to its local session adapter.
export const PANEL_SESSION_KIND = 'production';

/** True only in the isolated synthetic public-demo build. */
export function isPublicDemoSession(): boolean {
	return false;
}

/** Resolve immediately: the ordinary build talks to the real controller. */
export async function preparePanelSession(): Promise<void> {
	// Intentionally empty. Keeping the seam real means the layout does not need
	// a production/demo branch.
}
