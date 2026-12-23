// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

import { writable, derived, get } from 'svelte/store';
import { goto } from '$app/navigation';
import { resolve } from '$app/paths';
import { browser } from '$app/env';
import { create } from '@bufbuild/protobuf';
import { rpcClient } from '$lib/api/rpc-client';
import type { User, Permission } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	LoginRequestSchema,
	RegisterRequestSchema,
	ChangePasswordRequestSchema,
	UseRecoveryKeyRequestSchema,
	VerifySecondFactorRequestSchema
} from '$lib/proto/carbonpanel/v1/auth_pb';
import * as _ from 'lodash-es';

interface AuthState {
	user: User | null;
	token: string | null;
	permissions: Permission[];
	isAuthenticated: boolean;
	isLoading: boolean;
	localAuthEnabled: boolean;
	oidcEnabled: boolean;
	canLinkOidc: boolean;
	firstUserSetup: boolean;
	allowRegistration: boolean;
	anonymousAccessEnabled: boolean;
}

/** Check if a permission list grants access for the given resource/action/objectId. */
function checkPermission(
	permissions: Permission[],
	resource: string,
	action: string,
	objectId?: string
): boolean {
	return permissions.some(
		(p) =>
			(p.resource === '*' || p.resource === resource) &&
			(p.action === '*' || p.action === action) &&
			(p.objectId === '*' || !objectId || p.objectId === objectId)
	);
}

function syncSessionCookie(token: string | null) {
	// Same-origin browser resources, including maps and WebSockets, cannot set
	// Bearer headers. Synchronize before exposing the authenticated session.
	const secure = window.location.protocol === 'https:' ? '; Secure' : '';
	const expiry = token ? '' : '; Max-Age=0';
	document.cookie = `cp_session=${encodeURIComponent(token ?? '')}; Path=/; SameSite=Strict${secure}${expiry}`;
}

function persistBrowserSession(token: string | null) {
	if (!browser) return;
	if (token) localStorage.setItem('auth_token', token);
	else localStorage.removeItem('auth_token');
	syncSessionCookie(token);
}

