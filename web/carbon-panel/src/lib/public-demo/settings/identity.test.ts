// SPDX-License-Identifier: MPL-2.0
// Focused identity coverage for the public demo: reads are bounded synthetic
// users/roles, mutations stay typed Unimplemented, and reset/session boundaries
// cannot leak one visitor's records into another's.

import test from 'node:test';
import assert from 'node:assert/strict';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import {
	BeginOIDCLinkRequestSchema,
	CreateUserRequestSchema,
	DeleteUserRequestSchema,
	GetUserRequestSchema,
	ListUsersRequestSchema,
	UpdateUserRequestSchema,
	UserService
} from '$lib/proto/carbonpanel/v1/user_pb';
import {
	AssignRoleRequestSchema,
	CreateRoleRequestSchema,
	DeleteRoleRequestSchema,
	GetPermissionMatrixRequestSchema,
	GetRoleRequestSchema,
	ListRolesRequestSchema,
	RoleService,
	UnassignRoleRequestSchema,
	UpdatePermissionsRequestSchema,
	UpdateRoleRequestSchema
} from '$lib/proto/carbonpanel/v1/role_pb';
import { PublicDemoRuntime } from '../runtime';
import { registerPublicDemoFleet } from '../fleet/register';
import { getDemoSettingsSession, registerPublicDemoSettings } from './register';

function combinedRuntime(): PublicDemoRuntime {
	const runtime = new PublicDemoRuntime();
	registerPublicDemoFleet(runtime);
	registerPublicDemoSettings(runtime);
	return runtime;
}

function transport(runtime: PublicDemoRuntime) {
	return createRouterTransport((router) => {
		for (const registration of runtime.getServiceRegistrations()) {
			router.service(
				registration.service,
				registration.implementation as Parameters<typeof router.service>[1]
			);
		}
	});
}

function isCode(code: Code) {
	return (error: unknown) => error instanceof ConnectError && error.code === code;
}

test('users and roles are seeded synthetic read-only records', async () => {
	const runtime = combinedRuntime();
	const users = createClient(UserService, transport(runtime));
	const roles = createClient(RoleService, transport(runtime));

	const listed = await users.listUsers(create(ListUsersRequestSchema));
	assert.deepEqual(listed.users.map((entry) => entry.username).sort(), [
		'demo_ada',
		'demo_bren',
		'demo_operator'
	]);
	for (const entry of listed.users) {
		assert.match(entry.id, /^demo-/);
		assert.match(entry.email ?? '', /@example\.invalid$/);
		assert.equal(entry.authProvider, 'demo');
	}
	assert.equal(listed.users.find((entry) => entry.username === 'demo_operator')?.roles[0], 'admin');

	const roleList = await roles.listRoles(create(ListRolesRequestSchema));
	assert.deepEqual(roleList.roles.map((entry) => entry.name).sort(), [
		'admin',
		'moderator',
		'viewer'
	]);
	assert.ok(roleList.roles.every((entry) => entry.isSystem));

	const matrix = await roles.getPermissionMatrix(
		create(GetPermissionMatrixRequestSchema, { includeObjects: true })
	);
	assert.ok(matrix.resourceActions.some((entry) => entry.resource === 'servers'));
	assert.deepEqual(matrix.availableObjects.map((entry) => entry.id).sort(), [
		'demo-server-modded',
		'demo-server-paper',
		'demo-server-vanilla'
	]);
	assert.deepEqual(
		matrix.rolePermissions.admin?.permissions.map((entry) => [entry.resource, entry.action]),
		[['*', '*']]
	);

	const single = await roles.getRole(create(GetRoleRequestSchema, { id: 'role-viewer' }));
	assert.equal(single.role?.name, 'viewer');
	assert.equal(single.role?.isDefault, true);
});

