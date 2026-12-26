<!--
SPDX-License-Identifier: MIT AND MPL-2.0
This file includes DiscoPanel material under the MIT License,
Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
and still applies to that inherited material.
Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
If a copy of the MPL was not distributed with this file, You can obtain
one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount } from 'svelte';
	import { rpcClient } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import type { ProxyListener } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { ProxyListenerWithCount, ProxyRoute } from '$lib/proto/carbonpanel/v1/proxy_pb';
	import {
		CarbonButton,
		CarbonInlineLoading,
		CarbonConfirm,
		CarbonTextInput
	} from '$lib/components/carbon';
	import { toast } from 'svelte-sonner';
	import {
		Save,
		Plus,
		Trash2,
		Loader2,
		AlertCircle,
		Server,
		Activity,
		CheckCircle2,
		XCircle,
		Network,
		Info,
		Edit,
		Star
	} from '@lucide/svelte';

	interface Props {
		/** The public demo has no proxy process or provider, so routing is read-only. */
		demoMode?: boolean;
	}

	let { demoMode = isPublicDemoSession() }: Props = $props();

	let loading = $state(true);
	let saving = $state(false);
	let proxyEnabled = $state(false);
	let baseURL = $state('');
	const baseDomainHelp =
		'Optional base domain that will be appended to server hostnames (e.g., "survival" becomes "survival.minecraft.example.com")';
	let listenersWithCount = $state<ProxyListenerWithCount[]>([]);
	let editingListener = $state<ProxyListener | null>(null);
	let newListener = $state<{
		port: number | undefined;
		name: string;
		description: string;
		enabled: boolean;
		isDefault: boolean;
	}>({
		port: 25565,
		name: '',
		description: '',
		enabled: true,
		isDefault: false
	});
	// Kept as text so the port field is not rewritten while the operator is typing.
	let newListenerPort = $state('25565');
	let portError = $state('');
	let editListenerNameError = $state('');
	let activeRoutes = $state<ProxyRoute[]>([]);

	onMount(() => {
		if (demoMode) {
			// No proxy RPC is useful in the public demo; keep the surface settled
			// and explain the limitation instead of offering an un-saveable toggle.
			loading = false;
			return;
		}
		loadAll();
	});

	async function loadAll() {
		loading = true;
		try {
			await Promise.all([loadProxyConfig(), loadListeners(), loadActiveRoutes()]);
		} finally {
			loading = false;
		}
	}

	async function loadProxyConfig() {
		try {
			const status = await rpcClient.proxy.getProxyStatus({});
			proxyEnabled = status.enabled;
			baseURL = status.baseUrl || '';
		} catch (_e) {
			toast.error('Failed to load proxy configuration');
		}
	}

	async function loadListeners() {
		try {
			const response = await rpcClient.proxy.getProxyListeners({});
			listenersWithCount = response.listeners;
			// Set default port for new listener
			if (listenersWithCount.length > 0) {
				const usedPorts = new Set(listenersWithCount.map((lwc) => lwc.listener?.port || 0));
				let nextPort = 25565;
				while (usedPorts.has(nextPort)) {
					nextPort++;
				}
				newListener.port = nextPort;
				newListenerPort = String(nextPort);
			}
		} catch (_e) {
			toast.error('Failed to load proxy listeners');
		}
	}

	async function loadActiveRoutes() {
		try {
			const response = await rpcClient.proxy.getProxyRoutes({});
			activeRoutes = response.routes;
		} catch (error) {
			console.error('Failed to load active routes:', error);
		}
	}

	function validatePort(port: number): boolean {
		portError = '';

		if (!port || port < 1 || port > 65535) {
			portError = 'Port must be between 1 and 65535';
			return false;
		}

		// Check if port is already used by another listener
		const existingListener = listenersWithCount.find(
			(lwc) => lwc.listener?.port === port && lwc.listener?.id !== editingListener?.id
		);
		if (existingListener) {
			portError = `Port ${port} is already used by listener "${existingListener.listener?.name}"`;
			return false;
		}

		return true;
	}

	async function saveProxyConfig() {
		saving = true;
		try {
			await rpcClient.proxy.updateProxyConfig({
				enabled: proxyEnabled,
				baseUrl: baseURL
			});

			toast.success('Proxy configuration saved');
			await loadAll();
		} catch (_e) {
			toast.error('Failed to save proxy configuration');
		} finally {
			saving = false;
		}
	}

	async function createListener() {
		if (!newListener.name) {
			toast.error('Listener name is required');
			return;
		}

		if (!validatePort(newListener.port!)) {
			return;
		}

		try {
			await rpcClient.proxy.createProxyListener({
				port: newListener.port!,
				name: newListener.name,
				description: newListener.description || '',
				enabled: newListener.enabled,
				isDefault: newListener.isDefault
			});

			toast.success(`Listener "${newListener.name}" created`);

			// Reset form
			newListener = {
				port: 25565,
				name: '',
				description: '',
				enabled: true,
				isDefault: false
			};
			newListenerPort = '25565';

			await loadListeners();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to create listener');
		}
	}

	async function updateListener(listener: ProxyListener) {
		try {
			await rpcClient.proxy.updateProxyListener({
				id: listener.id,
				name: listener.name,
				description: listener.description,
				enabled: listener.enabled,
				isDefault: listener.isDefault
			});

			toast.success(`Listener "${listener.name}" updated`);
			editingListener = null;
			await loadListeners();
		} catch (_e) {
			toast.error('Failed to update listener');
		}
	}

	function saveEditedListener() {
		if (!editingListener) return;
		// Validate only the edit form. Row actions such as "Set as default" use
		// updateListener directly and must keep persisting the stored name.
		const name = editingListener.name.trim();
		if (!name) {
			editListenerNameError = 'Listener name is required';
			return;
		}
		editListenerNameError = '';
		editingListener.name = name;
		void updateListener(editingListener);
	}

	let pendingDelete = $state<ProxyListenerWithCount | null>(null);
	let confirmOpen = $state(false);

	async function deleteListener(listenerWithCount: ProxyListenerWithCount) {
		const listener = listenerWithCount.listener;
		if (!listener) return;

		// Check server count from the response
		if (listenerWithCount.serverCount > 0) {
			toast.error(
				`Cannot delete: ${listenerWithCount.serverCount} servers are using this listener`
			);
			return;
		}

		pendingDelete = listenerWithCount;
		confirmOpen = true;
	}

	async function confirmDeleteListener() {
		const target = pendingDelete;
		if (!target?.listener) return;
		const listener = target.listener;
		try {
			await rpcClient.proxy.deleteProxyListener({ id: listener.id });
			toast.success(`Listener "${listener.name}" deleted`);
			await loadListeners();
		} catch (error: unknown) {
			toast.error(error instanceof Error ? error.message : 'Failed to delete listener');
		} finally {
			pendingDelete = null;
		}
	}

	async function setDefaultListener(listener: ProxyListener) {
		listener.isDefault = true;
		await updateListener(listener);
	}

	function getListenerStatus(
		listener: ProxyListener | undefined,
		serverCount: number
	): 'active' | 'inactive' | 'disabled' {
		if (!listener || !listener.enabled) return 'disabled';
		if (!proxyEnabled) return 'inactive';
		return serverCount > 0 ? 'active' : 'inactive';
	}

	function getStatusColor(status: string): string {
		switch (status) {
			case 'active':
				return 'text-green-500';
			case 'inactive':
				return 'text-yellow-500';
			case 'disabled':
				return 'text-gray-500';
			default:
				return 'text-gray-500';
		}
	}

	function getStatusIcon(status: string) {
		switch (status) {
			case 'active':
				return CheckCircle2;
			case 'disabled':
				return XCircle;
			default:
				return AlertCircle;
		}
	}
