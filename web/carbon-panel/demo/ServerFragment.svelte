<!-- SPDX-License-Identifier: MPL-2.0 -->
<script lang="ts">
	import { onMount, onDestroy } from 'svelte';
	import { RotateCcw } from '@lucide/svelte';
	import ServerLifecycleActions from '$lib/components/fragments/ServerLifecycleActions.svelte';
	import CarbonTag from '$lib/components/carbon/CarbonTag.svelte';
	import {
		serverStatusLabel as getStatusDisplayName,
		serverStatusTone as getStatusTagType
	} from '$lib/features/servers/presentation';
	import { ServerStatus } from '$lib/proto/carbonpanel/v1/common_pb';
	let ready = $state(false);
	let status = $state(ServerStatus.RUNNING);
	let busy = $state(false);
	let message = $state('Server running');
	const initialActivity = [
		'World loaded: The Overworld',
		'Alex, River and Sam joined',
		'Server ready · Paper 1.21.1'
	];
	let activity = $state([...initialActivity]);
	let showActivity = $state(false);
	let timer: ReturnType<typeof setTimeout> | undefined;
	let fragmentRoot: HTMLDivElement;
	function publishWorldState() {
		fragmentRoot?.dispatchEvent(
			new CustomEvent('carbon-demo-server-state', {
				bubbles: true,
				composed: true,
				detail: { running: status === ServerStatus.RUNNING }
			})
		);
	}
	onMount(() => {
		ready = true;
		publishWorldState();
	});
	onDestroy(() => clearTimeout(timer));
	function reset() {
		clearTimeout(timer);
		status = ServerStatus.RUNNING;
		busy = false;
		message = 'Server reset';
		activity = [...initialActivity];
		showActivity = false;
		publishWorldState();
	}
	function act(action: 'start' | 'stop' | 'restart') {
		if (busy) return;
		busy = true;
		status = action === 'stop' ? ServerStatus.STOPPING : ServerStatus.STARTING;
		publishWorldState();
		showActivity = true;
		activity = [action === 'start' ? 'Starting container…' : 'Saving world and player data…'];
		message =
			action === 'stop'
				? 'Stopping server'
				: action === 'restart'
					? 'Restarting server'
					: 'Starting server';
		timer = setTimeout(() => {
			status = action === 'stop' ? ServerStatus.STOPPED : ServerStatus.RUNNING;
			busy = false;
			publishWorldState();
			activity =
				action === 'stop'
					? ['World and player data saved', 'Container stopped · memory released']
					: [
							'World loaded: The Overworld',
							'Server ready · accepting connections',
							'Alex, River and Sam rejoined'
						];
			message = action === 'stop' ? 'Server stopped' : 'Server running';
		}, 1000);
	}
</script>

<div class="fragment-root server-demo" data-carbon-theme="dark" bind:this={fragmentRoot}>
	<fieldset disabled={!ready}>
		<header class="demo-heading">
			<div class="demo-identity">
				<span class="demo-eyebrow">MINECRAFT SERVER</span>
				<div class="server-title-row">
					<h3>The Overworld</h3>
					<span class="engine-pill engine-pill-teal">Paper</span>
					<span class="engine-pill">MC 1.21.1</span>
				</div>
				<p>Local Docker node · JDK 21</p>
			</div>
			<div class="demo-heading-actions">
				<CarbonTag type={getStatusTagType(status)}>{getStatusDisplayName(status)}</CarbonTag><button
					class="demo-reset"
					onclick={reset}
					aria-label="Reset example"
					title="Reset example"
				>
					<RotateCcw size={15} aria-hidden="true" />
				</button>
			</div>
		</header>
		<div class="server-telemetry" aria-label="Sample server resources">
			<div class="telemetry-bars">
				<div class="telemetry-bar-item">
					<div class="telemetry-bar-head">
						<span>RAM</span>
						<strong>
							{status === ServerStatus.RUNNING ? '1.8' : busy ? '—' : '0.0'} / 4.0 GiB
						</strong>
					</div>
					<div class="telemetry-track" aria-hidden="true">
						<span
							class="telemetry-fill telemetry-fill-ram"
							style={`width:${status === ServerStatus.RUNNING ? 45 : busy ? 18 : 0}%`}
						></span>
					</div>
				</div>
				<div class="telemetry-bar-item">
					<div class="telemetry-bar-head">
						<span>CPU</span>
						<strong class="telemetry-accent">
							{status === ServerStatus.RUNNING ? '14.2%' : busy ? '28.0%' : '0.0%'}
						</strong>
					</div>
					<div class="telemetry-track" aria-hidden="true">
						<span
							class="telemetry-fill telemetry-fill-cpu"
							style={`width:${status === ServerStatus.RUNNING ? 14 : busy ? 28 : 0}%`}
						></span>
					</div>
				</div>
			</div>
			<dl class="telemetry-inline">
				<div>
					<dt>TPS</dt>
					<dd class:is-healthy={status === ServerStatus.RUNNING}>
						{status === ServerStatus.RUNNING ? '20.0' : '—'}
					</dd>
				</div>
				<div>
					<dt>Players</dt>
					<dd class:is-healthy={status === ServerStatus.RUNNING}>
						{status === ServerStatus.RUNNING ? '3 / 20' : '0 / 20'}
					</dd>
				</div>
				<div class="telemetry-address">
					<dt>Address</dt>
					<dd><code>overworld.example.com</code></dd>
				</div>
			</dl>
		</div>
		<div class="server-controls">
			<ServerLifecycleActions {status} actionLoading={busy} onaction={act} />
		</div>
		<details class="server-activity" bind:open={showActivity}>
			<summary>
				Activity<span>
					{busy ? 'In progress' : status === ServerStatus.RUNNING ? '3 online' : 'Stopped'}
				</span>
			</summary>
			<ol>
				{#each activity as line (line)}<li>{line}</li>{/each}
			</ol>
		</details>
		<div class="sr-only" role="status">{message}</div>
	</fieldset>
</div>
