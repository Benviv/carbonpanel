// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

import { createClient, type Client } from '@connectrpc/connect';
import { createPanelTransport } from '$lib/api/panel-transport';

// Keep the interceptor entry points stable for existing callers and tests.
export { authInterceptor, silentCallOptions, wasRpcErrorToasted } from './interceptor';

// SERVICES
import { AuthService } from '$lib/proto/carbonpanel/v1/auth_pb';
import { ActivityService } from '$lib/proto/carbonpanel/v1/activity_pb';
import { OperationService } from '$lib/proto/carbonpanel/v1/operation_pb';
import { BackupService } from '$lib/proto/carbonpanel/v1/backup_pb';
import { ConfigService } from '$lib/proto/carbonpanel/v1/config_pb';
import { FileService } from '$lib/proto/carbonpanel/v1/file_pb';
import { MinecraftService } from '$lib/proto/carbonpanel/v1/minecraft_pb';
import { ModService } from '$lib/proto/carbonpanel/v1/mod_pb';
import { ModBrowseService } from '$lib/proto/carbonpanel/v1/mod_browse_pb';
import { PackwizService } from '$lib/proto/carbonpanel/v1/packwiz_pb';
import { StagedConfigService } from '$lib/proto/carbonpanel/v1/staged_config_pb';
import { ModpackService } from '$lib/proto/carbonpanel/v1/modpack_pb';
import { ProxyService } from '$lib/proto/carbonpanel/v1/proxy_pb';
import { ServerService } from '$lib/proto/carbonpanel/v1/server_pb';
import { SupportService } from '$lib/proto/carbonpanel/v1/support_pb';
import { TaskService } from '$lib/proto/carbonpanel/v1/task_pb';
import { UploadService } from '$lib/proto/carbonpanel/v1/upload_pb';
import { UserService } from '$lib/proto/carbonpanel/v1/user_pb';
import { RoleService } from '$lib/proto/carbonpanel/v1/role_pb';
import { ModuleService } from '$lib/proto/carbonpanel/v1/module_pb';
import { NodeService } from '$lib/proto/carbonpanel/v1/node_pb';
import { DatapackService } from '$lib/proto/carbonpanel/v1/datapack_pb';
import { BlueprintService } from '$lib/proto/carbonpanel/v1/blueprint_pb';
import { PlayerService } from '$lib/proto/carbonpanel/v1/player_pb';
import { WorldService } from '$lib/proto/carbonpanel/v1/world_pb';
import { WorldViewService } from '$lib/proto/carbonpanel/v1/worldview_pb';

// Transport selected at compile time: production keeps the same-origin Connect
// transport; the public demo build aliases panel-transport to its local model.
const transport = createPanelTransport();

// Clients for each service
export class RpcClient {
	public readonly activity: Client<typeof ActivityService>;
	public readonly operation: Client<typeof OperationService>;
	public readonly backup: Client<typeof BackupService>;
	public readonly auth: Client<typeof AuthService>;
	public readonly config: Client<typeof ConfigService>;
	public readonly file: Client<typeof FileService>;
	public readonly minecraft: Client<typeof MinecraftService>;
	public readonly mod: Client<typeof ModService>;
	public readonly modBrowse: Client<typeof ModBrowseService>;
	public readonly modpack: Client<typeof ModpackService>;
	public readonly proxy: Client<typeof ProxyService>;
	public readonly server: Client<typeof ServerService>;
	public readonly packwiz: Client<typeof PackwizService>;
	public readonly stagedConfig: Client<typeof StagedConfigService>;
	public readonly support: Client<typeof SupportService>;
	public readonly task: Client<typeof TaskService>;
	public readonly upload: Client<typeof UploadService>;
	public readonly user: Client<typeof UserService>;
	public readonly role: Client<typeof RoleService>;
	public readonly module: Client<typeof ModuleService>;
	public readonly node: Client<typeof NodeService>;
	public readonly datapack: Client<typeof DatapackService>;
	public readonly blueprint: Client<typeof BlueprintService>;
	public readonly player: Client<typeof PlayerService>;
	public readonly world: Client<typeof WorldService>;
	public readonly worldView: Client<typeof WorldViewService>;

	constructor() {
		this.activity = createClient(ActivityService, transport);
		this.operation = createClient(OperationService, transport);
		this.backup = createClient(BackupService, transport);
		this.auth = createClient(AuthService, transport);
		this.config = createClient(ConfigService, transport);
		this.file = createClient(FileService, transport);
		this.minecraft = createClient(MinecraftService, transport);
		this.mod = createClient(ModService, transport);
		this.modBrowse = createClient(ModBrowseService, transport);
		this.modpack = createClient(ModpackService, transport);
		this.proxy = createClient(ProxyService, transport);
		this.server = createClient(ServerService, transport);
		this.packwiz = createClient(PackwizService, transport);
		this.stagedConfig = createClient(StagedConfigService, transport);
		this.support = createClient(SupportService, transport);
		this.task = createClient(TaskService, transport);
		this.upload = createClient(UploadService, transport);
		this.user = createClient(UserService, transport);
		this.role = createClient(RoleService, transport);
		this.module = createClient(ModuleService, transport);
		this.node = createClient(NodeService, transport);
		this.datapack = createClient(DatapackService, transport);
		this.blueprint = createClient(BlueprintService, transport);
		this.player = createClient(PlayerService, transport);
		this.world = createClient(WorldService, transport);
		this.worldView = createClient(WorldViewService, transport);
	}
}

// singleton
export const rpcClient = new RpcClient();