function createAuthStore() {
	let sessionRevision = 0;
	const { subscribe, set, update } = writable<AuthState>({
		user: null,
		token: null,
		permissions: [],
		isAuthenticated: false,
		isLoading: true,
		localAuthEnabled: true,
		oidcEnabled: false,
		canLinkOidc: false,
		firstUserSetup: false,
		allowRegistration: false,
		anonymousAccessEnabled: false
	});

	// Load token from localStorage on init
	if (browser) {
		const token = localStorage.getItem('auth_token');
		if (token) {
			syncSessionCookie(token);
			update((state) => ({ ...state, token }));
		}
	}

	return {
		subscribe,
		getSessionRevision: () => sessionRevision,

		async checkAuthStatus() {
			const generation = sessionRevision;
			try {
				const response = await rpcClient.auth.getAuthStatus({});
				const authEnabled = response.localAuthEnabled || response.oidcEnabled;
				const result = {
					enabled: authEnabled,
					firstUserSetup: response.firstUserSetup,
					allowRegistration: response.allowRegistration
				};
				if (generation !== sessionRevision) return result;
				update((state) => ({
					...state,
					localAuthEnabled: response.localAuthEnabled,
					oidcEnabled: response.oidcEnabled,
					firstUserSetup: response.firstUserSetup,
					allowRegistration: response.allowRegistration,
					anonymousAccessEnabled: response.anonymousAccessEnabled
				}));
				const currentToken = get({ subscribe }).token;
				if (!authEnabled || (!currentToken && response.anonymousAccessEnabled)) {
					try {
						const current = await rpcClient.auth.getCurrentUser({});
						if (generation === sessionRevision)
							update((state) => ({
								...state,
								...(!authEnabled ? { user: current.user || null } : {}),
								permissions: current.permissions ?? [],
								isLoading: false
							}));
					} catch {
						if (generation === sessionRevision) update((state) => ({ ...state, isLoading: false }));
					}
				} else if (currentToken) {
					await this.validateSession();
				} else if (generation === sessionRevision) {
					update((state) => ({ ...state, isLoading: false }));
				}
				return result;
			} catch (error) {
				if (generation === sessionRevision) {
					console.error('Failed to check auth status:', error);
					update((state) => ({ ...state, isLoading: false }));
				}
				return { enabled: false, firstUserSetup: false, allowRegistration: false };
			}
		},

		/**
		 * Sign in with a password. When the account has two-factor
		 * authentication the response carries `secondFactorRequired` and a
		 * challenge instead of a session: nothing is stored and the caller
		 * completes sign-in with `verifySecondFactor`.
		 */
		async login(username: string, password: string) {
			const generation = ++sessionRevision;
			try {
				const request = create(LoginRequestSchema, { username, password });
				const response = await rpcClient.auth.login(request);
				if (generation !== sessionRevision) return response;

				if (response.secondFactorRequired) {
					update((state) => ({ ...state, isLoading: false }));
					return response;
				}

				await this.adoptSession(response.token, response.user ?? null, generation);
				return response;
			} catch (error) {
				if (generation === sessionRevision) update((state) => ({ ...state, isLoading: false }));
				throw error;
			}
		},

		/**
		 * Complete a two-factor sign-in with an authenticator code or a
		 * recovery code. Exactly one of `totpCode` and `recoveryCode` is sent.
		 */
		async verifySecondFactor(
			challenge: string,
			factor: { totpCode: string } | { recoveryCode: string }
		) {
			const generation = ++sessionRevision;
			try {
				const request = create(VerifySecondFactorRequestSchema, { challenge, ...factor });
				const response = await rpcClient.auth.verifySecondFactor(request);
				if (generation !== sessionRevision) return response;
				await this.adoptSession(response.token, response.user ?? null, generation);
				return response;
			} catch (error) {
				if (generation === sessionRevision) update((state) => ({ ...state, isLoading: false }));
				throw error;
			}
		},

		/** Store a newly issued session and load its permissions. */
		async adoptSession(token: string, user: User | null, generation: number) {
			if (generation !== sessionRevision) return;
			persistBrowserSession(token || null);

			update((state) => ({
				...state,
				user,
				token,
				isAuthenticated: true,
				canLinkOidc: false,
				// A successful login (including the login after first-user
				// registration) means setup is complete. Keep the stale flag
				// from resetting inventory on the next in-app navigation.
				firstUserSetup: false,
				isLoading: false
			}));

			// Fetch permissions after login
			await this.validateSession();
		},

		async logout() {
			const generation = ++sessionRevision;
			const currentState: AuthState = get({ subscribe });

			try {
				if (currentState.token) {
					await rpcClient.auth.logout({});
				}
			} catch (error) {
				console.error('Logout error:', error);
			}

			if (generation !== sessionRevision) return;
			persistBrowserSession(null);

			// Reset state
			set({
				user: null,
				token: null,
				permissions: [],
				isAuthenticated: false,
				isLoading: false,
				localAuthEnabled: currentState.localAuthEnabled,
				oidcEnabled: currentState.oidcEnabled,
				canLinkOidc: false,
				firstUserSetup: currentState.firstUserSetup,
				allowRegistration: currentState.allowRegistration,
				anonymousAccessEnabled: currentState.anonymousAccessEnabled
			});

			// Redirect to login
			goto(resolve('/login'));
		},

		async register(
			username: string,
			email: string,
			password: string,
			inviteCode?: string,
			invitePin?: string
		) {
			const generation = sessionRevision;
			const request = create(RegisterRequestSchema, {
				username,
				email,
				password,
				inviteCode: inviteCode || undefined,
				invitePin: invitePin || undefined
			});
			await rpcClient.auth.register(request);
			if (generation !== sessionRevision) return;

			// After successful registration, log them in
			return await this.login(username, password);
		},

		setToken(token: string) {
			sessionRevision++;
			persistBrowserSession(token);
			update((state) => ({ ...state, token, canLinkOidc: false }));
		},

		/**
		 * Replace the whole store with a captured snapshot. Callers use this to
		 * undo a provisional auth check without signing the session out.
		 */
		restoreState(state: AuthState) {
			set(state);
		},

		async changePassword(oldPassword: string, newPassword: string) {
			try {
				const request = create(ChangePasswordRequestSchema, {
					oldPassword,
					newPassword
				});
				const response = await rpcClient.auth.changePassword(request);
				return response;
			} catch (error) {
				throw new Error(_.get(error, 'message') || 'Failed to change password', { cause: error });
			}
		},

		async useRecoveryKey(key: string) {
			const generation = ++sessionRevision;
			const request = create(UseRecoveryKeyRequestSchema, { recoveryKey: key });
			const response = await rpcClient.auth.useRecoveryKey(request);
			if (generation !== sessionRevision) return response;
			persistBrowserSession(null);
			set({
				user: null,
				token: null,
				permissions: [],
				isAuthenticated: false,
				isLoading: false,
				localAuthEnabled: true,
				oidcEnabled: false,
				canLinkOidc: false,
				firstUserSetup: true,
				allowRegistration: false,
				anonymousAccessEnabled: false
			});
			return response;
		},

		async validateSession() {
			const generation = sessionRevision;
			let currentToken: string | null = null;
			update((state) => {
				currentToken = state.token;
				return state;
			});

			if (!currentToken) {
				update((state) => ({ ...state, isLoading: false, canLinkOidc: false }));
				return false;
			}

			try {
				const response = await rpcClient.auth.getCurrentUser({});
				if (generation !== sessionRevision) return false;

				if (response.user) {
					update((state) => ({
						...state,
						user: response.user || null,
						permissions: response.permissions || [],
						isAuthenticated: true,
						canLinkOidc: response.canLinkOidc,
						// A validated session is past first-user setup even if a
						// stale status response said otherwise.
						firstUserSetup: false,
						isLoading: false
					}));
					return true;
				} else {
					// Invalid token, clear it
					sessionRevision++;
					persistBrowserSession(null);
					update((state) => ({
						...state,
						user: null,
						token: null,
						permissions: [],
						isAuthenticated: false,
						canLinkOidc: false,
						isLoading: false
					}));
					return false;
				}
			} catch {
				if (generation !== sessionRevision) return false;
				update((state) => ({ ...state, isLoading: false, canLinkOidc: false }));
				return false;
			}
		},

		getHeaders() {
			const state = get({ subscribe });
			const token = state.token || (browser ? localStorage.getItem('auth_token') : null);
			const headers: Record<string, string> = {};
			if (token) {
				headers['Authorization'] = `Bearer ${token}`;
			}
			return headers;
		},

		getToken(): string | null {
			const state = get({ subscribe });
			return state.token || (browser ? localStorage.getItem('auth_token') : null);
		},

		refreshBrowserSessionCookie() {
			const token = get({ subscribe }).token;
			if (browser && token) syncSessionCookie(token);
		},

		hasRole(role: string): boolean {
			const state = get({ subscribe });
			return state.user?.roles?.includes(role) ?? false;
		},

		hasPermission(resource: string, action: string, objectId?: string): boolean {
			const state = get({ subscribe });
			return checkPermission(state.permissions, resource, action, objectId);
		}
	};
}

