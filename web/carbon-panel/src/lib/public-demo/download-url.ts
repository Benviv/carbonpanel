// SPDX-License-Identifier: MPL-2.0
// Public-demo download transport. The real Panel streams an archive from
// `/api/v1/download/<sessionId>`; the demo has no backend, so it returns a
// bounded local Blob URL instead. Anything that is not a same-origin demo
// download route is a typed refusal rather than a silent network request.

import { Code, ConnectError } from '@connectrpc/connect';

const DOWNLOAD_PREFIX = '/api/v1/download/';
const SESSION_ID = /^[A-Za-z0-9_-]{1,64}$/;

/** Deterministic synthetic archive bytes for a demo download session. */
export function demoDownloadPayload(sessionId: string): string {
	return [
		'Carbon Panel public demo download',
		`session: ${sessionId}`,
		'This file is synthetic fixture data. No server archive was produced or fetched.',
		''
	].join('\n');
}

export function resolveStreamDownloadUrl(url: string): string {
	if (typeof window === 'undefined' || typeof URL.createObjectURL !== 'function') {
		throw new ConnectError('Downloads are unavailable in this environment.', Code.Unavailable);
	}
	const base = /^https?:\/\//i.test(window.location.href)
		? window.location.href
		: 'http://localhost/';
	let parsed: URL;
	try {
		parsed = new URL(url, base);
	} catch {
		throw new ConnectError('The demo download URL is not valid.', Code.InvalidArgument);
	}
	if (parsed.origin !== new URL(base).origin || !parsed.pathname.startsWith(DOWNLOAD_PREFIX)) {
		throw new ConnectError('Only synthetic demo downloads are available here.', Code.Unimplemented);
	}
	const sessionId = parsed.pathname.slice(DOWNLOAD_PREFIX.length).replace(/\/+$/, '');
	if (!SESSION_ID.test(sessionId)) {
		throw new ConnectError('The demo download session is not valid.', Code.InvalidArgument);
	}
	return URL.createObjectURL(
		new Blob([demoDownloadPayload(sessionId)], { type: 'text/plain; charset=utf-8' })
	);
}
