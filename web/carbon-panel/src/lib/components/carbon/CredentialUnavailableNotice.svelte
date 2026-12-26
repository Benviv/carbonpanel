<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->

<script lang="ts">
	import { Key } from '@lucide/svelte';
</script>

<div class="rounded-none border border-dashed border-border bg-background p-4 text-center">
	<Key class="mx-auto mb-2 h-6 w-6 text-muted-foreground" aria-hidden="true" />
	<p class="text-xs text-muted-foreground">
		Credential changes are not available in the public demo. This visitor uses a synthetic session,
		so no password, provider, or recovery key is accepted here.
	</p>
</div>