export const authStore = createAuthStore();

// Derived stores for convenience
export const isAuthenticated = derived(authStore, ($auth) => $auth.isAuthenticated);
export const currentUser = derived(authStore, ($auth) => $auth.user);
export const userPermissions = derived(authStore, ($auth) => $auth.permissions);
export const authEnabled = derived(
	authStore,
	($auth) => $auth.localAuthEnabled || $auth.oidcEnabled
);

// Permission-based derived stores
export const canReadUsers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'users', 'read')
);
export const canCreateUsers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'users', 'create')
);
export const canUpdateUsers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'users', 'update')
);
export const canDeleteUsers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'users', 'delete')
);
export const canReadRoles = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'roles', 'read')
);
export const canCreateRoles = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'roles', 'create')
);
export const canUpdateRoles = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'roles', 'update')
);
export const canDeleteRoles = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'roles', 'delete')
);
export const canReadSettings = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'settings', 'read')
);
export const canUpdateSettings = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'settings', 'update')
);
export const canReadServers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'servers', 'read')
);
export const canCreateServers = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'servers', 'create')
);
export const canReadModpacks = derived(authStore, ($auth) =>
	checkPermission($auth.permissions, 'modpacks', 'read')
);

// Check if user has any settings-adjacent permission (for sidebar visibility)
export const canAccessSettings = derived(
	authStore,
	($auth) =>
		checkPermission($auth.permissions, 'settings', 'read') ||
		checkPermission($auth.permissions, 'users', 'read') ||
		checkPermission($auth.permissions, 'roles', 'read')
);

export { checkPermission };
