// SPDX-License-Identifier: MPL-2.0
// Bounded read-only identity fixtures for the public demo. Users and roles are
// synthetic, contain no credential material, and are re-seeded by reset. Any
// account, invitation, enrollment, role or permission mutation stays outside
// this adapter so the generated service fails closed instead of pretending to
// change a real identity store.

import { create } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import {
	type Permission,
	PermissionSchema,
	type Role,
	RoleSchema,
	type User,
	UserSchema
} from '$lib/proto/carbonpanel/v1/common_pb';
import {
	type GetPermissionMatrixRequest,
	GetPermissionMatrixResponseSchema,
	type GetRoleRequest,
	GetRoleResponseSchema,
	type GetUserRolesRequest,
	GetUserRolesResponseSchema,
	type ListRolesRequest,
	ListRolesResponseSchema,
	type ResourceActions,
	ResourceActionsSchema,
	type ScopeableObject,
	ScopeableObjectSchema
} from '$lib/proto/carbonpanel/v1/role_pb';
import {
	type GetUserRequest,
	GetUserResponseSchema,
	type ListUsersRequest,
	ListUsersResponseSchema,
	type ListUsersResponse
} from '$lib/proto/carbonpanel/v1/user_pb';
import { Code, ConnectError } from '@connectrpc/connect';
import { DEMO_SERVER_MODDED_ID, DEMO_SERVER_PAPER_ID, DEMO_SERVER_VANILLA_ID } from '../ids';

const SEED_TIME_MS = Date.UTC(2026, 11, 1, 9, 0, 0);

const SEED_SERVER_NAMES: Record<string, string> = {
	[DEMO_SERVER_VANILLA_ID]: 'Demo Vanilla',
	[DEMO_SERVER_PAPER_ID]: 'Demo Paper',
	[DEMO_SERVER_MODDED_ID]: 'Demo Modded'
};

export interface DemoIdentityState {
	users: User[];
	roles: Role[];
	resourceActions: ResourceActions[];
	rolePermissions: Record<string, Permission[]>;
	availableObjects: ScopeableObject[];
}

function permission(resource: string, action: string, objectId = '*'): Permission {
	return create(PermissionSchema, { resource, action, objectId });
}

function user(id: string, username: string, email: string, roles: string[], isActive = true): User {
	const created = timestampFromMs(SEED_TIME_MS - 30 * 24 * 60 * 60 * 1000);
	return create(UserSchema, {
		id,
		username,
		email,
		authProvider: 'demo',
		isActive,
		roles,
		localRoles: roles,
		oidcRoles: [],
		createdAt: created,
		updatedAt: created
	});
}

function role(
	id: string,
	name: string,
	description: string,
	permissions: Permission[],
	isDefault = false
): Role {
	const created = timestampFromMs(SEED_TIME_MS - 30 * 24 * 60 * 60 * 1000);
	return create(RoleSchema, {
		id,
		name,
		description,
		isSystem: true,
		isDefault,
		permissions,
		createdAt: created,
		updatedAt: created
	});
}

function clonePermission(value: Permission): Permission {
	return create(PermissionSchema, {
		resource: value.resource,
		action: value.action,
		objectId: value.objectId
	});
}

function cloneUser(value: User): User {
	return create(UserSchema, {
		id: value.id,
		username: value.username,
		email: value.email,
		authProvider: value.authProvider,
		isActive: value.isActive,
		roles: [...value.roles],
		localRoles: [...value.localRoles],
		oidcRoles: [...value.oidcRoles],
		createdAt: value.createdAt,
		updatedAt: value.updatedAt,
		lastLogin: value.lastLogin
	});
}

function cloneRole(value: Role): Role {
	return create(RoleSchema, {
		id: value.id,
		name: value.name,
		description: value.description,
		isSystem: value.isSystem,
		isDefault: value.isDefault,
		permissions: value.permissions.map(clonePermission),
		createdAt: value.createdAt,
		updatedAt: value.updatedAt
	});
}

function cloneResourceActions(value: ResourceActions): ResourceActions {
	return create(ResourceActionsSchema, {
		resource: value.resource,
		actions: [...value.actions]
	});
}

function cloneScopeableObject(value: ScopeableObject): ScopeableObject {
	return create(ScopeableObjectSchema, {
		id: value.id,
		name: value.name,
		resource: value.resource,
		scopeSource: value.scopeSource
	});
}