</script>

<div class="space-y-6">
	{#if demoMode}
		<div
			role="status"
			data-demo-readonly="routing"
			class="flex gap-3 rounded-none border border-border bg-card p-4 text-muted-foreground"
		>
			<Info class="mt-0.5 h-4 w-4 shrink-0 text-accent-text" />
			<p class="text-xs leading-relaxed">
				Routing is not available in the public demo. No TCP proxy, listener, hostname, forwarding
				secret, or provider is configured, and nothing on this tab can be enabled or saved.
			</p>
		</div>
	{/if}
	<!-- Global Proxy Configuration -->
	<div class="space-y-4 rounded-none border border-border bg-card p-5 shadow-none">
		<div class="flex items-center justify-between border-b border-border pb-4">
			<div class="flex items-center gap-3">
				<Network class="h-5 w-5 text-accent-text" />
				<div>
					<h3 class="font-sans text-base font-normal text-foreground">Proxy Configuration</h3>
					<p class="text-xs text-muted-foreground">
						Global proxy settings and base domain configuration
					</p>
				</div>
			</div>
			<input
				id="proxy-enabled"
				type="checkbox"
				class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
				checked={proxyEnabled}
				onchange={(e) => (proxyEnabled = e.currentTarget.checked)}
				disabled={loading || saving || demoMode}
				aria-label="Enable proxy"
				title={demoMode ? 'Not available in the public demo' : undefined}
			/>
		</div>
		<div class="space-y-4">
			<CarbonTextInput
				id="base-url"
				label="Base domain"
				bind:value={baseURL}
				placeholder="minecraft.example.com"
				disabled={demoMode || saving || !proxyEnabled}
				helperText={baseDomainHelp}
				class="[&_input]:bg-background"
			/>

			<div class="flex justify-end">
				<CarbonButton
					kind="primary"
					size="md"
					class="px-6"
					onclick={saveProxyConfig}
					disabled={saving || demoMode}
					title={demoMode ? 'Not available in the public demo' : undefined}
				>
					{#if demoMode}
						<Info class="h-4 w-4" />
						<span>Unavailable in demo</span>
					{:else if saving}
						<Loader2 class="h-4 w-4 animate-spin" />
						<span>Saving…</span>
					{:else}
						<Save class="h-4 w-4" />
						<span>Save configuration</span>
					{/if}
				</CarbonButton>
			</div>
		</div>
	</div>

	{#if loading}
		<div class="flex items-center justify-center rounded-none border border-border bg-card p-12">
			<CarbonInlineLoading description="Loading proxy configuration…" />
		</div>
	{:else if !proxyEnabled}
		<div
			role="status"
			class="flex gap-3 rounded-none border border-border bg-card p-4 text-muted-foreground"
		>
			<Info class="mt-0.5 h-4 w-4 shrink-0 text-accent-text" />
			<p class="text-xs text-muted-foreground">
				{#if demoMode}
					The public demo has no routable proxy. Custom hostnames and listener management stay
					disabled.
				{:else}
					Enable the proxy to allow servers to use custom hostnames instead of direct port
					connections.
				{/if}
			</p>
		</div>
	{:else}
		<!-- Proxy Listeners -->
		<div class="space-y-4 rounded-none border border-border bg-card p-5 shadow-none">
			<div class="flex items-center justify-between border-b border-border pb-4">
				<div>
					<h3 class="font-sans text-base font-normal text-foreground">Proxy Listeners</h3>
					<p class="text-xs text-muted-foreground">Configure individual proxy listening ports</p>
				</div>
				<span
					class="inline-flex items-center gap-1 rounded-none border border-border bg-background px-2 py-0.5 font-mono text-xs text-muted-foreground"
				>
					<Server class="h-3 w-3 text-accent-text" />
					{listenersWithCount.length}
					{listenersWithCount.length === 1 ? 'Listener' : 'Listeners'}
				</span>
			</div>
			<div class="space-y-4">
				<!-- Existing Listeners -->
				{#if listenersWithCount.length > 0}
					<div class="space-y-3">
						{#each listenersWithCount as lwc (lwc.listener?.id)}
							{@const listener = lwc.listener}
							{@const status = getListenerStatus(listener, lwc.serverCount)}
							{@const StatusIcon = getStatusIcon(status)}
							{#if listener}
								<div class="rounded-none border border-border bg-card p-4">
									{#if editingListener?.id === listener.id}
										<!-- Edit Mode -->
										<div class="space-y-3">
											<div class="grid grid-cols-1 gap-3 md:grid-cols-2">
												<CarbonTextInput
													label="Name"
													bind:value={editingListener.name}
													oninput={() => (editListenerNameError = '')}
													error={editListenerNameError}
													placeholder="Listener name"
													class="[&_input]:bg-background"
												/>
												<CarbonTextInput
													label="Port"
													type="number"
													value={String(listener.port)}
													disabled
													class="[&_input]:bg-background [&_input]:text-muted-foreground"
												/>
											</div>
											<CarbonTextInput
												label="Description"
												bind:value={editingListener.description}
												placeholder="Optional description"
												class="[&_input]:bg-background"
											/>
											<div class="flex items-center justify-between pt-2">
												<div class="flex items-center gap-4">
													<label class="flex cursor-pointer items-center gap-2">
														<input
															type="checkbox"
															class="focus-ring h-4 w-4 cursor-pointer accent-primary"
															checked={editingListener?.enabled ?? false}
															onchange={(e) => {
																if (editingListener)
																	editingListener.enabled = e.currentTarget.checked;
															}}
														/>
														<span class="text-xs text-muted-foreground">Enabled</span>
													</label>
													<label class="flex cursor-pointer items-center gap-2">
														<input
															type="checkbox"
															class="focus-ring h-4 w-4 cursor-pointer accent-primary"
															checked={editingListener?.isDefault ?? false}
															onchange={(e) => {
																if (editingListener)
																	editingListener.isDefault = e.currentTarget.checked;
															}}
														/>
														<span class="text-xs text-muted-foreground">Default</span>
													</label>
												</div>
												<div class="flex gap-2">
													<CarbonButton
														kind="secondary"
														size="sm"
														onclick={() => {
															editingListener = null;
															editListenerNameError = '';
														}}
													>
														Cancel
													</CarbonButton>
													<CarbonButton kind="primary" size="sm" onclick={saveEditedListener}>
														Save
													</CarbonButton>
												</div>
											</div>
										</div>
									{:else}
										<!-- View Mode -->
										<div class="flex items-start justify-between">
											<div class="space-y-2">
												<div class="flex items-center gap-3">
													<StatusIcon class="h-4 w-4 {getStatusColor(status)}" />
													<span class="text-sm font-normal text-foreground">{listener.name}</span>
													<span
														class="rounded-none border border-border bg-background px-1.5 py-0.5 font-mono text-xs text-muted-foreground"
													>
														:{listener.port}
													</span>
													{#if listener.isDefault}
														<span
															class="inline-flex items-center gap-1 rounded-none border border-[var(--tag-blue-text)] bg-[var(--tag-blue-bg)] px-1.5 py-0.5 font-mono text-xs text-[var(--tag-blue-text)]"
														>
															<Star class="h-3 w-3" />
															Default
														</span>
													{/if}
													{#if !listener.enabled}
														<span
															class="rounded-none border border-border bg-transparent px-1.5 py-0.5 font-mono text-xs text-muted-foreground"
														>
															Disabled
														</span>
													{/if}
												</div>

												{#if listener.description}
													<p class="text-xs text-muted-foreground">{listener.description}</p>
												{/if}

												{#if lwc.serverCount > 0}
													<p class="text-xs text-muted-foreground">
														{lwc.serverCount}
														{lwc.serverCount === 1 ? 'server' : 'servers'} using this listener
													</p>
												{:else}
													<p class="text-xs text-muted-foreground">
														No servers using this listener
													</p>
												{/if}
											</div>

											<div class="flex gap-1">
												{#if !listener.isDefault}
													<button
														type="button"
														class="inline-flex h-8 w-8 cursor-pointer items-center justify-center rounded-none text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground"
														onclick={() => setDefaultListener(listener)}
														title="Set as default"
														aria-label="Set as default"
													>
														<Star class="h-4 w-4" />
													</button>
												{/if}
												<button
													type="button"
													class="inline-flex h-8 w-8 cursor-pointer items-center justify-center rounded-none text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground"
													onclick={() => {
														editingListener = { ...listener };
														editListenerNameError = '';
													}}
													aria-label="Edit listener"
												>
													<Edit class="h-4 w-4" />
												</button>
												{#if listenersWithCount.length > 1 && lwc.serverCount === 0}
													<button
														type="button"
														class="inline-flex h-8 w-8 cursor-pointer items-center justify-center rounded-none text-muted-foreground transition-colors hover:bg-destructive/20 hover:text-destructive-text"
														onclick={() => deleteListener(lwc)}
														aria-label="Delete listener"
													>
														<Trash2 class="h-4 w-4" />
													</button>
												{/if}
											</div>
										</div>
									{/if}
								</div>
							{/if}
						{/each}
					</div>
				{/if}

				<!-- Add New Listener -->
				<div class="border-t border-border pt-4">
					<h4 class="mb-3 text-sm font-normal text-foreground">Add New Listener</h4>
					<div class="space-y-3">
						<div class="grid grid-cols-1 gap-3 md:grid-cols-2">
							<CarbonTextInput
								label="Name"
								bind:value={newListener.name}
								placeholder="e.g., Secondary, Development"
								class="[&_input]:bg-background"
							/>
							<CarbonTextInput
								label="Port"
								type="number"
								min={1}
								max={65535}
								bind:value={newListenerPort}
								oninput={(event) => {
									const raw = event.currentTarget.value.trim();
									if (raw === '' || !/^\d+$/.test(raw)) {
										newListener.port = undefined;
										portError = 'Port must be between 1 and 65535';
										return;
									}
									const port = Number(raw);
									newListener.port = port;
									validatePort(port);
								}}
								error={portError}
								class="[&_input]:bg-background"
							/>
						</div>
						<CarbonTextInput
							label="Description (Optional)"
							bind:value={newListener.description}
							placeholder="Optional description for this listener"
							class="[&_input]:bg-background"
						/>
						<div class="flex items-center justify-between pt-2">
							<div class="flex items-center gap-4">
								<label class="flex cursor-pointer items-center gap-2">
									<input
										type="checkbox"
										class="focus-ring h-4 w-4 cursor-pointer accent-primary"
										checked={newListener.enabled}
										onchange={(e) => (newListener.enabled = e.currentTarget.checked)}
									/>
									<span class="text-xs text-muted-foreground">Enabled</span>
								</label>
								{#if listenersWithCount.length === 0}
									<label class="flex cursor-pointer items-center gap-2">
										<input
											type="checkbox"
											class="focus-ring h-4 w-4 cursor-pointer accent-primary"
											checked={newListener.isDefault}
											onchange={(e) => (newListener.isDefault = e.currentTarget.checked)}
										/>
										<span class="text-xs text-muted-foreground">Set as Default</span>
									</label>
								{/if}
							</div>
							<CarbonButton
								kind="primary"
								size="md"
								onclick={createListener}
								disabled={!newListener.name || !!portError}
							>
								<Plus class="h-4 w-4" />
								<span>Add Listener</span>
							</CarbonButton>
						</div>
					</div>
				</div>
			</div>
		</div>

		<!-- Active Routes -->
		{#if activeRoutes.length > 0}
			<div class="space-y-4 rounded-none border border-border bg-card p-5 shadow-none">
				<div class="border-b border-border pb-4">
					<h3 class="font-sans text-base font-normal text-foreground">Active Routes</h3>
					<p class="text-xs text-muted-foreground">Servers currently using proxy routing</p>
				</div>
				<div class="space-y-2">
					{#each activeRoutes as route (route.serverId)}
						<div
							class="flex items-center justify-between rounded-none border border-border bg-card p-3"
						>
							<div class="flex items-center gap-3">
								<Activity
									class="h-4 w-4 {route.active ? 'text-success-text' : 'text-muted-foreground'}"
								/>
								<div>
									<p class="font-mono text-xs text-foreground">{route.hostname}</p>
									<p class="text-xs text-muted-foreground">
										Server: {route.serverId.slice(0, 8)}…
									</p>
								</div>
							</div>
							<span
								class="rounded-none border px-2 py-0.5 font-mono text-xs {route.active
									? 'border-success bg-success/20 text-success-text'
									: 'border-border bg-transparent text-muted-foreground'}"
							>
								{route.active ? 'Active' : 'Inactive'}
							</span>
						</div>
					{/each}
				</div>
			</div>
		{/if}
	{/if}
</div>
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete listener?"
	message="The proxy port stops accepting connections. Servers using it were already checked."
	confirmLabel="Delete Listener"
	danger
	onconfirm={confirmDeleteListener}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete?.listener}{pendingDelete.listener.name} · port {pendingDelete.listener
				.port}{/if}
	{/snippet}
</CarbonConfirm>
