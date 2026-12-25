// SPDX-License-Identifier: MPL-2.0
// The public demo authenticates with an in-memory placeholder. Browser
// persistence is disabled at build time so no login/renewal path can write a
// cp_session cookie or auth_token localStorage entry.

export const PERSIST_BROWSER_SESSION = false;