/** Build a fresh identity seed for one visitor session. */
export function createDemoIdentityState(serverIds: string[]): DemoIdentityState {
	const users = [
		user('demo-operator', 'demo_operator', 'demo_operator@example.invalid', ['admin']),
		user('demo-user-ada', 'demo_ada', 'demo_ada@example.invalid', ['moderator']),
		user('demo-user-bren', 'demo_bren', 'demo_bren@example.invalid', ['viewer'], false)
	];

	const roles = [
		role('role-admin', 'admin', 'Full administrative access.', [permission('*', '*')]),
		role('role-moderator', 'moderator', 'Synthetic demo moderation access.', [
			permission('servers', 'read'),
			permission('servers', 'start'),
			permission('servers', 'stop'),
			permission('files', 'read'),
			permission('files', 'write'),
			permission('backups', 'read')
		]),
		role(
			'role-viewer',
			'viewer',
			'Read-only synthetic demo access.',
			[permission('servers', 'read'), permission('files', 'read')],
			true
		)
	];

	const resourceActions = [
		create(ResourceActionsSchema, {
			resource: 'servers',
			actions: ['read', 'write', 'start', 'stop', 'delete']
		}),
		create(ResourceActionsSchema, {
			resource: 'files',
			actions: ['read', 'write', 'delete']
		}),
		create(ResourceActionsSchema, {
			resource: 'backups',
			actions: ['read', 'write', 'delete']
		}),
		create(ResourceActionsSchema, {
			resource: 'users',
			actions: ['read', 'create', 'update', 'delete']
		}),
		create(ResourceActionsSchema, {
			resource: 'roles',
			actions: ['read', 'create', 'update', 'delete']
		}),
		create(ResourceActionsSchema, {
			resource: 'settings',
			actions: ['read', 'update']
		})
	];

	const availableObjects = serverIds.map((serverId) =>
		create(ScopeableObjectSchema, {
			id: serverId,
			name: SEED_SERVER_NAMES[serverId] ?? serverId,
			resource: 'servers',
			scopeSource: 'servers'
		})
	);

	const rolePermissions: Record<string, Permission[]> = {};
	for (const entry of roles) {
		rolePermissions[entry.name] = entry.permissions.map(clonePermission);
	}

	return { users, roles, resourceActions, rolePermissions, availableObjects };
}

function notFound(message: string): ConnectError {
	return new ConnectError(message, Code.NotFound);
}

/**
 * Read-only handlers over the current identity state. `getIdentity` is called
 * for every request so a reset that replaces the state object is visible to
 * the registered handlers.
 */
export function createDemoIdentityHandlers(getIdentity: () => DemoIdentityState) {
	return {
		async listUsers(_req: ListUsersRequest): Promise<ListUsersResponse> {
			return create(ListUsersResponseSchema, {
				users: getIdentity().users.map(cloneUser)
			});
		},

		async getUser(req: GetUserRequest) {
			const found = getIdentity().users.find((entry) => entry.id === req.id);
			if (!found) throw notFound('Demo user not found.');
			return create(GetUserResponseSchema, { user: cloneUser(found) });
		},

		async listRoles(_req: ListRolesRequest) {
			return create(ListRolesResponseSchema, {
				roles: getIdentity().roles.map(cloneRole)
			});
		},

		async getRole(req: GetRoleRequest) {
			const found = getIdentity().roles.find((entry) => entry.id === req.id);
			if (!found) throw notFound('Demo role not found.');
			return create(GetRoleResponseSchema, { role: cloneRole(found) });
		},

		async getPermissionMatrix(req: GetPermissionMatrixRequest) {
			const state = getIdentity();
			const rolePermissions: Record<string, { permissions: Permission[] }> = {};
			for (const [name, permissions] of Object.entries(state.rolePermissions)) {
				rolePermissions[name] = {
					permissions: permissions.map(clonePermission)
				};
			}
			return create(GetPermissionMatrixResponseSchema, {
				resourceActions: state.resourceActions.map(cloneResourceActions),
				rolePermissions,
				availableObjects: req.includeObjects ? state.availableObjects.map(cloneScopeableObject) : []
			});
		},

		async getUserRoles(req: GetUserRolesRequest) {
			const found = getIdentity().users.find((entry) => entry.id === req.userId);
			if (!found) throw notFound('Demo user not found.');
			return create(GetUserRolesResponseSchema, { roles: [...found.roles] });
		}
	};
}

export type DemoIdentityHandlers = ReturnType<typeof createDemoIdentityHandlers>;
