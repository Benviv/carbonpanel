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
	import { onDestroy, tick, untrack } from 'svelte';
	import { rpcClient, silentCallOptions, wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { isPublicDemoSession } from '$lib/api/panel-session';
	import { inlineRpcMessage } from '$lib/api/rpc-error';
	import { create } from '@bufbuild/protobuf';
	import type { Server } from '$lib/proto/carbonpanel/v1/common_pb';
	import { ServerStatus } from '$lib/proto/carbonpanel/v1/common_pb';
	import type { LogEntry } from '$lib/proto/carbonpanel/v1/server_pb';
	import {
		GetServerLogsRequestSchema,
		ClearServerLogsRequestSchema,
		SendCommandRequestSchema,
		UploadToMCLogsRequestSchema
	} from '$lib/proto/carbonpanel/v1/server_pb';
	import { ResizablePaneGroup, ResizablePane, ResizableHandle } from '$lib/components/ui/resizable';
	import { toast } from 'svelte-sonner';
	import {
		Send,
		Loader2,
		Download,
		Upload,
		Trash2,
		RefreshCw,
		Wifi,
		WifiOff,
		Maximize2,
		Minimize2,
		X
	} from '@lucide/svelte';
	import AnsiToHtml from 'ansi-to-html';
	import { getStringForEnum } from '$lib/utils';
	import { enablesWorldSaves } from '$lib/utils/console-command';
	import { ListOperationsRequestSchema } from '$lib/proto/carbonpanel/v1/operation_pb';
	import { wsClient } from '$lib/stores/websocket.svelte';
	import { createRequestSequence } from '$lib/utils/request-sequence';
	import {
		CarbonButton,
		CarbonConfirm,
		CarbonModal,
		CarbonSearch,
		CarbonTag
	} from '$lib/components/carbon';
	import ServerTabPanel from '$lib/components/server-ui/ServerTabPanel.svelte';
	import { theme as preferenceTheme } from '$lib/display-preferences.svelte';

	// ANSI defaults must follow the active theme: they are emitted as inline
	// colors on every log line, so a fixed dark palette is unreadable in light.
	let ansiConverter = $derived(
		new AnsiToHtml({
			fg: $preferenceTheme === 'light' ? '#161616' : '#f4f4f4',
			bg: $preferenceTheme === 'light' ? '#ffffff' : '#161616',
			newline: false,
			escapeXML: true,
			stream: true
		})
	);

	let { server, active = false }: { server: Server; active?: boolean } = $props();
	const demoMode = isPublicDemoSession();

	let logEntries = $state<LogEntry[]>([]);

	// Ownership of the live buffer. A log listing (RPC) or a full WebSocket
	// snapshot can resolve after the user has navigated away or after a newer
	// request started; neither may render or persist into the current server's
	// buffer. Two independent sequences cover the two producers.
	const logListingSeq = createRequestSequence();
	const logSubscriptionSeq = createRequestSequence();
	type LogBufferOwner = { generation: number; serverId: string };
	let logBufferOwner: LogBufferOwner = {
		generation: logSubscriptionSeq.next(),
		serverId: server.id
	};

	function rotateLogBuffer(serverId: string): void {
		logBufferOwner = { generation: logSubscriptionSeq.next(), serverId };
	}

	function ownsLogBuffer(owner: LogBufferOwner): boolean {
		return owner.generation === logBufferOwner.generation && owner.serverId === server.id;
	}

	let command = $state('');
	let backupOwnsServer = $state(false);
	let loading = $state(false);
	let autoScroll = $state(true);
	// Command history (session-scoped): ArrowUp/ArrowDown recall.
	let cmdHistory = $state<string[]>([]);
	let histIdx = $state(-1);
	function pushHistory(cmd: string) {
		cmdHistory = [...cmdHistory.slice(-49), cmd];
		histIdx = -1;
	}
	function handleCommandKey(e: KeyboardEvent) {
		if (e.key === 'Enter') {
			sendCommand();
			return;
		}
		if (e.key === 'ArrowUp') {
			e.preventDefault();
			if (cmdHistory.length === 0) return;
			histIdx = histIdx < 0 ? cmdHistory.length - 1 : Math.max(0, histIdx - 1);
			command = cmdHistory[histIdx];
		} else if (e.key === 'ArrowDown') {
			e.preventDefault();
			if (histIdx < 0) return;
			histIdx = histIdx + 1;
			command = histIdx >= cmdHistory.length ? ((histIdx = -1), '') : cmdHistory[histIdx];
		}
	}
	// Assertive error announcer (MINE-135): mirrors error toasts into a
	// role=alert node. The log stream itself is role=log (polite) so
	// per-line output stays quiet for screen readers.
	let alertMessage = $state('');
	let streamUnavailable = $state(false);
	function reportError(message: string, error?: unknown) {
		// Replace the previous announcement on every report, so a suppressed
		// refusal cannot leave an older, unrelated message in role=alert for
		// screen-reader users.
		alertMessage = '';
		// The RPC interceptor already toasted non-silent RPC failures; keep the
		// assertive announcement exactly once without a second error toast.
		if (demoMode) {
			// The public demo must expose one signal per refusal. A tagged failure
			// is already visible as the interceptor toast, so mirroring it into the
			// assertive alert repeats it; an untagged failure uses the durable
			// inline alert instead of adding a second toast. The ordinary product
			// keeps its existing toast plus announcement.
			if (!wasRpcErrorToasted(error)) alertMessage = message;
			return;
		}
		if (!wasRpcErrorToasted(error)) {
			toast.error(message);
		}
		alertMessage = message;
	}
	let scrollAreaRef = $state<HTMLDivElement | null>(null);
	let tailLines = $state(500);
	const MAX_LOG_ENTRIES = 5000;
	let searchQuery = $state('');
	let clearConfirmOpen = $state(false);
	let clearing = $state(false);
	let fullscreenOpen = $state(false);
	let filteredLogs = $derived(
		searchQuery.trim() === ''
			? logEntries
			: logEntries.filter((entry) =>
					entry.message.toLowerCase().includes(searchQuery.trim().toLowerCase())
				)
	);

	let wsConnectionState = $derived(wsClient.state.connectionState);
	let everConnected = $state(false);
	// Deliberately NOT `$state`: this is effect-local bookkeeping used only to
	// detect a connected -> disconnected transition. As `$state` it was both read
	// and written by the effect below, making the effect self-dependent; a
	// rapidly toggling connectionState could drive the effect into
	// `effect_update_depth_exceeded`, which unlinks and abandons the whole
	// flushed batch (including this page's poll interval). Plain `let` keeps the
	// value out of the reactivity graph entirely.
	let fallbackPollTimer: ReturnType<typeof setInterval> | null = null;

	function startFallbackPolling() {
		if (fallbackPollTimer) return;
		fallbackPollTimer = setInterval(() => {
			const state = wsClient.state.connectionState;
			// A signed-out session has no valid token; polling it would only
			// produce another 401/autologout. Stop until a new login reconnects.
			if (active && state !== 'authenticated' && state !== 'signed-out') {
				fetchLogs();
			}
		}, 5000);
	}

	function stopFallbackPolling() {
		if (fallbackPollTimer) {
			clearInterval(fallbackPollTimer);
			fallbackPollTimer = null;
		}
	}

	let previousConnectionState = 'disconnected';
	$effect(() => {
		const s = wsConnectionState;
		if (s === 'connected' || s === 'authenticated') everConnected = true;
		if (s !== 'authenticated') streamUnavailable = false;
		if (s === 'signed-out') {
			// Terminal credential rejection: say so once, never "reconnecting".
			alertMessage = 'Session expired. Sign in again.';
		} else if (
			(previousConnectionState === 'connected' || previousConnectionState === 'authenticated') &&
			s === 'disconnected'
		) {
			alertMessage = 'Console connection lost. Attempting to reconnect.';
		}
		previousConnectionState = s;

		if (active && s !== 'authenticated' && s !== 'signed-out') {
			startFallbackPolling();
		} else {
			stopFallbackPolling();
		}
	});
	let cleanupHandlers: (() => void)[] = [];
	let previousServerId = server.id;
	let previousContainerId = server.containerId;
	let previousStatus = server.status;

	onDestroy(() => {
		stopFallbackPolling();
		untrack(() => cleanupWebSocket());
	});

	$effect(() => {
		if (active) {
			untrack(() => setupWebSocket());
		} else {
			untrack(() => cleanupWebSocket());
		}
	});

	$effect(() => {
		const currentServerId = server.id;
		const currentContainerId = server.containerId;
		const currentStatus = server.status;

		if (currentServerId !== previousServerId) {
			const oldServerId = previousServerId;
			previousServerId = currentServerId;
			previousContainerId = currentContainerId;
			previousStatus = currentStatus;

			untrack(() => {
				wsClient.unsubscribe(oldServerId);
				// Invalidate every in-flight producer for the previous server
				// before the buffer is cleared, so a late listing or full log
				// snapshot for A cannot render or save into B's buffer.
				rotateLogBuffer(currentServerId);
				logEntries = [];
				command = '';
				loading = false;

				// Re-register handlers for the new owner, not just the socket
				// subscription: a captured owner makes stale callbacks inert.
				if (active) setupWebSocket();
			});
		} else if (
			(currentContainerId !== previousContainerId || currentStatus !== previousStatus) &&
			active
		) {
			const containerChanged = currentContainerId !== previousContainerId;
			const hadNoContainer = !previousContainerId && !!currentContainerId;
			const transitionedToActive =
				previousStatus === ServerStatus.CREATING &&
				(currentStatus === ServerStatus.STARTING || currentStatus === ServerStatus.RUNNING);

			previousContainerId = currentContainerId;
			previousStatus = currentStatus;

			// A new container id always starts a new log stream, even when the
			// status stays RUNNING. Fence the old stream and re-register rather
			// than letting a delayed response repaint the recreated view.
			if (containerChanged || hadNoContainer || transitionedToActive) {
				untrack(() => {
					// A recreated container starts a new log stream; drop any
					// in-flight listing from the previous stream before refetch.
					rotateLogBuffer(currentServerId);
					if (active) setupWebSocket();
				});
			}
		}
	});

	// OSS-358/OSS-555: while a backup owns the server's lifecycle transition the
	// backend refuses `save-on`. Surface that before the command is sent instead
	// of letting the console swallow the operator's intent; every other command
	// stays available. Polling is advisory, so failures leave the console usable
	// and the backend refusal remains the source of truth.
	$effect(() => {
		const serverId = server.id;
		if (!active) {
			backupOwnsServer = false;
			return;
		}
		let cancelled = false;
		const refresh = async () => {
			try {
				const response = await rpcClient.operation.listOperations(
					create(ListOperationsRequestSchema, { serverId, limit: 20 }),
					silentCallOptions
				);
				if (!cancelled) {
					backupOwnsServer = response.operations.some((op) => op.holdsLock && op.kind === 'backup');
				}
			} catch {
				// Advisory only: a stale answer must not disable the console.
			}
		};
		void refresh();
		const timer = setInterval(() => void refresh(), 15000);
		return () => {
			cancelled = true;
			clearInterval(timer);
		};
	});

	function setupWebSocket() {
		cleanupWebSocket();
		wsClient.connect();

		// Handlers capture this owner. Navigation or container recreation
		// rotates the owner and re-registers handlers, so a delayed full-list
		// message from the old stream is dropped instead of replacing the view.
		const owner = logBufferOwner;
		const unsubLogs = wsClient.onLogs((serverId, logs) => {
			if (!ownsLogBuffer(owner) || serverId !== owner.serverId) return;
			logEntries = logs.length > MAX_LOG_ENTRIES ? logs.slice(-MAX_LOG_ENTRIES) : logs;
			// The live snapshot is newer than any listing still in flight.
			logListingSeq.next();
		});

		const unsubStreamStatus = wsClient.onMessage(({ payload }) => {
			if (!ownsLogBuffer(owner) || payload.case !== 'log') return;
			const { serverId, streamUnavailable: unavailable } = payload.value;
			if (serverId === owner.serverId && unavailable !== undefined) {
				streamUnavailable = unavailable;
			}
		});

		const unsubLogEntry = wsClient.onLogEntry((serverId, logs) => {
			if (!ownsLogBuffer(owner) || serverId !== owner.serverId || logs.length === 0) return;
			const combined = [...logEntries, ...logs];
			logEntries = combined.length > MAX_LOG_ENTRIES ? combined.slice(-MAX_LOG_ENTRIES) : combined;
		});

		const unsubCommandResult = wsClient.onCommandResult((result) => {
			if (result.serverId === server.id) {
				loading = false;
				if (result.success) {
					toast.success('Command executed');
				} else {
					reportError(result.error || 'Failed to execute command');
				}
			}
		});

		cleanupHandlers = [unsubLogs, unsubStreamStatus, unsubLogEntry, unsubCommandResult];
		wsClient.subscribe(server.id, tailLines);
		fetchLogs();
	}

	function cleanupWebSocket() {
		stopFallbackPolling();
		wsClient.unsubscribe(server.id);
		cleanupHandlers.forEach((cleanup) => cleanup());
		cleanupHandlers = [];
		streamUnavailable = false;
	}

	$effect(() => {
		if (logEntries.length > 0 && autoScroll && scrollAreaRef) {
			queueMicrotask(() => {
				if (scrollAreaRef) {
					scrollAreaRef.scrollTop = scrollAreaRef.scrollHeight;
				}
			});
		}
	});

	function handleScroll() {
		if (!scrollAreaRef) return;
		const { scrollTop, scrollHeight, clientHeight } = scrollAreaRef;
		const atBottom = scrollHeight - scrollTop - clientHeight < 50;
		autoScroll = atBottom;
	}

	async function fetchLogs() {
		loading = true;
		const requestedId = server.id;
		const owner = logBufferOwner;
		const listingSeq = logListingSeq.next();
		try {
			const request = create(GetServerLogsRequestSchema, {
				id: requestedId,
				tail: tailLines
			});
			const response = await rpcClient.server.getServerLogs(request);
			// Both checks matter: identity rejects a response for another server,
			// sequence rejects an older (slower) listing for this same server.
			if (!ownsLogBuffer(owner) || !logListingSeq.isCurrent(listingSeq)) return;
			logEntries = response.logs;
		} catch (error) {
			if (!ownsLogBuffer(owner) || !logListingSeq.isCurrent(listingSeq)) return;
			reportError(
				'Failed to fetch logs: ' + (error instanceof Error ? error.message : 'Unknown error'),
				error
			);
		} finally {
			if (ownsLogBuffer(owner)) loading = false;
		}
	}

	async function clearLogs() {
		const owner = logBufferOwner;
		clearing = true;
		try {
			const request = create(ClearServerLogsRequestSchema, { id: server.id });
			await rpcClient.server.clearServerLogs(request);
			if (!ownsLogBuffer(owner)) return;
			logEntries = [];
			searchQuery = '';
			toast.success('Viewed buffer cleared');
		} catch (error) {
			if (!ownsLogBuffer(owner)) return;
			reportError(
				'Failed to clear logs: ' + (error instanceof Error ? error.message : 'Unknown error'),
				error
			);
		} finally {
			if (ownsLogBuffer(owner)) clearing = false;
		}
	}

	async function sendCommand() {
		if (!command.trim() || loading) return;
		// Defense-in-depth (MINE-129): the input/button are disabled unless
		// RUNNING/UNHEALTHY, but guard here too so no path (Enter, click,
		// programmatic call) can dispatch a command to an inactive server.
		if (server.status !== ServerStatus.RUNNING && server.status !== ServerStatus.UNHEALTHY) return;

		const currentCommand = command.trim();
		if (backupOwnsServer && enablesWorldSaves(currentCommand)) {
			reportError(
				'A backup owns this server right now, so world saves stay off until it finishes.'
			);
			return;
		}
		command = '';
		histIdx = -1;
		loading = true;

		if (wsClient.isReady) {
			pushHistory(currentCommand);
			wsClient.sendCommand(server.id, currentCommand);
			loading = false;
		} else {
			await sendCommandViaRpc(currentCommand);
		}
	}

	async function sendCommandViaRpc(cmdText: string) {
		try {
			const request = create(SendCommandRequestSchema, {
				id: server.id,
				command: cmdText
			});
			const response = await rpcClient.server.sendCommand(request);
			if (response.success) {
				pushHistory(cmdText);
				toast.success('Command executed');
				await fetchLogs();
			} else {
				reportError(response.error || 'Failed to execute command');
			}
		} catch (error) {
			reportError(
				'Failed to execute command: ' + (error instanceof Error ? error.message : 'Unknown error'),
				error
			);
		} finally {
			loading = false;
		}
	}

	let uploading = $state(false);
	async function uploadToMCLogs() {
		if (uploading) return;
		uploading = true;
		try {
			const request = create(UploadToMCLogsRequestSchema, {
				id: server.id
			});
			const response = await rpcClient.server.uploadToMCLogs(request);
			if (response.url) {
				window.open(response.url, '_blank');
				toast.success('Logs uploaded to mclo.gs');
			} else {
				reportError('Failed to upload logs');
			}
		} catch (error) {
			reportError(
				'Failed to upload to mclo.gs: ' + inlineRpcMessage(error, 'Unknown error'),
				error
			);
		} finally {
			uploading = false;
		}
	}

	function downloadLogs() {
		const logText = logEntries.map((entry) => entry.message).join('\n');
		const blob = new Blob([logText], { type: 'text/plain' });
		const url = URL.createObjectURL(blob);
		const a = document.createElement('a');
		a.href = url;
		a.download = `${server.name}-logs-${new Date().toISOString()}.txt`;
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
		URL.revokeObjectURL(url);
		toast.success('Logs downloaded');
	}

	function handleTailChange() {
		if (wsClient.isReady) {
			streamUnavailable = false;
			wsClient.unsubscribe(server.id);
			wsClient.subscribe(server.id, tailLines);
		} else {
			fetchLogs();
		}
	}

	function getConnectionColor() {
		switch (wsConnectionState) {
			case 'authenticated':
				return 'text-success-text';
			case 'connected':
			case 'connecting':
				return 'text-warning-text';
			default:
				return 'text-muted-foreground';
		}
	}
</script>

<!-- Carbon Code/Terminal Container (Requirement 5) -->
{#snippet logList(entries: LogEntry[])}
	<div class="font-mono text-xs leading-relaxed text-foreground">
		{#if entries.length === 0}
			<div class="py-12 text-center font-mono text-xs text-muted-foreground">
				{#if searchQuery.trim() !== '' && logEntries.length > 0}
					No lines match this filter.
				{:else if server.status === ServerStatus.CREATING}
					Server container is being initialized and configured…
				{:else if [ServerStatus.RUNNING, ServerStatus.STARTING, ServerStatus.UNHEALTHY].includes(server.status)}
					No logs available. Try refreshing or waiting for container output.
				{:else}
					No logs available. Start server to view live container telemetry.
				{/if}
			</div>
		{:else}
			{#each entries as entry, i (i)}
				<div class="log-line break-words whitespace-pre-wrap" data-type={entry.level}>
					<!-- eslint-disable-next-line svelte/no-at-html-tags -->
					{@html ansiConverter.toHtml(entry.message)}
				</div>
			{/each}
		{/if}
	</div>
{/snippet}

{#snippet consolePane(expanded: boolean)}
	<ServerTabPanel
		title="Server Console"
		description={expanded ? server.name : 'Live container logs and command input'}
		fill={!expanded}
		class={expanded ? 'h-full min-h-0 border-0' : ''}
	>
		{#snippet chip()}
			<CarbonTag type={server.status === ServerStatus.RUNNING ? 'green' : 'gray'} size="sm">
				{getStringForEnum(ServerStatus, server.status)?.toUpperCase()}
			</CarbonTag>
			{#if wsConnectionState === 'authenticated'}
				<Wifi class="h-3.5 w-3.5 {getConnectionColor()}" />
			{:else}
				<WifiOff class="h-3.5 w-3.5 {getConnectionColor()}" />
			{/if}
			{#if everConnected && wsConnectionState !== 'authenticated' && wsConnectionState !== 'signed-out'}
				<CarbonTag type="yellow" size="sm">
					<span class="motion-pulse">RECONNECTING</span>
				</CarbonTag>
			{/if}
			{#if wsConnectionState === 'signed-out'}
				<CarbonTag type="red" size="sm" aria-label="Session expired, signed out">
					SIGNED OUT
				</CarbonTag>
			{/if}
			{#if wsConnectionState === 'disconnected'}
				<button
					type="button"
					onclick={() => wsClient.reconnect()}
					class="cursor-pointer font-mono text-xs text-accent-text hover:text-accent-text hover:underline"
					aria-label="Reconnect WebSocket"
				>
					Reconnect
				</button>
			{/if}
		{/snippet}
		{#snippet actions()}
			<CarbonButton
				kind="ghost"
				size="sm"
				iconOnly
				onclick={fetchLogs}
				disabled={loading}
				aria-label="Refresh logs"
				title="Refresh logs"
			>
				{#if loading}
					<Loader2 class="h-3.5 w-3.5 animate-spin" />
				{:else}
					<RefreshCw class="h-3.5 w-3.5" />
				{/if}
			</CarbonButton>
			<CarbonButton
				kind="ghost"
				size="sm"
				iconOnly
				onclick={uploadToMCLogs}
				disabled={uploading}
				aria-label="Upload logs to mclo.gs"
				title="Upload logs to mclo.gs"
			>
				{#if uploading}
					<Loader2 class="h-3.5 w-3.5 animate-spin" />
				{:else}
					<Upload class="h-3.5 w-3.5" />
				{/if}
			</CarbonButton>
			<CarbonButton
				kind="ghost"
				size="sm"
				iconOnly
				onclick={downloadLogs}
				disabled={logEntries.length === 0}
				aria-label="Download raw log"
				title="Download raw log"
			>
				<Download class="h-3.5 w-3.5" />
			</CarbonButton>
			<CarbonButton
				kind="ghost"
				size="sm"
				iconOnly
				onclick={() => (clearConfirmOpen = true)}
				disabled={logEntries.length === 0}
				aria-label="Clear log buffer"
				title="Clear viewed buffer (daemon logs are kept)"
			>
				<Trash2 class="h-3.5 w-3.5" />
			</CarbonButton>
			<CarbonButton
				kind="ghost"
				size="sm"
				iconOnly
				onclick={() => (fullscreenOpen = !fullscreenOpen)}
				aria-label={expanded ? 'Exit fullscreen console' : 'Expand console'}
				title={expanded ? 'Exit fullscreen (Esc)' : 'Expand console'}
			>
				{#if expanded}
					<Minimize2 class="h-3.5 w-3.5" />
				{:else}
					<Maximize2 class="h-3.5 w-3.5" />
				{/if}
			</CarbonButton>
			{#if expanded}
				<CarbonButton
					kind="ghost"
					size="sm"
					iconOnly
					onclick={() => (fullscreenOpen = false)}
					aria-label="Close fullscreen console"
					title="Close (Esc)"
				>
					<X class="h-4 w-4" />
				</CarbonButton>
			{/if}
		{/snippet}
		{#snippet toolbar()}
			<div class="flex items-center gap-2 px-4 py-2">
				<div class="flex-1">
					<CarbonSearch bind:value={searchQuery} placeholder="Filter logs…" size="sm" />
				</div>
				{#if searchQuery.trim() !== ''}
					<span class="font-mono text-xs whitespace-nowrap text-muted-foreground">
						{filteredLogs.length} of {logEntries.length}
					</span>
				{/if}
			</div>
		{/snippet}
		<ResizablePaneGroup
			direction="vertical"
			class="h-full min-h-0 w-full overflow-hidden rounded-none bg-background font-mono text-foreground"
		>
			<ResizablePane defaultSize={78} minSize={30}>
				<div class="flex h-full min-h-0 flex-col">
					<div class="sr-only" role="alert">{alertMessage}</div>
					{#if streamUnavailable}
						<p
							role="alert"
							class="shrink-0 border-b border-border bg-background px-3 py-2 text-xs text-warning-text"
						>
							Docker log source unavailable. Retrying. Viewed logs remain available.
						</p>
					{/if}
					<!-- Terminal Output Stream: role=log is implicitly aria-live=polite -->
					<div
						role="log"
						aria-live="polite"
						aria-label="Server console output"
						class="custom-scrollbar min-h-0 flex-1 overflow-x-auto overflow-y-auto bg-background p-4 selection:bg-primary selection:text-primary-foreground"
						bind:this={scrollAreaRef}
						onscroll={handleScroll}
					>
						{@render logList(filteredLogs)}
					</div>
				</div>
			</ResizablePane>

			<ResizableHandle class="bg-secondary transition-colors hover:bg-secondary" />

			<!-- Carbon Command Input Bar -->
			<div class="flex flex-col bg-card">
				{#if backupOwnsServer}
					<p
						class="border-b border-border px-3 py-2 font-mono text-xs text-warning-text"
						role="status"
						data-testid="console-backup-notice"
					>
						A backup owns this server. World saves stay off until it finishes.
					</p>
				{/if}
				<div class="flex shrink-0 items-center gap-2 p-3">
					<span class="font-mono text-sm font-bold text-accent-text select-none">$</span>
					<input
						type="text"
						data-testid="console-command"
						placeholder={server.status === ServerStatus.CREATING
							? 'Server is creating…'
							: server.status === ServerStatus.STARTING
								? 'Server is starting…'
								: server.status === ServerStatus.RUNNING || server.status === ServerStatus.UNHEALTHY
									? 'Enter Minecraft server command (↑↓ recalls history)…'
									: 'Server must be active to execute commands'}
						bind:value={command}
						disabled={server.status !== ServerStatus.RUNNING &&
							server.status !== ServerStatus.UNHEALTHY}
						onkeydown={handleCommandKey}
						class="h-9 flex-1 rounded-none border border-border bg-background px-3 font-mono text-xs text-foreground transition-all placeholder:text-muted-foreground focus:border-primary focus:outline-none disabled:opacity-40"
					/>
					<button
						type="button"
						data-testid="console-send"
						onclick={sendCommand}
						disabled={(server.status !== ServerStatus.RUNNING &&
							server.status !== ServerStatus.UNHEALTHY) ||
							!command.trim() ||
							loading}
						class="flex h-9 cursor-pointer items-center gap-1.5 rounded-none bg-primary px-4 font-mono text-xs text-primary-foreground transition-colors hover:bg-[var(--button-primary-hover)] active:bg-[var(--button-primary-active)] disabled:bg-secondary disabled:text-foreground disabled:opacity-40"
					>
						<Send class="h-3.5 w-3.5" />
						<span>Send</span>
					</button>
				</div>

				<!-- Status / Config Footer -->
				<div
					class="flex shrink-0 items-center justify-between border-t border-border bg-background px-3 py-1.5 font-mono text-xs text-muted-foreground"
				>
					<div class="flex items-center gap-4">
						<label class="flex cursor-pointer items-center gap-2 select-none">
							<input
								type="checkbox"
								bind:checked={autoScroll}
								class="h-3.5 w-3.5 rounded-none accent-primary"
							/>
							<span>Auto-scroll</span>
						</label>
						<div class="flex items-center gap-1.5">
							<span>Tail:</span>
							<select
								bind:value={tailLines}
								onchange={handleTailChange}
								class="h-6 rounded-none border border-border bg-card px-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
							>
								<option value={100}>100</option>
								<option value={500}>500</option>
								<option value={1000}>1000</option>
								<option value={2000}>2000</option>
							</select>
						</div>
						{#if expanded}
							<span class="hidden font-mono text-xs text-muted-foreground sm:inline">
								Esc closes
							</span>
						{/if}
					</div>
					<div class="font-mono text-xs text-muted-foreground">
						{logEntries.length} lines in viewed buffer
					</div>
				</div>
			</div>
		</ResizablePaneGroup>
	</ServerTabPanel>
{/snippet}

{#if !fullscreenOpen}
	{@render consolePane(false)}
{/if}

<CarbonConfirm
	bind:open={clearConfirmOpen}
	title="Clear viewed log buffer?"
	message="Clears the viewed buffer only. Daemon logs are kept. This cannot be undone."
	confirmLabel="Clear viewed buffer"
	danger={true}
	confirming={clearing}
	onconfirm={clearLogs}
	onclose={() => {}}
/>

<CarbonModal
	bind:open={fullscreenOpen}
	title="Server Console"
	fullscreen
	bare
	hasFooter={false}
	onclose={async () => {
		// The inline pane remounts on close; return focus to its expand button.
		await tick();
		const button = document.querySelector('[aria-label="Expand console"]') as HTMLElement | null;
		button?.focus();
	}}
>
	{@render consolePane(true)}
</CarbonModal>

<style>
	.custom-scrollbar {
		scrollbar-width: thin;
		scrollbar-color: var(--secondary) transparent;
	}

	.custom-scrollbar::-webkit-scrollbar {
		width: 10px;
	}

	.custom-scrollbar::-webkit-scrollbar-track {
		background: var(--background);
	}

	.custom-scrollbar::-webkit-scrollbar-thumb {
		background-color: var(--secondary);
		border-radius: 0px;
	}

	.custom-scrollbar::-webkit-scrollbar-thumb:hover {
		background-color: var(--muted-foreground);
	}

	.log-line {
		padding: 1px 0;
		line-height: 1.5;
	}

	.log-line:hover {
		background-color: var(--accent);
	}

	.log-line[data-type='command'] {
		/* tag-blue-text is the darker blue in light theme, so it also clears AA
		 * when the row is hovered over the accent surface. */
		color: var(--tag-blue-text);
		font-weight: 500;
	}

	.log-line[data-type='command']::before {
		content: '$ ';
		color: var(--primary);
		font-weight: bold;
	}

	.log-line[data-type='command_output'] {
		opacity: 0.9;
		padding-left: 0.75rem;
	}

	/* Severity tinting: backend marks skipped-burst sentinels as warn and
	   failures as error so they stand out from the info/debug stream. */
	.log-line[data-type='warn'] {
		color: var(--warning-text);
		border-left: 2px solid var(--warning);
		padding-left: 0.5rem;
	}

	.log-line[data-type='error'] {
		color: var(--destructive-text);
		border-left: 2px solid var(--destructive);
		padding-left: 0.5rem;
	}
</style>
