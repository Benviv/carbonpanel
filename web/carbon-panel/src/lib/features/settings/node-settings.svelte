<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { onMount, tick } from 'svelte';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { rpcClient, silentCallOptions, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { inlineRpcMessage } from '$lib/api/rpc-error';
	import { NodeStatus, type Node } from '$lib/proto/carbonpanel/v1/node_pb';
	import { parseCapacity } from '$lib/utils/node-capacity';
	import { toast } from 'svelte-sonner';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonInlineLoading,
		CarbonModal,
		CarbonTag,
		CarbonTextInput,
		CarbonTile
	} from '$lib/components/carbon';
	import {
		Server,
		Plus,
		Trash2,
		Loader2,
		Activity,
		CheckCircle2,
		RefreshCw,
		Layers,
		Edit,
		Radio
	} from '@lucide/svelte';
	import {
		buildTlsUpdate,
		hasTlsReplacementErrors,
		validateTlsReplacement,
		type TlsCredentialIntent
	} from '$lib/utils/node-tls-form';
	interface Props {
		demoMode?: boolean;
	}
	let { demoMode = isPublicDemoSession() }: Props = $props();
	const ADD_NODE_REFUSAL = 'Adding Docker nodes is not available in the public demo.';
	const EDIT_NODE_REFUSAL = 'Editing Docker nodes is not available in the public demo.';
	const DELETE_NODE_REFUSAL = 'Deleting Docker nodes is not available in the public demo.';
	const NODE_MANAGEMENT_REFUSAL = 'Docker node management is not available in the public demo.';
	let loading = $state(true);
	let nodes = $state<Node[]>([]);
	let pingingNodeId = $state<string | null>(null);
	let pingLatencies = $state<
		Record<string, { latency: number; status: NodeStatus; message?: string }>
	>({});
	let scanning = $state(false);

	// Detected-daemons dialog state (auto-detect results pending registration).
	type DetectedDaemon = {
		host: string;
		latencyMs: number;
		source: string;
		alreadyRegistered: boolean;
		name: string;
		advertisedIp: string;
	};
	let showDetectedDialog = $state(false);
	let detectedDaemons = $state<DetectedDaemon[]>([]);
	let addingDaemonHost = $state<string | null>(null);
	// The Auto-detect trigger disables itself while scanning, which moves focus to
	// the document body before the dialog opens. Keep the clicked control so the
	// dialog can return focus to it on close.
	let detectedDialogTrigger = $state<HTMLElement | null>(null);

	// Dialog state
	let showAddDialog = $state(false);
	let showEditDialog = $state(false);
	let isSaving = $state(false);
	// The refreshed node list replaces the edit trigger. Keep the edited node's
	// id so a successful save can move focus to the equivalent new control.
	let editTriggerNodeId = $state<string | null>(null);
	let settingsRoot = $state<HTMLDivElement | null>(null);

	let newNode = $state({
		name: '',
		host: 'tcp://',
		advertisedIp: '',
		tlsEnabled: false,
		tlsSkipVerify: false,
		tlsCaCert: '',
		tlsCert: '',
		tlsKey: '',
		maxMemoryMb: 0,
		maxServers: 0,
		enabled: true
	});
	// Capacity fields stay as text so a partial entry is not rewritten on each keystroke.
	let newNodeMemoryText = $state('0');
	let newNodeServersText = $state('0');
	let editMemoryText = $state('0');
	let editServersText = $state('0');

	let newMemoryError = $derived(
		parseCapacity(newNodeMemoryText) === null
			? 'Enter a whole number of MB, or leave blank for unlimited'
			: ''
	);
	let newServersError = $derived(
		parseCapacity(newNodeServersText) === null
			? 'Enter a whole number of containers, or leave blank for unlimited'
			: ''
	);
	let editMemoryError = $derived(
		parseCapacity(editMemoryText) === null
			? 'Enter a whole number of MB, or leave blank for unlimited'
			: ''
	);
	let editServersError = $derived(
		parseCapacity(editServersText) === null
			? 'Enter a whole number of containers, or leave blank for unlimited'
			: ''
	);

	let editingNode = $state<{
		id: string;
		name: string;
		host: string;
		advertisedIp: string;
		tlsEnabled: boolean;
		tlsSkipVerify: boolean;
		tlsCaCert: string;
		tlsCert: string;
		tlsKey: string;
		maxMemoryMb: number;
		maxServers: number;
		enabled: boolean;
	} | null>(null);

	// Redacted reads never disclose TLS material. The editor keeps the secret
	// fields empty until the operator explicitly asks to replace credentials;
	// 'unchanged' omits them from UpdateNode so stored bytes and the endpoint
	// generation are preserved on a non-secret edit.
	let tlsReplaceIntent = $state<TlsCredentialIntent>('unchanged');
	let tlsErrors = $derived(
		editingNode
			? validateTlsReplacement(tlsReplaceIntent, editingNode)
			: { tlsCaCert: '', tlsCert: '', tlsKey: '' }
	);

	onMount(() => {
		loadNodes();
	});

	async function loadNodes() {
		loading = true;
		try {
			const res = await rpcClient.node.listNodes({});
			nodes = res.nodes;
		} catch (error) {
			console.error('Failed to load nodes:', error);
			toast.error('Failed to load Docker nodes');
		} finally {
			loading = false;
		}
	}

	// Normalize a candidate host for comparison against registered node hosts
	// (unix socket paths and tcp addresses can both exist for one daemon).
	function normalizeHost(host: string): string {
		return host.trim().toLowerCase().replace(/\/+$/, '');
	}

	async function handleAutoDetect(event?: MouseEvent) {
		if (event?.currentTarget instanceof HTMLElement) {
			detectedDialogTrigger = event.currentTarget;
		}
		scanning = true;
		try {
			const data = await rpcClient.node.scanNodes({}, silentCallOptions);
			const candidates = data.candidates.map((candidate) => ({
				...candidate,
				latencyMs: Number(candidate.latencyMs)
			}));

			await loadNodes();

			const registeredHosts = new Set(nodes.map((n) => n.host).map(normalizeHost));
			const reachable = candidates.filter((c) => c.reachable);
			// Prioritize the local socket (same-host daemon) first, then latency.
			detectedDaemons = reachable.map((c) => ({
				host: c.host,
				latencyMs: c.latencyMs,
				source: c.source || 'scan',
				alreadyRegistered: registeredHosts.has(normalizeHost(c.host)),
				name: suggestDaemonName(c.host, c.source || 'scan'),
				advertisedIp: guessAdvertisedIp(c.host)
			}));
			// Drop already-registered ones unless nothing unregistered remains —
			// then fall back to showing all reachable for visibility.
			const newOnes = detectedDaemons.filter((d) => !d.alreadyRegistered);
			if (newOnes.length > 0) {
				detectedDaemons = newOnes;
			}
			if (reachable.length === 0) {
				toast.info(
					`Auto-detect scanned ${candidates.length} daemon endpoint(s) across local interfaces — none reachable. Add a node manually if its daemon needs TLS or a custom port.`
				);
			} else if (newOnes.length > 0) {
				// Per your workflow: found daemons should offer a prompt to add.
				showDetectedDialog = true;
			} else {
				toast.success(`Auto-detect found ${reachable.length} daemon(s) — all already registered.`);
			}
			// Re-probe registered nodes via the existing health endpoint.
			for (const node of nodes) {
				try {
					await rpcClient.node.pingNode({ id: node.id });
				} catch {
					// Per-node ping failures already surface via loadNodes statuses.
				}
			}
			await loadNodes();
		} catch (error: unknown) {
			// A silent scan leaves reporting to this component; strip any
			// transport prefix and show the bounded refusal message.
			if (!wasRpcErrorToasted(error)) {
				toast.error(`Auto-detect failed: ${inlineRpcMessage(error, 'Unknown error')}`);
			}
		} finally {
			scanning = false;
		}
	}

	function suggestDaemonName(host: string, source: string): string {
		const m = /tcp:\/\/([^:]+):/.exec(host);
		if (m) {
			return `node-${m[1]}`;
		}
		if (host.startsWith('unix://')) {
			return source === 'local-socket' ? 'local-docker' : host.replace('unix://', '');
		}
		return `docker-${source}`;
	}

	function guessAdvertisedIp(host: string): string {
		const m = /tcp:\/\/(\d+\.\d+\.\d+\.\d+):/.exec(host);
		if (m) return m[1];
		// Local unix socket daemon — the panel host's external IP isn't known
		// client-side; leave empty and let the operator fill it in.
		return '';
	}

	async function addDetectedDaemon(d: DetectedDaemon) {
		addingDaemonHost = d.host;
		try {
			await rpcClient.node.createNode({
				name: d.name.trim() || suggestDaemonName(d.host, d.source),
				host: d.host,
				advertisedIp: d.advertisedIp.trim(),
				tlsEnabled: false,
				tlsSkipVerify: false,
				tlsCaCert: '',
				tlsCert: '',
				tlsKey: '',
				maxMemoryMb: BigInt(0),
				maxServers: 0,
				enabled: true
			});
			d.alreadyRegistered = true;
			toast.success(`Node "${d.name}" added from auto-detect (${d.host})`);
			await loadNodes();
			// Close the prompt once every found daemon has been registered or skipped.
			if (detectedDaemons.every((x) => x.alreadyRegistered)) {
				showDetectedDialog = false;
			}
		} catch (error: unknown) {
			toast.error(
				`Failed to add node: ${error instanceof Error ? error.message : 'Unknown error'}`
			);
		} finally {
			addingDaemonHost = null;
		}
	}

	async function handlePingNode(nodeId: string) {
		pingingNodeId = nodeId;
		try {
			const res = await rpcClient.node.pingNode({ id: nodeId });
			pingLatencies[nodeId] = {
				latency: Number(res.latencyMs),
				status: res.status,
				message: res.message
			};
			if (res.success) {
				toast.success(`Node responded in ${res.latencyMs}ms`);
			} else {
				toast.error(`Node ping failed: ${res.message}`);
			}
			await loadNodes();
		} catch (error: unknown) {
			toast.error(`Ping failed: ${error instanceof Error ? error.message : 'Unknown error'}`);
		} finally {
			pingingNodeId = null;
		}
	}

	async function handleCreateNode() {
		if (!newNode.name.trim()) {
			toast.error('Node name is required');
			return;
		}
		if (!newNode.host.trim()) {
			toast.error('Docker host URL is required');
			return;
		}
		const maxMemoryMb = parseCapacity(newNodeMemoryText);
		const maxServers = parseCapacity(newNodeServersText);
		if (maxMemoryMb === null || maxServers === null) {
			toast.error('Memory and server limits must be whole numbers, or blank for unlimited');
			return;
		}

		isSaving = true;
		try {
			await rpcClient.node.createNode({
				name: newNode.name.trim(),
				host: newNode.host.trim(),
				advertisedIp: newNode.advertisedIp.trim(),
				tlsEnabled: newNode.tlsEnabled,
				tlsSkipVerify: newNode.tlsSkipVerify,
				tlsCaCert: newNode.tlsCaCert,
				tlsCert: newNode.tlsCert,
				tlsKey: newNode.tlsKey,
				maxMemoryMb: BigInt(maxMemoryMb),
				maxServers,
				enabled: newNode.enabled
			});

			toast.success(`Node "${newNode.name}" added`);
			showAddDialog = false;
			// Reset form
			newNode = {
				name: '',
				host: 'tcp://',
				advertisedIp: '',
				tlsEnabled: false,
				tlsSkipVerify: false,
				tlsCaCert: '',
				tlsCert: '',
				tlsKey: '',
				maxMemoryMb: 0,
				maxServers: 0,
				enabled: true
			};
			newNodeMemoryText = '0';
			newNodeServersText = '0';
			await loadNodes();
		} catch (error: unknown) {
			toast.error(
				`Failed to add node: ${error instanceof Error ? error.message : 'Unknown error'}`
			);
		} finally {
			isSaving = false;
		}
	}

	function focusEditedNodeTrigger(nodeId: string) {
		const editButtons = settingsRoot?.querySelectorAll<HTMLElement>('[data-node-edit]') ?? [];
		for (const button of editButtons) {
			if (button.dataset.nodeEdit === nodeId) {
				button.focus();
				return;
			}
		}
		// The node may have been renamed out of the list or otherwise removed.
		// Fall back to a stable action rather than leaving focus on <body>.
		settingsRoot?.querySelector<HTMLElement>('[data-node-add]')?.focus();
	}

	function openEditNode(node: Node) {
		if (demoMode) {
			toast.error(EDIT_NODE_REFUSAL);
			return;
		}
		editTriggerNodeId = node.id;
		// TLS secrets are redacted on read. Never copy whatever the response
		// carries into editable state: an empty value means "unchanged", and a
		// non-empty placeholder is not real credential material either.
		tlsReplaceIntent = 'unchanged';
		editingNode = {
			id: node.id,
			name: node.name,
			host: node.host,
			advertisedIp: node.advertisedIp,
			tlsEnabled: node.tlsEnabled,
			tlsSkipVerify: node.tlsSkipVerify,
			tlsCaCert: '',
			tlsCert: '',
			tlsKey: '',
			maxMemoryMb: Number(node.maxMemoryMb),
			maxServers: node.maxServers,
			enabled: node.enabled
		};
		editMemoryText = String(Number(node.maxMemoryMb));
		editServersText = String(node.maxServers);
		showEditDialog = true;
	}

	function cancelTlsReplacement() {
		tlsReplaceIntent = 'unchanged';
		if (editingNode) {
			editingNode.tlsCaCert = '';
			editingNode.tlsCert = '';
			editingNode.tlsKey = '';
		}
	}

	async function handleUpdateNode() {
		if (demoMode) {
			toast.error(EDIT_NODE_REFUSAL);
			return;
		}
		if (!editingNode) return;
		if (!editingNode.name.trim()) {
			toast.error('Node name is required');
			return;
		}
		if (!editingNode.host.trim()) {
			toast.error('Docker host URL is required');
			return;
		}
		const maxMemoryMb = parseCapacity(editMemoryText);
		const maxServers = parseCapacity(editServersText);
		if (maxMemoryMb === null || maxServers === null) {
			toast.error('Memory and server limits must be whole numbers, or blank for unlimited');
			return;
		}
		if (hasTlsReplacementErrors(tlsErrors)) {
			toast.error('Provide every TLS credential to replace them, or keep the stored values');
			return;
		}

		const updatedNodeId = editTriggerNodeId ?? editingNode.id;
		isSaving = true;
		try {
			await rpcClient.node.updateNode({
				id: updatedNodeId,
				name: editingNode.name.trim(),
				host: editingNode.host.trim(),
				advertisedIp: editingNode.advertisedIp.trim(),
				...buildTlsUpdate(editingNode, tlsReplaceIntent),
				maxMemoryMb: BigInt(maxMemoryMb),
				maxServers,
				enabled: editingNode.enabled
			});

			toast.success(`Node "${editingNode.name}" updated`);
			showEditDialog = false;
			editingNode = null;
			await loadNodes();
			// The list was rebuilt, so the trigger that existed at open is gone.
			// Wait for the refreshed tiles, then return focus to the same node.
			await tick();
			focusEditedNodeTrigger(updatedNodeId);
		} catch (error: unknown) {
			toast.error(
				`Failed to update node: ${error instanceof Error ? error.message : 'Unknown error'}`
			);
		} finally {
			isSaving = false;
		}
	}

	let pendingDelete = $state<Node | null>(null);
	let confirmOpen = $state(false);

	async function handleDeleteNode(node: Node) {
		if (demoMode) {
			toast.error(DELETE_NODE_REFUSAL);
			return;
		}
		if (node.isLocal) {
			toast.error('Local Docker daemon cannot be deleted');
			return;
		}

		if (node.serverCount > 0) {
			toast.error(`Cannot delete node: ${node.serverCount} servers are assigned to it`);
			return;
		}

		pendingDelete = node;
		confirmOpen = true;
	}

	async function confirmDeleteNode() {
		if (demoMode) {
			toast.error(DELETE_NODE_REFUSAL);
			return;
		}
		const node = pendingDelete;
		if (!node) return;
		try {
			await rpcClient.node.deleteNode({ id: node.id });
			toast.success(`Node "${node.name}" deleted`);
			await loadNodes();
		} catch (error: unknown) {
			toast.error(
				`Failed to delete node: ${error instanceof Error ? error.message : 'Unknown error'}`
			);
		} finally {
			pendingDelete = null;
		}
	}

	type NodeStatusTag = { label: string; type: 'green' | 'red' | 'gray' };

	function getNodeStatusTag(status: NodeStatus): NodeStatusTag {
		switch (status) {
			case NodeStatus.ONLINE:
				return { label: 'Online', type: 'green' };
			case NodeStatus.ERROR:
				return { label: 'Error', type: 'red' };
			case NodeStatus.OFFLINE:
				return { label: 'Offline', type: 'gray' };
			default:
				return { label: 'Unknown', type: 'gray' };
		}
	}

	function formatMemory(mb: number | bigint): string {
		const val = Number(mb);
		if (val <= 0) return '0 MB';
		if (val >= 1024) {
			return `${(val / 1024).toFixed(1)} GB`;
		}
		return `${val} MB`;
	}

	// Effective memory ceiling for a node: an explicit max wins, otherwise the
	// daemon-reported host total is the best available bound.
	function memoryCap(node: Node): number {
		const max = Number(node.maxMemoryMb);
		return max > 0 ? max : Number(node.totalMemoryMb);
	}

	function memoryPercent(node: Node): number {
		const cap = memoryCap(node);
		if (cap <= 0) return 0;
		return Math.min(100, Math.round((Number(node.allocatedMemoryMb) / cap) * 100));
	}

	function getAvailableMemory(node: Node): { text: string; state: 'ok' | 'full' | 'unknown' } {
		const available = Number(node.availableMemoryMb);
		const max = Number(node.maxMemoryMb);
		const total = Number(node.totalMemoryMb);
		const allocated = Number(node.allocatedMemoryMb);

		if (available > 0) return { text: formatMemory(available), state: 'ok' };
		if (max > 0 && max <= allocated) return { text: '0 MB', state: 'full' };
		if (total > 0 && total <= allocated) return { text: '0 MB', state: 'full' };
		if (max > 0) return { text: formatMemory(max - allocated), state: 'ok' };
		return { text: 'Dynamic', state: 'unknown' };
	}

	const nodeSummary = $derived.by(() => {
		let online = 0;
		let runningServers = 0;
		let totalServers = 0;
		let allocatedMemoryMb = 0;

		for (const node of nodes) {
			if (node.status === NodeStatus.ONLINE) online += 1;
			runningServers += node.runningCount;
			totalServers += node.serverCount;
			allocatedMemoryMb += Number(node.allocatedMemoryMb);
		}

		return { total: nodes.length, online, runningServers, totalServers, allocatedMemoryMb };
	});
