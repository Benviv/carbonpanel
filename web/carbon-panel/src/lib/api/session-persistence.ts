// SPDX-License-Identifier: MPL-2.0
// Compile-time selector for browser credential persistence. The ordinary Panel
// build keeps the real localStorage/cookie session; the public-demo build
// aliases this module to a module whose constant is false, so the synthetic
// placeholder token can never be written to cp_session or auth_token.
export const PERSIST_BROWSER_SESSION = true;