test('identity reads are clones and unknown ids are NotFound', async () => {
	const runtime = combinedRuntime();
	const users = createClient(UserService, transport(runtime));
	const roles = createClient(RoleService, transport(runtime));

	const first = await users.listUsers(create(ListUsersRequestSchema));
	first.users[0]!.username = 'mutated-by-caller';
	const second = await users.listUsers(create(ListUsersRequestSchema));
	assert.notEqual(second.users[0]?.username, 'mutated-by-caller');

	const firstRoles = await roles.listRoles(create(ListRolesRequestSchema));
	firstRoles.roles[0]!.name = 'mutated-role';
	const secondRoles = await roles.listRoles(create(ListRolesRequestSchema));
	assert.notEqual(secondRoles.roles[0]?.name, 'mutated-role');

	await assert.rejects(
		() => users.getUser(create(GetUserRequestSchema, { id: 'real-user-not-in-demo' })),
		isCode(Code.NotFound)
	);
	await assert.rejects(
		() => roles.getRole(create(GetRoleRequestSchema, { id: 'real-role-not-in-demo' })),
		isCode(Code.NotFound)
	);
});

test('identity mutations remain one typed demo refusal instead of fake success', async () => {
	const runtime = combinedRuntime();
	const users = createClient(UserService, transport(runtime));
	const roles = createClient(RoleService, transport(runtime));

	const unimplemented = isCode(Code.Unimplemented);
	await assert.rejects(
		() =>
			users.createUser(
				create(CreateUserRequestSchema, {
					username: 'new_admin',
					email: 'new_admin@example.invalid',
					password: 'not-a-real-password',
					roles: ['admin']
				})
			),
		unimplemented
	);
	await assert.rejects(
		() => users.updateUser(create(UpdateUserRequestSchema, { id: 'demo-user-ada' })),
		unimplemented
	);
	await assert.rejects(
		() => users.deleteUser(create(DeleteUserRequestSchema, { id: 'demo-user-ada' })),
		unimplemented
	);
	await assert.rejects(
		() => users.beginOIDCLink(create(BeginOIDCLinkRequestSchema)),
		unimplemented
	);

	await assert.rejects(
		() => roles.createRole(create(CreateRoleRequestSchema, { name: 'operator' })),
		unimplemented
	);
	await assert.rejects(
		() => roles.updateRole(create(UpdateRoleRequestSchema, { id: 'role-viewer' })),
		unimplemented
	);
	await assert.rejects(
		() => roles.deleteRole(create(DeleteRoleRequestSchema, { id: 'role-viewer' })),
		unimplemented
	);
	await assert.rejects(
		() => roles.updatePermissions(create(UpdatePermissionsRequestSchema, { roleName: 'viewer' })),
		unimplemented
	);
	await assert.rejects(
		() =>
			roles.assignRole(
				create(AssignRoleRequestSchema, { userId: 'demo-user-ada', roleName: 'admin' })
			),
		unimplemented
	);
	await assert.rejects(
		() =>
			roles.unassignRole(
				create(UnassignRoleRequestSchema, { userId: 'demo-user-ada', roleName: 'moderator' })
			),
		unimplemented
	);
});

test('reset re-seeds identity and two visitors stay isolated', async () => {
	const a = combinedRuntime();
	const b = combinedRuntime();
	const sessionA = getDemoSettingsSession(a);
	const sessionB = getDemoSettingsSession(b);

	// Mutate the in-memory seed directly to prove the two runtimes own distinct
	// state objects rather than a shared module-level fixture.
	sessionA.state.identity.users.push({
		...sessionA.state.identity.users[0]!,
		id: 'session-a-only',
		username: 'session_a_only'
	});
	assert.equal(
		sessionB.state.identity.users.some((entry) => entry.id === 'session-a-only'),
		false
	);
	assert.equal(
		sessionA.state.identity.users.some((entry) => entry.id === 'session-a-only'),
		true
	);

	a.reset();
	assert.equal(
		getDemoSettingsSession(a).state.identity.users.some((entry) => entry.id === 'session-a-only'),
		false
	);
	assert.deepEqual(
		getDemoSettingsSession(a)
			.state.identity.users.map((entry) => entry.username)
			.sort(),
		['demo_ada', 'demo_bren', 'demo_operator']
	);
	const listed = await createClient(UserService, transport(a)).listUsers(
		create(ListUsersRequestSchema)
	);
	assert.equal(listed.users.length, 3);
});
