<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { Dialog as DialogPrimitive } from 'bits-ui';
	import {
		DialogContent,
		DialogDescription,
		DialogHeader,
		DialogTitle
	} from '$lib/components/ui/dialog';
	import { CarbonButton } from '$lib/components/carbon';
	import { Download, Loader2, Package } from '@lucide/svelte';
	import { toast } from 'svelte-sonner';
	import { wasRpcErrorToasted } from '$lib/api/rpc-client';
	import { inlineRpcMessage } from '$lib/api/rpc-error';
	import DatapackSearch from '$lib/components/datapack-search.svelte';

	interface Props {
		open: boolean;
		gameVersion?: string;
		description?: string;
		/** The install goes into the shared update batch instead of the live world. */
		staged?: boolean;
		/** Installs a datapack by index id. Injected so the dialog works for
		 * servers (world datapacks/) and studio packs (override datapacks/). */
		install: (datapackId: string, gameVersion: string, indexer: string) => Promise<void>;
		onInstalled?: () => void;
	}

	let {
		open = $bindable(false),
		gameVersion = '',
		description = "Search and install datapacks into the world's datapacks/ folder. Datapacks run on Vanilla servers with no mod loader.",
		staged = false,
		install,
		onInstalled
	}: Props = $props();

	let installing = $state<Record<string, boolean>>({});

	async function installDatapack(id: string, name: string, indexer: string) {
		installing = { ...installing, [id]: true };
		try {
			await install(id, gameVersion, indexer);
			toast.success(
				staged
					? `Staged datapack ${name}. Find it in the Scheduled update card above the tabs.`
					: `Installed datapack ${name}`
			);
			onInstalled?.();
		} catch (e) {
			if (!wasRpcErrorToasted(e)) {
				toast.error(inlineRpcMessage(e, 'Install failed'));
			}
		} finally {
			installing = { ...installing, [id]: false };
		}
	}
</script>

<DialogPrimitive.Root bind:open>
	<DialogContent class="border-border bg-background text-foreground sm:max-w-2xl">
		<DialogHeader>
			<DialogTitle class="flex items-center gap-2">
				<Package class="h-4 w-4" /> Browse Datapacks
			</DialogTitle>
			<DialogDescription class="text-muted-foreground">{description}</DialogDescription>
		</DialogHeader>

		{#if staged}
			<p
				class="border-l-2 border-accent-text bg-card px-3 py-2 text-xs leading-relaxed text-muted-foreground"
				role="note"
			>
				Staged installs wait for the server's apply window. The live world is not changed; review
				them in the Scheduled update card above the tabs.
			</p>
		{/if}

		<DatapackSearch {gameVersion} emptyHint="Search for datapacks to install into this world.">
			{#snippet actions(d)}
				<CarbonButton
					onclick={() => installDatapack(d.id, d.name, d.indexer)}
					disabled={installing[d.id]}
					class="rounded-none bg-primary text-white"
				>
					{#if installing[d.id]}<Loader2 class="h-4 w-4 animate-spin" />{:else}<Download
							class="h-4 w-4"
						/>{/if}
					{staged ? 'Stage' : 'Install'}
				</CarbonButton>
			{/snippet}
		</DatapackSearch>
	</DialogContent>
</DialogPrimitive.Root>