</script>

<div bind:this={settingsRoot} class="space-y-4">
	<!-- Header panel: section title, node actions, and cluster summary -->
	<CarbonTile class="overflow-hidden rounded-none !border-border !bg-card !p-0">
		<div class="flex flex-col gap-4 p-5 sm:flex-row sm:items-start sm:justify-between">
			<div class="min-w-0">
				<div class="flex items-center gap-2">
					<Layers class="h-4 w-4 shrink-0 text-accent-text" />
					<h2 class="truncate font-sans text-base font-semibold text-foreground">
						Docker Daemons & Nodes
					</h2>
				</div>
				<p class="mt-1 max-w-2xl font-sans text-xs text-muted-foreground">
					Configure multiple remote Docker daemons for distributed container execution and load
					balancing.
				</p>
			</div>
			<div class="flex flex-wrap items-center gap-2">
				<CarbonButton
					kind="secondary"
					size="md"
					class="justify-center"
					onclick={handleAutoDetect}
					disabled={loading || scanning}
					title="Scan local network interfaces for active Docker daemons"
				>
					<Radio class="h-4 w-4 {scanning ? 'animate-pulse' : ''}" />
					<span>{scanning ? 'Scanning…' : 'Auto-detect'}</span>
				</CarbonButton>
				<CarbonButton
					kind="secondary"
					size="md"
					class="justify-center"
					onclick={loadNodes}
					disabled={loading}
				>
					<RefreshCw class="h-4 w-4 {loading ? 'animate-spin' : ''}" />
					<span>Refresh</span>
				</CarbonButton>
				{#if demoMode}
					<p class="max-w-xs font-sans text-xs text-muted-foreground" data-demo-add-node-refusal>
						{ADD_NODE_REFUSAL}
					</p>
				{:else}
					<CarbonButton
						kind="primary"
						size="md"
						class="justify-center"
						data-node-add
						onclick={() => (showAddDialog = true)}
					>
						<Plus class="h-4 w-4" />
						<span>Add Docker node</span>
					</CarbonButton>
				{/if}
			</div>
		</div>

		{#if !loading}
			<!-- One-line cluster summary; 1px gaps paint the dividers -->
			<div class="grid grid-cols-2 gap-px border-t border-border bg-secondary sm:grid-cols-4">
				<div class="bg-card px-5 py-3">
					<p class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase">
						Nodes
					</p>
					<p class="mt-0.5 font-mono text-base font-semibold text-foreground">
						{nodeSummary.total}
					</p>
				</div>
				<div class="bg-card px-5 py-3">
					<p class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase">
						Online
					</p>
					<p class="mt-0.5 font-mono text-base font-semibold text-success-text">
						{nodeSummary.online}
						<span class="text-sm text-muted-foreground">/ {nodeSummary.total}</span>
					</p>
				</div>
				<div class="bg-card px-5 py-3">
					<p class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase">
						Running Servers
					</p>
					<p class="mt-0.5 font-mono text-base font-semibold text-foreground">
						{nodeSummary.runningServers}
						<span class="text-sm text-muted-foreground">/ {nodeSummary.totalServers}</span>
					</p>
				</div>
				<div class="bg-card px-5 py-3">
					<p class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase">
						Allocated RAM
					</p>
					<p class="mt-0.5 font-mono text-base font-semibold text-foreground">
						{formatMemory(nodeSummary.allocatedMemoryMb)}
					</p>
				</div>
			</div>
		{/if}
	</CarbonTile>

	<!-- Nodes List -->
	{#if loading}
		<CarbonTile class="rounded-none !border-border !bg-card !p-0">
			<div class="flex items-center justify-center px-5 py-16">
				<CarbonInlineLoading description="Loading Docker nodes…" />
			</div>
		</CarbonTile>
	{:else if nodes.length === 0}
		<CarbonTile class="rounded-none !border-border !bg-card !p-0">
			<div class="flex flex-col items-center justify-center gap-4 px-5 py-16 text-center">
				<div class="flex h-12 w-12 items-center justify-center border border-border bg-background">
					<Server class="h-6 w-6 text-muted-foreground" />
				</div>
				<div class="space-y-1">
					<h3 class="font-sans text-base font-semibold text-foreground">No Docker nodes found</h3>
					<p class="mx-auto max-w-md font-sans text-xs text-muted-foreground">
						Add a remote Docker host to scale servers across multiple physical machines, or
						auto-detect daemons listening on your local network.
					</p>
					{#if demoMode}
						<p
							class="mx-auto max-w-md font-sans text-xs text-muted-foreground"
							data-demo-node-management-refusal
						>
							{NODE_MANAGEMENT_REFUSAL}
						</p>
					{/if}
				</div>
				<div class="flex flex-wrap items-center justify-center gap-2">
					<CarbonButton
						kind="tertiary"
						size="md"
						class="justify-center"
						onclick={handleAutoDetect}
						disabled={scanning}
					>
						<Radio class="h-4 w-4 {scanning ? 'animate-pulse' : ''}" />
						<span>{scanning ? 'Scanning…' : 'Auto-detect daemons'}</span>
					</CarbonButton>
					{#if !demoMode}
						<CarbonButton
							kind="primary"
							size="md"
							class="justify-center"
							onclick={() => (showAddDialog = true)}
						>
							<Plus class="h-4 w-4" />
							<span>Add Docker node</span>
						</CarbonButton>
					{/if}
				</div>
			</div>
		</CarbonTile>
	{:else}
		<div class="motion-stagger grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
			{#each nodes as node (node.id)}
				{@const statusTag = getNodeStatusTag(node.status)}
				{@const pingInfo = pingLatencies[node.id]}
				{@const available = getAvailableMemory(node)}
				{@const capMb = memoryCap(node)}
				{@const usedPercent = memoryPercent(node)}
				{@const pingFailed =
					pingInfo?.status === NodeStatus.ERROR || pingInfo?.status === NodeStatus.OFFLINE}

				<CarbonTile
					class="flex h-full flex-col rounded-none !border-border !bg-card !p-0 transition-colors hover:!border-[var(--button-secondary-hover)]"
				>
					<!-- Identity -->
					<div class="px-5 pt-4">
						<div class="flex items-start justify-between gap-3">
							<h3
								class="min-w-0 flex-1 truncate font-sans text-sm font-semibold text-foreground"
								title={node.name}
							>
								{node.name}
							</h3>
							<CarbonTag type={statusTag.type} size="sm">{statusTag.label}</CarbonTag>
						</div>
						<div class="mt-1 flex items-center justify-between gap-2">
							<p
								class="min-w-0 flex-1 truncate font-mono text-[11px] text-muted-foreground"
								title={node.host}
							>
								{node.host}
							</p>
							<div class="flex shrink-0 items-center gap-1">
								{#if node.isLocal}
									<CarbonTag type="gray" size="sm">Local</CarbonTag>
								{/if}
								{#if !node.enabled}
									<CarbonTag type="warm-gray" size="sm">Disabled</CarbonTag>
								{/if}
							</div>
						</div>
					</div>

					<!-- Metrics -->
					<div class="flex flex-1 flex-col px-5 pt-4">
						<div class="grid grid-cols-1 gap-x-4 gap-y-3 min-[380px]:grid-cols-2">
							<div class="min-w-0">
								<p
									class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase"
								>
									Servers
								</p>
								<p
									class="mt-0.5 flex flex-wrap items-baseline gap-x-1.5 font-mono text-sm text-foreground"
								>
									<span class="whitespace-nowrap">{node.runningCount} / {node.serverCount}</span>
									{#if node.maxServers > 0}
										<span class="text-[11px] whitespace-nowrap text-muted-foreground">
											MAX {node.maxServers}
										</span>
									{/if}
								</p>
							</div>

							<div class="min-w-0">
								<p
									class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase"
								>
									Allocated RAM
								</p>
								<p
									class="mt-0.5 flex flex-wrap items-baseline gap-x-1.5 font-mono text-sm text-foreground"
								>
									<span class="whitespace-nowrap">{formatMemory(node.allocatedMemoryMb)}</span>
									{#if capMb > 0}
										<span class="text-[11px] whitespace-nowrap text-muted-foreground">
											/ {formatMemory(capMb)}
										</span>
									{/if}
								</p>
							</div>

							<div class="min-w-0">
								<p
									class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase"
								>
									Available RAM
								</p>
								<p
									class="mt-0.5 font-mono text-sm whitespace-nowrap {available.state === 'full'
										? 'text-destructive-text'
										: available.state === 'ok'
											? 'text-success-text'
											: 'text-muted-foreground'}"
								>
									{available.text}{available.state === 'full' ? ' (full)' : ''}
								</p>
							</div>

							<div class="min-w-0">
								<p
									class="font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase"
								>
									TLS
								</p>
								<p class="mt-0.5 flex flex-wrap items-baseline gap-x-1.5 font-mono text-sm">
									<span
										class="whitespace-nowrap {node.tlsEnabled
											? 'text-success-text'
											: 'text-muted-foreground'}"
									>
										{node.tlsEnabled ? 'Enabled' : 'Off'}
									</span>
									{#if node.tlsEnabled && node.tlsSkipVerify}
										<span class="text-[11px] whitespace-nowrap text-warning-text">SKIP VERIFY</span>
									{/if}
								</p>
							</div>

							<div class="min-w-0 min-[380px]:col-span-2">
								<div class="flex items-baseline justify-between gap-3">
									<p
										class="shrink-0 font-mono text-[11px] leading-4 tracking-wider text-muted-foreground uppercase"
									>
										Advertised IP
									</p>
									<p
										class="min-w-0 truncate font-mono text-[13px] {node.advertisedIp
											? 'text-foreground'
											: 'text-muted-foreground'}"
										title={node.advertisedIp || 'Not set'}
									>
										{node.advertisedIp || 'Not set'}
									</p>
								</div>
							</div>
						</div>

						<!-- Sharp capacity bar for the memory ceiling -->
						{#if capMb > 0}
							<div
								class="mt-3 h-1 w-full overflow-hidden bg-secondary"
								role="progressbar"
								aria-label="{node.name} allocated memory"
								aria-valuemin="0"
								aria-valuemax="100"
								aria-valuenow={usedPercent}
							>
								<div
									class="h-full {usedPercent >= 100
										? 'bg-destructive'
										: 'bg-primary'} transition-[width] duration-[var(--motion-slow)] ease-[var(--ease-out-quart)]"
									style="width: {usedPercent}%"
								></div>
							</div>
						{/if}

						{#if pingInfo}
							<p
								class="mt-2.5 font-mono text-[11px] tracking-wider uppercase {pingFailed
									? 'text-destructive-text'
									: 'text-accent-text'}"
							>
								Last ping {pingInfo.latency} ms
							</p>
						{/if}
					</div>

					<!-- Footer actions, pinned to the bottom of the tile -->
					<div
						class="mt-auto flex items-center justify-between gap-2 border-t border-border px-4 py-1.5"
					>
						<CarbonButton
							kind="ghost"
							size="md"
							class="justify-center"
							onclick={() => handlePingNode(node.id)}
							disabled={pingingNodeId === node.id}
							title="Ping {node.name}"
						>
							{#if pingingNodeId === node.id}
								<Loader2 class="h-4 w-4 animate-spin" />
								<span>Pinging…</span>
							{:else}
								<Activity class="h-4 w-4" />
								<span>Ping</span>
							{/if}
						</CarbonButton>

						<div class="flex items-center gap-1">
							<CarbonButton
								kind="ghost"
								iconOnly
								data-node-edit={node.id}
								onclick={() => openEditNode(node)}
								title="Edit node"
								aria-label="Edit {node.name}"
							>
								<Edit class="h-4 w-4" />
							</CarbonButton>
							{#if !node.isLocal}
								<CarbonButton
									kind="ghost"
									iconOnly
									class="hover:text-destructive-text"
									onclick={() => handleDeleteNode(node)}
									title="Delete node"
									aria-label="Delete {node.name}"
								>
									<Trash2 class="h-4 w-4" />
								</CarbonButton>
							{/if}
						</div>
					</div>
				</CarbonTile>
			{/each}
		</div>
	{/if}
</div>

<!-- Detected Daemons Dialog (auto-detect results pending registration) -->
<CarbonModal
	bind:open={showDetectedDialog}
	title="Docker daemons detected"
	description="Reachable Docker daemons found on this host's network. Register the ones the placement engine should use; names, IPs, and limits can be changed later."
	size="xl"
	hasFooter={false}
	restoreFocusTo={detectedDialogTrigger}
>
	<div class="max-h-[50vh] space-y-3 overflow-y-auto">
		{#each detectedDaemons as d (d.host)}
			<div class="space-y-2 rounded-none border border-border bg-card p-3">
				<div class="flex items-center justify-between gap-2">
					<div class="min-w-0">
						<div class="flex items-center gap-2">
							<CheckCircle2 class="h-4 w-4 shrink-0 text-success-text" />
							<span class="truncate font-mono text-xs text-foreground" title={d.host}>
								{d.host}
							</span>
						</div>
						<p class="mt-0.5 text-xs text-muted-foreground" data-detected-meta>
							{#if d.latencyMs > 0}responded in {d.latencyMs} ms · {d.source}{:else}{d.source}{/if}
						</p>
					</div>
					<CarbonButton
						size="sm"
						kind="primary"
						onclick={() => addDetectedDaemon(d)}
						disabled={d.alreadyRegistered || addingDaemonHost !== null}
					>
						{#if addingDaemonHost === d.host}
							<Loader2 class="h-4 w-4 animate-spin" />
							Adding…
						{:else if d.alreadyRegistered}
							Added
						{:else}
							<Plus class="h-4 w-4" />
							Add
						{/if}
					</CarbonButton>
				</div>
				{#if !d.alreadyRegistered}
					<div class="grid grid-cols-1 gap-2 sm:grid-cols-2">
						<CarbonTextInput
							id="det-name-{d.host}"
							label="Node name"
							class="text-xs [&_input]:h-8 [&_input]:text-xs [&_label]:text-xs"
							bind:value={d.name}
							disabled={addingDaemonHost !== null}
						/>
						<CarbonTextInput
							id="det-ip-{d.host}"
							label="Advertised IP"
							class="text-xs [&_input]:h-8 [&_input]:text-xs [&_label]:text-xs"
							placeholder="e.g. 192.168.1.10"
							bind:value={d.advertisedIp}
							disabled={addingDaemonHost !== null}
						/>
					</div>
				{/if}
			</div>
		{/each}
	</div>
	{#snippet footer()}
		<div class="flex justify-end p-4">
			<CarbonButton kind="secondary" size="md" onclick={() => (showDetectedDialog = false)}>
				{#if detectedDaemons.some((d) => !d.alreadyRegistered)}
					Skip for now
				{:else}
					Close
				{/if}
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>

<!-- Add Node Dialog -->
<CarbonModal
	bind:open={showAddDialog}
	title="Add Docker Daemon Node"
	description="Connect an external Docker daemon host via TCP socket or unix pipe."
	size="lg"
	hasFooter={false}
>
	<div class="space-y-4">
		<CarbonTextInput
			id="node-name"
			label="Node Name *"
			placeholder="e.g. worker-1"
			bind:value={newNode.name}
			disabled={isSaving}
			class="[&_input]:bg-card"
		/>

		<CarbonTextInput
			id="node-host"
			label="Docker Host URL *"
			placeholder="tcp://192.168.0.102:2376 or unix:///var/run/docker.sock"
			bind:value={newNode.host}
			disabled={isSaving}
			helperText="Ensure Docker daemon on the host is listening on this socket/address."
			class="[&_input]:bg-card"
		/>

		<CarbonTextInput
			id="node-adv-ip"
			label="Advertised IP Address"
			placeholder="e.g. 192.168.0.102"
			bind:value={newNode.advertisedIp}
			disabled={isSaving}
			helperText="External IP address that players connect to when servers run on this node."
			class="[&_input]:bg-card"
		/>

		<div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
			<CarbonTextInput
				id="node-max-mem"
				label="Max Memory Limit (MB)"
				type="number"
				min={0}
				step={1024}
				placeholder="0 = Unlimited"
				bind:value={newNodeMemoryText}
				error={newMemoryError}
				disabled={isSaving}
				class="[&_input]:bg-card"
			/>
			<CarbonTextInput
				id="node-max-srv"
				label="Max Server Containers"
				type="number"
				min={0}
				placeholder="0 = Unlimited"
				bind:value={newNodeServersText}
				error={newServersError}
				disabled={isSaving}
				class="[&_input]:bg-card"
			/>
		</div>

		<div class="flex items-center justify-between rounded-none border border-border bg-card p-3">
			<div class="space-y-0.5 pr-4">
				<label for="node-enabled" class="font-sans text-sm text-foreground">Enable Node</label>
				<p class="text-xs text-muted-foreground">
					Allow placement engine to assign servers to this Docker node.
				</p>
			</div>
			<input
				id="node-enabled"
				type="checkbox"
				class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
				bind:checked={newNode.enabled}
				disabled={isSaving}
			/>
		</div>

		<div class="space-y-3 rounded-none border border-border bg-card p-3">
			<div class="flex items-center justify-between gap-4">
				<div class="space-y-0.5">
					<label for="node-tls" class="font-sans text-sm text-foreground">TLS Authentication</label>
					<p class="text-xs text-muted-foreground">
						Use client certificates for mutual TLS docker daemon auth.
					</p>
				</div>
				<input
					id="node-tls"
					type="checkbox"
					class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
					bind:checked={newNode.tlsEnabled}
					disabled={isSaving}
				/>
			</div>

			{#if newNode.tlsEnabled}
				<div class="space-y-3 border-t border-border pt-3">
					<div class="flex items-center justify-between gap-4">
						<label for="node-skip-verify" class="text-xs text-muted-foreground">
							Skip TLS Certificate Verification
						</label>
						<input
							id="node-skip-verify"
							type="checkbox"
							class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
							bind:checked={newNode.tlsSkipVerify}
							disabled={isSaving}
						/>
					</div>

					<div class="space-y-1">
						<label for="node-ca-cert" class="text-xs text-muted-foreground">
							CA Certificate (PEM)
						</label>
						<textarea
							id="node-ca-cert"
							placeholder="-----BEGIN CERTIFICATE-----&#10;..."
							bind:value={newNode.tlsCaCert}
							disabled={isSaving}
							class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
						></textarea>
					</div>

					<div class="space-y-1">
						<label for="node-cert" class="text-xs text-muted-foreground">
							Client Certificate (PEM)
						</label>
						<textarea
							id="node-cert"
							placeholder="-----BEGIN CERTIFICATE-----&#10;..."
							bind:value={newNode.tlsCert}
							disabled={isSaving}
							class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
						></textarea>
					</div>

					<div class="space-y-1">
						<label for="node-key" class="text-xs text-muted-foreground">
							Client Private Key (PEM)
						</label>
						<textarea
							id="node-key"
							placeholder="-----BEGIN RSA PRIVATE KEY-----&#10;..."
							bind:value={newNode.tlsKey}
							disabled={isSaving}
							class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
						></textarea>
					</div>
				</div>
			{/if}
		</div>
	</div>
	{#snippet footer()}
		<div class="flex w-full items-center justify-end">
			<CarbonButton
				kind="secondary"
				size="lg"
				class="w-1/2 justify-center rounded-none"
				onclick={() => (showAddDialog = false)}
				disabled={isSaving}
			>
				Cancel
			</CarbonButton>
			<CarbonButton
				kind="primary"
				size="lg"
				class="w-1/2 justify-center rounded-none"
				onclick={handleCreateNode}
				disabled={isSaving || newMemoryError !== '' || newServersError !== ''}
			>
				{#if isSaving}
					<Loader2 class="h-4 w-4 animate-spin" />
					Adding…
				{:else}
					Add node
				{/if}
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>

<!-- Edit Node Dialog -->
<CarbonModal
	bind:open={showEditDialog}
	title="Edit Docker Daemon Node"
	description="Update host, capacity limits, or TLS configuration for this node."
	size="lg"
	hasFooter={false}
>
	{#if editingNode}
		<div class="space-y-4">
			<CarbonTextInput
				id="edit-node-name"
				label="Node Name *"
				bind:value={editingNode.name}
				disabled={isSaving}
				class="[&_input]:bg-card"
			/>

			<CarbonTextInput
				id="edit-node-host"
				label="Docker Host URL *"
				bind:value={editingNode.host}
				disabled={isSaving}
				class="[&_input]:bg-card"
			/>

			<CarbonTextInput
				id="edit-node-adv-ip"
				label="Advertised IP Address"
				placeholder="e.g. 192.168.0.102"
				bind:value={editingNode.advertisedIp}
				disabled={isSaving}
				class="[&_input]:bg-card"
			/>

			<div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
				<CarbonTextInput
					id="edit-node-max-mem"
					label="Max Memory Limit (MB)"
					type="number"
					min={0}
					step={1024}
					placeholder="0 = Unlimited"
					bind:value={editMemoryText}
					error={editMemoryError}
					disabled={isSaving}
					class="[&_input]:bg-card"
				/>
				<CarbonTextInput
					id="edit-node-max-srv"
					label="Max Server Containers"
					type="number"
					min={0}
					placeholder="0 = Unlimited"
					bind:value={editServersText}
					error={editServersError}
					disabled={isSaving}
					class="[&_input]:bg-card"
				/>
			</div>

			<div class="flex items-center justify-between rounded-none border border-border bg-card p-3">
				<div class="space-y-0.5 pr-4">
					<label for="edit-node-enabled" class="font-sans text-sm text-foreground">
						Enable Node
					</label>
					<p class="text-xs text-muted-foreground">
						Allow placement engine to assign servers to this Docker node.
					</p>
				</div>
				<input
					id="edit-node-enabled"
					type="checkbox"
					class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
					checked={editingNode.enabled}
					onchange={(e) => {
						if (editingNode) editingNode.enabled = e.currentTarget.checked;
					}}
					disabled={isSaving}
				/>
			</div>

			<div class="space-y-3 rounded-none border border-border bg-card p-3">
				<div class="flex items-center justify-between gap-4">
					<div class="space-y-0.5">
						<label for="edit-node-tls" class="font-sans text-sm text-foreground">
							TLS Authentication
						</label>
						<p class="text-xs text-muted-foreground">
							Use client certificates for mutual TLS auth.
						</p>
					</div>
					<input
						id="edit-node-tls"
						type="checkbox"
						class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
						checked={editingNode.tlsEnabled}
						onchange={(e) => {
							if (editingNode) editingNode.tlsEnabled = e.currentTarget.checked;
						}}
						disabled={isSaving}
					/>
				</div>

				{#if editingNode.tlsEnabled}
					<div class="space-y-3 border-t border-border pt-3">
						<div class="flex items-center justify-between gap-4">
							<label for="edit-node-skip-verify" class="text-xs text-muted-foreground">
								Skip TLS Certificate Verification
							</label>
							<input
								id="edit-node-skip-verify"
								type="checkbox"
								class="focus-ring h-4 w-4 shrink-0 cursor-pointer accent-primary"
								checked={editingNode.tlsSkipVerify}
								onchange={(e) => {
									if (editingNode) editingNode.tlsSkipVerify = e.currentTarget.checked;
								}}
								disabled={isSaving}
							/>
						</div>

						<div class="space-y-2 rounded-none border border-border bg-card p-3">
							<div class="flex flex-wrap items-center justify-between gap-2">
								<div class="min-w-0 space-y-0.5">
									<p class="text-xs text-muted-foreground">TLS client credentials</p>
									<p class="text-xs text-muted-foreground">
										{#if tlsReplaceIntent === 'unchanged'}
											Stored on the server and never displayed. Saving without a replacement keeps
											them.
										{:else}
											All three values are required. Replacing overwrites every stored credential.
										{/if}
									</p>
								</div>
								{#if tlsReplaceIntent === 'unchanged'}
									<CarbonButton
										kind="tertiary"
										size="sm"
										onclick={() => (tlsReplaceIntent = 'replace')}
										disabled={isSaving}
									>
										Replace TLS credentials
									</CarbonButton>
								{:else}
									<CarbonButton
										kind="secondary"
										size="sm"
										onclick={cancelTlsReplacement}
										disabled={isSaving}
									>
										Cancel replacement
									</CarbonButton>
								{/if}
							</div>

							{#if tlsReplaceIntent === 'replace'}
								<div class="space-y-3 border-t border-border pt-3">
									<div class="space-y-1">
										<label for="edit-node-ca-cert" class="text-xs text-muted-foreground">
											CA Certificate (PEM)
										</label>
										<textarea
											id="edit-node-ca-cert"
											placeholder="-----BEGIN CERTIFICATE-----&#10;..."
											bind:value={editingNode.tlsCaCert}
											disabled={isSaving}
											aria-invalid={tlsErrors.tlsCaCert !== ''}
											aria-describedby={tlsErrors.tlsCaCert ? 'edit-node-ca-cert-error' : undefined}
											class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
										></textarea>
										{#if tlsErrors.tlsCaCert}
											<p
												id="edit-node-ca-cert-error"
												role="alert"
												class="text-xs text-destructive-text"
											>
												{tlsErrors.tlsCaCert}
											</p>
										{/if}
									</div>

									<div class="space-y-1">
										<label for="edit-node-cert" class="text-xs text-muted-foreground">
											Client Certificate (PEM)
										</label>
										<textarea
											id="edit-node-cert"
											placeholder="-----BEGIN CERTIFICATE-----&#10;..."
											bind:value={editingNode.tlsCert}
											disabled={isSaving}
											aria-invalid={tlsErrors.tlsCert !== ''}
											aria-describedby={tlsErrors.tlsCert ? 'edit-node-cert-error' : undefined}
											class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
										></textarea>
										{#if tlsErrors.tlsCert}
											<p
												id="edit-node-cert-error"
												role="alert"
												class="text-xs text-destructive-text"
											>
												{tlsErrors.tlsCert}
											</p>
										{/if}
									</div>

									<div class="space-y-1">
										<label for="edit-node-key" class="text-xs text-muted-foreground">
											Client Private Key (PEM)
										</label>
										<textarea
											id="edit-node-key"
											placeholder="-----BEGIN RSA PRIVATE KEY-----&#10;..."
											bind:value={editingNode.tlsKey}
											disabled={isSaving}
											aria-invalid={tlsErrors.tlsKey !== ''}
											aria-describedby={tlsErrors.tlsKey ? 'edit-node-key-error' : undefined}
											class="focus-ring h-16 w-full resize-none rounded-none border border-border bg-background px-4 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-border"
										></textarea>
										{#if tlsErrors.tlsKey}
											<p
												id="edit-node-key-error"
												role="alert"
												class="text-xs text-destructive-text"
											>
												{tlsErrors.tlsKey}
											</p>
										{/if}
									</div>
								</div>
							{/if}
						</div>
					</div>
				{/if}
			</div>
		</div>
	{/if}
	{#snippet footer()}
		<div class="flex w-full items-center justify-end">
			<CarbonButton
				kind="secondary"
				size="lg"
				class="w-1/2 justify-center rounded-none"
				onclick={() => (showEditDialog = false)}
				disabled={isSaving}
			>
				Cancel
			</CarbonButton>
			<CarbonButton
				kind="primary"
				size="lg"
				class="w-1/2 justify-center rounded-none"
				onclick={handleUpdateNode}
				disabled={isSaving ||
					editMemoryError !== '' ||
					editServersError !== '' ||
					hasTlsReplacementErrors(tlsErrors)}
			>
				{#if isSaving}
					<Loader2 class="h-4 w-4 animate-spin" />
					Saving…
				{:else}
					Save changes
				{/if}
			</CarbonButton>
		</div>
	{/snippet}
</CarbonModal>
<CarbonConfirm
	bind:open={confirmOpen}
	title="Delete Docker node?"
	message="The node is removed from the panel. Containers on it are left untouched."
	confirmLabel="Delete node"
	danger
	onconfirm={confirmDeleteNode}
	onclose={() => (pendingDelete = null)}
>
	{#snippet details()}
		{#if pendingDelete}{pendingDelete.name}{/if}
	{/snippet}
</CarbonConfirm>
