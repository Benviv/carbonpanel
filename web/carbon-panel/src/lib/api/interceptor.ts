// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

import { type Interceptor, ConnectError, Code } from '@connectrpc/connect';
import { toast } from 'svelte-sonner';
import { authStore } from '$lib/stores/auth';
import { loadingStore } from '$lib/stores/loading.svelte';
import { formatRpcError } from './rpc-error';

// Header to mark requests as silent / no loader
const SILENT_HEADER = 'X-Silent-Request';

export const silentCallOptions = { headers: new Headers({ [SILENT_HEADER]: 'true' }) };

/**
 * True when the RPC interceptor already showed a toast for this error.
 * Callers with their own failure UI should check this to avoid a duplicate.
 */
export function wasRpcErrorToasted(error: unknown): boolean {
	const seen = new Set<unknown>();
	let current = error;
	while (typeof current === 'object' && current !== null && !seen.has(current)) {
		seen.add(current);
		if ((current as { __rpcToasted?: boolean }).__rpcToasted === true) return true;
		current = (current as { cause?: unknown }).cause;
	}
	return false;
}

const recentErrorToasts = new Set<string>();
let loggingOut = false;

// Login auth interception. Exported for the interceptor contract test; the
// transport below is its only production caller.
export const authInterceptor: Interceptor = (next) => async (req) => {
	// Auth headers
	const sessionRevision = authStore.getSessionRevision();
	const authHeaders = authStore.getHeaders();
	Object.entries(authHeaders).forEach(([key, value]) => {
		req.header.set(key, value as string);
	});

	// Check for silence
	const isSilent = req.header.get(SILENT_HEADER) === 'true';

	// Operation ID for loading tracking
	const operationId = `rpc-${req.service.typeName}-${req.method.name}-${Date.now()}`;

	// Show loading indicator
	const showLoading = !isSilent && !req.method.name.toLowerCase().includes('status');
	if (showLoading) {
		loadingStore.start(operationId);
	}

	try {
		const res = await next(req);
		return res;
	} catch (error) {
		// A previous account's response must not log out or toast in a newer session.
		if (sessionRevision !== authStore.getSessionRevision()) throw error;
		const onLoginPage = typeof window !== 'undefined' && window.location.pathname === '/login';

		// Log out on expired/invalid session
		if (error instanceof ConnectError && error.code === Code.Unauthenticated) {
			if (!onLoginPage && !loggingOut) {
				loggingOut = true;
				authStore.logout().finally(() => {
					loggingOut = false;
				});
			}
			// Never toast auth errors — the auto-logout redirect handles them
			throw error;
		}

		const message = formatRpcError(error, 'The request failed. Please try again.');
		const displayError =
			error instanceof ConnectError
				? new ConnectError(message, error.code, error.metadata, [], error)
				: new Error(message, { cause: error });

		if (!isSilent && !onLoginPage) {
			// Deduplicate the underlying refusal, not its rendered copy. Several
			// distinct failures share one formatted message (Unimplemented always
			// renders the same sentence), so keying on `message` would suppress a
			// later, different refusal for three seconds and leave it tagged as
			// already shown. Include the operation, transport code and raw server
			// message so only a genuinely repeated refusal is deduplicated.
			const operation = `${req.service.typeName}/${req.method.name}`;
			const dedupeKey =
				error instanceof ConnectError
					? `${operation}:${error.code}:${error.rawMessage || message}`
					: `${operation}:${message}`;
			if (!recentErrorToasts.has(dedupeKey)) {
				recentErrorToasts.add(dedupeKey);
				toast.error(message);
				setTimeout(() => recentErrorToasts.delete(dedupeKey), 3000);
			}
			// Tag the error so a caller that also reports failures does not show
			// the same problem twice. A deduplicated repeat is still presented by
			// the toast already on screen, so it stays tagged; a later distinct
			// refusal has a different key, is toasted above, and is tagged there.
			(displayError as Error & { __rpcToasted?: boolean }).__rpcToasted = true;
		}
		throw displayError;
	} finally {
		if (showLoading) {
			loadingStore.stop(operationId);
		}
	}
};
