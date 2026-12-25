// SPDX-License-Identifier: MPL-2.0
// Browser credential persistence for the auth store. The public-demo build
// selects `PERSIST_BROWSER_SESSION = false`, so every caller becomes a no-op
// without a runtime demo flag in the ordinary bundle.
import { browser } from '$app/env';
import { PERSIST_BROWSER_SESSION } from '$lib/api/session-persistence';

export function readBrowserSessionToken(): string | null {
	return browser && PERSIST_BROWSER_SESSION ? localStorage.getItem('auth_token') : null;
}

export function syncSessionCookie(
	token: string | null,
	enabled: boolean = PERSIST_BROWSER_SESSION
): void {
	if (!enabled) return;
	// Same-origin browser resources, including maps and WebSockets, cannot set
	// Bearer headers. Synchronize before exposing the authenticated session.
	const secure = window.location.protocol === 'https:' ? '; Secure' : '';
	const expiry = token ? '' : '; Max-Age=0';
	document.cookie = `cp_session=${encodeURIComponent(token ?? '')}; Path=/; SameSite=Strict${secure}${expiry}`;
}

export function persistBrowserSession(
	token: string | null,
	options: { enabled?: boolean; isBrowser?: boolean } = {}
): void {
	const enabled = options.enabled ?? PERSIST_BROWSER_SESSION;
	const isBrowser = options.isBrowser ?? browser;
	if (!isBrowser || !enabled) return;
	if (token) localStorage.setItem('auth_token', token);
	else localStorage.removeItem('auth_token');
	syncSessionCookie(token, enabled);
}
